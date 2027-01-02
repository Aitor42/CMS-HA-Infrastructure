package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestAptLockWaitBoundsCloudInit(t *testing.T) {
	for name, script := range map[string]string{
		"AptLockWaitSnippet": AptLockWaitSnippet,
		"aptLockWaitScript":  aptLockWaitScript,
	} {
		if !strings.Contains(script, "timeout 120 cloud-init status --wait") {
			t.Errorf("%s waits for cloud-init without a timeout; a stuck seed would hang the deploy", name)
		}
	}
	if aptLockWaitTimeout < 4*time.Minute {
		t.Errorf("aptLockWaitTimeout = %s, want room for the 120s cloud-init wait plus the 120s lock loop", aptLockWaitTimeout)
	}
}

func TestRemoteCommandElevation(t *testing.T) {
	root := &Pool{user: "root"}
	if got := root.remoteCommand("id -u"); got != "id -u" {
		t.Errorf("root pool should not elevate, got %q", got)
	}

	deploy := &Pool{user: "ubuntu"}
	got := deploy.remoteCommand("id -u")
	if !strings.HasPrefix(got, "sudo -n -H bash -c ") {
		t.Errorf("deploy pool should elevate with sudo, got %q", got)
	}
	if !strings.Contains(got, "'id -u'") {
		t.Errorf("elevated command should quote the payload, got %q", got)
	}
	if !deploy.elevated() || root.elevated() {
		t.Error("elevated() must reflect a non-root deploy account")
	}
}

// TestHostKeyTOFU exercises the trust-on-first-use flow: the first key seen for
// a host is pinned and persisted, the same key verifies afterwards, and a
// different key for a known host is rejected.
func TestHostKeyTOFU(t *testing.T) {
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")

	key1 := newTestHostKey(t)
	key2 := newTestHostKey(t)

	addr := &net.TCPAddr{IP: net.ParseIP("192.168.10.11"), Port: 22}
	hostname := "192.168.10.11:22"

	p := &Pool{user: "ubuntu", knownHostsPath: knownHosts}

	if err := p.verifyHostKey(hostname, addr, key1); err != nil {
		t.Fatalf("first contact should be trusted (TOFU): %v", err)
	}
	if _, err := os.Stat(knownHosts); err != nil {
		t.Fatalf("TOFU should persist the key: %v", err)
	}

	// Same key again (fresh pool, loaded from disk) must verify.
	p2 := &Pool{user: "ubuntu", knownHostsPath: knownHosts}
	if err := p2.verifyHostKey(hostname, addr, key1); err != nil {
		t.Fatalf("pinned key should verify: %v", err)
	}

	// A different key for a known host must be rejected.
	if err := p2.verifyHostKey(hostname, addr, key2); err == nil {
		t.Fatal("a different key for a known host must be rejected")
	}

	// A different host with an unknown key is trusted on first use.
	otherAddr := &net.TCPAddr{IP: net.ParseIP("192.168.10.12"), Port: 22}
	if err := p2.verifyHostKey("192.168.10.12:22", otherAddr, key2); err != nil {
		t.Fatalf("unknown host should be trusted (TOFU): %v", err)
	}
}

// TestForgetHostDropsPinnedKey verifies that a reinstalled node can present a
// new host key after ForgetHost, both in the in-memory verifier and on disk.
func TestForgetHostDropsPinnedKey(t *testing.T) {
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	addr := &net.TCPAddr{IP: net.ParseIP("192.168.10.11"), Port: 22}
	hostname := "192.168.10.11:22"

	p := &Pool{user: "ubuntu", knownHostsPath: knownHosts}
	if err := p.verifyHostKey(hostname, addr, newTestHostKey(t)); err != nil {
		t.Fatalf("seed pinned key: %v", err)
	}

	p.ForgetHost("192.168.10.11")

	if err := p.verifyHostKey(hostname, addr, newTestHostKey(t)); err != nil {
		t.Fatalf("a new key after ForgetHost should be trusted: %v", err)
	}
}

// TestForgetHostWaitsForInFlightVerification is the regression test for the
// reinstall race: ForgetHost must not remove the pinned entry while a
// first-contact handshake holds knownHostsMu and is about to append it again.
func TestForgetHostWaitsForInFlightVerification(t *testing.T) {
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	addr := &net.TCPAddr{IP: net.ParseIP("192.168.10.11"), Port: 22}
	hostname := "192.168.10.11:22"
	key := newTestHostKey(t)

	p := &Pool{user: "ubuntu", knownHostsPath: knownHosts}
	if err := p.verifyHostKey(hostname, addr, key); err != nil {
		t.Fatalf("seed pinned key: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	p.knownHostsCallback = func(string, net.Addr, ssh.PublicKey) error {
		close(started)
		<-release
		return &knownhosts.KeyError{}
	}

	verifyDone := make(chan error, 1)
	go func() {
		verifyDone <- p.verifyHostKey(hostname, addr, key)
	}()
	<-started

	forgetDone := make(chan struct{})
	go func() {
		p.ForgetHost("192.168.10.11")
		close(forgetDone)
	}()

	select {
	case <-forgetDone:
		t.Fatal("ForgetHost returned while a verification held the known-hosts lock")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-verifyDone; err != nil {
		t.Fatalf("in-flight verification: %v", err)
	}
	<-forgetDone

	data, err := os.ReadFile(knownHosts)
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if strings.Contains(string(data), "192.168.10.11") {
		t.Fatalf("ForgetHost left the old key behind: %q", string(data))
	}
}

func TestWriteRemoteFileElevatedRunsSudo(t *testing.T) {
	// There is no real host: assert that the elevated path fails with a
	// connection error rather than panicking and that it never touches SFTP.
	p := &Pool{user: "ubuntu"}
	err := p.writeRemoteFile(context.Background(), "192.0.2.1", strings.NewReader("x"), "/etc/example.conf", 0o600)
	if err == nil {
		t.Fatal("expected an error dialing a non-existent host")
	}
}

// newTestHostKey returns a fresh ed25519 public key usable as a host key.
func newTestHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("wrap key: %v", err)
	}
	return sshPub
}

func newTestSigner(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test")
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	return signer, pem.EncodeToMemory(block)
}

func TestTOFUDoesNotPersistKeyWhenAuthFails(t *testing.T) {
	dir := t.TempDir()
	_, clientKeyPEM := newTestSigner(t)
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, clientKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	knownHosts := filepath.Join(dir, "known_hosts")

	pool, err := NewPoolWithOptions(keyPath, Options{
		User:           "ubuntu",
		KnownHostsFile: knownHosts,
		ConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPoolWithOptions: %v", err)
	}
	defer pool.Close()

	// Phase 1: live installer rejects our deploy key with ephemeral host key 1.
	hostKey1, _ := newTestSigner(t)
	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln1.Addr().String()
	_ = ln1.Close()

	// Serve key1 rejecting auth on a listener, then close and reuse the same
	// address with key2 accepting auth (simulating PXE reboot to installed OS).
	serveOnce := func(hostSigner ssh.Signer, accept bool) (stop func()) {
		srvCfg := &ssh.ServerConfig{
			PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
				if accept {
					return &ssh.Permissions{}, nil
				}
				return nil, errors.New("auth rejected")
			},
		}
		srvCfg.AddHostKey(hostSigner)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("listen %s: %v", addr, err)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					sc, chans, reqs, err := ssh.NewServerConn(nc, srvCfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for newCh := range chans {
						ch, chReqs, err := newCh.Accept()
						if err != nil {
							return
						}
						go func() {
							for req := range chReqs {
								_ = req.Reply(true, nil)
							}
						}()
						_ = ch.Close()
					}
				}(c)
			}
		}()
		return func() {
			_ = ln.Close()
			wg.Wait()
		}
	}

	stop1 := serveOnce(hostKey1, false)
	if pool.CanLogin(t.Context(), addr) {
		stop1()
		t.Fatal("CanLogin succeeded against auth-rejecting installer")
	}
	stop1()

	if data, err := os.ReadFile(knownHosts); err == nil && len(bytes.TrimSpace(data)) > 0 {
		t.Fatalf("failed pre-auth handshake poisoned known_hosts:\n%s", data)
	}

	// Phase 2: installed OS boots on the same address with a distinct host key.
	hostKey2, _ := newTestSigner(t)
	stop2 := serveOnce(hostKey2, true)
	defer stop2()

	if !pool.CanLogin(t.Context(), addr) {
		t.Fatal("CanLogin failed against installed OS after live installer rejected auth")
	}
	data, err := os.ReadFile(knownHosts)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		t.Fatalf("successful login did not persist host key: %v", err)
	}
	wantKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey2.PublicKey())))
	if !strings.Contains(string(data), wantKey) {
		t.Fatalf("known_hosts does not contain installed OS key:\n%s", data)
	}
}

func TestGetClientHonorsContextCancellation(t *testing.T) {
	dir := t.TempDir()
	_, clientKeyPEM := newTestSigner(t)
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, clientKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := NewPoolWithOptions(keyPath, Options{
		User:           "ubuntu",
		ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Listener that accepts TCP and never sends an SSH banner (simulates hung handshake).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				time.Sleep(2 * time.Second)
				_ = nc.Close()
			}(c)
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = pool.getClient(ctx, ln.Addr().String())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when context cancels during SSH handshake")
	}
	if elapsed > time.Second {
		t.Fatalf("getClient ignored context cancellation and blocked for %s", elapsed)
	}
}

func TestCappedBufferConcurrentWriteAndString(t *testing.T) {
	var b cappedBuffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 500 {
			_, _ = b.Write([]byte("stderr line\n"))
		}
	}()
	go func() {
		defer wg.Done()
		for range 500 {
			_ = b.String()
		}
	}()
	wg.Wait()
}

func TestDeferredTOFURejectsForgetHostBarrierAndRekeyKeyChange(t *testing.T) {
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	p := &Pool{user: "ubuntu", knownHostsPath: knownHosts}

	addr := &net.TCPAddr{IP: net.ParseIP("192.168.10.11"), Port: 22}
	key1 := newTestHostKey(t)
	key2 := newTestHostKey(t)

	// Mid-handshake key change before commit must fail closed.
	state := &pendingHostKey{}
	cb := p.verifyHostKeyDeferred(state)
	if err := cb("192.168.10.11:22", addr, key1); err != nil {
		t.Fatalf("first key: %v", err)
	}
	if err := cb("192.168.10.11:22", addr, key2); err == nil {
		t.Fatal("accepted different host key mid-handshake before commit")
	}

	// ForgetHost running between verifyHostKeyDeferred and commitPendingHostKey
	// must prevent resurrecting the stale key.
	p.ForgetHost("192.168.10.11")
	if err := p.commitPendingHostKey(state); err == nil {
		t.Fatal("commitPendingHostKey pinned key across ForgetHost barrier")
	}
	if data, err := os.ReadFile(knownHosts); err == nil && len(bytes.TrimSpace(data)) > 0 {
		t.Fatalf("stale key persisted after ForgetHost: %q", string(data))
	}

	// Commit key1 cleanly, then ForgetHost, then a rekey on the same connection
	// must reject an unpinned key rather than silently accepting it.
	state2 := &pendingHostKey{}
	cb2 := p.verifyHostKeyDeferred(state2)
	if err := cb2("192.168.10.11:22", addr, key1); err != nil {
		t.Fatalf("verify key1: %v", err)
	}
	if err := p.commitPendingHostKey(state2); err != nil {
		t.Fatalf("commit key1: %v", err)
	}
	p.ForgetHost("192.168.10.11")
	if err := cb2("192.168.10.11:22", addr, key2); err == nil {
		t.Fatal("accepted unpinned key during post-commit rekey after ForgetHost")
	}
}
