package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateKeyIsPostQuantumHybrid(t *testing.T) {
	pub, priv, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if !strings.HasPrefix(pub, "age1pq1") {
		t.Fatalf("public key = %q, want age1pq1 prefix", pub)
	}
	if !strings.HasPrefix(priv, "AGE-SECRET-KEY-PQ-1") {
		t.Fatalf("private key does not have AGE-SECRET-KEY-PQ-1 prefix")
	}
	derivedPub, err := PublicKeyFromPrivate(priv)
	if err != nil {
		t.Fatalf("PublicKeyFromPrivate(hybrid): %v", err)
	}
	if derivedPub != pub {
		t.Fatalf("PublicKeyFromPrivate = %q, want %q", derivedPub, pub)
	}

	// Whitespace around public key is tolerated.
	encrypted, err := EncryptValue("pq-secret-value", "  "+pub+"\n")
	if err != nil {
		t.Fatalf("EncryptValue(hybrid): %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "age.key")
	if err := os.WriteFile(keyPath, []byte(priv+"\n"), 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	decrypted, err := DecryptValue(encrypted, keyPath)
	if err != nil {
		t.Fatalf("DecryptValue(hybrid): %v", err)
	}
	if decrypted != "pq-secret-value" {
		t.Fatalf("decrypted = %q, want %q", decrypted, "pq-secret-value")
	}
}

func TestEncryptValueRejectsInvalidAndNonPostQuantumKeys(t *testing.T) {
	_, hybridPriv, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	t.Run("rejects private key without leaking key material", func(t *testing.T) {
		_, err := EncryptValue("secret", hybridPriv)
		if err == nil {
			t.Fatal("EncryptValue accepted private key")
		}
		if strings.Contains(err.Error(), hybridPriv) {
			t.Fatal("error message leaked private key material")
		}
	})

	t.Run("rejects non-hybrid, malformed, or empty public keys", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"   ",
			"not-a-key",
			"age1nonpostquantumkey",
			"age1pq1invalidchecksum",
		} {
			if _, err := EncryptValue("secret", bad); err == nil {
				t.Fatalf("EncryptValue(%q) unexpectedly succeeded", bad)
			}
		}
	})
}

func TestParseHybridIdentityNeverLeaksPrivateKeyInErrors(t *testing.T) {
	secretSamples := []string{
		hybridIdentityPrefix + "not-valid-key",
		anyIdentityPrefix + "1not-a-pq-key",
		"SUPER-SECRET-UNRECOGNIZED-TOKEN-99999",
	}
	dir := t.TempDir()
	for i, sample := range secretSamples {
		if _, err := PublicKeyFromPrivate(sample); err == nil {
			t.Fatalf("PublicKeyFromPrivate(%d) succeeded", i)
		} else if strings.Contains(err.Error(), sample) {
			t.Fatalf("PublicKeyFromPrivate error leaked input material")
		}

		keyPath := filepath.Join(dir, "bad-"+string(rune('a'+i))+".key")
		if err := os.WriteFile(keyPath, []byte(sample), 0600); err != nil {
			t.Fatalf("write bad key: %v", err)
		}
		if _, err := newDecrypter(keyPath); err == nil {
			t.Fatalf("newDecrypter(%d) succeeded", i)
		} else if strings.Contains(err.Error(), sample) {
			t.Fatalf("newDecrypter error leaked input material")
		}
	}
}

func TestLoadAutoEncryptHybridBehavior(t *testing.T) {
	t.Run("generates hybrid post-quantum key when none exists", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgPath, []byte("database:\n  user: cms\n  password: fresh-secret\n"), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		cfg, err := LoadAutoEncrypt(cfgPath)
		if err != nil {
			t.Fatalf("LoadAutoEncrypt: %v", err)
		}
		if cfg.Database.Password != "fresh-secret" {
			t.Fatalf("decrypted password = %q", cfg.Database.Password)
		}

		privBytes, err := os.ReadFile(filepath.Join(home, ".config", "cms-ha", "age.key"))
		if err != nil {
			t.Fatalf("read generated age.key: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(privBytes)), "AGE-SECRET-KEY-PQ-1") {
			t.Fatal("generated age.key is not a post-quantum hybrid identity")
		}
		pubBytes, err := os.ReadFile(filepath.Join(home, ".config", "cms-ha", "age.pub"))
		if err != nil {
			t.Fatalf("read generated age.pub: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(pubBytes)), "age1pq1") {
			t.Fatalf("generated age.pub = %q, want age1pq1 prefix", string(pubBytes))
		}
	})

	t.Run("reuses existing hybrid post-quantum key", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		pub, priv, err := GenerateKey()
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		keyDir := filepath.Join(home, ".config", "cms-ha")
		if err := os.MkdirAll(keyDir, 0700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		keyPath := filepath.Join(keyDir, "age.key")
		if err := os.WriteFile(keyPath, []byte(priv+"\n"), 0600); err != nil {
			t.Fatalf("write age.key: %v", err)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgPath, []byte("database:\n  password: reuse-secret\n"), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		cfg, err := LoadAutoEncrypt(cfgPath)
		if err != nil {
			t.Fatalf("LoadAutoEncrypt: %v", err)
		}
		if cfg.Database.Password != "reuse-secret" {
			t.Fatalf("decrypted password = %q", cfg.Database.Password)
		}
		afterPriv, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatalf("read age.key: %v", err)
		}
		if strings.TrimSpace(string(afterPriv)) != priv {
			t.Fatal("existing hybrid age.key was overwritten")
		}
		pubBytes, err := os.ReadFile(filepath.Join(keyDir, "age.pub"))
		if err != nil {
			t.Fatalf("read age.pub: %v", err)
		}
		if strings.TrimSpace(string(pubBytes)) != pub {
			t.Fatalf("age.pub = %q, want %q", strings.TrimSpace(string(pubBytes)), pub)
		}
	})

	t.Run("rejects non-post-quantum identity file without modifying config", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		keyDir := filepath.Join(home, ".config", "cms-ha")
		if err := os.MkdirAll(keyDir, 0700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(keyDir, "age.key"), []byte(anyIdentityPrefix+"1not-post-quantum\n"), 0600); err != nil {
			t.Fatalf("write non-pq age.key: %v", err)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		origContent := "database:\n  password: plaintext-new-secret\n"
		if err := os.WriteFile(cfgPath, []byte(origContent), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		if _, err := LoadAutoEncrypt(cfgPath); err == nil {
			t.Fatal("LoadAutoEncrypt accepted non-post-quantum identity")
		}
		afterCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		if string(afterCfg) != origContent {
			t.Fatal("failed LoadAutoEncrypt modified config.yaml")
		}
	})

	t.Run("migrateLegacyIdentity moves project-local hybrid key outside repository", func(t *testing.T) {
		_, hybridPriv, err := GenerateKey()
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		src := filepath.Join(t.TempDir(), "private.key")
		if err := os.WriteFile(src, []byte(hybridPriv+"\n"), 0600); err != nil {
			t.Fatalf("write src: %v", err)
		}
		dst, err := migrateLegacyIdentity(src)
		if err != nil {
			t.Fatalf("migrateLegacyIdentity(hybrid): %v", err)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Fatalf("source private.key was not removed")
		}
		migrated, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("read migrated key: %v", err)
		}
		if strings.TrimSpace(string(migrated)) != hybridPriv {
			t.Fatalf("migrated key content mismatch")
		}
	})
}

func TestEncryptAndRekeyRejectInvalidPublicKeyBeforeTouchingConfig(t *testing.T) {
	_, priv, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "hybrid.key")
	if err := os.WriteFile(keyPath, []byte(priv+"\n"), 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	emptyCfg := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(emptyCfg, []byte("database:\n  user: cms\n"), 0600); err != nil {
		t.Fatalf("write empty config: %v", err)
	}
	if err := EncryptConfig(emptyCfg, "age1nonpostquantumkey"); err == nil {
		t.Fatal("EncryptConfig accepted non-post-quantum public key")
	}
	if err := RekeyConfig(emptyCfg, keyPath, "age1nonpostquantumkey"); err == nil {
		t.Fatal("RekeyConfig accepted non-post-quantum public key")
	}
}
