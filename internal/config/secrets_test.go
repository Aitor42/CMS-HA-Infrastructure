package config

import (
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

// encodeTestBech32 encodes a raw byte payload into BIP173 Bech32 so tests can
// synthesize deterministic legacy X25519 identities without calling the
// deprecated age.GenerateX25519Identity or embedding static key literals that
// trigger secret scanners.
func encodeTestBech32(hrp string, data []byte) string {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	generators := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}

	// Convert 8-bit bytes into 5-bit groups with zero padding.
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
	if strings.ToUpper(hrp) == hrp {
		return strings.ToUpper(out.String())
	}
	return out.String()
}

// makeLegacyX25519TestIdentity synthesizes a legacy X25519 keypair from a
// 32-byte seed without using deprecated age.GenerateX25519Identity or
// age.ParseX25519Recipient.
func makeLegacyX25519TestIdentity(t *testing.T, seed string) (pub string, priv string, id *age.X25519Identity) {
	t.Helper()
	if len(seed) != 32 {
		t.Fatalf("legacy X25519 seed must be 32 bytes, got %d", len(seed))
	}
	priv = encodeTestBech32("AGE-SECRET-KEY-", []byte(seed))
	parsed, err := age.ParseX25519Identity(priv)
	if err != nil {
		t.Fatalf("ParseX25519Identity(test fixture): %v", err)
	}
	return parsed.Recipient().String(), priv, parsed
}

// encryptWithLegacyX25519 encrypts plaintext to a legacy X25519 identity's
// recipient without calling deprecated age.ParseX25519Recipient.
func encryptWithLegacyX25519(t *testing.T, id *age.X25519Identity, plaintext string) string {
	t.Helper()
	buf := &bytes.Buffer{}
	w, err := age.Encrypt(buf, id.Recipient())
	if err != nil {
		t.Fatalf("age.Encrypt(legacy): %v", err)
	}
	if _, err := io.WriteString(w, plaintext); err != nil {
		t.Fatalf("write legacy ciphertext: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close legacy ciphertext: %v", err)
	}
	return encPrefix + base64.StdEncoding.EncodeToString(buf.Bytes()) + encSuffix
}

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

func TestEncryptValueRejectsLegacyAndInvalidKeys(t *testing.T) {
	legacyPub, legacyPriv, _ := makeLegacyX25519TestIdentity(t, "cms-ha-legacy-x25519-test-key-01")
	_, hybridPriv, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	t.Run("rejects legacy X25519 public key with actionable guidance", func(t *testing.T) {
		_, err := EncryptValue("secret", legacyPub)
		if err == nil {
			t.Fatal("EncryptValue accepted legacy X25519 public key")
		}
		msg := err.Error()
		if !strings.Contains(msg, "post-quantum") || !strings.Contains(msg, "cms-ha secrets rotate") {
			t.Fatalf("error = %q; want post-quantum and migration guidance", msg)
		}
	})

	t.Run("rejects private keys without leaking key material", func(t *testing.T) {
		for _, priv := range []string{hybridPriv, legacyPriv} {
			_, err := EncryptValue("secret", priv)
			if err == nil {
				t.Fatal("EncryptValue accepted private key")
			}
			if strings.Contains(err.Error(), priv) {
				t.Fatal("error message leaked private key material")
			}
		}
	})

	t.Run("rejects malformed or empty public keys", func(t *testing.T) {
		for _, bad := range []string{"", "   ", "not-a-key", "age1pq1invalidchecksum"} {
			if _, err := EncryptValue("secret", bad); err == nil {
				t.Fatalf("EncryptValue(%q) unexpectedly succeeded", bad)
			}
		}
	})
}

func TestParseIdentityNeverLeaksPrivateKeyInErrors(t *testing.T) {
	secretSamples := []string{
		hybridIdentityPrefix + "not-valid-key",
		legacyIdentityPrefix + "not-valid-key",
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

func TestLegacyX25519DecryptAndPublicKeyCompatibility(t *testing.T) {
	legacyPub, legacyPriv, legacyID := makeLegacyX25519TestIdentity(t, "cms-ha-legacy-x25519-test-key-02")

	gotPub, err := PublicKeyFromPrivate(legacyPriv)
	if err != nil {
		t.Fatalf("PublicKeyFromPrivate(legacy): %v", err)
	}
	if gotPub != legacyPub {
		t.Fatalf("PublicKeyFromPrivate(legacy) = %q, want %q", gotPub, legacyPub)
	}

	encPass := encryptWithLegacyX25519(t, legacyID, "legacy-db-pass")
	encBackup := encryptWithLegacyX25519(t, legacyID, "legacy-s3-secret")

	home := t.TempDir()
	t.Setenv("HOME", home)
	keyDir := filepath.Join(home, ".config", "cms-ha")
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		t.Fatalf("mkdir keyDir: %v", err)
	}
	keyPath := filepath.Join(keyDir, "age.key")
	if err := os.WriteFile(keyPath, []byte(legacyPriv+"\n"), 0600); err != nil {
		t.Fatalf("write legacy key: %v", err)
	}

	gotVal, err := DecryptValue(encPass, keyPath)
	if err != nil {
		t.Fatalf("DecryptValue(legacy): %v", err)
	}
	if gotVal != "legacy-db-pass" {
		t.Fatalf("DecryptValue = %q, want %q", gotVal, "legacy-db-pass")
	}

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := "database:\n  user: cms\n  password: " + encPass + "\nbackup:\n  secret_key: " + encBackup + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load(legacy): %v", err)
	}
	if cfg.Database.Password != "legacy-db-pass" || cfg.Backup.SecretKey != "legacy-s3-secret" {
		t.Fatalf("Load decrypted = (%q, %q)", cfg.Database.Password, cfg.Backup.SecretKey)
	}

	cfg2, err := DecryptConfig(cfgPath, keyPath)
	if err != nil {
		t.Fatalf("DecryptConfig(legacy): %v", err)
	}
	if cfg2.Database.Password != "legacy-db-pass" {
		t.Fatalf("DecryptConfig decrypted = %q", cfg2.Database.Password)
	}

	// LoadAutoEncrypt with all secrets already encrypted works with legacy key.
	cfg3, err := LoadAutoEncrypt(cfgPath)
	if err != nil {
		t.Fatalf("LoadAutoEncrypt(all encrypted, legacy): %v", err)
	}
	if cfg3.Database.Password != "legacy-db-pass" {
		t.Fatalf("LoadAutoEncrypt decrypted = %q", cfg3.Database.Password)
	}
}

func TestLoadAutoEncryptHybridAndLegacyBehavior(t *testing.T) {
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

	t.Run("fails cleanly when existing key is legacy X25519 and plaintext secrets are present", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		_, legacyPriv, _ := makeLegacyX25519TestIdentity(t, "cms-ha-legacy-x25519-test-key-03")
		keyDir := filepath.Join(home, ".config", "cms-ha")
		if err := os.MkdirAll(keyDir, 0700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(keyDir, "age.key"), []byte(legacyPriv+"\n"), 0600); err != nil {
			t.Fatalf("write legacy age.key: %v", err)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		origContent := "database:\n  password: plaintext-new-secret\n"
		if err := os.WriteFile(cfgPath, []byte(origContent), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		_, err := LoadAutoEncrypt(cfgPath)
		if err == nil {
			t.Fatal("LoadAutoEncrypt encrypted plaintext secret with legacy X25519 key")
		}
		msg := err.Error()
		if !strings.Contains(msg, "cms-ha secrets rotate") || !strings.Contains(msg, "post-quantum") {
			t.Fatalf("error = %q; want actionable migration message", msg)
		}
		afterCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		if string(afterCfg) != origContent {
			t.Fatal("failed LoadAutoEncrypt modified config.yaml")
		}
	})

	t.Run("migrateLegacyIdentity accepts both legacy X25519 and hybrid keys", func(t *testing.T) {
		_, legacyPriv, _ := makeLegacyX25519TestIdentity(t, "cms-ha-legacy-x25519-test-key-04")
		_, hybridPriv, err := GenerateKey()
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}

		for name, keyContent := range map[string]string{
			"legacy": legacyPriv,
			"hybrid": hybridPriv,
		} {
			t.Run(name, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				src := filepath.Join(t.TempDir(), "private.key")
				if err := os.WriteFile(src, []byte(keyContent+"\n"), 0600); err != nil {
					t.Fatalf("write src: %v", err)
				}
				dst, err := migrateLegacyIdentity(src)
				if err != nil {
					t.Fatalf("migrateLegacyIdentity(%s): %v", name, err)
				}
				if _, err := os.Stat(src); !os.IsNotExist(err) {
					t.Fatalf("source private.key was not removed")
				}
				migrated, err := os.ReadFile(dst)
				if err != nil {
					t.Fatalf("read migrated key: %v", err)
				}
				if strings.TrimSpace(string(migrated)) != keyContent {
					t.Fatalf("migrated key content mismatch")
				}
			})
		}
	})
}

func TestRekeyConfigFromLegacyX25519ToHybrid(t *testing.T) {
	legacyPub, legacyPriv, legacyID := makeLegacyX25519TestIdentity(t, "cms-ha-legacy-x25519-test-key-05")
	newPub, newPriv, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	dir := t.TempDir()
	legacyKeyPath := filepath.Join(dir, "legacy.key")
	newKeyPath := filepath.Join(dir, "hybrid.key")
	if err := os.WriteFile(legacyKeyPath, []byte(legacyPriv+"\n"), 0600); err != nil {
		t.Fatalf("write legacy key: %v", err)
	}
	if err := os.WriteFile(newKeyPath, []byte(newPriv+"\n"), 0600); err != nil {
		t.Fatalf("write new key: %v", err)
	}

	encOld := encryptWithLegacyX25519(t, legacyID, "old-encrypted-secret")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "database:\n  user: cms\n  password: " + encOld + "\n  root_password: plain-root-secret\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Rekeying to a legacy X25519 recipient must be rejected before modifying config.
	if err := RekeyConfig(cfgPath, legacyKeyPath, legacyPub); err == nil {
		t.Fatal("RekeyConfig accepted legacy X25519 recipient")
	}
	unchanged, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after rejected rekey: %v", err)
	}
	if string(unchanged) != cfgYAML {
		t.Fatal("rejected RekeyConfig modified config.yaml")
	}

	// Rekeying from legacy X25519 to hybrid post-quantum succeeds.
	if err := RekeyConfig(cfgPath, legacyKeyPath, newPub); err != nil {
		t.Fatalf("RekeyConfig(legacy -> hybrid): %v", err)
	}
	cfg, err := LoadWithKey(cfgPath, newKeyPath)
	if err != nil {
		t.Fatalf("LoadWithKey(new hybrid): %v", err)
	}
	if cfg.Database.Password != "old-encrypted-secret" || cfg.Database.RootPassword != "plain-root-secret" {
		t.Fatalf("decrypted secrets = (%q, %q)", cfg.Database.Password, cfg.Database.RootPassword)
	}
	if _, err := LoadWithKey(cfgPath, legacyKeyPath); err == nil {
		t.Fatal("legacy X25519 key still decrypts rekeyed config")
	}

	// EncryptConfig and RekeyConfig must reject legacy public keys even if no secrets need encryption.
	emptyCfg := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(emptyCfg, []byte("database:\n  user: cms\n"), 0600); err != nil {
		t.Fatalf("write empty config: %v", err)
	}
	if err := EncryptConfig(emptyCfg, legacyPub); err == nil {
		t.Fatal("EncryptConfig accepted legacy X25519 public key on config without plaintext secrets")
	}
	if err := RekeyConfig(emptyCfg, newKeyPath, legacyPub); err == nil {
		t.Fatal("RekeyConfig accepted legacy X25519 public key on config without secrets")
	}
}
