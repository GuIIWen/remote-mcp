//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

type testSSHAgent struct {
	sock        string
	keyring     agent.Agent
	totalConns  atomic.Int32
	activeConns atomic.Int32
}

func startTestSSHAgent(t *testing.T, keys ...agent.AddedKey) *testSSHAgent {
	t.Helper()
	kr := agent.NewKeyring()
	for _, k := range keys {
		if err := kr.Add(k); err != nil {
			t.Fatalf("keyring.Add: %v", err)
		}
	}
	// Keep Unix socket path short (< 104 bytes) regardless of test name length.
	dir, err := os.MkdirTemp("", "rmcp-ag-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	ta := &testSSHAgent{sock: sock, keyring: kr}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			ta.totalConns.Add(1)
			ta.activeConns.Add(1)
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer ta.activeConns.Add(-1)
				defer c.Close()
				_ = agent.ServeAgent(kr, c)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ta
}

func waitZeroActiveAgentConns(t *testing.T, ta *testSSHAgent) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for ta.activeConns.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := ta.activeConns.Load(); got != 0 {
		t.Fatalf("ssh-agent unix socket leaked: activeConns = %d, want 0", got)
	}
}

func generatePassphraseKey(t *testing.T, dir, name, passphrase string, writePub bool) (priv ed25519.PrivateKey, signer ssh.Signer, keyPath string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err = ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "encrypted-test", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "plain-test")
	}
	if err != nil {
		t.Fatal(err)
	}
	keyPath = filepath.Join(dir, name)
	fixtureFile(t, keyPath, pem.EncodeToMemory(block))
	if writePub {
		fixtureFile(t, keyPath+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()))
	}
	return priv, signer, keyPath
}

func signUserCert(t *testing.T, ca ssh.Signer, pub ssh.PublicKey, principal string) *ssh.Certificate {
	t.Helper()
	cert := &ssh.Certificate{
		Key:             pub,
		Serial:          42,
		CertType:        ssh.UserCert,
		KeyId:           "agent-cert",
		ValidPrincipals: []string{principal},
		ValidAfter:      uint64(time.Now().Add(-time.Minute).Unix()),
		ValidBefore:     uint64(time.Now().Add(time.Hour).Unix()),
		Permissions:     ssh.Permissions{Extensions: map[string]string{"permit-pty": ""}},
	}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestSSHAgentAuthenticationUnix(t *testing.T) {
	t.Run("explicit encrypted key uses ssh-agent and closes socket", func(t *testing.T) {
		keyDir := t.TempDir()
		priv, signer, keyFile := generatePassphraseKey(t, keyDir, "id_enc", "top-secret", true)
		ta := startTestSSHAgent(t, agent.AddedKey{PrivateKey: priv})
		t.Setenv("SSH_AUTH_SOCK", ta.sock)

		srv := startAdminSSH(t, "", func(string) testExecution {
			return testExecution{stdout: "agent-key-ok\n", known: true}
		})
		srv.server.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && bytes.Equal(key.Marshal(), signer.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("denied")
		}
		h, p := hostPort(t, srv.listener.Addr().String())
		cfg := &config{
			Nodes: map[string]node{
				"agent-node": {Via: "direct", Access: "full", Address: h, Port: p, User: "fixture", Auth: "key", Key: keyFile, KnownHosts: srv.trust},
			},
		}
		cfg.Hosts.Allowed = []string{"*"}
		pool := newPool(cfg, nil)
		defer pool.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := pool.Run(ctx, "agent-node", "echo ok", "", time.Second, true)
		if err != nil || res.Stdout != "agent-key-ok\n" {
			t.Fatalf("ssh-agent explicit encrypted key failed: res=%+v err=%v", res, err)
		}
		if ta.totalConns.Load() == 0 {
			t.Fatal("expected at least one connection to ssh-agent")
		}
		waitZeroActiveAgentConns(t, ta)
	})

	t.Run("explicit encrypted key with cert wraps agent key via NewCertSigner", func(t *testing.T) {
		keyDir := t.TempDir()
		ca := newSigner(t)
		priv, signer, keyFile := generatePassphraseKey(t, keyDir, "id_cert_enc", "top-secret", false)
		cert := signUserCert(t, ca, signer.PublicKey(), "fixture")
		certFile := keyFile + "-cert.pub"
		fixtureFile(t, certFile, ssh.MarshalAuthorizedKey(cert))

		ta := startTestSSHAgent(t, agent.AddedKey{PrivateKey: priv})
		t.Setenv("SSH_AUTH_SOCK", ta.sock)

		srv := startAdminSSH(t, "", func(string) testExecution {
			return testExecution{stdout: "agent-cert-wrapped\n", known: true}
		})
		checker := &ssh.CertChecker{
			IsUserAuthority: func(auth ssh.PublicKey) bool {
				return bytes.Equal(auth.Marshal(), ca.PublicKey().Marshal())
			},
		}
		srv.server.PublicKeyCallback = checker.Authenticate
		h, p := hostPort(t, srv.listener.Addr().String())
		cfg := &config{
			Nodes: map[string]node{
				"cert-wrap": {Via: "direct", Access: "full", Address: h, Port: p, User: "fixture", Auth: "key", Key: keyFile, Cert: certFile, KnownHosts: srv.trust},
			},
		}
		cfg.Hosts.Allowed = []string{"*"}
		pool := newPool(cfg, nil)
		defer pool.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := pool.Run(ctx, "cert-wrap", "echo ok", "", time.Second, true)
		if err != nil || res.Stdout != "agent-cert-wrapped\n" {
			t.Fatalf("ssh-agent encrypted key + cert wrap failed: res=%+v err=%v", res, err)
		}
		waitZeroActiveAgentConns(t, ta)
	})

	t.Run("explicit encrypted key with cert reuses agent cert signer directly", func(t *testing.T) {
		keyDir := t.TempDir()
		ca := newSigner(t)
		priv, signer, keyFile := generatePassphraseKey(t, keyDir, "id_cert_direct", "top-secret", false)
		cert := signUserCert(t, ca, signer.PublicKey(), "fixture")
		certFile := keyFile + "-cert.pub"
		fixtureFile(t, certFile, ssh.MarshalAuthorizedKey(cert))

		ta := startTestSSHAgent(t, agent.AddedKey{PrivateKey: priv, Certificate: cert})
		t.Setenv("SSH_AUTH_SOCK", ta.sock)

		srv := startAdminSSH(t, "", func(string) testExecution {
			return testExecution{stdout: "agent-cert-direct\n", known: true}
		})
		checker := &ssh.CertChecker{
			IsUserAuthority: func(auth ssh.PublicKey) bool {
				return bytes.Equal(auth.Marshal(), ca.PublicKey().Marshal())
			},
		}
		srv.server.PublicKeyCallback = checker.Authenticate
		h, p := hostPort(t, srv.listener.Addr().String())
		cfg := &config{
			Nodes: map[string]node{
				"cert-direct": {Via: "direct", Access: "full", Address: h, Port: p, User: "fixture", Auth: "key", Key: keyFile, Cert: certFile, KnownHosts: srv.trust},
			},
		}
		cfg.Hosts.Allowed = []string{"*"}
		pool := newPool(cfg, nil)
		defer pool.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := pool.Run(ctx, "cert-direct", "echo ok", "", time.Second, true)
		if err != nil || res.Stdout != "agent-cert-direct\n" {
			t.Fatalf("ssh-agent cert signer direct reuse failed: res=%+v err=%v", res, err)
		}
		waitZeroActiveAgentConns(t, ta)
	})

	t.Run("explicit encrypted key missing from agent gives clear error", func(t *testing.T) {
		keyDir := t.TempDir()
		_, _, keyFile := generatePassphraseKey(t, keyDir, "id_missing", "top-secret", true)

		// Case 1: SSH_AUTH_SOCK unset
		t.Setenv("SSH_AUTH_SOCK", "")
		_, cleanup, err := endpointSigners(keyFile, "")
		cleanup()
		if err == nil || !strings.Contains(err.Error(), "ssh-add") || !strings.Contains(err.Error(), "ssh-agent") {
			t.Fatalf("expected clear ssh-add/ssh-agent error when SSH_AUTH_SOCK unset, got %v", err)
		}

		// Case 2: SSH_AUTH_SOCK points to agent without the key loaded
		ta := startTestSSHAgent(t)
		t.Setenv("SSH_AUTH_SOCK", ta.sock)
		_, cleanup, err = endpointSigners(keyFile, "")
		cleanup()
		if err == nil || !strings.Contains(err.Error(), "ssh-add") || !strings.Contains(err.Error(), "ssh-agent") {
			t.Fatalf("expected clear ssh-add/ssh-agent error when key not loaded in agent, got %v", err)
		}
		waitZeroActiveAgentConns(t, ta)
	})

	t.Run("default discovery includes encrypted cert wrap, agent-only keys, and deduplicates", func(t *testing.T) {
		fakeHome := t.TempDir()
		sshDir := filepath.Join(fakeHome, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", fakeHome)

		// Encrypted default id_ed25519 + id_ed25519-cert.pub on disk; private key loaded in agent.
		ca := newSigner(t)
		encPriv, encSigner, encPath := generatePassphraseKey(t, sshDir, "id_ed25519", "secret", true)
		cert := signUserCert(t, ca, encSigner.PublicKey(), "fixture")
		fixtureFile(t, encPath+"-cert.pub", ssh.MarshalAuthorizedKey(cert))

		// Unencrypted id_rsa (ed25519 key in id_ecdsa slot) both on disk and in agent -> must deduplicate.
		dupPriv, dupSigner, _ := generatePassphraseKey(t, sshDir, "id_ecdsa", "", true)

		// Extra key ONLY in ssh-agent (not on disk).
		_, agentOnlyPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		agentOnlySigner, err := ssh.NewSignerFromKey(agentOnlyPriv)
		if err != nil {
			t.Fatal(err)
		}

		ta := startTestSSHAgent(t,
			agent.AddedKey{PrivateKey: encPriv},
			agent.AddedKey{PrivateKey: dupPriv},
			agent.AddedKey{PrivateKey: agentOnlyPriv},
		)
		t.Setenv("SSH_AUTH_SOCK", ta.sock)

		signers, cleanup, err := endpointSigners("", "")
		if err != nil {
			t.Fatalf("endpointSigners default discovery failed: %v", err)
		}
		seen := map[string]int{}
		for _, s := range signers {
			seen[string(s.PublicKey().Marshal())]++
		}
		cleanup()
		waitZeroActiveAgentConns(t, ta)

		if len(signers) != 4 {
			t.Fatalf("expected 4 unique signers (cert, enc raw, dup raw, agent-only), got %d", len(signers))
		}
		for _, want := range [][]byte{
			cert.Marshal(),
			encSigner.PublicKey().Marshal(),
			dupSigner.PublicKey().Marshal(),
			agentOnlySigner.PublicKey().Marshal(),
		} {
			if seen[string(want)] != 1 {
				t.Fatalf("expected signer to appear exactly once, count=%d", seen[string(want)])
			}
		}

		// End-to-end 1: cert auth via default discovery with encrypted disk key + agent.
		certSrv := startAdminSSH(t, "", func(string) testExecution {
			return testExecution{stdout: "default-cert-ok\n", known: true}
		})
		checker := &ssh.CertChecker{
			IsUserAuthority: func(auth ssh.PublicKey) bool {
				return bytes.Equal(auth.Marshal(), ca.PublicKey().Marshal())
			},
		}
		certSrv.server.PublicKeyCallback = checker.Authenticate
		ch, cp := hostPort(t, certSrv.listener.Addr().String())

		// End-to-end 2: agent-only key auth via default discovery.
		agentSrv := startAdminSSH(t, "", func(string) testExecution {
			return testExecution{stdout: "agent-only-ok\n", known: true}
		})
		agentSrv.server.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && bytes.Equal(key.Marshal(), agentOnlySigner.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("denied")
		}
		ah, ap := hostPort(t, agentSrv.listener.Addr().String())

		cfg := &config{
			Nodes: map[string]node{
				"def-cert":  {Via: "direct", Access: "full", Address: ch, Port: cp, User: "fixture", Auth: "key", KnownHosts: certSrv.trust},
				"def-agent": {Via: "direct", Access: "full", Address: ah, Port: ap, User: "fixture", Auth: "key", KnownHosts: agentSrv.trust},
			},
		}
		cfg.Hosts.Allowed = []string{"*"}
		pool := newPool(cfg, nil)
		defer pool.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if res, err := pool.Run(ctx, "def-cert", "echo ok", "", time.Second, true); err != nil || res.Stdout != "default-cert-ok\n" {
			t.Fatalf("default discovery cert auth failed: res=%+v err=%v", res, err)
		}
		if res, err := pool.Run(ctx, "def-agent", "echo ok", "", time.Second, true); err != nil || res.Stdout != "agent-only-ok\n" {
			t.Fatalf("default discovery agent-only auth failed: res=%+v err=%v", res, err)
		}
		waitZeroActiveAgentConns(t, ta)
	})
}

func TestUnixSignalsShutdownAndSIGHUPReload(t *testing.T) {
	if !slices.Contains(shutdownSignals(), os.Interrupt) || !slices.Contains(shutdownSignals(), os.Signal(syscall.SIGTERM)) {
		t.Fatalf("shutdownSignals() = %v, want os.Interrupt and SIGTERM", shutdownSignals())
	}
	if !slices.Contains(reloadSignals(), os.Signal(syscall.SIGHUP)) {
		t.Fatalf("reloadSignals() = %v, want SIGHUP", reloadSignals())
	}

	stubStdinTerminal(t, false)

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	initialTOML := `[daemon]
port = 8765
remote_auth = false

[hosts]
allowed = ["node-a"]

[host.node-a]
via = "direct"
address = "127.0.0.1"
port = 2222
user = "fixture"
auth = "key"
`
	fixtureFile(t, cfgPath, []byte(initialTOML))

	var logMu sync.Mutex
	var logs []string
	urlCh := make(chan string, 1)
	readyCh := make(chan struct{}, 1)
	reloadedCh := make(chan struct{}, 4)

	logf := func(msg string) {
		logMu.Lock()
		logs = append(logs, msg)
		logMu.Unlock()
		if addr, ok := strings.CutPrefix(msg, "Remote MCP Go listening on "); ok {
			select {
			case urlCh <- strings.TrimSpace(addr):
			default:
			}
		}
		if strings.Contains(msg, "已启用 SIGHUP 配置热重载监听") {
			select {
			case readyCh <- struct{}{}:
			default:
			}
		}
		if strings.Contains(msg, "SIGHUP 热重载完成") {
			select {
			case reloadedCh <- struct{}{}:
			default:
			}
		}
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stopSignals()

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, cliOptions{
			configFile: cfgPath,
			listen:     "127.0.0.1:0",
			timeout:    10 * time.Second,
			lazy:       true,
			logf:       logf,
		})
	}()

	var mcpURL string
	select {
	case mcpURL = <-urlCh:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server listener URL")
	}
	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SIGHUP handler registration")
	}

	baseURL := strings.TrimSuffix(mcpURL, "/mcp")
	client := &http.Client{Timeout: 3 * time.Second}

	// Verify /healthz works on live server.
	resp, err := client.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("unexpected /healthz response: status=%d body=%q", resp.StatusCode, string(body))
	}

	// Update config.toml (keep remote_auth = false, add node-b with passwordless auth="password") and send SIGHUP.
	updatedTOML := `[daemon]
port = 8765
remote_auth = false

[hosts]
allowed = ["node-a", "node-b"]

[host.node-a]
via = "direct"
address = "127.0.0.1"
port = 2222
user = "fixture"
auth = "key"

[host.node-b]
via = "direct"
address = "127.0.0.1"
port = 2223
user = "fixture"
auth = "password"
`
	fixtureFile(t, cfgPath, []byte(updatedTOML))
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	select {
	case <-reloadedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SIGHUP hot reload")
	}

	// Verify node-b appears in list_hosts over MCP HTTP and remote_auth stayed enabled.
	callMCP := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		r, err := client.Do(req)
		if err != nil {
			t.Fatalf("MCP %s request failed: %v", tool, err)
		}
		defer r.Body.Close()
		raw, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("MCP %s status=%d body=%s", tool, r.StatusCode, string(raw))
		}
		var rpcResp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &rpcResp); err != nil {
			t.Fatalf("decode MCP response: %v (%s)", err, string(raw))
		}
		if len(rpcResp.Result.Content) == 0 {
			return "", rpcResp.Result.IsError
		}
		return rpcResp.Result.Content[0].Text, rpcResp.Result.IsError
	}

	hostsText, isErr := callMCP("list_hosts", map[string]any{})
	if isErr || !strings.Contains(hostsText, "node-b:") {
		t.Fatalf("expected node-b after SIGHUP reload, got isErr=%v text=%q", isErr, hostsText)
	}
	// authenticate_bastion should complain about no bastion configured (NOT remote_auth disabled!).
	authText, isErr := callMCP("authenticate_bastion", map[string]any{"code": "123456"})
	if !isErr || strings.Contains(authText, "disabled") || !strings.Contains(authText, "no bastion is configured") {
		t.Fatalf("expected remote_auth to stay enabled after SIGHUP, got isErr=%v text=%q", isErr, authText)
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "[host.node-b]") {
		t.Fatalf("expected SIGHUP reload warning for passwordless [host.node-b], got:\n%s", joined)
	}

	// Send SIGTERM and verify graceful shutdown returns nil (exit code 0).
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("expected graceful SIGTERM shutdown with nil error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for graceful SIGTERM shutdown")
	}
}
