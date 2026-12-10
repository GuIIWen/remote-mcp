package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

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
		progressed = append(progressed, r)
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
