package puppet

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/logging"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/shell"
)

// catalogConcurrency resolves the first-catalog concurrency: the
// PUPPET_CONCURRENCY environment variable wins, then deploy.puppet_concurrency,
// and finally an automatic value derived from the host's CPU count (4 to 8).
// The measured run at concurrency 6 took 376s for 1,953s of per-node work
// (floor 325.5s), so ordering controls the tail but cannot beat the floor.
func (p *Phase) catalogConcurrency() (int, string) {
	if envC := strings.TrimSpace(os.Getenv("PUPPET_CONCURRENCY")); envC != "" {
		if c, err := strconv.Atoi(envC); err == nil && c > 0 {
			return c, "PUPPET_CONCURRENCY"
		}
		logging.Warn("Ignoring invalid PUPPET_CONCURRENCY=%q (expected a positive integer)", envC)
	}
	if c := p.cfg.Deploy.PuppetConcurrency; c > 0 {
		return c, "config"
	}
	c := runtime.NumCPU() / 2
	if c < 4 {
		c = 4
	}
	if c > 8 {
		c = 8
	}
	return c, "auto"
}

// firstCatalogCommand runs one agent catalog with the daemon stopped to avoid
// the catalog lock, then always leaves the service running. A failed catalog
// still restarts the daemon so the node keeps retrying instead of silently
// drifting with Puppet disabled.
func firstCatalogCommand(server string) string {
	return fmt.Sprintf(`
		set +e
		systemctl stop puppet 2>/dev/null || true
		/opt/puppetlabs/bin/puppet agent -t --server %s
		code=$?
		if [ $code -eq 0 ] || [ $code -eq 2 ]; then
			if ! systemctl start puppet; then
				echo "puppet service failed to start after a successful catalog" >&2
				exit 1
			fi
			if ! systemctl is-active --quiet puppet; then
				echo "puppet service is not active after a successful catalog" >&2
				exit 1
			fi
			exit 0
		fi
		systemctl start puppet 2>/dev/null || true
		exit $code
	`, shell.Quote(server))
}

// isPuppetSSLResetError identifies failures that can be repaired by deleting
// the agent's stale certificate and asking the server for a new one. A key
// mismatch is the historical case; signature/verify failures are the same
// class of stale or partially rotated SSL state.
func isPuppetSSLResetError(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	for _, marker := range []string{
		"does not match its private key",
		"certificate signature failure",
		"certificate verify failed",
	} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	return false
}

// catalogRank returns the role -> scheduling rank map for the first catalog.
// internal-storage must rank first: CMS frontends mount its uploads export
// during their catalog, and runFirstCatalog gates frontend dispatch on storage
// convergence. The remaining ranks follow longest-processing-time-first:
// frontends install WordPress, PHP and Apache; the monitor installs
// Prometheus, Grafana and Alertmanager. Starting those heavy nodes late made
// their runtime the tail of the phase while the concurrency window kept freeing
// slots earlier. Longest-processing-time-first is the standard makespan
// heuristic and does not change the concurrency limit itself.
func (p *Phase) catalogRank() map[string]int {
	ranks := map[string]int{}
	mark := func(specs []config.NodeDetail, rank int) {
		for _, n := range specs {
			if n.IP == "" {
				continue
			}
			if current, ok := ranks[n.IP]; !ok || rank < current {
				ranks[n.IP] = rank
			}
		}
	}
	mark([]config.NodeDetail{p.cfg.Nodes.Storage}, 0)
	mark(p.cfg.Nodes.CMSFrontends, 1)
	mark([]config.NodeDetail{p.cfg.Nodes.Monitor}, 2)
	mark(p.cfg.Nodes.Masters, 3)
	mark(p.cfg.Nodes.Workers, 4)
	mark(p.cfg.Nodes.LBs, 5)
	mark([]config.NodeDetail{p.cfg.Nodes.Router}, 6)
	return ranks
}

// orderCatalogNodes returns a copy sorted heaviest-first, stable for equal
// ranks so the configured order is still the tie-breaker. Nodes without a known
// role (hotdesks and future additions) run last; a wrong guess only changes
// order, never correctness.
func (p *Phase) orderCatalogNodes(nodes []config.NodeSpec) []config.NodeSpec {
	const unknownRank = 7
	ranks := p.catalogRank()
	rankOf := func(spec config.NodeSpec) int {
		if rank, ok := ranks[spec.IP]; ok {
			return rank
		}
		return unknownRank
	}

	ordered := make([]config.NodeSpec, len(nodes))
	copy(ordered, nodes)
	sort.SliceStable(ordered, func(i, j int) bool {
		return rankOf(ordered[i]) < rankOf(ordered[j])
	})
	return ordered
}

func (p *Phase) runFirstCatalog(ctx context.Context, nodes []config.NodeSpec) error {
	if len(nodes) == 0 {
		return nil
	}
	var errs []string
	var mu sync.Mutex
	jumpstartIP := p.cfg.Nodes.Jumpstart.IP
	server := p.jumpstartServerName()
	cmd := firstCatalogCommand(server)

	concurrency, source := p.catalogConcurrency()
	if concurrency > len(nodes) {
		concurrency = len(nodes)
	}

	ordered := p.orderCatalogNodes(nodes)

	// CMS frontends mount internal-storage's NFS export during their catalog.
	// Running both concurrently made a slow storage convergence fail the mount
	// with "Connection refused" (runs 156 and 157). Keep storage in the initial
	// wave and dispatch frontends only after it converges; if storage fails,
	// skip the dependent frontends with an explicit error instead of attempting
	// a doomed mount.
	storageIP := strings.TrimSpace(p.cfg.Nodes.Storage.IP)
	frontendIPs := make(map[string]bool)
	for _, frontend := range p.cfg.Nodes.CMSFrontends {
		if frontend.IP != "" && frontend.IP != storageIP {
			frontendIPs[frontend.IP] = true
		}
	}
	gateFrontends := false
	if storageIP != "" && len(frontendIPs) > 0 {
		hasStorage, hasFrontend := false, false
		for _, spec := range ordered {
			if spec.IP == storageIP {
				hasStorage = true
			}
			if frontendIPs[spec.IP] {
				hasFrontend = true
			}
		}
		gateFrontends = hasStorage && hasFrontend
	}
	var initial, dependent []config.NodeSpec
	for _, spec := range ordered {
		if gateFrontends && frontendIPs[spec.IP] {
			dependent = append(dependent, spec)
			continue
		}
		initial = append(initial, spec)
	}
	if gateFrontends {
		logging.Info("Waiting for internal-storage (%s) to converge before CMS frontends...", storageIP)
	}

	logging.Info("Running first catalog in parallel across %d nodes (concurrency limit: %d, source: %s)...", len(nodes), concurrency, source)

	// A fixed worker pool consumes the sorted slice, so the first `concurrency`
	// nodes to start are deterministically the prioritized ones. The previous
	// semaphore-per-goroutine version left that choice to the scheduler.
	jobs := make(chan config.NodeSpec)
	var wg sync.WaitGroup
	var storageDone chan error
	if gateFrontends {
		storageDone = make(chan error, 1)
	}

	runNode := func(spec config.NodeSpec) {
		logging.Info("Applying Puppet catalog on %s (%s)...", spec.Name, spec.IP)

		// Each attempt and reset step gets its own timeout derived from the
		// phase context. Sharing one context here meant a catalog that ran
		// close to the deadline left the self-healing reset and retry with an
		// already-expired context, turning a recoverable SSL failure into a
		// hard one.
		catalogCtx, cancelCatalog := context.WithTimeout(ctx, firstCatalogTimeout)
		stdout, stderr, code, err := p.pool.RunCommand(catalogCtx, spec.IP, cmd)
		cancelCatalog()

		// Self-healing: remove the stale client certificate and its server
		// record, then retry once. This covers both a private-key mismatch
		// and the signature/verify failures left by a partial CA rotation.
		if code != 0 && isPuppetSSLResetError(stdout, stderr) {
			certname := certnameForSpec(spec)
			logging.Warn("Stale Puppet SSL state detected on %s (%s) for certname %s. Performing self-healing reset...", spec.Name, spec.IP, certname)
			if certname != "" {
				cleanCtx, cancelClean := context.WithTimeout(ctx, puppetSSLResetTimeout)
				cleanCmd := fmt.Sprintf("puppetserver ca clean --certname %s", shell.Quote(certname))
				if _, cleanStderr, cleanCode, cleanErr := p.pool.RunCommand(cleanCtx, jumpstartIP, cleanCmd); cleanErr != nil || cleanCode != 0 {
					logging.Warn("Could not clean Puppet certificate for %s on jumpstart (exit %d): %v %s", certname, cleanCode, cleanErr, logging.Tail(cleanStderr, 5))
				}
				cancelClean()
			}
			resetCtx, cancelReset := context.WithTimeout(ctx, puppetSSLResetTimeout)
			if _, resetStderr, resetCode, resetErr := p.pool.RunCommand(resetCtx, spec.IP, "rm -rf /etc/puppetlabs/puppet/ssl /etc/puppet/ssl"); resetErr != nil || resetCode != 0 {
				logging.Warn("Could not remove stale Puppet SSL directory on %s (exit %d): %v %s", spec.IP, resetCode, resetErr, logging.Tail(resetStderr, 5))
			}
			cancelReset()

			retryCtx, cancelRetry := context.WithTimeout(ctx, firstCatalogTimeout)
			stdout, stderr, code, err = p.pool.RunCommand(retryCtx, spec.IP, cmd)
			cancelRetry()
		}

		var nodeErr error
		if err != nil || code != 0 {
			nodeErr = fmt.Errorf("%s (%s): exit %d: %v\nSTDOUT: %s\nSTDERR: %s", spec.Name, spec.IP, code, err, strings.TrimSpace(stdout), strings.TrimSpace(stderr))
			mu.Lock()
			errs = append(errs, nodeErr.Error())
			mu.Unlock()
		} else {
			logging.Success("Node %s converged successfully", spec.Name)
		}
		if gateFrontends && spec.IP == storageIP {
			storageDone <- nodeErr
		}
	}

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for spec := range jobs {
				runNode(spec)
			}
		}()
	}
	for _, spec := range initial {
		jobs <- spec
	}
	if gateFrontends {
		if err := <-storageDone; err != nil {
			mu.Lock()
			for _, spec := range dependent {
				errs = append(errs, fmt.Sprintf("%s (%s): skipped CMS frontend: internal-storage (%s) did not converge: %v", spec.Name, spec.IP, storageIP, err))
			}
			mu.Unlock()
		} else {
			for _, spec := range dependent {
				jobs <- spec
			}
		}
	}
	close(jobs)
	wg.Wait()

	if len(errs) > 0 {
		return fmt.Errorf("failed catalog run on some nodes:\n%s", strings.Join(errs, "\n"))
	}
	return nil
}
