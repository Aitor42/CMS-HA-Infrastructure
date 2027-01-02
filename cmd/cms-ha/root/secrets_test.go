package root

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
)

func resetRotateFlags(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		configPath = defaultConfigPath
		rootCmd.SetArgs(nil)
		if cmd, _, err := rootCmd.Find([]string{"secrets", "rotate"}); err == nil {
			_ = cmd.Flags().Set("key", "")
			_ = cmd.Flags().Set("new-key", "")
		}
	})
}

func TestSecretsRotate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetRotateFlags(t)

	oldPublic, oldPrivate, err := config.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyDir := filepath.Join(home, ".config", "cms-ha")
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		t.Fatalf("create key dir: %v", err)
	}
	keyPath := filepath.Join(keyDir, "age.key")
	if err := os.WriteFile(keyPath, []byte(oldPrivate), 0600); err != nil {
		t.Fatalf("write old key: %v", err)
	}

	configPath = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("database:\n  user: cms\n  password: db-secret\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	rootCmd.SetArgs([]string{"-c", configPath, "secrets", "rotate"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("secrets rotate: %v", err)
	}

	backups, err := filepath.Glob(configPath + ".bak-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("config backups = %v, %v; want exactly one", backups, err)
	}
	keyBackups, err := filepath.Glob(keyPath + ".bak-*")
	if err != nil || len(keyBackups) != 1 {
		t.Fatalf("key backups = %v, %v; want exactly one", keyBackups, err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat new key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("new key mode = %04o, want 0600", perm)
	}
	newPrivate, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read new key: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(newPrivate)), "AGE-SECRET-KEY-PQ-1") {
		t.Fatal("rotated age.key is not a post-quantum hybrid identity")
	}
	cfg, err := config.LoadWithKey(configPath, keyPath)
	if err != nil {
		t.Fatalf("load rekeyed config: %v", err)
	}
	if cfg.Database.Password != "db-secret" {
		t.Fatalf("decrypted password = %q", cfg.Database.Password)
	}
	if _, err := config.LoadWithKey(configPath, keyBackups[0]); err == nil {
		t.Fatal("old key still decrypts the rekeyed config")
	}
	newPublic, err := config.PublicKeyFromPrivate(string(newPrivate))
	if err != nil {
		t.Fatalf("parse new key: %v", err)
	}
	if !strings.HasPrefix(newPublic, "age1pq1") {
		t.Fatalf("rotated public key = %q, want age1pq1 prefix", newPublic)
	}
	if newPublic == oldPublic {
		t.Fatal("age identity was not rotated")
	}
}

func TestSecretsRotateRejectsInvalidNewKeyWithoutBackup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetRotateFlags(t)

	_, oldPrivate, err := config.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	dir := t.TempDir()
	oldKeyPath := filepath.Join(dir, "old.key")
	badNewKeyPath := filepath.Join(dir, "bad-new.key")
	if err := os.WriteFile(oldKeyPath, []byte(oldPrivate+"\n"), 0600); err != nil {
		t.Fatalf("write old key: %v", err)
	}
	if err := os.WriteFile(badNewKeyPath, []byte("AGE-SECRET-KEY-1not-post-quantum\n"), 0600); err != nil {
		t.Fatalf("write bad new key: %v", err)
	}

	cfgFile := filepath.Join(dir, "config.yaml")
	origContent := "database:\n  user: cms\n  password: stay-untouched\n"
	if err := os.WriteFile(cfgFile, []byte(origContent), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	rootCmd.SetArgs([]string{"-c", cfgFile, "secrets", "rotate", "--key", oldKeyPath, "--new-key", badNewKeyPath})
	if err := rootCmd.Execute(); err == nil {
		t.Fatal("secrets rotate accepted a non-post-quantum --new-key")
	}

	backups, err := filepath.Glob(cfgFile + ".bak-*")
	if err != nil || len(backups) != 0 {
		t.Fatalf("config backups = %v, %v; want none on rejected --new-key", backups, err)
	}
	after, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if string(after) != origContent {
		t.Fatal("rejected rotate modified config.yaml")
	}
}

func TestSecretsEncryptFindsDefaultAgePub(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	resetRotateFlags(t)

	pub, _, err := config.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(home, ".config", "cms-ha")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "age.pub"), []byte(pub+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("database:\n  password: secret-val\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rootCmd.SetArgs([]string{"-c", cfgFile, "secrets", "encrypt"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("secrets encrypt failed to find ~/.config/cms-ha/age.pub: %v", err)
	}
	data, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "ENC[age,") {
		t.Fatalf("config was not encrypted:\n%s", data)
	}
}

func TestSecretsRotateExpandsTildeConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetRotateFlags(t)

	_, oldPriv, err := config.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(home, ".config", "cms-ha")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "age.key"), []byte(oldPriv), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(home, "tilde-config.yaml")
	if err := os.WriteFile(cfgFile, []byte("database:\n  password: secret-val\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rootCmd.SetArgs([]string{"-c", "~/tilde-config.yaml", "secrets", "rotate"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("secrets rotate failed on tilde path: %v", err)
	}
}

func TestConfigValidateDoesNotMutatePlaintextConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetRotateFlags(t)

	raw, err := os.ReadFile("../../../config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Replace(string(raw), `password: ""`, `password: "plaintext-secret"`, 1)
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	rootCmd.SetArgs([]string{"-c", cfgFile, "config", "validate"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("config validate failed: %v", err)
	}
	after, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != content {
		t.Fatal("config validate mutated config.yaml in place")
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "cms-ha", "age.key")); !os.IsNotExist(err) {
		t.Fatal("config validate created an age key on disk")
	}
}
