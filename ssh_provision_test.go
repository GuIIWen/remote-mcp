package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"remote-mcp/go-mvp/desktop"
)

func testGenerateSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEnsureLocalSSHKeyAutoGenerateAndReload(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")

	if _, _, _, err := ensureLocalSSHKey(keyPath, false); err == nil {
		t.Fatal("expected error when key missing and autoGen=false")
	}

	s1, pub1, resolved, err := ensureLocalSSHKey(keyPath, true)
	if err != nil {
		t.Fatalf("ensureLocalSSHKey(autoGen=true) failed: %v", err)
	}
	if resolved != keyPath || !strings.HasPrefix(pub1, "ssh-ed25519 ") {
		t.Fatalf("unexpected resolved=%q pub=%q", resolved, pub1)
	}

	s2, pub2, _, err := ensureLocalSSHKey(keyPath, false)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if !bytes.Equal(s1.PublicKey().Marshal(), s2.PublicKey().Marshal()) || pub1 != pub2 {
		t.Fatalf("reloaded key mismatch")
	}
}

func TestLocalKnownHostsAcceptNewAndMismatchReplace(t *testing.T) {
	dir := t.TempDir()
	khPath := filepath.Join(dir, "known_hosts")
	key1 := testGenerateSigner(t).PublicKey()
	key2 := testGenerateSigner(t).PublicKey()
	addr := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2222}

	var prompts []desktop.HostKeyMismatch
	allowReplace := false
	mgr := &localKnownHostsManager{
		path: khPath,
		confirm: func(_ context.Context, m desktop.HostKeyMismatch) bool {
			prompts = append(prompts, m)
			return allowReplace
		},
	}
	cb := mgr.callback(context.Background(), "node-1", nil)

	// First connect: accept-new records key1 without prompting.
	if err := cb("127.0.0.1:2222", addr, key1); err != nil {
		t.Fatalf("accept-new failed: %v", err)
	}
	if len(prompts) != 0 {
		t.Fatalf("expected 0 prompts on first connect, got %d", len(prompts))
	}

	// Same key: passes silently.
	if err := cb("127.0.0.1:2222", addr, key1); err != nil {
		t.Fatalf("same key failed: %v", err)
	}

	// Changed key + user rejects: fails and keeps key1.
	allowReplace = false
	if err := cb("127.0.0.1:2222", addr, key2); err == nil || !strings.Contains(err.Error(), "指纹已变更") {
		t.Fatalf("expected mismatch rejection, got %v", err)
	}
	if len(prompts) != 1 || prompts[0].OldFingerprint != ssh.FingerprintSHA256(key1) || prompts[0].NewFingerprint != ssh.FingerprintSHA256(key2) {
		t.Fatalf("unexpected mismatch payload: %+v", prompts)
	}
	// Old key still trusted.
	if err := cb("127.0.0.1:2222", addr, key1); err != nil {
		t.Fatalf("old key should still be trusted after rejection: %v", err)
	}

	// Changed key + user accepts: replaces key1 with key2.
	allowReplace = true
	if err := cb("127.0.0.1:2222", addr, key2); err != nil {
		t.Fatalf("accepted replacement failed: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("expected 2nd prompt, got %d", len(prompts))
	}
	// Now key2 passes without prompting again.
	if err := cb("127.0.0.1:2222", addr, key2); err != nil {
		t.Fatalf("new key should now be trusted: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("expected no further prompt for replaced key, got %d", len(prompts))
	}
}

func startProvisionTestSSH(t *testing.T, wantUser, wantPassword string) (host string, port int) {
	t.Helper()
	hostSigner := testGenerateSigner(t)

	var mu sync.Mutex
	authorized := map[string]bool{}

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == wantUser && string(pass) == wantPassword {
				return nil, nil
			}
			return nil, io.EOF
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			mu.Lock()
			ok := c.User() == wantUser && authorized[string(key.Marshal())]
			mu.Unlock()
			if ok {
				return nil, nil
			}
			return nil, io.EOF
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, chReqs <-chan *ssh.Request) {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								_ = req.Reply(false, nil)
								continue
							}
							var payload struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
								_ = req.Reply(false, nil)
								continue
							}
							_ = req.Reply(true, nil)
							if payload.Command == "sh -s" {
								stdinBytes, _ := io.ReadAll(ch)
								// Extract the k='ssh-ed25519 ...' line from authorizedKeyScript.
								for _, line := range strings.Split(string(stdinBytes), "\n") {
									if strings.HasPrefix(line, "k='") && strings.HasSuffix(line, "'") {
										pubLine := strings.TrimSuffix(strings.TrimPrefix(line, "k='"), "'")
										if pk, _, _, _, parseErr := ssh.ParseAuthorizedKey([]byte(pubLine)); parseErr == nil {
											mu.Lock()
											authorized[string(pk.Marshal())] = true
											mu.Unlock()
										}
									}
								}
								_, _ = io.WriteString(ch, "added\n")
							}
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}(ch, chReqs)
				}
			}(conn)
		}
	}()

	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(pStr)
	return h, p
}

func TestSetupSSHKeysLocalDirectBatchAndConfigSync(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	h1, p1 := startProvisionTestSSH(t, "ops", "secret123")
	h2, p2 := startProvisionTestSSH(t, "ops", "secret123")

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialCfg := `[daemon]
port = 8765

[hosts]
allowed = ["old-node"]

[host.old-node]
via = "direct"
address = "127.0.0.1"
user = "ops"
auth = "password"
`
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0600); err != nil {
		t.Fatal(err)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "", 30*time.Second, true, false)
	keyPath := filepath.Join(tmpHome, ".ssh", "id_ed25519")

	var progMu sync.Mutex
	var progressed []desktop.SSHKeyTargetResult
	summary, err := b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:           sshModeLocalDirect,
		User:           "ops",
		DefaultPort:    22,
		Password:       "secret123",
		KeyPath:        keyPath,
		AutoGenKey:     true,
		SaveToConfig:   true,
		ConfigAuth:     "key",
		ConfigAccess:   "full",
		AddToAllowlist: true,
		Targets: []desktop.SSHKeyTarget{
			{Alias: "node-a", Host: h1, Port: p1},
			{Alias: "node-b", Host: h2, Port: p2},
		},
	}, nil, func(r desktop.SSHKeyTargetResult) {
		progMu.Lock()
		progressed = append(progressed, r)
		progMu.Unlock()
	})
	if err != nil {
		t.Fatalf("SetupSSHKeys failed: %v", err)
	}
	if summary.Total != 2 || summary.Succeeded != 2 || summary.Failed != 0 || summary.ConfigSaved != 2 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if len(progressed) != 2 {
		t.Fatalf("expected 2 progress callbacks, got %d", len(progressed))
	}

	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig after batch upsert failed: %v", err)
	}
	for _, alias := range []string{"node-a", "node-b"} {
		n, ok := reloaded.Nodes[alias]
		if !ok {
			t.Fatalf("missing %s in saved config", alias)
		}
		if n.Via != "direct" || n.User != "ops" || n.Auth != "key" || n.Password != "" || n.Key != keyPath || n.Access != "full" {
			t.Fatalf("unexpected node %s: %+v", alias, n)
		}
		if !slices.Contains(reloaded.Hosts.Allowed, alias) {
			t.Fatalf("%s missing from allowlist: %v", alias, reloaded.Hosts.Allowed)
		}
	}
}

func TestSetupSSHKeysConfigOnlyBatchImport(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialCfg := `[daemon]
port = 8765

[bastion.jump1]
host = "10.0.0.1"
user = "jump"

[hosts]
allowed = ["old"]

[host.old]
via = "hop"
bastion = "jump1"
node = "old"
`
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0600); err != nil {
		t.Fatal(err)
	}
	b := newDesktopBackend(context.Background(), cfgPath, "", 30*time.Second, true, false)
	summary, err := b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:           sshModeBastionHop,
		Bastion:        "jump1",
		User:           "root",
		DefaultPort:    22,
		ConfigOnly:     true,
		SaveToConfig:   true,
		ConfigAccess:   "read_only",
		AddToAllowlist: true,
		Targets: []desktop.SSHKeyTarget{
			{Alias: "10.1.1.10", Host: "10.1.1.10"},
			{Alias: "gpu-11", Host: "10.1.1.11", Port: 2222},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("ConfigOnly SetupSSHKeys failed: %v", err)
	}
	if summary.ConfigSaved != 2 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	n1 := reloaded.Nodes["10.1.1.10"]
	if n1.Via != "hop" || n1.Bastion != "jump1" || n1.Node != "10.1.1.10" || n1.User != "root" || n1.Access != "read_only" {
		t.Fatalf("unexpected n1: %+v", n1)
	}
	n2 := reloaded.Nodes["gpu-11"]
	if n2.Via != "hop" || n2.Bastion != "jump1" || n2.Node != "10.1.1.11" || n2.Port != 2222 || n2.User != "root" {
		t.Fatalf("unexpected n2: %+v", n2)
	}
	if !slices.Contains(reloaded.Hosts.Allowed, "10.1.1.10") || !slices.Contains(reloaded.Hosts.Allowed, "gpu-11") {
		t.Fatalf("allowlist missing imported aliases: %v", reloaded.Hosts.Allowed)
	}
}

func TestSetupSSHKeysPreservesExistingPortCustomKnownHostsAndNeverSavesPassword(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	h1, p1 := startProvisionTestSSH(t, "ops", "secret123")
	customKH := filepath.Join(tmpHome, "custom_known_hosts")

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialCfg := "[daemon]\nport = 8765\n\n[hosts]\nallowed = [\"custom-node\"]\n\n[host.custom-node]\nvia = \"direct\"\naddress = \"" + h1 + "\"\nport = " + strconv.Itoa(p1) + "\nuser = \"ops\"\nauth = \"password\"\nknown_hosts = \"" + filepath.ToSlash(customKH) + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0600); err != nil {
		t.Fatal(err)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "", 30*time.Second, true, false)
	keyPath := filepath.Join(tmpHome, ".ssh", "id_ed25519")
	summary, err := b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:           sshModeLocalDirect,
		DefaultPort:    22,
		Password:       "secret123",
		KeyPath:        keyPath,
		AutoGenKey:     true,
		SaveToConfig:   true,
		ConfigAuth:     "password", // Must still force "key" and never store plaintext password during key setup.
		ConfigAccess:   "full",
		AddToAllowlist: true,
		Targets:        []desktop.SSHKeyTarget{{Alias: "custom-node", FromCfg: true}},
	}, nil, nil)
	if err != nil {
		t.Fatalf("SetupSSHKeys failed: %v", err)
	}
	if summary.Succeeded != 1 || summary.ConfigSaved != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if _, err := os.Stat(customKH); err != nil {
		t.Fatalf("expected custom known_hosts %s to be written: %v", customKH, err)
	}
	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	n := reloaded.Nodes["custom-node"]
	if int(n.Port) != p1 {
		t.Fatalf("existing custom port lost: got %d, want %d", n.Port, p1)
	}
	if n.Auth != "key" || n.Password != "" {
		t.Fatalf("expected key auth without saved password, got auth=%q password=%q", n.Auth, n.Password)
	}

	specs := bastionKnownHostSpecs(resolvedHopTarget{sshTarget: "nmz28", hostname: "10.20.30.28", port: 2222})
	if len(specs) != 2 || specs[0] != "[10.20.30.28]:2222" || specs[1] != "[nmz28]:2222" {
		t.Fatalf("unexpected bastionKnownHostSpecs: %v", specs)
	}
}

type noDeadlineConn struct {
	net.Conn
}

func (c noDeadlineConn) SetDeadline(time.Time) error {
	return errors.New("ssh: deadline not supported")
}
func (c noDeadlineConn) SetReadDeadline(time.Time) error {
	return errors.New("ssh: deadline not supported")
}
func (c noDeadlineConn) SetWriteDeadline(time.Time) error {
	return errors.New("ssh: deadline not supported")
}

func TestDialAndRunSSHTimeoutAndPromptPauseWithoutDeadlines(t *testing.T) {
	t.Run("unresponsive handshake times out near timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		acceptedDone := make(chan struct{})
		go func() {
			defer close(acceptedDone)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			// Hold connection open without sending SSH banner until client closes.
			_, _ = io.Copy(io.Discard, conn)
		}()

		outerCtx, outerCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer outerCancel()

		dial := func(ctx context.Context, addr string) (net.Conn, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			return noDeadlineConn{Conn: raw}, nil
		}

		start := time.Now()
		_, err = dialAndRunSSH(
			outerCtx,
			dial,
			ln.Addr().String(),
			"ops",
			oneShotPasswordAuth("secret"),
			func(func(bool)) ssh.HostKeyCallback { return ssh.InsecureIgnoreHostKey() },
			nil,
			"true",
			"",
			150*time.Millisecond,
		)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected unresponsive handshake to time out")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded error, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("handshake timeout took %v, expected near 150ms (well before 5s outer ctx)", elapsed)
		}
		<-acceptedDone
	})

	t.Run("host-key prompt pauses timer and allows command to succeed", func(t *testing.T) {
		host, port := startProvisionTestSSH(t, "ops", "secret123")
		endpoint := net.JoinHostPort(host, strconv.Itoa(port))

		dial := func(ctx context.Context, addr string) (net.Conn, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			return noDeadlineConn{Conn: raw}, nil
		}

		promptCalled := false
		buildVerify := func(onPrompt func(bool)) ssh.HostKeyCallback {
			return func(string, net.Addr, ssh.PublicKey) error {
				promptCalled = true
				onPrompt(true)
				time.Sleep(350 * time.Millisecond) // Longer than the 150ms timeout.
				onPrompt(false)
				return nil
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := dialAndRunSSH(ctx, dial, endpoint, "ops", oneShotPasswordAuth("secret123"), buildVerify, nil, "true", "", 150*time.Millisecond); err != nil {
			t.Fatalf("expected paused timer to let handshake and command succeed, got %v", err)
		}
		if !promptCalled {
			t.Fatal("expected verify callback to run")
		}
	})
}

func TestSetupSSHKeysTXTImportExistingAliasPreservesCustomPortAndExplicitHopPort22(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	h1, p1 := startProvisionTestSSH(t, "ops", "secret123")
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialCfg := `[daemon]
port = 8765

[bastion.jump1]
host = "10.0.0.1"
user = "jump"

[hosts]
allowed = ["txt-existing", "hop-existing-22"]

[host.txt-existing]
via = "direct"
address = "` + h1 + `"
port = ` + strconv.Itoa(p1) + `
user = "ops"
auth = "password"

[host.hop-existing-22]
via = "hop"
bastion = "jump1"
node = "10.2.0.22"
port = 22
`
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0600); err != nil {
		t.Fatal(err)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "", 30*time.Second, true, false)
	keyPath := filepath.Join(tmpHome, ".ssh", "id_ed25519")

	// (a) TXT-imported existing alias without :port (FromCfg=false, Port=0) must preserve its custom port.
	summary, err := b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:         sshModeLocalDirect,
		DefaultPort:  22,
		Password:     "secret123",
		KeyPath:      keyPath,
		AutoGenKey:   true,
		SaveToConfig: true,
		Targets: []desktop.SSHKeyTarget{
			{Alias: "txt-existing", Host: h1, Port: 0, FromCfg: false},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("SetupSSHKeys TXT import failed: %v", err)
	}
	if summary.Succeeded != 1 || summary.ConfigSaved != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := int(reloaded.Nodes["txt-existing"].Port); got != p1 {
		t.Fatalf("TXT-imported existing alias lost custom port: got %d, want %d", got, p1)
	}

	// (b) Hop nodes with explicit port = 22 (new or existing) must retain port = 22 in saved TOML,
	// while a hop node without explicit port omits port (Port == 0).
	_, err = b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:         sshModeBastionHop,
		Bastion:      "jump1",
		DefaultPort:  22,
		ConfigOnly:   true,
		SaveToConfig: true,
		Targets: []desktop.SSHKeyTarget{
			{Alias: "hop-existing-22", Host: "10.2.0.22", Port: 0, FromCfg: false},
			{Alias: "hop-new-explicit-22", Host: "10.2.0.23", Port: 22},
			{Alias: "hop-new-implicit", Host: "10.2.0.24", Port: 0},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("ConfigOnly hop save failed: %v", err)
	}
	reloaded, err = loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Nodes["hop-existing-22"].Port != 22 {
		t.Fatalf("existing hop node explicit port=22 was stripped: got %d", reloaded.Nodes["hop-existing-22"].Port)
	}
	if reloaded.Nodes["hop-new-explicit-22"].Port != 22 {
		t.Fatalf("new hop node explicit port=22 was stripped: got %d", reloaded.Nodes["hop-new-explicit-22"].Port)
	}
	if reloaded.Nodes["hop-new-implicit"].Port != 0 {
		t.Fatalf("new hop node without explicit port should omit port (0), got %d", reloaded.Nodes["hop-new-implicit"].Port)
	}
}

func TestSetupSSHKeysPreservesExistingAccessAndAllowlistByDefault(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialCfg := `[daemon]
port = 8765

[hosts]
allowed = ["already-allowed"]

[host.already-allowed]
via = "direct"
address = "10.0.0.1"
user = "ops"
auth = "key"
access = "full"

[host.ro-hidden]
via = "direct"
address = "10.0.0.2"
user = "ops"
auth = "password"
access = "read_only"
`
	if err := os.WriteFile(cfgPath, []byte(initialCfg), 0600); err != nil {
		t.Fatal(err)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "", 30*time.Second, true, false)

	// Default OverwriteExistingPolicy=false: existing node keeps read_only & stays out of allowed;
	// new node gets full & is added to allowed.
	_, err := b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:           sshModeLocalDirect,
		User:           "ops",
		DefaultPort:    22,
		ConfigOnly:     true,
		SaveToConfig:   true,
		ConfigAuth:     "key",
		ConfigAccess:   "full",
		AddToAllowlist: true,
		Targets: []desktop.SSHKeyTarget{
			{Alias: "ro-hidden", FromCfg: true},
			{Alias: "new-node", Host: "10.0.0.3"},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("default save failed: %v", err)
	}
	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Nodes["ro-hidden"].Access != "read_only" {
		t.Fatalf("existing ro-hidden access escalated to %q", reloaded.Nodes["ro-hidden"].Access)
	}
	if slices.Contains(reloaded.Hosts.Allowed, "ro-hidden") {
		t.Fatalf("existing non-allowed ro-hidden was added to allowlist: %v", reloaded.Hosts.Allowed)
	}
	if reloaded.Nodes["new-node"].Access != "full" || !slices.Contains(reloaded.Hosts.Allowed, "new-node") {
		t.Fatalf("new-node did not receive defaults: node=%+v allowed=%v", reloaded.Nodes["new-node"], reloaded.Hosts.Allowed)
	}

	// Explicit OverwriteExistingPolicy=true: overwrites existing node's access and adds to allowlist.
	_, err = b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:                    sshModeLocalDirect,
		User:                    "ops",
		DefaultPort:             22,
		ConfigOnly:              true,
		SaveToConfig:            true,
		ConfigAuth:              "key",
		ConfigAccess:            "full",
		AddToAllowlist:          true,
		OverwriteExistingPolicy: true,
		Targets: []desktop.SSHKeyTarget{
			{Alias: "ro-hidden", FromCfg: true},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("explicit override save failed: %v", err)
	}
	reloaded, err = loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Nodes["ro-hidden"].Access != "full" {
		t.Fatalf("expected ro-hidden access to become full with override, got %q", reloaded.Nodes["ro-hidden"].Access)
	}
	if !slices.Contains(reloaded.Hosts.Allowed, "ro-hidden") {
		t.Fatalf("expected ro-hidden to be added to allowlist with override: %v", reloaded.Hosts.Allowed)
	}
}

func TestBastionHopArgsPortConsistencyAndControlMaster(t *testing.T) {
	cases := []struct {
		name         string
		port         int
		explicitPort bool
		wantPortFlag bool
		wantPortVal  string
	}{
		{"implicit zero", 0, false, false, ""},
		{"implicit 22", 22, false, false, ""},
		{"explicit 22", 22, true, true, "22"},
		{"explicit 2222", 2222, true, true, "2222"},
		{"resolved 2222", 2222, false, true, "2222"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolveArgs := bastionResolveArgs("node1", tc.port, tc.explicitPort, "root")
			target := resolvedHopTarget{sshTarget: "node1", hostname: "node1", port: tc.port, explicitPort: tc.explicitPort, user: "root"}
			verifyArgs := bastionVerifyArgs(target, "yes")
			ptyPort := bastionPTYPortArg(target)

			hasResolvePort := slices.Contains(resolveArgs, "-p")
			hasVerifyPort := slices.Contains(verifyArgs, "-p")
			hasPTYPort := ptyPort != ""
			if hasResolvePort != tc.wantPortFlag || hasVerifyPort != tc.wantPortFlag || hasPTYPort != tc.wantPortFlag {
				t.Fatalf("port flag inconsistency: resolve=%v verify=%v pty=%q (want %v)", resolveArgs, verifyArgs, ptyPort, tc.wantPortFlag)
			}
			if tc.wantPortFlag {
				if ptyPort != tc.wantPortVal || !slices.Contains(resolveArgs, tc.wantPortVal) || !slices.Contains(verifyArgs, tc.wantPortVal) {
					t.Fatalf("expected port %s in all paths: resolve=%v verify=%v pty=%q", tc.wantPortVal, resolveArgs, verifyArgs, ptyPort)
				}
			}
			joinedVerify := strings.Join(verifyArgs, " ")
			if !strings.Contains(joinedVerify, "-o ControlMaster=no") || !strings.Contains(joinedVerify, "-o ControlPath=none") {
				t.Fatalf("verify args missing ControlMaster disable flags: %v", verifyArgs)
			}
			if !strings.Contains(joinedVerify, "-o StrictHostKeyChecking=yes") || strings.Contains(joinedVerify, "accept-new") {
				t.Fatalf("verify args must enforce StrictHostKeyChecking=yes without accept-new: %v", verifyArgs)
			}
			if !strings.Contains(joinedVerify, "-o UpdateHostKeys=no") {
				t.Fatalf("verify args must disable UpdateHostKeys: %v", verifyArgs)
			}
			if !strings.Contains(joinedVerify, "-o CheckHostIP=no") {
				t.Fatalf("verify args must disable CheckHostIP: %v", verifyArgs)
			}
		})
	}
}

func TestIsUnsupportedStrictHostKeyOption(t *testing.T) {
	positive := []string{
		`command-line line 0: Unsupported option "accept-new"`,
		`command-line line 0: unsupported option "accept-new".`,
		`command-line line 0: Bad configuration option: stricthostkeychecking`,
		`command-line line 0: bad configuration option: accept-new`,
	}
	for _, s := range positive {
		if !isUnsupportedStrictHostKeyOption(s) {
			t.Fatalf("expected true for %q", s)
		}
	}
	negative := []string{
		"",
		"Permission denied (publickey).",
		"REMOTE HOST IDENTIFICATION HAS CHANGED!",
	}
	for _, s := range negative {
		if isUnsupportedStrictHostKeyOption(s) {
			t.Fatalf("expected false for %q", s)
		}
	}
}

func TestLocalKnownHostsReplacePreservesSiblingHosts(t *testing.T) {
	dir := t.TempDir()
	khPath := filepath.Join(dir, "known_hosts")
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()

	hashedC := knownhosts.HashHostname("hostc.local")
	initial := knownhosts.Line([]string{"hosta.local", "hostb.local"}, oldKey) + "\n" +
		knownhosts.Line([]string{hashedC}, oldKey) + "\n"
	if err := os.WriteFile(khPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	mgr := &localKnownHostsManager{
		path:    khPath,
		confirm: func(context.Context, desktop.HostKeyMismatch) bool { return true },
	}
	cb := mgr.callback(context.Background(), "hosta", nil)

	// Replace hosta.local; hostb.local must remain with oldKey.
	if err := cb("hosta.local:22", &net.TCPAddr{IP: net.ParseIP("10.10.10.1"), Port: 22}, newKey); err != nil {
		t.Fatalf("replace hosta.local failed: %v", err)
	}

	check, err := knownhosts.New(khPath)
	if err != nil {
		t.Fatalf("knownhosts.New failed: %v", err)
	}
	if err := check("hosta.local:22", &net.TCPAddr{IP: net.ParseIP("10.10.10.1"), Port: 22}, newKey); err != nil {
		t.Fatalf("hosta.local should validate with newKey: %v", err)
	}
	if err := check("hostb.local:22", &net.TCPAddr{IP: net.ParseIP("10.10.10.2"), Port: 22}, oldKey); err != nil {
		t.Fatalf("sibling hostb.local lost its oldKey entry: %v", err)
	}

	// Replace hashed hostc.local entry as well.
	if err := cb("hostc.local:22", &net.TCPAddr{IP: net.ParseIP("10.10.10.3"), Port: 22}, newKey); err != nil {
		t.Fatalf("replace hashed hostc.local failed: %v", err)
	}
	check, err = knownhosts.New(khPath)
	if err != nil {
		t.Fatalf("knownhosts.New after hashed replace failed: %v", err)
	}
	if err := check("hostc.local:22", &net.TCPAddr{IP: net.ParseIP("10.10.10.3"), Port: 22}, newKey); err != nil {
		t.Fatalf("hostc.local should validate with newKey: %v", err)
	}
}

func TestSetupSSHKeysBOMStaleCertAndConfigOnlyCancel(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	oldKey := filepath.Join(cfgDir, "old_key")
	newKey := filepath.Join(cfgDir, "new_key")
	certPath := filepath.Join(cfgDir, "old_key-cert.pub")
	bomCfg := "\xef\xbb\xbf[daemon]\nport = 8765\n\n[hosts]\nallowed = [\"cert-node\"]\n\n[host.cert-node]\nvia = \"direct\"\naddress = \"10.0.0.9\"\nuser = \"ops\"\nauth = \"key\"\nkey = \"" + filepath.ToSlash(oldKey) + "\"\ncert = \"" + filepath.ToSlash(certPath) + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(bomCfg), 0600); err != nil {
		t.Fatal(err)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "", 30*time.Second, true, false)

	// Cancelled ctx in ConfigOnly must fail without modifying config.toml or emitting [OK] progress.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var progressCount int
	_, err := b.SetupSSHKeys(canceledCtx, desktop.SSHKeySetupRequest{
		Mode:         sshModeLocalDirect,
		User:         "ops",
		ConfigOnly:   true,
		SaveToConfig: true,
		KeyPath:      newKey,
		Targets:      []desktop.SSHKeyTarget{{Alias: "cert-node", FromCfg: true}},
	}, nil, func(desktop.SSHKeyTargetResult) {
		progressCount++
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for cancelled ConfigOnly, got %v", err)
	}
	if progressCount != 0 {
		t.Fatalf("expected 0 progress callbacks on cancelled ConfigOnly, got %d", progressCount)
	}
	afterCancel, err := os.ReadFile(cfgPath)
	if err != nil || string(afterCancel) != bomCfg {
		t.Fatalf("cancelled ConfigOnly modified config.toml")
	}

	// Valid ConfigOnly on BOM-prefixed config with changed key must succeed, backup original BOM bytes, and clear stale cert.
	summary, err := b.SetupSSHKeys(context.Background(), desktop.SSHKeySetupRequest{
		Mode:         sshModeLocalDirect,
		User:         "ops",
		ConfigOnly:   true,
		SaveToConfig: true,
		ConfigAuth:   "key",
		KeyPath:      newKey,
		Targets:      []desktop.SSHKeyTarget{{Alias: "cert-node", FromCfg: true}},
	}, nil, func(desktop.SSHKeyTargetResult) {
		progressCount++
	})
	if err != nil {
		t.Fatalf("BOM ConfigOnly failed: %v", err)
	}
	if summary.ConfigSaved != 1 || progressCount != 1 {
		t.Fatalf("unexpected summary/progress: summary=%+v progress=%d", summary, progressCount)
	}
	bakBytes, err := os.ReadFile(cfgPath + ".bak")
	if err != nil || string(bakBytes) != bomCfg {
		t.Fatalf("backup did not preserve original BOM config bytes")
	}
	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig after BOM save failed: %v", err)
	}
	n := reloaded.Nodes["cert-node"]
	if n.Key != newKey {
		t.Fatalf("expected updated key %q, got %q", newKey, n.Key)
	}
	if n.Cert != "" {
		t.Fatalf("expected stale cert to be deleted when key changed, got %q", n.Cert)
	}
}

func TestRunOnBastionLinkNewSessionTimeoutAndPTYAcceptNewFallback(t *testing.T) {
	t.Run("blocked NewSession respects timeout", func(t *testing.T) {
		hostSigner := testGenerateSigner(t)
		srvCfg := &ssh.ServerConfig{NoClientAuth: true}
		srvCfg.AddHostKey(hostSigner)

		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
			if err != nil {
				return
			}
			defer sc.Close()
			go ssh.DiscardRequests(reqs)
			// Read incoming channel open requests but intentionally never Accept or Reject
			// until the transport closes, blocking client.NewSession().
			_ = sc.Wait()
			for range chans {
			}
		}()

		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
			User:            "jump",
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
		if err != nil {
			t.Fatal(err)
		}
		client := ssh.NewClient(cc, chans, reqs)
		defer client.Close()

		link := &poolLink{
			label:  "test-bastion",
			client: client,
			raw:    raw,
			closed: make(chan struct{}),
		}

		start := time.Now()
		_, _, _, err = runOnBastionLink(context.Background(), link, "true", "", 150*time.Millisecond)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded when NewSession hangs, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("runOnBastionLink NewSession timeout took %v, expected near 150ms", elapsed)
		}
		<-srvDone
	})

	t.Run("injectBastionKeyViaPTY always uses StrictHostKeyChecking=yes", func(t *testing.T) {
		var mu sync.Mutex
		var seenCmds []string
		link := startMockBastionExecServer(t, func(cmd, _ string) (string, string, uint32) {
			mu.Lock()
			seenCmds = append(seenCmds, cmd)
			mu.Unlock()
			return "__ADDED__\n", "", 0
		})
		pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))
		state, err := injectBastionKeyViaPTY(
			context.Background(),
			link,
			resolvedHopTarget{sshTarget: "node-22", hostname: "10.0.0.22", port: 22, explicitPort: true, user: "root"},
			"pw",
			pubLine,
		)
		if err != nil || state != "added" {
			t.Fatalf("injectBastionKeyViaPTY failed: state=%q err=%v", state, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenCmds) != 1 {
			t.Fatalf("expected 1 PTY attempt with StrictHostKeyChecking=yes, got %d", len(seenCmds))
		}
		if strings.Contains(seenCmds[0], "accept-new") {
			t.Fatalf("PTY command must never use accept-new: %q", seenCmds[0])
		}
		if !strings.Contains(seenCmds[0], "'yes'") || !strings.Contains(seenCmds[0], "'22'") {
			t.Fatalf("PTY attempt expected strict='yes' and port='22', got: %q", seenCmds[0])
		}
		if !strings.Contains(seenCmds[0], `"UpdateHostKeys=no"`) {
			t.Fatalf("PTY attempt must pass -o UpdateHostKeys=no, got: %q", seenCmds[0])
		}
	})
}

func startMockSSHWithHostKey(t *testing.T, wantUser, wantPassword string) (addr string, hostKey ssh.PublicKey) {
	t.Helper()
	hostSigner := testGenerateSigner(t)
	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == wantUser && string(pass) == wantPassword {
				return nil, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)
	ln := loopbackListener(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(nc ssh.NewChannel) {
						channel, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type == "exec" {
								_ = req.Reply(true, nil)
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}(ch)
				}
			}(c)
		}
	}()
	return ln.Addr().String(), hostSigner.PublicKey()
}

func TestLocalKnownHostsConfirmDoesNotExhaustSiblingHandshakeTimeout(t *testing.T) {
	addrA, keyA := startMockSSHWithHostKey(t, "tester", "pw")
	addrB, keyB := startMockSSHWithHostKey(t, "tester", "pw")
	wrongKeyA := testGenerateSigner(t).PublicKey()
	wrongKeyB := testGenerateSigner(t).PublicKey()

	t.Run("trusted sibling succeeds while peer waits on 350ms confirm", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		initial := knownhosts.Line([]string{knownhosts.Normalize(addrA)}, wrongKeyA) + "\n" +
			knownhosts.Line([]string{knownhosts.Normalize(addrB)}, keyB) + "\n"
		if err := os.WriteFile(khPath, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}

		confirmStarted := make(chan struct{})
		pool := newLocalKnownHostsPool(func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			close(confirmStarted)
			time.Sleep(350 * time.Millisecond)
			return true
		})
		mgr := pool.forPath(khPath)
		dial := func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", addr)
		}

		var wg sync.WaitGroup
		var errA, errB error
		var durB time.Duration
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errA = dialAndRunSSH(
				context.Background(), dial, addrA, "tester", oneShotPasswordAuth("pw"),
				func(onPrompt func(bool)) ssh.HostKeyCallback {
					return mgr.callback(context.Background(), "node-a", onPrompt)
				},
				nil,
				"true", "", 150*time.Millisecond,
			)
		}()

		<-confirmStarted
		startB := time.Now()
		_, errB = dialAndRunSSH(
			context.Background(), dial, addrB, "tester", oneShotPasswordAuth("pw"),
			func(onPrompt func(bool)) ssh.HostKeyCallback {
				return mgr.callback(context.Background(), "node-b", onPrompt)
			},
			nil,
			"true", "", 150*time.Millisecond,
		)
		durB = time.Since(startB)
		wg.Wait()

		if errA != nil {
			t.Fatalf("node-a failed despite prompt pause: %v", errA)
		}
		if errB != nil {
			t.Fatalf("trusted sibling node-b timed out/failed while node-a waited on confirm: %v", errB)
		}
		if durB >= 300*time.Millisecond {
			t.Fatalf("trusted sibling node-b was blocked behind node-a's confirm dialog (%v)", durB)
		}
	})

	t.Run("two mismatched siblings both pause handshake timers and succeed", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		initial := knownhosts.Line([]string{knownhosts.Normalize(addrA)}, wrongKeyA) + "\n" +
			knownhosts.Line([]string{knownhosts.Normalize(addrB)}, wrongKeyB) + "\n"
		if err := os.WriteFile(khPath, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}

		var confirmMu sync.Mutex
		var activeConfirms, maxConcurrentConfirms int
		pool := newLocalKnownHostsPool(func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmMu.Lock()
			activeConfirms++
			if activeConfirms > maxConcurrentConfirms {
				maxConcurrentConfirms = activeConfirms
			}
			confirmMu.Unlock()
			time.Sleep(350 * time.Millisecond)
			confirmMu.Lock()
			activeConfirms--
			confirmMu.Unlock()
			return true
		})
		mgr := pool.forPath(khPath)
		dial := func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", addr)
		}

		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errA = dialAndRunSSH(
				context.Background(), dial, addrA, "tester", oneShotPasswordAuth("pw"),
				func(onPrompt func(bool)) ssh.HostKeyCallback {
					return mgr.callback(context.Background(), "node-a", onPrompt)
				},
				nil,
				"true", "", 150*time.Millisecond,
			)
		}()
		go func() {
			defer wg.Done()
			_, errB = dialAndRunSSH(
				context.Background(), dial, addrB, "tester", oneShotPasswordAuth("pw"),
				func(onPrompt func(bool)) ssh.HostKeyCallback {
					return mgr.callback(context.Background(), "node-b", onPrompt)
				},
				nil,
				"true", "", 150*time.Millisecond,
			)
		}()
		wg.Wait()

		if errA != nil || errB != nil {
			t.Fatalf("concurrent mismatched nodes failed (timeout?): errA=%v errB=%v", errA, errB)
		}
		if maxConcurrentConfirms != 1 {
			t.Fatalf("expected serialized confirm dialogs (max=1), got %d", maxConcurrentConfirms)
		}
		check, err := knownhosts.New(khPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := check(addrA, &net.TCPAddr{IP: net.ParseIP("127.0.0.1")}, keyA); err != nil {
			t.Fatalf("srvA not updated in known_hosts: %v", err)
		}
		if err := check(addrB, &net.TCPAddr{IP: net.ParseIP("127.0.0.1")}, keyB); err != nil {
			t.Fatalf("srvB not updated in known_hosts: %v", err)
		}
	})
}

func TestLocalKnownHostsRefusesWildcardDeletion(t *testing.T) {
	dir := t.TempDir()
	khPath := filepath.Join(dir, "known_hosts")
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()

	initial := knownhosts.Line([]string{"*.example.com"}, oldKey) + "\n"
	if err := os.WriteFile(khPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	mgr := &localKnownHostsManager{
		path:    khPath,
		confirm: func(context.Context, desktop.HostKeyMismatch) bool { return true },
	}
	cb := mgr.callback(context.Background(), "app", nil)
	err := cb("app.example.com:22", &net.TCPAddr{IP: net.ParseIP("10.20.30.40"), Port: 22}, newKey)
	if err == nil || !strings.Contains(err.Error(), "通配符") {
		t.Fatalf("expected wildcard refusal error, got: %v", err)
	}
	after, readErr := os.ReadFile(khPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != initial {
		t.Fatalf("known_hosts was modified despite wildcard refusal:\ngot:\n%s\nwant:\n%s", string(after), initial)
	}
}

func TestBastionReplaceKnownHostPreservesSiblingsAndRefusesWildcards(t *testing.T) {
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()

	var mu sync.Mutex
	khContent := knownhosts.Line([]string{"hosta.local", "hostb.local"}, oldKey) + "\n" +
		knownhosts.Line([]string{"other.local"}, oldKey) + "\n"
	writeCount := 0
	sawKeygenR := false

	hostSigner := testGenerateSigner(t)
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)
	ln := loopbackListener(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(nc ssh.NewChannel) {
						channel, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &p)
							_ = req.Reply(true, nil)
							mu.Lock()
							if strings.Contains(p.Command, "ssh-keygen -R") {
								sawKeygenR = true
							}
							if strings.Contains(p.Command, "mktemp") {
								mu.Unlock()
								stdinData, _ := io.ReadAll(channel)
								mu.Lock()
								khContent = string(stdinData)
								writeCount++
								mu.Unlock()
							} else {
								out := khContent
								mu.Unlock()
								_, _ = io.WriteString(channel, out)
							}
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}(ch)
				}
			}(c)
		}
	}()

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
		User:            "bastion",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	link := &poolLink{client: client, raw: raw, closed: make(chan struct{})}

	// Case 1: comma-separated sibling hosta.local,hostb.local -> removes only hosta.local.
	targetA := resolvedHopTarget{sshTarget: "hosta.local", hostname: "hosta.local", port: 22}
	if err := replaceBastionKnownHost(context.Background(), link, targetA, newKey); err != nil {
		t.Fatalf("replaceBastionKnownHost failed: %v", err)
	}
	mu.Lock()
	afterCase1 := khContent
	usedKeygenR := sawKeygenR
	writesAfter1 := writeCount
	mu.Unlock()

	if usedKeygenR {
		t.Fatal("replaceBastionKnownHost must not call ssh-keygen -R")
	}
	if writesAfter1 != 1 {
		t.Fatalf("expected 1 atomic write, got %d", writesAfter1)
	}
	tmpKH := filepath.Join(t.TempDir(), "bastion_known_hosts")
	if err := os.WriteFile(tmpKH, []byte(afterCase1), 0600); err != nil {
		t.Fatal(err)
	}
	check, err := knownhosts.New(tmpKH)
	if err != nil {
		t.Fatalf("knownhosts.New failed on updated bastion known_hosts: %v\n%s", err, afterCase1)
	}
	if err := check("hosta.local:22", &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 22}, newKey); err != nil {
		t.Fatalf("hosta.local should validate with newKey: %v", err)
	}
	if err := check("hostb.local:22", &net.TCPAddr{IP: net.ParseIP("10.0.0.2"), Port: 22}, oldKey); err != nil {
		t.Fatalf("sibling hostb.local lost its oldKey entry: %v\n%s", err, afterCase1)
	}
	if err := check("other.local:22", &net.TCPAddr{IP: net.ParseIP("10.0.0.3"), Port: 22}, oldKey); err != nil {
		t.Fatalf("other.local lost its entry: %v", err)
	}

	// Case 2: wildcard rule *.example.com -> refuses auto-deletion without modifying bastion file.
	wildInitial := knownhosts.Line([]string{"*.example.com"}, oldKey) + "\n"
	mu.Lock()
	khContent = wildInitial
	mu.Unlock()

	targetWild := resolvedHopTarget{sshTarget: "app.example.com", hostname: "app.example.com", port: 22}
	err = replaceBastionKnownHost(context.Background(), link, targetWild, newKey)
	if err == nil || !strings.Contains(err.Error(), "通配符") {
		t.Fatalf("expected wildcard refusal error on bastion, got: %v", err)
	}
	mu.Lock()
	afterCase2 := khContent
	writesAfter2 := writeCount
	mu.Unlock()
	if writesAfter2 != writesAfter1 || afterCase2 != wildInitial {
		t.Fatalf("bastion known_hosts was modified despite wildcard refusal: writes=%d content=%q", writesAfter2, afterCase2)
	}
}

func TestBastionReplaceKnownHostConcurrentAppendCASRetry(t *testing.T) {
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()
	otherKey := testGenerateSigner(t).PublicKey()

	var mu sync.Mutex
	khContent := knownhosts.Line([]string{"target.local"}, oldKey) + "\n"
	var reads atomic.Int32
	var casConflicts atomic.Int32
	var writes atomic.Int32
	casHashRe := regexp.MustCompile(`"\$__cur" != "([0-9a-f]{64})"`)

	hostSigner := testGenerateSigner(t)
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)
	ln := loopbackListener(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(nc ssh.NewChannel) {
						channel, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &p)
							_ = req.Reply(true, nil)

							if strings.Contains(p.Command, "mktemp") {
								stdinData, _ := io.ReadAll(channel)
								m := casHashRe.FindStringSubmatch(p.Command)
								if len(m) != 2 {
									_, _ = io.WriteString(channel.Stderr(), "missing CAS hash in bastion write script")
									_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								mu.Lock()
								sum := sha256.Sum256([]byte(khContent))
								curHash := hex.EncodeToString(sum[:])
								if curHash != m[1] {
									mu.Unlock()
									casConflicts.Add(1)
									_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{42}))
									return
								}
								khContent = string(stdinData)
								writes.Add(1)
								mu.Unlock()
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}

							readNum := reads.Add(1)
							mu.Lock()
							snapshot := khContent
							if readNum == 1 {
								// Simulate a concurrent append of other-host AFTER initial read
								// and BEFORE the first write attempt.
								khContent += knownhosts.Line([]string{"other-host"}, otherKey) + "\n"
							}
							mu.Unlock()
							_, _ = io.WriteString(channel, snapshot)
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}(ch)
				}
			}(c)
		}
	}()

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
		User:            "bastion",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	link := &poolLink{client: client, raw: raw, closed: make(chan struct{})}

	target := resolvedHopTarget{sshTarget: "target.local", hostname: "target.local", port: 22}
	if err := replaceBastionKnownHost(context.Background(), link, target, newKey); err != nil {
		t.Fatalf("replaceBastionKnownHost failed: %v", err)
	}

	if reads.Load() != 2 || casConflicts.Load() != 1 || writes.Load() != 1 {
		t.Fatalf("expected reads=2 casConflicts=1 writes=1, got reads=%d casConflicts=%d writes=%d",
			reads.Load(), casConflicts.Load(), writes.Load())
	}

	mu.Lock()
	finalContent := khContent
	mu.Unlock()

	tmpKH := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(tmpKH, []byte(finalContent), 0o600); err != nil {
		t.Fatal(err)
	}
	check, err := knownhosts.New(tmpKH)
	if err != nil {
		t.Fatalf("knownhosts.New failed: %v\n%s", err, finalContent)
	}
	if err := check("target.local:22", &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 22}, newKey); err != nil {
		t.Fatalf("target.local did not validate with newKey: %v\n%s", err, finalContent)
	}
	if err := check("other-host:22", &net.TCPAddr{IP: net.ParseIP("10.0.0.2"), Port: 22}, otherKey); err != nil {
		t.Fatalf("concurrently appended other-host was lost: %v\n%s", err, finalContent)
	}
	if strings.Contains(finalContent, knownhosts.Line([]string{"target.local"}, oldKey)) {
		t.Fatalf("old target.local key was not removed:\n%s", finalContent)
	}

	// Sub-check: execute the real production bastion lock + CAS scripts under sh.
	t.Run("real-shell-lock-and-cas", func(t *testing.T) {
		shPath := findPOSIXShell(t)
		fakeHome := t.TempDir()
		env := []string{"HOME=" + filepath.ToSlash(fakeHome)}
		sshDir := filepath.Join(fakeHome, ".ssh")
		khPath := filepath.Join(sshDir, "known_hosts")

		// 1. Missing-file CAS succeeds when known_hosts does not exist yet.
		line1 := knownhosts.Line([]string{"first.local"}, oldKey) + "\n"
		_, stderr, code := runShellScript(shPath, buildBastionReplaceKnownHostScript(bastionKnownHostsMissingSentinel), line1, env)
		if code != 0 {
			t.Fatalf("missing-sentinel replace failed (code=%d): %s", code, stderr)
		}
		// 2. Missing-file CAS rejects (exit 42) once known_hosts exists.
		_, stderr, code = runShellScript(shPath, buildBastionReplaceKnownHostScript(bastionKnownHostsMissingSentinel), "clobber\n", env)
		if code != 42 {
			t.Fatalf("expected exit 42 when file concurrently appeared, got code=%d stderr=%s", code, stderr)
		}
		// 3. Append uses the same lock and appends other-host cleanly.
		appendScript := buildBastionAppendKnownHostScript(knownhosts.Line([]string{"other-host"}, otherKey))
		_, stderr, code = runShellScript(shPath, appendScript, "", env)
		if code != 0 {
			t.Fatalf("append script failed (code=%d): %s", code, stderr)
		}
		// 4. Replace with stale hash (line1 hash) exits 42 and leaves appended other-host intact.
		staleSum := sha256.Sum256([]byte(line1))
		_, stderr, code = runShellScript(shPath, buildBastionReplaceKnownHostScript(hex.EncodeToString(staleSum[:])), "stale-overwrite\n", env)
		if code != 42 {
			t.Fatalf("expected exit 42 on stale hash after concurrent append, got code=%d stderr=%s", code, stderr)
		}
		gotAfterStale, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(gotAfterStale), "other-host") {
			t.Fatalf("stale replace corrupted known_hosts:\n%s", string(gotAfterStale))
		}
		// 5. Replace with fresh hash succeeds and leaves zero lock/temp artifacts.
		freshSum := sha256.Sum256(gotAfterStale)
		merged := knownhosts.Line([]string{"first.local"}, newKey) + "\n" + knownhosts.Line([]string{"other-host"}, otherKey) + "\n"
		_, stderr, code = runShellScript(shPath, buildBastionReplaceKnownHostScript(hex.EncodeToString(freshSum[:])), merged, env)
		if code != 0 {
			t.Fatalf("fresh-hash replace failed (code=%d): %s", code, stderr)
		}
		entries, err := os.ReadDir(sshDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "known_hosts" {
				t.Fatalf("left behind unexpected file/dir in .ssh: %q", e.Name())
			}
		}
	})
}

func TestKnownHostsRotationPreservesCertAuthorityAndRevoked(t *testing.T) {
	caKey := testGenerateSigner(t).PublicKey()
	revokedKey := testGenerateSigner(t).PublicKey()
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()

	caLine := "@cert-authority hosta.local " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caKey)))
	caWildLine := "@cert-authority *.local " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caKey)))
	revokedLine := "@revoked hosta.local " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(revokedKey)))
	oldHostLine := knownhosts.Line([]string{"hosta.local"}, oldKey)
	siblingLine := knownhosts.Line([]string{"sibling.local"}, oldKey)
	newHostLine := knownhosts.Line([]string{"hosta.local"}, newKey)

	initial := strings.Join([]string{
		caLine,
		caWildLine,
		revokedLine,
		oldHostLine,
		siblingLine,
	}, "\n") + "\n"

	assertPreserved := func(t *testing.T, label, got string) {
		t.Helper()
		for _, wantLine := range []string{caLine, caWildLine, revokedLine, siblingLine, newHostLine} {
			if !strings.Contains(got, wantLine+"\n") {
				t.Fatalf("%s: expected line %q to be preserved/present in:\n%s", label, wantLine, got)
			}
		}
		if strings.Contains(got, oldHostLine) {
			t.Fatalf("%s: old host key line was not removed:\n%s", label, got)
		}
	}

	// 1. Direct helper (used by bastion rotation, removeLines == nil).
	updatedBastionContent, err := replaceKnownHostsContent(initial, nil, []string{"hosta.local"}, []string{"hosta.local"}, newKey)
	if err != nil {
		t.Fatalf("replaceKnownHostsContent failed: %v", err)
	}
	assertPreserved(t, "replaceKnownHostsContent", updatedBastionContent)

	// 2. Local helper (localKnownHostsManager.callback + explicit replaceLines).
	dir := t.TempDir()
	khPath := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(khPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := &localKnownHostsManager{
		path:    khPath,
		confirm: func(context.Context, desktop.HostKeyMismatch) bool { return true },
	}
	cb := mgr.callback(context.Background(), "hosta", nil)
	if err := cb("hosta.local:22", &net.TCPAddr{IP: net.ParseIP("10.0.0.10"), Port: 22}, newKey); err != nil {
		t.Fatalf("local callback rotation failed: %v", err)
	}
	localAfter, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatal(err)
	}
	assertPreserved(t, "localKnownHostsManager.callback", string(localAfter))

	// Even if explicit line numbers include @cert-authority / @revoked lines, they stay untouched.
	if err := os.WriteFile(khPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.replaceLines(map[int]bool{1: true, 2: true, 3: true, 4: true}, "hosta.local", nil, newKey); err != nil {
		t.Fatalf("local replaceLines failed: %v", err)
	}
	localExplicitAfter, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatal(err)
	}
	assertPreserved(t, "localKnownHostsManager.replaceLines", string(localExplicitAfter))

	// 3. Full bastion helper via mock bastion SSH server.
	var mu sync.Mutex
	bastionKH := initial
	hostSigner := testGenerateSigner(t)
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)
	ln := loopbackListener(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(nc ssh.NewChannel) {
						channel, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &p)
							_ = req.Reply(true, nil)
							if strings.Contains(p.Command, "mktemp") {
								stdinData, _ := io.ReadAll(channel)
								mu.Lock()
								bastionKH = string(stdinData)
								mu.Unlock()
							} else {
								mu.Lock()
								out := bastionKH
								mu.Unlock()
								_, _ = io.WriteString(channel, out)
							}
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}(ch)
				}
			}(c)
		}
	}()

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
		User:            "bastion",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	link := &poolLink{client: client, raw: raw, closed: make(chan struct{})}

	target := resolvedHopTarget{sshTarget: "hosta.local", hostname: "hosta.local", port: 22}
	if err := replaceBastionKnownHost(context.Background(), link, target, newKey); err != nil {
		t.Fatalf("replaceBastionKnownHost failed: %v", err)
	}
	mu.Lock()
	bastionAfter := bastionKH
	mu.Unlock()
	assertPreserved(t, "replaceBastionKnownHost", bastionAfter)
}

func TestBastionHopProvisionUsesStrictHostKeyYesAndLockedKeyscanAppend(t *testing.T) {
	newKey := testGenerateSigner(t).PublicKey()
	keyscanLine := knownhosts.Line([]string{"10.0.0.55"}, newKey)
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))

	runScenario := func(t *testing.T, alreadyPasswordless bool) {
		t.Helper()
		var mu sync.Mutex
		var seenCmds []string
		knownHostRecorded := false
		keyInstalled := alreadyPasswordless
		var appendLockCalls int

		hostSigner := testGenerateSigner(t)
		srvCfg := &ssh.ServerConfig{NoClientAuth: true}
		srvCfg.AddHostKey(hostSigner)
		ln := loopbackListener(t)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for ch := range chans {
						// Reject direct-tcpip so the password flow exercises the PTY fallback path.
						if ch.ChannelType() != "session" {
							_ = ch.Reject(ssh.Prohibited, "tcp forwarding disabled")
							continue
						}
						go func(nc ssh.NewChannel) {
							channel, creqs, err := nc.Accept()
							if err != nil {
								return
							}
							defer channel.Close()
							for req := range creqs {
								if req.Type != "exec" {
									if req.WantReply {
										_ = req.Reply(false, nil)
									}
									continue
								}
								var p struct{ Command string }
								_ = ssh.Unmarshal(req.Payload, &p)
								_ = req.Reply(true, nil)

								cmd := p.Command
								var stdinStr string
								if cmd == "sh -s" || strings.HasPrefix(cmd, "python3 -c ") {
									stdinBytes, _ := io.ReadAll(channel)
									stdinStr = string(stdinBytes)
								}

								mu.Lock()
								seenCmds = append(seenCmds, cmd)
								var stdout, stderr string
								var code uint32
								switch {
								case strings.HasPrefix(cmd, "ssh -G "):
									stdout = "hostname 10.0.0.55\nport 22\nuser ops\n"
								case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
									if !knownHostRecorded {
										stderr = "No ED25519 host key is known for 10.0.0.55 and you have requested strict checking.\nHost key verification failed.\n"
										code = 255
									} else if !keyInstalled {
										stderr = "Permission denied (publickey).\n"
										code = 255
									} else {
										code = 0
									}
								case strings.HasPrefix(cmd, "ssh-keyscan "):
									stdout = keyscanLine + "\n"
								case strings.Contains(cmd, "ssh-keygen -F "):
									if knownHostRecorded {
										stdout = keyscanLine + "\n"
									}
								case cmd == "sh -s" && strings.Contains(stdinStr, ".known_hosts.remote-mcp.lock"):
									appendLockCalls++
									knownHostRecorded = true
								case strings.HasPrefix(cmd, "python3 -c "):
									if !knownHostRecorded {
										stdout = "Host key verification failed.\n"
										code = 255
									} else {
										keyInstalled = true
										stdout = "__ADDED__\n"
									}
								}
								mu.Unlock()

								if stdout != "" {
									_, _ = io.WriteString(channel, stdout)
								}
								if stderr != "" {
									_, _ = io.WriteString(channel.Stderr(), stderr)
								}
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
								return
							}
						}(ch)
					}
				}(c)
			}
		}()

		raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
			User:            "bastion",
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
		if err != nil {
			t.Fatal(err)
		}
		client := ssh.NewClient(cc, chans, reqs)
		defer client.Close()
		link := &poolLink{client: client, raw: raw, closed: make(chan struct{})}

		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		req := desktop.SSHKeySetupRequest{
			Mode:        sshModeBastionHop,
			DefaultPort: 22,
			Bastion:     "jump",
		}
		if !alreadyPasswordless {
			req.Password = "secret"
		}
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			req,
			desktop.SSHKeyTarget{Alias: "node55", Host: "10.0.0.55", User: "ops"},
			nil, "", nil,
			"jump", link, pubLine, newBastionKnownHostsSync(), nil,
		)
		if !res.OK {
			t.Fatalf("provisionOneTarget failed (alreadyPasswordless=%v): %+v", alreadyPasswordless, res)
		}
		mu.Lock()
		defer mu.Unlock()
		if appendLockCalls != 1 {
			t.Fatalf("expected exactly 1 locked appendBastionKnownHost call, got %d", appendLockCalls)
		}
		for _, c := range seenCmds {
			if strings.Contains(c, "accept-new") {
				t.Fatalf("bastion provisioning must never invoke OpenSSH accept-new, saw: %q", c)
			}
		}
	}

	t.Run("already-passwordless-new-host", func(t *testing.T) {
		runScenario(t, true)
	})
	t.Run("pty-fallback-new-host", func(t *testing.T) {
		runScenario(t, false)
	})
}

func testGenerateECDSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func startMockBastionExecServer(t *testing.T, handler func(cmd, stdin string) (stdout, stderr string, code uint32)) *poolLink {
	t.Helper()
	hostSigner := testGenerateSigner(t)
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)
	ln := loopbackListener(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.Prohibited, "tcp forwarding disabled")
						continue
					}
					go func(nc ssh.NewChannel) {
						channel, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &p)
							_ = req.Reply(true, nil)

							var stdinStr string
							if p.Command == "sh -s" || strings.HasPrefix(p.Command, "sh -c ") || strings.HasPrefix(p.Command, "python3 -c ") {
								b, _ := io.ReadAll(channel)
								stdinStr = string(b)
							}
							stdout, stderr, code := handler(p.Command, stdinStr)
							if stdout != "" {
								_, _ = io.WriteString(channel, stdout)
							}
							if stderr != "" {
								_, _ = io.WriteString(channel.Stderr(), stderr)
							}
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
							return
						}
					}(ch)
				}
			}(c)
		}
	}()

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
		User:            "bastion",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { client.Close() })
	return &poolLink{client: client, raw: raw, closed: make(chan struct{})}
}

func TestBastionMultiKeyPTYFallbackNoFalseHostKeyMismatch(t *testing.T) {
	ecdsaKey := testGenerateECDSASigner(t).PublicKey()
	ed25519Key := testGenerateSigner(t).PublicKey()
	ecdsaLine := knownhosts.Line([]string{"10.0.0.77"}, ecdsaKey)
	ed25519Line := knownhosts.Line([]string{"10.0.0.77"}, ed25519Key)
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))

	t.Run("ensureBastionKnownHostFromKeyscan-matches-ed25519-when-ecdsa-first", func(t *testing.T) {
		var writeCalls atomic.Int32
		link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			switch {
			case strings.HasPrefix(cmd, "ssh-keyscan "):
				// ECDSA printed BEFORE ED25519.
				return ecdsaLine + "\n" + ed25519Line + "\n", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				return ed25519Line + "\n", "", 0
			default:
				writeCalls.Add(1)
				return "", "", 0
			}
		})

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		}
		target := resolvedHopTarget{sshTarget: "10.0.0.77", hostname: "10.0.0.77", port: 22}
		accepted, err := ensureBastionKnownHostFromKeyscan(context.Background(), newBastionKnownHostsSync(), link, "jump", "node77", target, confirm)
		if err != nil || !accepted {
			t.Fatalf("expected (true, nil), got accepted=%v err=%v", accepted, err)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 confirm prompts, got %d", confirmCalls.Load())
		}
		if writeCalls.Load() != 0 {
			t.Fatalf("expected 0 known_hosts writes, got %d", writeCalls.Load())
		}
	})

	t.Run("ensureBastionKnownHostFromKeyscan-matches-ecdsa-when-only-ecdsa-trusted", func(t *testing.T) {
		var writeCalls atomic.Int32
		link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			switch {
			case strings.HasPrefix(cmd, "ssh-keyscan "):
				return ecdsaLine + "\n" + ed25519Line + "\n", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				return ecdsaLine + "\n", "", 0
			default:
				writeCalls.Add(1)
				return "", "", 0
			}
		})

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		}
		target := resolvedHopTarget{sshTarget: "10.0.0.77", hostname: "10.0.0.77", port: 22}
		accepted, err := ensureBastionKnownHostFromKeyscan(context.Background(), newBastionKnownHostsSync(), link, "jump", "node77", target, confirm)
		if err != nil || !accepted {
			t.Fatalf("expected (true, nil), got accepted=%v err=%v", accepted, err)
		}
		if confirmCalls.Load() != 0 || writeCalls.Load() != 0 {
			t.Fatalf("expected 0 prompts and 0 writes, got prompts=%d writes=%d", confirmCalls.Load(), writeCalls.Load())
		}
	})

	t.Run("pty-fallback-after-strict-permission-denied-no-prompt-and-updatehostkeys-no", func(t *testing.T) {
		var mu sync.Mutex
		keyInstalled := false
		var keyscanCalls int
		var sawPTYUpdateHostKeysNo bool
		var sawVerifyUpdateHostKeysNo bool
		var sawPTYCheckHostIPNo bool
		var sawVerifyCheckHostIPNo bool

		link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return "hostname 10.0.0.77\nport 22\nuser ops\n", "", 0
			case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
				if strings.Contains(cmd, "-o UpdateHostKeys=no") {
					sawVerifyUpdateHostKeysNo = true
				}
				if strings.Contains(cmd, "-o CheckHostIP=no") {
					sawVerifyCheckHostIPNo = true
				}
				if !keyInstalled {
					return "", "Permission denied (publickey).\n", 255
				}
				return "", "", 0
			case strings.HasPrefix(cmd, "ssh-keyscan "):
				keyscanCalls++
				return ecdsaLine + "\n" + ed25519Line + "\n", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				return ed25519Line + "\n", "", 0
			case strings.HasPrefix(cmd, "python3 -c "):
				if strings.Contains(cmd, `"UpdateHostKeys=no"`) {
					sawPTYUpdateHostKeysNo = true
				}
				if strings.Contains(cmd, `"CheckHostIP=no"`) {
					sawPTYCheckHostIPNo = true
				}
				keyInstalled = true
				return "__ADDED__\n", "", 0
			}
			return "", "", 0
		})

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		}
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeBastionHop,
				DefaultPort: 22,
				Bastion:     "jump",
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "node77", Host: "10.0.0.77", User: "ops"},
			nil, "", nil,
			"jump", link, pubLine, newBastionKnownHostsSync(), confirm,
		)
		if !res.OK {
			t.Fatalf("expected provisionOneTarget to succeed, got %+v", res)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 host-key confirm prompts, got %d", confirmCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if keyscanCalls != 0 {
			t.Fatalf("expected 0 ssh-keyscan calls when strict verify already trusted host key, got %d", keyscanCalls)
		}
		if !sawVerifyUpdateHostKeysNo {
			t.Fatal("expected verifyBastionHopBatch command to pass -o UpdateHostKeys=no")
		}
		if !sawPTYUpdateHostKeysNo {
			t.Fatal("expected injectBastionKeyViaPTY script to pass -o UpdateHostKeys=no")
		}
		if !sawVerifyCheckHostIPNo {
			t.Fatal("expected verifyBastionHopBatch command to pass -o CheckHostIP=no")
		}
		if !sawPTYCheckHostIPNo {
			t.Fatal("expected injectBastionKeyViaPTY script to pass -o CheckHostIP=no")
		}
	})

	t.Run("pty-fallback-retries-keyscan-if-unknown-host-key-occurs-later", func(t *testing.T) {
		var mu sync.Mutex
		knownHostRecorded := false
		keyInstalled := false
		var appendedScript string

		link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return "hostname 10.0.0.77\nport 22\nuser ops\n", "", 0
			case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
				if !keyInstalled {
					// Initial verify failed with transient error, not host-key error.
					return "", "ssh: connect to host 10.0.0.77 port 22: Connection refused\n", 255
				}
				return "", "", 0
			case strings.HasPrefix(cmd, "ssh-keyscan "):
				return ecdsaLine + "\n" + ed25519Line + "\n", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				if knownHostRecorded {
					return ed25519Line + "\n", "", 0
				}
				return "", "", 0
			case cmd == "sh -s":
				appendedScript = stdin
				knownHostRecorded = true
				return "", "", 0
			case strings.HasPrefix(cmd, "python3 -c "):
				if !knownHostRecorded {
					return "No ED25519 host key is known for 10.0.0.77.\nHost key verification failed.\n", "", 255
				}
				keyInstalled = true
				return "__ADDED__\n", "", 0
			}
			return "", "", 0
		})

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		}
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeBastionHop,
				DefaultPort: 22,
				Bastion:     "jump",
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "node77", Host: "10.0.0.77", User: "ops"},
			nil, "", nil,
			"jump", link, pubLine, newBastionKnownHostsSync(), confirm,
		)
		if !res.OK {
			t.Fatalf("expected PTY retry after late unknown host key to succeed, got %+v", res)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 confirm prompts, got %d", confirmCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(appendedScript, "ssh-ed25519") {
			t.Fatalf("expected preferred ED25519 key to be appended, got script:\n%s", appendedScript)
		}
	})
}

func TestBastionCustomUserKnownHostsFileAndHostKeyAlias(t *testing.T) {
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()

	var mu sync.Mutex
	var lastCheckCmd, lastAppendScript, lastReadCmd, lastReplaceCmd, lastReplaceStdin string
	customKHContent := knownhosts.Line([]string{"prod-key-alias"}, oldKey) + "\n"

	link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "ssh -G "):
			return strings.Join([]string{
				"hostname 10.0.0.88",
				"port 2222",
				"user ops",
				"hostkeyalias prod-key-alias",
				`userknownhostsfile "~/.ssh/custom_kh" "~/.ssh/known_hosts2"`,
			}, "\n") + "\n", "", 0
		case strings.Contains(cmd, "ssh-keygen -F "):
			lastCheckCmd = cmd
			return customKHContent, "", 0
		case cmd == "sh -s":
			lastAppendScript = stdin
			return "", "", 0
		case strings.Contains(cmd, "if [ ! -e \"$f\" ]; then exit 3; fi; cat -- \"$f\""):
			if strings.Contains(cmd, "known_hosts2") {
				return "", "", 3
			}
			lastReadCmd = cmd
			return customKHContent, "", 0
		case strings.HasPrefix(cmd, "sh -c "):
			lastReplaceCmd = cmd
			lastReplaceStdin = stdin
			return "", "", 0
		}
		return "", "", 0
	})

	resolved := resolveBastionTarget(context.Background(), link, "prod-alias", 0, false, "")
	if resolved.hostname != "10.0.0.88" || resolved.port != 2222 || resolved.user != "ops" {
		t.Fatalf("unexpected resolved basic fields: %+v", resolved)
	}
	if resolved.hostKeyAlias != "prod-key-alias" {
		t.Fatalf("expected hostKeyAlias=prod-key-alias, got %q", resolved.hostKeyAlias)
	}
	if resolved.knownHostsFile != "~/.ssh/custom_kh" {
		t.Fatalf("expected knownHostsFile=~/.ssh/custom_kh, got %q", resolved.knownHostsFile)
	}
	if !slices.Equal(resolved.knownHostsFiles, []string{"~/.ssh/custom_kh", "~/.ssh/known_hosts2"}) {
		t.Fatalf("expected knownHostsFiles=[~/.ssh/custom_kh ~/.ssh/known_hosts2], got %v", resolved.knownHostsFiles)
	}

	// Per OpenSSH sshconnect.c, HostKeyAlias is always looked up and recorded
	// literally, never wrapped as [alias]:port even on non-22 ports.
	specs := bastionKnownHostSpecs(resolved)
	if len(specs) != 1 || specs[0] != "prod-key-alias" {
		t.Fatalf("expected literal HostKeyAlias specs=[prod-key-alias] on port 2222, got %v", specs)
	}
	specsPort22 := bastionKnownHostSpecs(resolvedHopTarget{hostname: "10.0.0.88", port: 22, hostKeyAlias: "prod-key-alias"})
	if len(specsPort22) != 1 || specsPort22[0] != "prod-key-alias" {
		t.Fatalf("expected port-22 specs=[prod-key-alias], got %v", specsPort22)
	}

	matched, oldFP, err := checkBastionKnownHost(context.Background(), link, resolved, oldKey)
	if err != nil || !matched || oldFP != "" {
		t.Fatalf("expected checkBastionKnownHost match, got matched=%v oldFP=%q err=%v", matched, oldFP, err)
	}
	if err := appendBastionKnownHost(context.Background(), link, resolved, newKey); err != nil {
		t.Fatalf("appendBastionKnownHost failed: %v", err)
	}
	if err := replaceBastionKnownHost(context.Background(), link, resolved, newKey); err != nil {
		t.Fatalf("replaceBastionKnownHost failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	wantPathExpr := `f="$HOME/"'.ssh/custom_kh'`
	wantSecondPathExpr := `f="$HOME/"'.ssh/known_hosts2'`
	if !strings.Contains(lastCheckCmd, wantPathExpr) || !strings.Contains(lastCheckCmd, wantSecondPathExpr) ||
		!strings.Contains(lastCheckCmd, `'prod-key-alias'`) || strings.Contains(lastCheckCmd, `[prod-key-alias]:2222`) {
		t.Fatalf("checkBastionKnownHost did not target both custom known_hosts files and literal HostKeyAlias:\n%s", lastCheckCmd)
	}
	if !strings.Contains(lastAppendScript, wantPathExpr) || !strings.Contains(lastAppendScript, "prod-key-alias ") || strings.Contains(lastAppendScript, "[prod-key-alias]:2222") {
		t.Fatalf("appendBastionKnownHost did not target custom known_hosts and literal HostKeyAlias:\n%s", lastAppendScript)
	}
	if !strings.Contains(lastReadCmd, wantPathExpr) {
		t.Fatalf("replaceBastionKnownHost readCmd did not target custom known_hosts:\n%s", lastReadCmd)
	}
	if !strings.Contains(lastReplaceCmd, ".ssh/custom_kh") || !strings.Contains(lastReplaceStdin, "prod-key-alias ") || strings.Contains(lastReplaceStdin, "[prod-key-alias]:2222") {
		t.Fatalf("replaceBastionKnownHost write did not target custom known_hosts and literal HostKeyAlias:\ncmd=%s\nstdin=%s", lastReplaceCmd, lastReplaceStdin)
	}

	t.Run("real-shell-custom-known-hosts-path", func(t *testing.T) {
		shPath := findPOSIXShell(t)
		fakeHome := t.TempDir()
		env := []string{"HOME=" + filepath.ToSlash(fakeHome)}
		customTarget := resolvedHopTarget{
			sshTarget:      "prod-alias",
			hostname:       "10.0.0.88",
			port:           2222,
			hostKeyAlias:   "prod-key-alias",
			knownHostsFile: "~/.ssh/custom_kh",
		}

		// Append writes literal HostKeyAlias to $HOME/.ssh/custom_kh and leaves default known_hosts absent.
		appendLine := knownhosts.Line(bastionKnownHostSpecs(customTarget), oldKey)
		if !strings.HasPrefix(appendLine, "prod-key-alias ") {
			t.Fatalf("expected literal HostKeyAlias prefix, got %q", appendLine)
		}
		_, stderr, code := runShellScript(shPath, buildBastionAppendKnownHostScriptForTarget(customTarget, appendLine), "", env)
		if code != 0 {
			t.Fatalf("custom append script failed (code=%d): %s", code, stderr)
		}
		customPath := filepath.Join(fakeHome, ".ssh", "custom_kh")
		gotCustom, err := os.ReadFile(customPath)
		if err != nil {
			t.Fatalf("expected custom_kh to be created: %v", err)
		}
		if strings.TrimSpace(string(gotCustom)) != appendLine {
			t.Fatalf("unexpected custom_kh content: got %q want %q", string(gotCustom), appendLine)
		}
		if _, err := os.Stat(filepath.Join(fakeHome, ".ssh", "known_hosts")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("default ~/.ssh/known_hosts should not have been created, stat err=%v", err)
		}

		// Replace updates $HOME/.ssh/custom_kh with CAS check and leaves zero lock/temp files.
		sum := sha256.Sum256(gotCustom)
		newLine := knownhosts.Line(bastionKnownHostSpecs(customTarget), newKey) + "\n"
		_, stderr, code = runShellScript(shPath, buildBastionReplaceKnownHostScriptForTarget(customTarget, hex.EncodeToString(sum[:])), newLine, env)
		if code != 0 {
			t.Fatalf("custom replace script failed (code=%d): %s", code, stderr)
		}
		gotReplaced, err := os.ReadFile(customPath)
		if err != nil || string(gotReplaced) != newLine {
			t.Fatalf("unexpected replaced custom_kh content: got=%q err=%v", string(gotReplaced), err)
		}
		entries, err := os.ReadDir(filepath.Join(fakeHome, ".ssh"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "custom_kh" {
				t.Fatalf("left behind unexpected artifact in .ssh: %q", e.Name())
			}
		}
	})
}

func TestParseSSHUserKnownHostsFiles(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{
			name: "default dual paths",
			raw:  "~/.ssh/known_hosts ~/.ssh/known_hosts2",
			want: []string{"~/.ssh/known_hosts", "~/.ssh/known_hosts2"},
		},
		{
			name: "default dual paths tilde-expanded on linux",
			raw:  "/home/alice/.ssh/known_hosts /home/alice/.ssh/known_hosts2",
			want: []string{"/home/alice/.ssh/known_hosts", "/home/alice/.ssh/known_hosts2"},
		},
		{
			name: "default dual paths tilde-expanded with spaces in home",
			raw:  "/Users/John Doe/.ssh/known_hosts /Users/John Doe/.ssh/known_hosts2",
			want: []string{"/Users/John Doe/.ssh/known_hosts", "/Users/John Doe/.ssh/known_hosts2"},
		},
		{
			name: "default dual paths tilde-expanded on windows",
			raw:  `C:\Users\alice/.ssh/known_hosts C:\Users\alice/.ssh/known_hosts2`,
			want: []string{`C:\Users\alice/.ssh/known_hosts`, `C:\Users\alice/.ssh/known_hosts2`},
		},
		{
			name:    "relative known_hosts pair still fails closed",
			raw:     "foo/.ssh/known_hosts foo/.ssh/known_hosts2",
			wantErr: true,
		},
		{
			name:    "unquoted two absolute paths indistinguishable from quoted spaced path",
			raw:     "/tmp/cache /trust",
			wantErr: true,
		},
		{
			name:    "unquoted custom dual home paths fail closed",
			raw:     "~/.ssh/kh1 ~/.ssh/kh2",
			wantErr: true,
		},
		{
			name:    "unquoted rooted path with trailing non-rooted token is ambiguous",
			raw:     "/tmp/my dir/known hosts",
			wantErr: true,
		},
		{
			name:    "unquoted dot-relative path with space is ambiguous",
			raw:     "./a b",
			wantErr: true,
		},
		{
			name:    "unquoted home path with space is ambiguous",
			raw:     "~/my dir/kh1 ~/.ssh/kh2",
			wantErr: true,
		},
		{
			name: "quoted dev null filtered",
			raw:  `"/dev/null" "~/.ssh/kh2" "NONE"`,
			want: []string{"~/.ssh/kh2"},
		},
		{
			name: "quoted paths with spaces",
			raw:  `"/tmp/my dir/kh1" '~/.ssh/kh 2'`,
			want: []string{"/tmp/my dir/kh1", "~/.ssh/kh 2"},
		},
		{
			name: "quoted multiple rooted and percent token paths",
			raw:  `"./kh1" "%d/.ssh/known_hosts"`,
			want: []string{"./kh1", "%d/.ssh/known_hosts"},
		},
		{
			name: "only none",
			raw:  "none",
			want: nil,
		},
		{
			name: "quoted preserves parent traversal across potential symlinks",
			raw:  `"~/kh" "~/link/../kh"`,
			want: []string{"~/kh", "~/link/../kh"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveBastionKnownHostsFiles(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveBastionKnownHostsFiles(%q) expected ambiguity error, got %#v", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveBastionKnownHostsFiles(%q) unexpected error: %v", tc.raw, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("resolveBastionKnownHostsFiles(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestBastionUserKnownHostsSpacesAndMultiFile(t *testing.T) {
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()

	t.Run("real-shell-spaces-in-path-check-append-replace", func(t *testing.T) {
		shPath := findPOSIXShell(t)
		fakeHome := t.TempDir()
		env := []string{"HOME=" + filepath.ToSlash(fakeHome)}
		target := resolvedHopTarget{
			sshTarget:       "space-node",
			hostname:        "10.0.0.91",
			port:            22,
			knownHostsFile:  "~/my kh dir/known hosts",
			knownHostsFiles: []string{"~/my kh dir/known hosts"},
		}

		// Append to path containing spaces.
		appendLine := knownhosts.Line(bastionKnownHostSpecs(target), oldKey)
		_, stderr, code := runShellScript(shPath, buildBastionAppendKnownHostScriptForTarget(target, appendLine), "", env)
		if code != 0 {
			t.Fatalf("append with spaces failed (code=%d): %s", code, stderr)
		}
		khPath := filepath.Join(fakeHome, "my kh dir", "known hosts")
		got, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatalf("expected spaced known_hosts file to exist: %v", err)
		}
		if strings.TrimSpace(string(got)) != appendLine {
			t.Fatalf("unexpected content after spaced append: got=%q want=%q", string(got), appendLine)
		}

		// Verify check command properly quotes spaced path (run with a stub ssh-keygen that echoes -f file).
		stubDir := t.TempDir()
		stubPath := filepath.Join(stubDir, "ssh-keygen")
		stubScript := "#!/bin/sh\nfile=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-f\" ]; then shift; file=\"$1\"; fi\n  shift\ndone\ncat -- \"$file\"\n"
		if err := os.WriteFile(stubPath, []byte(stubScript), 0o755); err != nil {
			t.Fatal(err)
		}
		checkCmd := `PATH=` + shellQuote(toPOSIXShellPath(stubDir)) + `:"$PATH"; export PATH` + "\n" + buildBastionCheckKnownHostCmd(target)
		checkOut, checkErr, checkCode := runShellScript(shPath, checkCmd, "", env)
		if checkCode != 0 || !strings.Contains(checkOut, appendLine) {
			t.Fatalf("spaced check command failed (code=%d, stderr=%q): out=%q", checkCode, checkErr, checkOut)
		}

		// Replace file at spaced path with CAS check and verify zero leftover artifacts.
		sum := sha256.Sum256(got)
		newLine := knownhosts.Line(bastionKnownHostSpecs(target), newKey) + "\n"
		_, stderr, code = runShellScript(shPath, buildBastionReplaceKnownHostScriptForTarget(target, hex.EncodeToString(sum[:])), newLine, env)
		if code != 0 {
			t.Fatalf("replace with spaces failed (code=%d): %s", code, stderr)
		}
		gotReplaced, err := os.ReadFile(khPath)
		if err != nil || string(gotReplaced) != newLine {
			t.Fatalf("unexpected content after spaced replace: got=%q err=%v", string(gotReplaced), err)
		}
		entries, err := os.ReadDir(filepath.Join(fakeHome, "my kh dir"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "known hosts" {
				t.Fatalf("left behind artifact in spaced dir: %q", e.Name())
			}
		}
	})

	t.Run("second-known-hosts-file-trusted-and-replaced-on-conflict", func(t *testing.T) {
		kh1Content := ""
		kh2Content := knownhosts.Line([]string{"10.0.0.92"}, oldKey) + "\n"
		var mu sync.Mutex
		var writtenFiles []string

		link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return "hostname 10.0.0.92\nport 22\nuser ops\nuserknownhostsfile ~/.ssh/known_hosts ~/.ssh/known_hosts2\n", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				if strings.Contains(cmd, "known_hosts2") {
					return kh2Content, "", 0
				}
				return kh1Content, "", 0
			case strings.Contains(cmd, "if [ ! -e \"$f\" ]; then exit 3; fi; cat -- \"$f\""):
				if strings.Contains(cmd, "known_hosts2") {
					return kh2Content, "", 0
				}
				if kh1Content == "" {
					return "", "", 3
				}
				return kh1Content, "", 0
			case strings.HasPrefix(cmd, "sh -c "):
				if strings.Contains(cmd, "known_hosts2") {
					writtenFiles = append(writtenFiles, "known_hosts2")
					kh2Content = stdin
				} else if strings.Contains(cmd, "known_hosts") {
					writtenFiles = append(writtenFiles, "known_hosts")
					kh1Content = stdin
				}
				return "", "", 0
			}
			return "", "", 0
		})

		resolved := resolveBastionTarget(context.Background(), link, "10.0.0.92", 0, false, "")
		if !slices.Equal(resolved.knownHostsFiles, []string{"~/.ssh/known_hosts", "~/.ssh/known_hosts2"}) {
			t.Fatalf("unexpected knownHostsFiles: %v", resolved.knownHostsFiles)
		}

		// Host key present in known_hosts2 must be recognized as trusted.
		matched, oldFP, err := checkBastionKnownHostKeys(context.Background(), link, resolved, []ssh.PublicKey{oldKey})
		if err != nil || !matched || oldFP != "" {
			t.Fatalf("expected key in known_hosts2 to match, got matched=%v oldFP=%q err=%v", matched, oldFP, err)
		}

		// When replacing a conflicting key stored in known_hosts2, primary known_hosts
		// is updated first and known_hosts2 has its conflicting entry stripped afterwards.
		if err := replaceBastionKnownHost(context.Background(), link, resolved, newKey); err != nil {
			t.Fatalf("replaceBastionKnownHost across multiple files failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(writtenFiles, []string{"known_hosts", "known_hosts2"}) {
			t.Fatalf("expected primary known_hosts update followed by known_hosts2 conflict strip, got writes=%v", writtenFiles)
		}
		if strings.TrimSpace(kh2Content) != "" {
			t.Fatalf("expected conflicting entry stripped from known_hosts2, got %q", kh2Content)
		}
		if !strings.Contains(kh1Content, knownhosts.Line([]string{"10.0.0.92"}, newKey)) {
			t.Fatalf("expected new key written to primary known_hosts, got %q", kh1Content)
		}
	})

	t.Run("primary-write-failure-preserves-secondary-known-hosts", func(t *testing.T) {
		origKH2 := knownhosts.Line([]string{"10.0.0.93"}, oldKey) + "\n"
		kh2Content := origKH2
		var mu sync.Mutex
		var writtenFiles []string

		link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return "hostname 10.0.0.93\nport 22\nuser ops\nuserknownhostsfile ~/.ssh/known_hosts ~/.ssh/known_hosts2\n", "", 0
			case strings.Contains(cmd, "if [ ! -e \"$f\" ]; then exit 3; fi; cat -- \"$f\""):
				if strings.Contains(cmd, "known_hosts2") {
					return kh2Content, "", 0
				}
				return "", "", 3
			case strings.HasPrefix(cmd, "sh -c "):
				if strings.Contains(cmd, "known_hosts2") {
					writtenFiles = append(writtenFiles, "known_hosts2")
					kh2Content = stdin
					return "", "", 0
				}
				if strings.Contains(cmd, "known_hosts") {
					writtenFiles = append(writtenFiles, "known_hosts")
					return "", "Permission denied", 1
				}
			}
			return "", "", 0
		})

		resolved := resolveBastionTarget(context.Background(), link, "10.0.0.93", 0, false, "")
		err := replaceBastionKnownHost(context.Background(), link, resolved, newKey)
		if err == nil {
			t.Fatal("expected replaceBastionKnownHost to fail when primary known_hosts write fails")
		}
		mu.Lock()
		defer mu.Unlock()
		if slices.Contains(writtenFiles, "known_hosts2") {
			t.Fatalf("secondary known_hosts2 must not be modified when primary known_hosts write fails, writes=%v", writtenFiles)
		}
		if kh2Content != origKH2 {
			t.Fatalf("expected known_hosts2 to remain untouched on primary failure, got %q want %q", kh2Content, origKH2)
		}
	})
}

func TestBastionLiteralHostKeyAliasWithColonPort(t *testing.T) {
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()
	oldLine := "endpoint:2222 " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(oldKey)))
	newLine := "endpoint:2222 " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(newKey)))

	var mu sync.Mutex
	var appendScript, replaceStdin string
	link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "ssh -G "):
			return "hostname 10.0.0.96\nport 2222\nuser ops\nhostkeyalias endpoint:2222\n", "", 0
		case cmd == "sh -s":
			appendScript = stdin
			return "", "", 0
		case strings.Contains(cmd, "if [ ! -e \"$f\" ]; then exit 3; fi; cat -- \"$f\""):
			return oldLine + "\n", "", 0
		case strings.HasPrefix(cmd, "sh -c "):
			replaceStdin = stdin
			return "", "", 0
		}
		return "", "", 0
	})

	resolved := resolveBastionTarget(context.Background(), link, "colon-alias", 2222, true, "ops")
	if resolved.hostKeyAlias != "endpoint:2222" {
		t.Fatalf("expected hostKeyAlias=endpoint:2222, got %q", resolved.hostKeyAlias)
	}
	if specs := bastionKnownHostSpecs(resolved); !slices.Equal(specs, []string{"endpoint:2222"}) {
		t.Fatalf("expected literal specs=[endpoint:2222], got %v", specs)
	}

	if err := appendBastionKnownHost(context.Background(), link, resolved, oldKey); err != nil {
		t.Fatalf("appendBastionKnownHost failed: %v", err)
	}
	if err := replaceBastionKnownHost(context.Background(), link, resolved, newKey); err != nil {
		t.Fatalf("replaceBastionKnownHost failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(appendScript, oldLine) || strings.Contains(appendScript, "[endpoint]:2222") {
		t.Fatalf("expected literal endpoint:2222 line in append script without bracket mangling:\n%s", appendScript)
	}
	if strings.TrimSpace(replaceStdin) != newLine || strings.Contains(replaceStdin, "[endpoint]:2222") {
		t.Fatalf("expected literal endpoint:2222 line in replace output, got %q want %q", strings.TrimSpace(replaceStdin), newLine)
	}
}

func TestBastionAmbiguousBareRelativeUserKnownHostsFile(t *testing.T) {
	key := testGenerateSigner(t).PublicKey()

	t.Run("bare-relative-multi-token-always-fails-closed-without-probing-or-writing", func(t *testing.T) {
		var mu sync.Mutex
		var sshGCalls, otherCalls int
		link := startMockBastionExecServer(t, func(cmd, _ string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			if strings.HasPrefix(cmd, "ssh -G ") {
				sshGCalls++
				return "hostname 10.0.0.97\nport 22\nuser ops\nuserknownhostsfile primary secondary\n", "", 0
			}
			otherCalls++
			return "", "", 0
		})
		resolved := resolveBastionTarget(context.Background(), link, "10.0.0.97", 0, false, "")
		if resolved.knownHostsErr == nil || !strings.Contains(resolved.knownHostsErr.Error(), "歧义") {
			t.Fatalf("expected actionable ambiguity error, got %v", resolved.knownHostsErr)
		}
		if len(resolved.knownHostsFiles) != 0 || resolved.knownHostsFile != "" {
			t.Fatalf("expected empty knownHostsFiles on ambiguity, got file=%q files=%v", resolved.knownHostsFile, resolved.knownHostsFiles)
		}
		if _, _, err := checkBastionKnownHost(context.Background(), link, resolved, key); !errors.Is(err, resolved.knownHostsErr) {
			t.Fatalf("expected checkBastionKnownHost to return knownHostsErr, got %v", err)
		}
		if err := appendBastionKnownHost(context.Background(), link, resolved, key); !errors.Is(err, resolved.knownHostsErr) {
			t.Fatalf("expected appendBastionKnownHost to return knownHostsErr, got %v", err)
		}
		if err := replaceBastionKnownHost(context.Background(), link, resolved, key); !errors.Is(err, resolved.knownHostsErr) {
			t.Fatalf("expected replaceBastionKnownHost to return knownHostsErr, got %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if sshGCalls != 1 || otherCalls != 0 {
			t.Fatalf("expected only ssh -G with zero existence probes or writes, got sshGCalls=%d otherCalls=%d", sshGCalls, otherCalls)
		}
	})

	t.Run("bare-relative-repeated-token-fails-closed", func(t *testing.T) {
		if _, err := resolveBastionKnownHostsFiles("custom custom"); err == nil || !strings.Contains(err.Error(), "歧义") {
			t.Fatalf("expected ambiguity error for repeated bare-relative token, got %v", err)
		}
	})

	t.Run("unambiguous-paths-resolve-cleanly", func(t *testing.T) {
		cases := []struct {
			raw  string
			want []string
		}{
			{raw: "custom_kh", want: []string{"custom_kh"}},
			{raw: "~/.ssh/known_hosts ~/.ssh/known_hosts2", want: []string{"~/.ssh/known_hosts", "~/.ssh/known_hosts2"}},
			{raw: `"/tmp/kh1" "/tmp/kh2"`, want: []string{"/tmp/kh1", "/tmp/kh2"}},
			{raw: `"~/my dir/known hosts"`, want: []string{"~/my dir/known hosts"}},
			{raw: `"/tmp/my dir/kh"`, want: []string{"/tmp/my dir/kh"}},
			{raw: `"primary secondary"`, want: []string{"primary secondary"}},
		}
		for _, tc := range cases {
			got, err := resolveBastionKnownHostsFiles(tc.raw)
			if err != nil {
				t.Fatalf("resolveBastionKnownHostsFiles(%q) unexpected error: %v", tc.raw, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("resolveBastionKnownHostsFiles(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("unquoted-multi-token-non-default-fails-closed", func(t *testing.T) {
		for _, raw := range []string{"/tmp/cache /trust", "/tmp/kh1 /tmp/kh2", "~/.ssh/kh1 ~/.ssh/kh2", "/tmp/a b", "./a b", "~/my dir/kh"} {
			if got, err := resolveBastionKnownHostsFiles(raw); err == nil {
				t.Fatalf("resolveBastionKnownHostsFiles(%q) expected ambiguity error, got %#v", raw, got)
			}
		}
	})
}

func TestBastionDeduplicateEquivalentUserKnownHostsPaths(t *testing.T) {
	shPath := findPOSIXShell(t)
	oldKey := testGenerateSigner(t).PublicKey()
	newKey := testGenerateSigner(t).PublicKey()
	oldLine := knownhosts.Line([]string{"10.0.0.98"}, oldKey)
	newLine := knownhosts.Line([]string{"10.0.0.98"}, newKey)

	runBastionExecInFakeHome := func(t *testing.T, fakeHome string, sshGOut string) *poolLink {
		t.Helper()
		env := []string{"HOME=" + toPOSIXShellPath(fakeHome)}
		return startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
			if strings.HasPrefix(cmd, "ssh -G ") {
				return sshGOut, "", 0
			}
			out, errOut, code := runShellScript(shPath, cmd, stdin, env)
			return out, errOut, uint32(code)
		})
	}

	t.Run("normalized-dot-segment-dedup-preserves-new-key", func(t *testing.T) {
		fakeHome := t.TempDir()
		sshDir := filepath.Join(fakeHome, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		khPath := filepath.Join(sshDir, "kh")
		if err := os.WriteFile(khPath, []byte(oldLine+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := runBastionExecInFakeHome(t, fakeHome, "hostname 10.0.0.98\nport 22\nuser ops\nuserknownhostsfile \"~/.ssh/kh\" \"~/.ssh/./kh\"\n")
		resolved := resolveBastionTarget(context.Background(), link, "10.0.0.98", 0, false, "")
		if resolved.knownHostsErr != nil {
			t.Fatalf("unexpected knownHostsErr: %v", resolved.knownHostsErr)
		}
		if !slices.Equal(resolved.knownHostsFiles, []string{"~/.ssh/kh"}) {
			t.Fatalf("expected deduplicated knownHostsFiles=[~/.ssh/kh], got %v", resolved.knownHostsFiles)
		}
		if err := replaceBastionKnownHost(context.Background(), link, resolved, newKey); err != nil {
			t.Fatalf("replaceBastionKnownHost failed: %v", err)
		}
		got, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), newLine) || strings.Contains(string(got), oldLine) {
			t.Fatalf("expected new key to survive intact in ~/.ssh/kh, got %q", string(got))
		}
	})

	t.Run("same-inode-alias-and-symlink-preserved-by-ef-guard", func(t *testing.T) {
		fakeHome := t.TempDir()
		sshDir := filepath.Join(fakeHome, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		khPath := filepath.Join(sshDir, "kh")
		if err := os.WriteFile(khPath, []byte(oldLine+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		absKH := toPOSIXShellPath(khPath)
		files := []string{"~/.ssh/kh", absKH}
		symlinkPath := filepath.Join(sshDir, "kh_link")
		if err := os.Symlink(khPath, symlinkPath); err == nil {
			files = append(files, "~/.ssh/kh_link")
		}

		link := runBastionExecInFakeHome(t, fakeHome, "")
		target := resolvedHopTarget{
			sshTarget:       "10.0.0.98",
			hostname:        "10.0.0.98",
			port:            22,
			knownHostsFile:  files[0],
			knownHostsFiles: files,
		}
		if err := replaceBastionKnownHost(context.Background(), link, target, newKey); err != nil {
			t.Fatalf("replaceBastionKnownHost with same-file alias failed: %v", err)
		}
		got, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), newLine) || strings.Contains(string(got), oldLine) {
			t.Fatalf("expected new key to survive intact when secondary path aliases primary file, got %q", string(got))
		}

		// Directly exercise the writeScript -ef guard as belt-and-suspenders.
		sum := sha256.Sum256(got)
		secTarget := resolvedHopTarget{knownHostsFile: absKH}
		guardScript := buildBastionReplaceKnownHostScriptForTargetWithPrimary(secTarget, "~/.ssh/kh", hex.EncodeToString(sum[:]))
		_, stderr, code := runShellScript(shPath, guardScript, "", []string{"HOME=" + toPOSIXShellPath(fakeHome)})
		if code != 0 {
			t.Fatalf("expected secondary writeScript -ef guard to exit 0, got code=%d stderr=%q", code, stderr)
		}
		afterGuard, err := os.ReadFile(khPath)
		if err != nil || string(afterGuard) != string(got) {
			t.Fatalf("expected -ef guard in writeScript to leave primary file untouched, got=%q want=%q err=%v", string(afterGuard), string(got), err)
		}
	})
}

func TestBastionHostKeyAlgorithmsKeySelection(t *testing.T) {
	ed25519Key := testGenerateSigner(t).PublicKey()
	ecdsaKey := testGenerateECDSASigner(t).PublicKey()
	ed25519Line := knownhosts.Line([]string{"10.0.0.95"}, ed25519Key)
	ecdsaLine := knownhosts.Line([]string{"10.0.0.95"}, ecdsaKey)

	// Unit check: selectPreferredBastionKey respects allowedAlgos ordering and fails closed.
	got, err := selectPreferredBastionKey([]ssh.PublicKey{ed25519Key, ecdsaKey}, []string{ssh.KeyAlgoECDSA256})
	if err != nil || got.Type() != ssh.KeyAlgoECDSA256 {
		t.Fatalf("expected ECDSA when allowedAlgos=[ecdsa-sha2-nistp256], got key=%v err=%v", got, err)
	}
	got, err = selectPreferredBastionKey([]ssh.PublicKey{ed25519Key, ecdsaKey}, nil)
	if err != nil || got.Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("expected first key (ED25519) when allowedAlgos empty, got key=%v err=%v", got, err)
	}
	if _, err := selectPreferredBastionKey([]ssh.PublicKey{ed25519Key, ecdsaKey}, []string{ssh.KeyAlgoRSA}); err == nil {
		t.Fatal("expected error when no scanned key matches allowedAlgos")
	}

	var mu sync.Mutex
	var appendedScript string
	link := startMockBastionExecServer(t, func(cmd, stdin string) (string, string, uint32) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "ssh -G "):
			return "hostname 10.0.0.95\nport 22\nuser ops\nhostkeyalgorithms ecdsa-sha2-nistp256\n", "", 0
		case strings.HasPrefix(cmd, "ssh-keyscan "):
			return ed25519Line + "\n" + ecdsaLine + "\n", "", 0
		case strings.Contains(cmd, "ssh-keygen -F "):
			return "", "", 0
		case cmd == "sh -s":
			appendedScript = stdin
			return "", "", 0
		}
		return "", "", 0
	})

	resolved := resolveBastionTarget(context.Background(), link, "10.0.0.95", 0, false, "")
	if !slices.Equal(resolved.hostKeyAlgos, []string{"ecdsa-sha2-nistp256"}) {
		t.Fatalf("expected resolved.hostKeyAlgos=[ecdsa-sha2-nistp256], got %v", resolved.hostKeyAlgos)
	}
	accepted, err := ensureBastionKnownHostFromKeyscan(context.Background(), newBastionKnownHostsSync(), link, "jump", "node95", resolved, nil)
	if err != nil || !accepted {
		t.Fatalf("ensureBastionKnownHostFromKeyscan failed: accepted=%v err=%v", accepted, err)
	}
	mu.Lock()
	if !strings.Contains(appendedScript, "ecdsa-sha2-nistp256") || strings.Contains(appendedScript, "ssh-ed25519") {
		mu.Unlock()
		t.Fatalf("expected ECDSA key (matching HostKeyAlgorithms) to be appended, got script:\n%s", appendedScript)
	}
	mu.Unlock()

	t.Run("unmatched-host-key-algorithms-fails-closed-without-writing", func(t *testing.T) {
		var failMu sync.Mutex
		writeCount := 0
		failLink := startMockBastionExecServer(t, func(cmd, _ string) (string, string, uint32) {
			failMu.Lock()
			defer failMu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return "hostname 10.0.0.95\nport 22\nuser ops\nhostkeyalgorithms ssh-rsa\n", "", 0
			case strings.HasPrefix(cmd, "ssh-keyscan "):
				return ed25519Line + "\n" + ecdsaLine + "\n", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				return "", "", 0
			case cmd == "sh -s" || strings.HasPrefix(cmd, "sh -c "):
				writeCount++
				return "", "", 0
			}
			return "", "", 0
		})
		failResolved := resolveBastionTarget(context.Background(), failLink, "10.0.0.95", 0, false, "")
		accepted, err := ensureBastionKnownHostFromKeyscan(context.Background(), newBastionKnownHostsSync(), failLink, "jump", "node95", failResolved, nil)
		if err == nil || accepted {
			t.Fatalf("expected fail-closed error when no scanned key matches HostKeyAlgorithms=ssh-rsa, got accepted=%v err=%v", accepted, err)
		}
		failMu.Lock()
		defer failMu.Unlock()
		if writeCount != 0 {
			t.Fatalf("expected zero writes to known_hosts when HostKeyAlgorithms unmatched, got %d", writeCount)
		}
	})
}

func startMultiKeyTestSSH(t *testing.T, wantUser, wantPassword string, hostSigners ...ssh.Signer) (host string, port int) {
	t.Helper()
	var mu sync.Mutex
	authorized := map[string]bool{}
	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == wantUser && string(pass) == wantPassword {
				return nil, nil
			}
			return nil, io.EOF
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			mu.Lock()
			ok := c.User() == wantUser && authorized[string(key.Marshal())]
			mu.Unlock()
			if ok {
				return nil, nil
			}
			return nil, io.EOF
		},
	}
	for _, s := range hostSigners {
		srvCfg.AddHostKey(s)
	}
	ln := loopbackListener(t)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, chReqs <-chan *ssh.Request) {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								_ = req.Reply(false, nil)
								continue
							}
							var payload struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
								_ = req.Reply(false, nil)
								continue
							}
							_ = req.Reply(true, nil)
							if payload.Command == "sh -s" {
								stdinBytes, _ := io.ReadAll(ch)
								for _, line := range strings.Split(string(stdinBytes), "\n") {
									if strings.HasPrefix(line, "k='") && strings.HasSuffix(line, "'") {
										pubLine := strings.TrimSuffix(strings.TrimPrefix(line, "k='"), "'")
										if pk, _, _, _, parseErr := ssh.ParseAuthorizedKey([]byte(pubLine)); parseErr == nil {
											mu.Lock()
											authorized[string(pk.Marshal())] = true
											mu.Unlock()
										}
									}
								}
								_, _ = io.WriteString(ch, "added\n")
							}
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}(ch, chReqs)
				}
			}(conn)
		}
	}()
	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatal(err)
	}
	return h, p
}

func startMockBastionTunnelServer(t *testing.T, handler func(cmd, stdin string) (stdout, stderr string, code uint32)) *poolLink {
	t.Helper()
	hostSigner := testGenerateSigner(t)
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)
	ln := loopbackListener(t)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					switch ch.ChannelType() {
					case "session":
						go func(nc ssh.NewChannel) {
							channel, creqs, err := nc.Accept()
							if err != nil {
								return
							}
							defer channel.Close()
							for req := range creqs {
								if req.Type != "exec" {
									if req.WantReply {
										_ = req.Reply(false, nil)
									}
									continue
								}
								var p struct{ Command string }
								_ = ssh.Unmarshal(req.Payload, &p)
								_ = req.Reply(true, nil)
								var stdinStr string
								if p.Command == "sh -s" || strings.HasPrefix(p.Command, "sh -c ") || strings.HasPrefix(p.Command, "python3 -c ") {
									b, _ := io.ReadAll(channel)
									stdinStr = string(b)
								}
								stdout, stderr, code := handler(p.Command, stdinStr)
								if stdout != "" {
									_, _ = io.WriteString(channel, stdout)
								}
								if stderr != "" {
									_, _ = io.WriteString(channel.Stderr(), stderr)
								}
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
								return
							}
						}(ch)
					case "direct-tcpip":
						go func(nc ssh.NewChannel) {
							var p struct {
								DestAddr string
								DestPort uint32
								OrigAddr string
								OrigPort uint32
							}
							if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
								_ = nc.Reject(ssh.ConnectionFailed, err.Error())
								return
							}
							targetConn, err := net.DialTimeout("tcp", net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort))), 2*time.Second)
							if err != nil {
								_ = nc.Reject(ssh.ConnectionFailed, err.Error())
								return
							}
							channel, creqs, err := nc.Accept()
							if err != nil {
								_ = targetConn.Close()
								return
							}
							go ssh.DiscardRequests(creqs)
							go func() {
								_, _ = io.Copy(targetConn, channel)
								_ = targetConn.Close()
							}()
							go func() {
								_, _ = io.Copy(channel, targetConn)
								_ = channel.Close()
							}()
						}(ch)
					default:
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
					}
				}
			}(c)
		}
	}()

	raw, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, ln.Addr().String(), &ssh.ClientConfig{
		User:            "bastion",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { client.Close() })
	return &poolLink{client: client, raw: raw, closed: make(chan struct{})}
}

func TestMultiKeyGoSSHTunnelNoFalseMismatch(t *testing.T) {
	ecdsaSigner := testGenerateECDSASigner(t)
	ed25519Signer := testGenerateSigner(t)
	host, port := startMultiKeyTestSSH(t, "ops", "secret", ecdsaSigner, ed25519Signer)
	endpoint := net.JoinHostPort(host, strconv.Itoa(port))

	// Control check: default golang.org/x/crypto/ssh prefers ECDSA over ED25519
	// on this multi-key server, which is the exact false-mismatch trigger.
	var defaultNegotiated string
	rawCtrl, err := net.DialTimeout("tcp", endpoint, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctrlConn, ctrlChans, ctrlReqs, err := ssh.NewClientConn(rawCtrl, endpoint, &ssh.ClientConfig{
		User: "ops",
		Auth: oneShotPasswordAuth("secret"),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			defaultNegotiated = key.Type()
			return nil
		},
	})
	if err != nil {
		_ = rawCtrl.Close()
		t.Fatalf("control handshake failed: %v", err)
	}
	_ = ssh.NewClient(ctrlConn, ctrlChans, ctrlReqs).Close()
	if defaultNegotiated != ssh.KeyAlgoECDSA256 {
		t.Fatalf("expected Go default handshake to negotiate ECDSA on multi-key server, got %s", defaultNegotiated)
	}

	t.Run("local-direct-prefers-trusted-ed25519-zero-prompts", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		if err := os.WriteFile(khPath, []byte(knownhosts.Line([]string{knownhosts.Normalize(endpoint)}, ed25519Signer.PublicKey())+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		localSigner := testGenerateSigner(t)
		localPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(localSigner.PublicKey())))
		var confirmCalls atomic.Int32
		khPool := newLocalKnownHostsPool(func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		})
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{
				"multi": {Address: host, Port: uint16(port), User: "ops", KnownHosts: khPath},
			}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeLocalDirect,
				DefaultPort: 22,
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "multi", Host: host, Port: port, User: "ops"},
			localSigner, localPubLine, khPool,
			"", nil, "", nil, nil,
		)
		if !res.OK {
			t.Fatalf("expected local direct provisioning on multi-key server to succeed without false mismatch, got %+v", res)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 host-key confirm prompts, got %d", confirmCalls.Load())
		}
	})

	t.Run("bastion-tunnel-prefers-trusted-ed25519-zero-prompts-and-no-pty", func(t *testing.T) {
		trustedLine := knownhosts.Line([]string{bastionKnownHostSpec(host, port)}, ed25519Signer.PublicKey())
		bastionPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))
		var mu sync.Mutex
		verifyCalls := 0
		ptyCalls := 0

		link := startMockBastionTunnelServer(t, func(cmd, stdin string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return fmt.Sprintf("hostname %s\nport %d\nuser ops\n", host, port), "", 0
			case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
				verifyCalls++
				if verifyCalls == 1 {
					return "", "Permission denied (publickey).\n", 255
				}
				return "", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				return trustedLine + "\n", "", 0
			case strings.HasPrefix(cmd, "python3 -c "):
				ptyCalls++
				return "__ADDED__\n", "", 0
			}
			return "", "", 0
		})

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		}
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeBastionHop,
				DefaultPort: 22,
				Bastion:     "jump",
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "multi-hop", Host: host, Port: port, User: "ops"},
			nil, "", nil,
			"jump", link, bastionPubLine, newBastionKnownHostsSync(), confirm,
		)
		if !res.OK {
			t.Fatalf("expected bastion tunnel provisioning on multi-key server to succeed without false mismatch, got %+v", res)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 host-key confirm prompts, got %d", confirmCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if ptyCalls != 0 {
			t.Fatalf("expected pure-Go tunnel to succeed without PTY fallback, got ptyCalls=%d", ptyCalls)
		}
	})
}

func TestLocalDirectSSHHostCertificateSupport(t *testing.T) {
	if algos, err := prioritizeHostKeyAlgos(nil, nil); err != nil || algos != nil {
		t.Fatalf("expected prioritizeHostKeyAlgos(nil, nil) == (nil, nil) to preserve Go defaults, got %v err=%v", algos, err)
	}
	if algos, err := prioritizeHostKeyAlgos([]string{ssh.KeyAlgoED25519}, nil); err != nil || !slices.Contains(algos, ssh.CertAlgoED25519v01) {
		t.Fatalf("expected prioritizeHostKeyAlgos with plain trusted key to keep CertAlgo* enabled, got %v err=%v", algos, err)
	}

	caSigner := testGenerateSigner(t)
	hostSigner := testGenerateSigner(t)
	cert := &ssh.Certificate{
		Key:             hostSigner.PublicKey(),
		Serial:          1,
		CertType:        ssh.HostCert,
		KeyId:           "test-host-cert",
		ValidPrincipals: []string{"127.0.0.1"},
		ValidAfter:      0,
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, caSigner); err != nil {
		t.Fatalf("SignCert failed: %v", err)
	}
	certSigner, err := ssh.NewCertSigner(cert, hostSigner)
	if err != nil {
		t.Fatalf("NewCertSigner failed: %v", err)
	}

	host, port := startMultiKeyTestSSH(t, "ops", "secret", certSigner)
	endpoint := net.JoinHostPort(host, strconv.Itoa(port))

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	caLine := "@cert-authority " + knownhosts.Normalize(endpoint) + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey()))) + "\n"
	if err := os.WriteFile(khPath, []byte(caLine), 0o600); err != nil {
		t.Fatal(err)
	}

	localSigner := testGenerateSigner(t)
	localPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(localSigner.PublicKey())))
	var confirmCalls atomic.Int32
	khPool := newLocalKnownHostsPool(func(_ context.Context, _ desktop.HostKeyMismatch) bool {
		confirmCalls.Add(1)
		return false
	})
	if types := khPool.forPath(khPath).knownKeyTypes(endpoint); !slices.Contains(types, knownHostCertAuthorityMarker) {
		t.Fatalf("expected knownKeyTypes to detect @cert-authority, got %v", types)
	}

	b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
	res := b.provisionOneTarget(
		context.Background(),
		&config{Nodes: map[string]node{
			"cert-host": {Address: host, Port: uint16(port), User: "ops", KnownHosts: khPath},
		}},
		nil,
		desktop.SSHKeySetupRequest{
			Mode:        sshModeLocalDirect,
			DefaultPort: 22,
			Password:    "secret",
		},
		desktop.SSHKeyTarget{Alias: "cert-host", Host: host, Port: port, User: "ops"},
		localSigner, localPubLine, khPool,
		"", nil, "", nil, nil,
	)
	if !res.OK {
		t.Fatalf("expected local direct provisioning against host-cert-only SSH server to succeed, got %+v", res)
	}
	if confirmCalls.Load() != 0 {
		t.Fatalf("expected 0 host-key confirm prompts for valid @cert-authority host cert, got %d", confirmCalls.Load())
	}
}

func TestBastionHostKeyAlgorithmsFailClosed(t *testing.T) {
	if algos, err := prioritizeHostKeyAlgos(nil, []string{"ssh-dss"}); err == nil || len(algos) != 0 {
		t.Fatalf("expected prioritizeHostKeyAlgos to fail closed on unsupported configured algos, got algos=%v err=%v", algos, err)
	}
	if algos, err := prioritizeHostKeyAlgos([]string{ssh.KeyAlgoED25519}, []string{"ssh-dss"}); err == nil || len(algos) != 0 {
		t.Fatalf("expected prioritizeHostKeyAlgos to fail closed even when trustedKeyTypes is non-empty, got algos=%v err=%v", algos, err)
	}
	if algos, err := prioritizeHostKeyAlgos([]string{ssh.KeyAlgoED25519}, []string{"ssh-dss", ssh.KeyAlgoED25519}); err != nil || !slices.Equal(algos, []string{ssh.KeyAlgoED25519}) {
		t.Fatalf("expected intersection [ssh-ed25519], got algos=%v err=%v", algos, err)
	}

	ed25519Signer := testGenerateSigner(t)
	host, port := startMultiKeyTestSSH(t, "ops", "secret", ed25519Signer)
	bastionPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))

	var mu sync.Mutex
	ptyCalls := 0
	writeCalls := 0
	link := startMockBastionTunnelServer(t, func(cmd, _ string) (string, string, uint32) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "ssh -G "):
			return fmt.Sprintf("hostname %s\nport %d\nuser ops\nhostkeyalgorithms ssh-dss\n", host, port), "", 0
		case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
			return "", "Permission denied (publickey).\n", 255
		case strings.Contains(cmd, "ssh-keygen -F "):
			return "", "", 0
		case strings.HasPrefix(cmd, "python3 -c "):
			ptyCalls++
			return "__ADDED__\n", "", 0
		case cmd == "sh -s" || strings.HasPrefix(cmd, "sh -c "):
			writeCalls++
			return "", "", 0
		}
		return "", "", 0
	})

	var confirmCalls atomic.Int32
	confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
		confirmCalls.Add(1)
		return true
	}
	b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
	res := b.provisionOneTarget(
		context.Background(),
		&config{Nodes: map[string]node{}},
		nil,
		desktop.SSHKeySetupRequest{
			Mode:        sshModeBastionHop,
			DefaultPort: 22,
			Bastion:     "jump",
			Password:    "secret",
		},
		desktop.SSHKeyTarget{Alias: "dss-only", Host: host, Port: port, User: "ops"},
		nil, "", nil,
		"jump", link, bastionPubLine, newBastionKnownHostsSync(), confirm,
	)
	if res.OK {
		t.Fatalf("expected bastion provisioning to fail closed when HostKeyAlgorithms has no Go intersection, got %+v", res)
	}
	if !strings.Contains(res.Error, "HostKeyAlgorithms") {
		t.Fatalf("expected error to mention HostKeyAlgorithms, got %q", res.Error)
	}
	if confirmCalls.Load() != 0 {
		t.Fatalf("expected 0 host-key confirm prompts, got %d", confirmCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if ptyCalls != 0 || writeCalls != 0 {
		t.Fatalf("expected 0 PTY calls and 0 known_hosts writes on HostKeyAlgorithms fail-closed, got pty=%d writes=%d", ptyCalls, writeCalls)
	}
}

func TestBastionTunnelHostCertificateVerification(t *testing.T) {
	caSigner := testGenerateSigner(t)
	otherCASigner := testGenerateSigner(t)
	hostSigner := testGenerateSigner(t)

	cert := &ssh.Certificate{
		Key:             hostSigner.PublicKey(),
		Serial:          7,
		CertType:        ssh.HostCert,
		KeyId:           "bastion-tunnel-host-cert",
		ValidPrincipals: []string{"127.0.0.1"},
		ValidAfter:      0,
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, caSigner); err != nil {
		t.Fatalf("SignCert failed: %v", err)
	}
	certSigner, err := ssh.NewCertSigner(cert, hostSigner)
	if err != nil {
		t.Fatalf("NewCertSigner failed: %v", err)
	}

	host, port := startMultiKeyTestSSH(t, "ops", "secret", certSigner)
	spec := bastionKnownHostSpec(host, port)
	caLine := "@cert-authority " + spec + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey())))
	otherCALine := "@cert-authority " + spec + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(otherCASigner.PublicKey())))
	revokedCALine := "@revoked " + spec + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey())))
	revokedHostLine := "@revoked " + spec + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())))

	t.Run("valid-cert-authority-succeeds-zero-prompts-and-no-pty", func(t *testing.T) {
		bastionPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))
		var mu sync.Mutex
		verifyCalls := 0
		ptyCalls := 0
		writeCalls := 0

		link := startMockBastionTunnelServer(t, func(cmd, _ string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return fmt.Sprintf("hostname %s\nport %d\nuser ops\n", host, port), "", 0
			case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
				verifyCalls++
				if verifyCalls == 1 {
					return "", "Permission denied (publickey).\n", 255
				}
				return "", "", 0
			case strings.Contains(cmd, "ssh-keygen -F "):
				return caLine + "\n", "", 0
			case strings.HasPrefix(cmd, "python3 -c "):
				ptyCalls++
				return "__ADDED__\n", "", 0
			case cmd == "sh -s" || strings.HasPrefix(cmd, "sh -c "):
				writeCalls++
				return "", "", 0
			}
			return "", "", 0
		})

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return false
		}
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeBastionHop,
				DefaultPort: 22,
				Bastion:     "jump",
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "cert-hop", Host: host, Port: port, User: "ops"},
			nil, "", nil,
			"jump", link, bastionPubLine, newBastionKnownHostsSync(), confirm,
		)
		if !res.OK {
			t.Fatalf("expected bastion tunnel with @cert-authority host cert to succeed, got %+v", res)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 host-key confirm prompts, got %d", confirmCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if ptyCalls != 0 {
			t.Fatalf("expected 0 PTY fallback calls, got %d", ptyCalls)
		}
		if writeCalls != 0 {
			t.Fatalf("expected 0 known_hosts writes for trusted @cert-authority cert, got %d", writeCalls)
		}
	})

	t.Run("untrusted-ca-fails-closed-without-tofu-append", func(t *testing.T) {
		var mu sync.Mutex
		writeCalls := 0
		link := startMockBastionExecServer(t, func(cmd, _ string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(cmd, "ssh-keygen -F "):
				return otherCALine + "\n", "", 0
			case cmd == "sh -s" || strings.HasPrefix(cmd, "sh -c "):
				writeCalls++
				return "", "", 0
			}
			return "", "", 0
		})
		target := resolvedHopTarget{sshTarget: host, hostname: host, port: port}
		var confirmCalls atomic.Int32
		cb := newBastionKnownHostsSync().callback(context.Background(), link, "jump", "cert-hop", target, func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return true
		}, nil)
		if err := cb(net.JoinHostPort(host, strconv.Itoa(port)), nil, cert); err == nil {
			t.Fatal("expected host cert signed by untrusted CA to be rejected")
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 confirm prompts on untrusted cert, got %d", confirmCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if writeCalls != 0 {
			t.Fatalf("expected 0 TOFU writes on untrusted cert, got %d", writeCalls)
		}
	})

	t.Run("revoked-ca-or-host-key-is-rejected", func(t *testing.T) {
		link := startMockBastionExecServer(t, func(cmd, _ string) (string, string, uint32) {
			if strings.Contains(cmd, "ssh-keygen -F ") {
				return caLine + "\n" + revokedCALine + "\n" + revokedHostLine + "\n", "", 0
			}
			return "", "", 0
		})
		target := resolvedHopTarget{sshTarget: host, hostname: host, port: port}
		if matched, _, err := checkBastionKnownHost(context.Background(), link, target, cert); err == nil || matched {
			t.Fatalf("expected revoked CA host cert to be rejected, got matched=%v err=%v", matched, err)
		}
		if matched, _, err := checkBastionKnownHost(context.Background(), link, target, hostSigner.PublicKey()); err == nil || matched {
			t.Fatalf("expected revoked plain host key to be rejected, got matched=%v err=%v", matched, err)
		}
	})

	t.Run("alias-only-cert-principal-and-ca-rejected-when-hostname-differs", func(t *testing.T) {
		aliasOnlyCert := &ssh.Certificate{
			Key:             hostSigner.PublicKey(),
			Serial:          8,
			CertType:        ssh.HostCert,
			KeyId:           "alias-only-cert",
			ValidPrincipals: []string{"alias-only-node"},
			ValidAfter:      0,
			ValidBefore:     ssh.CertTimeInfinity,
		}
		if err := aliasOnlyCert.SignCert(rand.Reader, caSigner); err != nil {
			t.Fatalf("SignCert failed: %v", err)
		}
		aliasSpec := bastionKnownHostSpec("alias-only-node", port)
		aliasCALine := "@cert-authority " + aliasSpec + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey())))
		link := startMockBastionExecServer(t, func(cmd, _ string) (string, string, uint32) {
			if strings.Contains(cmd, "ssh-keygen -F ") {
				return aliasCALine + "\n", "", 0
			}
			return "", "", 0
		})
		target := resolvedHopTarget{sshTarget: "alias-only-node", hostname: host, port: port}
		// Must not match @cert-authority or certificate principal using sshTarget alias
		// when HostKeyAlias is unset (OpenSSH matches resolved HostName only).
		if types := bastionKnownHostKeyTypes(context.Background(), link, target); slices.Contains(types, knownHostCertAuthorityMarker) {
			t.Fatalf("expected bastionKnownHostKeyTypes not to prioritize cert from alias-only CA, got %v", types)
		}
		if matched, _, err := checkBastionKnownHost(context.Background(), link, target, aliasOnlyCert); err == nil || matched {
			t.Fatalf("expected alias-only host cert to be rejected when HostName differs and HostKeyAlias unset, got matched=%v err=%v", matched, err)
		}
	})

	t.Run("casignaturealgorithms-enforced-on-host-cert", func(t *testing.T) {
		bastionPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))
		var mu sync.Mutex
		ptyCalls := 0
		writeCalls := 0

		// Disallow ssh-ed25519 in CASignatureAlgorithms (cert is signed by an Ed25519 CA).
		link := startMockBastionTunnelServer(t, func(cmd, _ string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return fmt.Sprintf("hostname %s\nport %d\nuser ops\ncasignaturealgorithms ecdsa-sha2-nistp256\n", host, port), "", 0
			case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
				return "", "Permission denied (publickey).\n", 255
			case strings.Contains(cmd, "ssh-keygen -F "):
				return caLine + "\n", "", 0
			case strings.HasPrefix(cmd, "python3 -c "):
				ptyCalls++
				return "__ADDED__\n", "", 0
			case cmd == "sh -s" || strings.HasPrefix(cmd, "sh -c "):
				writeCalls++
				return "", "", 0
			}
			return "", "", 0
		})

		resolved := resolveBastionTarget(context.Background(), link, host, port, true, "ops")
		if !slices.Equal(resolved.caSigAlgos, []string{"ecdsa-sha2-nistp256"}) {
			t.Fatalf("expected caSigAlgos=[ecdsa-sha2-nistp256], got %v", resolved.caSigAlgos)
		}
		if types := bastionKnownHostKeyTypes(context.Background(), link, resolved); slices.Contains(types, knownHostCertAuthorityMarker) {
			t.Fatalf("expected disallowed Ed25519 CA not to prioritize cert auth in bastionKnownHostKeyTypes, got %v", types)
		}

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return true
		}
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeBastionHop,
				DefaultPort: 22,
				Bastion:     "jump",
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "cert-ca-sig-reject", Host: host, Port: port, User: "ops"},
			nil, "", nil,
			"jump", link, bastionPubLine, newBastionKnownHostsSync(), confirm,
		)
		if res.OK {
			t.Fatalf("expected host cert to fail closed when CA signature algorithm is disallowed by CASignatureAlgorithms, got %+v", res)
		}
		if !strings.Contains(res.Error, "CASignatureAlgorithms") {
			t.Fatalf("expected error to mention CASignatureAlgorithms, got %q", res.Error)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 confirm prompts when CA signature algorithm is disallowed, got %d", confirmCalls.Load())
		}
		mu.Lock()
		gotPTY, gotWrites := ptyCalls, writeCalls
		mu.Unlock()
		if gotPTY != 0 || gotWrites != 0 {
			t.Fatalf("expected 0 PTY calls and 0 writes on CASignatureAlgorithms rejection, got pty=%d writes=%d", gotPTY, gotWrites)
		}

		// Control check: when CASignatureAlgorithms allows ssh-ed25519, the exact same cert succeeds.
		allowedTarget := resolved
		allowedTarget.caSigAlgos = []string{"ecdsa-sha2-nistp256", "ssh-ed25519"}
		if matched, _, err := checkBastionKnownHost(context.Background(), link, allowedTarget, cert); err != nil || !matched {
			t.Fatalf("expected host cert to match when ssh-ed25519 is in CASignatureAlgorithms, got matched=%v err=%v", matched, err)
		}
	})

	t.Run("empty-casignaturealgorithms-rejects-all-host-certs", func(t *testing.T) {
		bastionPubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testGenerateSigner(t).PublicKey())))
		var mu sync.Mutex
		ptyCalls := 0
		writeCalls := 0

		// OpenSSH emits `casignaturealgorithms ` (empty value) for `CASignatureAlgorithms=-*`.
		link := startMockBastionTunnelServer(t, func(cmd, _ string) (string, string, uint32) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, "ssh -G "):
				return fmt.Sprintf("hostname %s\nport %d\nuser ops\ncasignaturealgorithms \n", host, port), "", 0
			case strings.HasPrefix(cmd, "ssh -o BatchMode=yes "):
				return "", "Permission denied (publickey).\n", 255
			case strings.Contains(cmd, "ssh-keygen -F "):
				return caLine + "\n", "", 0
			case strings.HasPrefix(cmd, "python3 -c "):
				ptyCalls++
				return "__ADDED__\n", "", 0
			case cmd == "sh -s" || strings.HasPrefix(cmd, "sh -c "):
				writeCalls++
				return "", "", 0
			}
			return "", "", 0
		})

		resolved := resolveBastionTarget(context.Background(), link, host, port, true, "ops")
		if !resolved.caSigAlgosSet || len(resolved.caSigAlgos) != 0 {
			t.Fatalf("expected caSigAlgosSet=true and empty caSigAlgos, got set=%v algos=%v", resolved.caSigAlgosSet, resolved.caSigAlgos)
		}
		if types := bastionKnownHostKeyTypes(context.Background(), link, resolved); slices.Contains(types, knownHostCertAuthorityMarker) {
			t.Fatalf("expected empty CASignatureAlgorithms not to prioritize cert auth, got %v", types)
		}

		var confirmCalls atomic.Int32
		confirm := func(_ context.Context, _ desktop.HostKeyMismatch) bool {
			confirmCalls.Add(1)
			return true
		}
		b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "", 10*time.Second, true, false)
		res := b.provisionOneTarget(
			context.Background(),
			&config{Nodes: map[string]node{}},
			nil,
			desktop.SSHKeySetupRequest{
				Mode:        sshModeBastionHop,
				DefaultPort: 22,
				Bastion:     "jump",
				Password:    "secret",
			},
			desktop.SSHKeyTarget{Alias: "cert-ca-sig-empty", Host: host, Port: port, User: "ops"},
			nil, "", nil,
			"jump", link, bastionPubLine, newBastionKnownHostsSync(), confirm,
		)
		if res.OK {
			t.Fatalf("expected empty CASignatureAlgorithms to reject all host certs, got %+v", res)
		}
		if !strings.Contains(res.Error, "CASignatureAlgorithms") {
			t.Fatalf("expected error to mention CASignatureAlgorithms, got %q", res.Error)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("expected 0 confirm prompts on empty CASignatureAlgorithms rejection, got %d", confirmCalls.Load())
		}
		mu.Lock()
		gotPTY, gotWrites := ptyCalls, writeCalls
		mu.Unlock()
		if gotPTY != 0 || gotWrites != 0 {
			t.Fatalf("expected 0 PTY calls and 0 writes on empty CASignatureAlgorithms rejection, got pty=%d writes=%d", gotPTY, gotWrites)
		}
	})
}
