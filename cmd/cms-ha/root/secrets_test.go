package root

import (
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/Aitor42/CMS-HA-Infrastructure/internal/config"
)

func encodeTestLegacyBech32(hrp string, data []byte) string {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	generators := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}

	var values []byte
	var acc uint32
	var bits uint
	for _, b := range data {
		acc = (acc << 8) | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			values = append(values, byte((acc>>bits)&31))
		}
	}
	if bits > 0 {
		values = append(values, byte((acc<<(5-bits))&31))
	}

	lowerHRP := strings.ToLower(hrp)
	expanded := make([]byte, 0, len(lowerHRP)*2+1+len(values)+6)
	for i := 0; i < len(lowerHRP); i++ {
		expanded = append(expanded, lowerHRP[i]>>5)
	}
	expanded = append(expanded, 0)
	for i := 0; i < len(lowerHRP); i++ {
		expanded = append(expanded, lowerHRP[i]&31)
	}
	expanded = append(expanded, values...)
	expanded = append(expanded, 0, 0, 0, 0, 0, 0)

	chk := uint32(1)
	for _, v := range expanded {
		top := chk >> 25
		chk = ((chk & 0x1ffffff) << 5) ^ uint32(v)
		for i := range 5 {
			if (top>>i)&1 == 1 {
				chk ^= generators[i]
			}
		}
	}
	mod := chk ^ 1

	var out strings.Builder
	out.WriteString(lowerHRP)
	out.WriteByte('1')
	for _, v := range values {
		out.WriteByte(charset[v])
	}
	for p := range 6 {
		out.WriteByte(charset[(mod>>(5*(5-p)))&31])
	}
	return strings.ToUpper(out.String())
}

func makeLegacyX25519Fixture(t *testing.T, seed string) (priv string, encrypt func(string) string) {
	t.Helper()
	priv = encodeTestLegacyBech32("AGE-SECRET-KEY-", []byte(seed))
	id, err := age.ParseX25519Identity(priv)
	if err != nil {
		t.Fatalf("ParseX25519Identity(fixture): %v", err)
	}
	return priv, func(plain string) string {
		t.Helper()
		buf := &bytes.Buffer{}
		w, err := age.Encrypt(buf, id.Recipient())
		if err != nil {
			t.Fatalf("age.Encrypt(legacy): %v", err)
		}
		if _, err := io.WriteString(w, plain); err != nil {
			t.Fatalf("write legacy ciphertext: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("close legacy ciphertext: %v", err)
		}
		return "ENC[age," + base64.StdEncoding.EncodeToString(buf.Bytes()) + "]"
	}
}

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

func TestSecretsRotateFromLegacyX25519(t *testing.T) {
	t.Run("generates hybrid post-quantum key when rotating from legacy X25519", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		resetRotateFlags(t)

		legacyPriv, encryptLegacy := makeLegacyX25519Fixture(t, "cms-ha-cli-legacy-x25519-key-001")
		keyDir := filepath.Join(home, ".config", "cms-ha")
		if err := os.MkdirAll(keyDir, 0700); err != nil {
			t.Fatalf("mkdir keyDir: %v", err)
		}
		keyPath := filepath.Join(keyDir, "age.key")
		if err := os.WriteFile(keyPath, []byte(legacyPriv+"\n"), 0600); err != nil {
			t.Fatalf("write legacy key: %v", err)
		}

		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		cfgContent := "database:\n  user: cms\n  password: " + encryptLegacy("legacy-db-secret") + "\n  root_password: plain-root\n"
		if err := os.WriteFile(cfgFile, []byte(cfgContent), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		rootCmd.SetArgs([]string{"-c", cfgFile, "secrets", "rotate"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("secrets rotate from legacy: %v", err)
		}

		newPriv, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatalf("read new key: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(newPriv)), "AGE-SECRET-KEY-PQ-1") {
			t.Fatal("new key is not a post-quantum hybrid identity")
		}
		newPub, err := os.ReadFile(filepath.Join(keyDir, "age.pub"))
		if err != nil {
			t.Fatalf("read age.pub: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(newPub)), "age1pq1") {
			t.Fatalf("age.pub = %q, want age1pq1 prefix", string(newPub))
		}

		cfg, err := config.LoadWithKey(cfgFile, keyPath)
		if err != nil {
			t.Fatalf("load rekeyed config: %v", err)
		}
		if cfg.Database.Password != "legacy-db-secret" || cfg.Database.RootPassword != "plain-root" {
			t.Fatalf("decrypted = (%q, %q)", cfg.Database.Password, cfg.Database.RootPassword)
		}

		keyBackups, err := filepath.Glob(keyPath + ".bak-*")
		if err != nil || len(keyBackups) != 1 {
			t.Fatalf("key backups = %v, %v; want 1", keyBackups, err)
		}
		if _, err := config.LoadWithKey(cfgFile, keyBackups[0]); err == nil {
			t.Fatal("backed-up legacy X25519 key still decrypts rekeyed config")
		}
	})

	t.Run("accepts explicit hybrid post-quantum --new-key when rotating from legacy X25519", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		resetRotateFlags(t)

		legacyPriv, encryptLegacy := makeLegacyX25519Fixture(t, "cms-ha-cli-legacy-x25519-key-002")
		_, hybridPriv, err := config.GenerateKey()
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}

		dir := t.TempDir()
		oldKeyPath := filepath.Join(dir, "legacy.key")
		newKeyPath := filepath.Join(dir, "hybrid.key")
		if err := os.WriteFile(oldKeyPath, []byte(legacyPriv+"\n"), 0600); err != nil {
			t.Fatalf("write old key: %v", err)
		}
		if err := os.WriteFile(newKeyPath, []byte(hybridPriv+"\n"), 0600); err != nil {
			t.Fatalf("write new key: %v", err)
		}

		cfgFile := filepath.Join(dir, "config.yaml")
		cfgContent := "database:\n  user: cms\n  password: " + encryptLegacy("team-db-secret") + "\n"
		if err := os.WriteFile(cfgFile, []byte(cfgContent), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		rootCmd.SetArgs([]string{"-c", cfgFile, "secrets", "rotate", "--key", oldKeyPath, "--new-key", newKeyPath})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("secrets rotate --new-key hybrid: %v", err)
		}

		cfg, err := config.LoadWithKey(cfgFile, newKeyPath)
		if err != nil {
			t.Fatalf("load with supplied hybrid key: %v", err)
		}
		if cfg.Database.Password != "team-db-secret" {
			t.Fatalf("decrypted password = %q", cfg.Database.Password)
		}
		if _, err := config.LoadWithKey(cfgFile, oldKeyPath); err == nil {
			t.Fatal("old legacy key still decrypts rekeyed config")
		}
	})

	t.Run("rejects legacy X25519 --new-key cleanly without creating backups or touching config", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		resetRotateFlags(t)

		legacyOldPriv, encryptLegacy := makeLegacyX25519Fixture(t, "cms-ha-cli-legacy-x25519-key-003")
		legacyNewPriv, _ := makeLegacyX25519Fixture(t, "cms-ha-cli-legacy-x25519-key-004")

		dir := t.TempDir()
		oldKeyPath := filepath.Join(dir, "old.key")
		newKeyPath := filepath.Join(dir, "legacy-new.key")
		if err := os.WriteFile(oldKeyPath, []byte(legacyOldPriv+"\n"), 0600); err != nil {
			t.Fatalf("write old key: %v", err)
		}
		if err := os.WriteFile(newKeyPath, []byte(legacyNewPriv+"\n"), 0600); err != nil {
			t.Fatalf("write legacy new key: %v", err)
		}

		cfgFile := filepath.Join(dir, "config.yaml")
		origContent := "database:\n  user: cms\n  password: " + encryptLegacy("stay-untouched") + "\n"
		if err := os.WriteFile(cfgFile, []byte(origContent), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		rootCmd.SetArgs([]string{"-c", cfgFile, "secrets", "rotate", "--key", oldKeyPath, "--new-key", newKeyPath})
		err := rootCmd.Execute()
		if err == nil {
			t.Fatal("secrets rotate accepted a legacy X25519 --new-key")
		}
		if !strings.Contains(err.Error(), "post-quantum") {
			t.Fatalf("error = %q; want post-quantum rejection message", err.Error())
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
	})
}
