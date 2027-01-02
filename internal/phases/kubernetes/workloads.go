package kubernetes

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/logging"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/retry"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/shell"
)

var k3sManifestsDirPattern = regexp.MustCompile(`^/tmp/k3s-manifests\.[A-Za-z0-9]{6}$`)

func (p *Phase) deployWorkloads(ctx context.Context, master1 config.NodeDetail) error {
	manifestsDir, cleanup, err := p.prepareManifests(ctx, master1)
	if err != nil {
		return err
	}
	defer cleanup()

	backupsOn, secretPath, backupSecretPath, backupConfigPath, err := p.uploadGeneratedManifests(ctx, master1, manifestsDir)
	if err != nil {
		return err
	}
	if err := p.applyGeneratedManifests(ctx, master1, manifestsDir, secretPath, backupSecretPath, backupConfigPath, backupsOn); err != nil {
		return err
	}
	if err := p.applyKustomizeRoots(ctx, master1, manifestsDir, backupsOn); err != nil {
		return err
	}
	if backupsOn {
		if err := p.syncBackupSchedules(ctx, master1); err != nil {
			return err
		}
	} else if err := p.removeBackupStack(ctx, master1); err != nil {
		return err
	}
	if err := p.waitForMariaDB(ctx, master1); err != nil {
		return err
	}
	return p.applyInitJob(ctx, master1, manifestsDir)
}

// prepareManifests extracts the kustomize tree (base, backups, jobs,
// monitoring and the overlays) to master1, preserving the layout so relative
// references (e.g. ../../base) resolve.
func (p *Phase) prepareManifests(ctx context.Context, master1 config.NodeDetail) (string, func(), error) {
	logging.Info("Applying Kubernetes Manifests (kustomize)...")
	// Create a unique private directory (0700) via mktemp instead of a fixed
	// /tmp path so concurrent runs cannot collide or race on symlinks.
	out, stderr, code, err := p.pool.RunCommand(ctx, master1.IP, "mktemp -d /tmp/k3s-manifests.XXXXXX")
	if err != nil || code != 0 {
		return "", nil, fmt.Errorf("create private manifest directory failed (exit %d): %v %s", code, err, strings.TrimSpace(stderr))
	}
	manifestsDir := strings.TrimSpace(out)
	if !k3sManifestsDirPattern.MatchString(manifestsDir) {
		return "", nil, fmt.Errorf("unexpected manifest directory path from mktemp: %q", manifestsDir)
	}
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, errOut, rmCode, rmErr := p.pool.RunCommand(cleanupCtx, master1.IP, "rm -rf -- "+shell.Quote(manifestsDir)); rmErr != nil || rmCode != 0 {
			logging.Warn("Failed to remove temporary manifest directory %s on %s (exit %d): %v %s",
				manifestsDir, master1.IP, rmCode, rmErr, strings.TrimSpace(errOut))
		}
	}

	if err := copyKustomizeTree(ctx, p.pool, master1.IP, manifestsDir); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("failed to copy the kustomize tree: %w", err)
	}

	generatedDir := fmt.Sprintf("%s/generated", manifestsDir)
	if err := runChecked(ctx, p.pool, master1.IP, "install -d -m 0700 -- "+shell.Quote(generatedDir), "create generated manifest directory"); err != nil {
		cleanup()
		return "", nil, err
	}
	return manifestsDir, cleanup, nil
}

// uploadGeneratedManifests generates the MariaDB and backup credentials from
// config.yaml and uploads them. All files are generated before the first apply,
// so a malformed value fails before any object is created.
func (p *Phase) uploadGeneratedManifests(ctx context.Context, master1 config.NodeDetail, manifestsDir string) (bool, string, string, string, error) {
	generatedDir := fmt.Sprintf("%s/generated", manifestsDir)
	secretManifest, err := makeMariaDBSecret(p.cfg.Database.RootPassword, p.cfg.Database.Password, p.cfg.Database.ExporterPassword)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to generate MariaDB Secret manifest: %w", err)
	}
	secretPath := fmt.Sprintf("%s/mariadb-secret.yaml", generatedDir)
	if err := p.pool.CopyContent(ctx, master1.IP, secretManifest, secretPath, 0600); err != nil {
		return false, "", "", "", fmt.Errorf("failed to copy generated MariaDB Secret: %w", err)
	}

	// Backups live off the DRBD device (Garage S3 on the hypervisor). The jobs
	// read the endpoint/bucket from a ConfigMap and the credentials from a
	// Secret, both generated here so config.yaml stays the single source of
	// truth. When backup.engine is empty the whole feature is skipped.
	backupsOn := p.cfg.BackupEnabled()
	backupSecretPath := ""
	backupConfigPath := ""
	if backupsOn {
		backupSecret, err := makeBackupSecret(p.cfg.BackupAccessKey(), p.cfg.Backup.SecretKey)
		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to generate backup Secret manifest: %w", err)
		}
		backupSecretPath = fmt.Sprintf("%s/backup-secret.yaml", generatedDir)
		if err := p.pool.CopyContent(ctx, master1.IP, backupSecret, backupSecretPath, 0600); err != nil {
			return false, "", "", "", fmt.Errorf("failed to copy generated backup Secret: %w", err)
		}

		backupConfig, err := makeBackupConfigMap(p.cfg.BackupS3Endpoint(), p.cfg.BackupBucket(), p.cfg.BackupS3Region(), p.cfg.BackupRetentionDays())
		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to generate backup ConfigMap manifest: %w", err)
		}
		backupConfigPath = fmt.Sprintf("%s/backup-config.yaml", generatedDir)
		if err := p.pool.CopyContent(ctx, master1.IP, backupConfig, backupConfigPath, 0644); err != nil {
			return false, "", "", "", fmt.Errorf("failed to copy generated backup ConfigMap: %w", err)
		}
	}
	return backupsOn, secretPath, backupSecretPath, backupConfigPath, nil
}

// applyGeneratedManifests creates the namespace and credentials before any
// workload can start against a missing Secret.
func (p *Phase) applyGeneratedManifests(ctx context.Context, master1 config.NodeDetail, manifestsDir, secretPath, backupSecretPath, backupConfigPath string, backupsOn bool) error {
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -f "+shell.Quote(manifestsDir+"/base/namespace.yaml"), "apply Kubernetes namespace"); err != nil {
		return err
	}
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -f "+shell.Quote(secretPath), "apply MariaDB Secret"); err != nil {
		return err
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	_, _, rmCode, rmErr := p.pool.RunCommand(cleanupCtx, master1.IP, "rm -f -- "+shell.Quote(secretPath))
	cancel()
	if rmErr != nil || rmCode != 0 {
		return fmt.Errorf("failed to remove generated MariaDB Secret manifest %s (exit %d): %w", secretPath, rmCode, rmErr)
	}

	if backupsOn {
		if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -f "+shell.Quote(backupConfigPath), "apply backup ConfigMap"); err != nil {
			return err
		}
		if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -f "+shell.Quote(backupSecretPath), "apply backup Secret"); err != nil {
			return err
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_, _, rmCode, rmErr := p.pool.RunCommand(cleanupCtx, master1.IP, "rm -f -- "+shell.Quote(backupSecretPath))
		cancel()
		if rmErr != nil || rmCode != 0 {
			return fmt.Errorf("failed to remove generated backup Secret manifest %s (exit %d): %w", backupSecretPath, rmCode, rmErr)
		}
	}
	return nil
}

func (p *Phase) applyKustomizeRoots(ctx context.Context, master1 config.NodeDetail, manifestsDir string, backupsOn bool) error {
	// Core platform via the lab kustomize overlay (base + overlays).
	logging.Info("Applying base manifests with kustomize (kubectl apply -k overlays/lab)...")
	err := retry.DoContext(ctx, retry.Config{MaxAttempts: 6, Interval: 5 * time.Second, Timeout: 60 * time.Second}, func(attemptCtx context.Context) error {
		return runChecked(attemptCtx, p.pool, master1.IP, "kubectl apply -k "+shell.Quote(manifestsDir+"/overlays/lab"), "apply base kustomize overlay")
	})
	if err != nil {
		return fmt.Errorf("failed to apply base kustomize overlay: %w", err)
	}

	// Least-privilege scrape RBAC for Prometheus (ServiceAccount + read-only
	// ClusterRole/binding). It lives in its own kustomize root because it
	// targets kube-system, which the other roots rewrite via `namespace:`.
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -k "+shell.Quote(manifestsDir+"/monitoring"), "apply Prometheus scrape RBAC"); err != nil {
		return err
	}

	// Off-DRBD backup stack (only when configured).
	if backupsOn {
		if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -k "+shell.Quote(manifestsDir+"/backups"), "apply backup kustomize root"); err != nil {
			return err
		}
	}
	return nil
}

// syncBackupSchedules keeps the CronJob schedules in sync with config.yaml;
// the schedules baked into the manifests are only fallbacks. Schedules are
// validated in config.Validate() to be shell-safe. A failed patch is fatal:
// silently leaving the fallback schedule would run the backup at a time the
// operator did not configure.
func (p *Phase) syncBackupSchedules(ctx context.Context, master1 config.NodeDetail) error {
	schedules := []struct {
		name string
		spec string
	}{
		{"mariadb-backup", p.cfg.BackupSchedule()},
		{"mariadb-restore-test", p.cfg.BackupRestoreTestSchedule()},
	}
	for _, sched := range schedules {
		patch := fmt.Sprintf(`{"spec":{"schedule":"%s"}}`, sched.spec)
		cmd := fmt.Sprintf("kubectl patch cronjob %s -n cms --type merge -p '%s'", sched.name, patch)
		if err := runCheckedRetry(ctx, p.pool, master1.IP, cmd, "sync the schedule of CronJob "+sched.name); err != nil {
			return err
		}
	}
	return nil
}

// removeBackupStack deletes the backup CronJobs and their credentials when
// backup.engine is empty. Without it, disabling the feature in config.yaml
// leaves the previously applied CronJobs running against a bucket the deploy
// no longer provisions.
func (p *Phase) removeBackupStack(ctx context.Context, master1 config.NodeDetail) error {
	logging.Info("Backup disabled (backup.engine is empty); removing any previously deployed backup CronJobs and credentials...")
	cmd := "kubectl delete cronjob mariadb-backup mariadb-restore-test -n cms --ignore-not-found=true && " +
		"kubectl delete secret backup-secret -n cms --ignore-not-found=true && " +
		"kubectl delete configmap backup-config -n cms --ignore-not-found=true"
	return runCheckedRetry(ctx, p.pool, master1.IP, cmd, "remove the disabled backup stack")
}

func (p *Phase) waitForMariaDB(ctx context.Context, master1 config.NodeDetail) error {
	logging.Info("Waiting for MariaDB pod to be Ready...")
	// The StatefulSet controller creates mariadb-0 asynchronously and
	// `kubectl wait` fails outright when no pod matches yet, so wait for the
	// pod object to appear before waiting on its readiness condition.
	err := retry.DoContext(ctx, retry.Config{MaxAttempts: 40, Interval: 3 * time.Second, MaxInterval: 10 * time.Second, Timeout: 2 * time.Minute}, func(attemptCtx context.Context) error {
		return runChecked(attemptCtx, p.pool, master1.IP, "kubectl get pod mariadb-0 -n cms", "wait for the MariaDB pod to be created")
	})
	if err != nil {
		return fmt.Errorf("mariadb pod was never created: %w", err)
	}
	// Wait for condition=Ready (backed by startupProbe + readinessProbe) so
	// MariaDB has finished InnoDB initialization and is serving TCP 3306.
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl wait --for=condition=Ready pod/mariadb-0 -n cms --timeout=300s", "wait for MariaDB pod"); err != nil {
		return fmt.Errorf("mariadb pod failed to become Ready: %w", err)
	}
	return nil
}

func (p *Phase) applyInitJob(ctx context.Context, master1 config.NodeDetail, manifestsDir string) error {
	logging.Info("Applying init-db-job...")
	// The Job name is fixed, so a resumed deploy has to clear the previous
	// object first. kubectl delete already waits for it to disappear, but the
	// failure was discarded: a delete that did not happen turned into a
	// confusing "object is being deleted" error on the apply instead.
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl delete job init-wordpress-db -n cms --ignore-not-found=true", "clear previous MariaDB initialization Job"); err != nil {
		return err
	}
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl apply -k "+shell.Quote(manifestsDir+"/jobs"), "apply MariaDB initialization Job"); err != nil {
		return err
	}

	logging.Info("Waiting for init-db-job completion...")
	// The Job exists as soon as it is applied; wait for its complete condition.
	if err := runCheckedRetry(ctx, p.pool, master1.IP, "kubectl wait --for=condition=complete job/init-wordpress-db -n cms --timeout=300s", "wait for MariaDB initialization Job"); err != nil {
		return fmt.Errorf("init-wordpress-db job did not complete: %w", err)
	}
	return nil
}

// copyKustomizeTree copies the embedded kubernetes/ kustomize tree to the remote
// host, preserving the directory layout so relative resource references
// (e.g. ../../base from an overlay) keep working. The whole tree is packed into
// a single tar and extracted in one SSH session (directories 0700, files 0644)
// instead of one round-trip per directory and per file.
