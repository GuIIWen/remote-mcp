package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"remote-mcp/go-mvp/desktop"
)

func hostPort(t *testing.T, addr string) (string, uint16) {
	t.Helper()
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return h, uint16(n)
}

func TestAuthCancelInKeyboardInteractiveDoesNotDoublePrompt(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		_, err := challenge("", "", []string{"Password: "}, []bool{false})
		return nil, err
	}
	fixture.server.PasswordCallback = func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
		return nil, errors.New("rejected")
	}

	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Nodes: map[string]node{
			"pw-node": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "password", KnownHosts: fixture.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	var prompts atomic.Int32
	var mu sync.Mutex
	var logs []string
	pool := newPool(cfg, func(_ context.Context, _ string, _ bool) (string, error) {
		prompts.Add(1)
		return "", desktop.ErrPromptCanceled
	}, func(msg string) {
		mu.Lock()
		logs = append(logs, msg)
		mu.Unlock()
	})
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := pool.Run(ctx, "pw-node", "true", "", time.Second, true)
	if !errors.Is(err, errPromptDeferred) {
		t.Fatalf("expected errPromptDeferred, got %v", err)
	}
	if prompts.Load() != 1 {
		t.Fatalf("expected 1 prompt (no double prompt into PasswordCallback), got %d", prompts.Load())
	}

	// Second call while in cooldown must not prompt again.
	_, err = pool.Run(ctx, "pw-node", "true", "", time.Second, true)
	if !errors.Is(err, errPromptDeferred) {
		t.Fatalf("expected cooldown errPromptDeferred, got %v", err)
	}
	if prompts.Load() != 1 {
		t.Fatalf("cooldown failed to suppress prompt, prompts=%d", prompts.Load())
	}

	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "pw-node") || !strings.Contains(joined, "10 分钟") {
		t.Fatalf("expected cooldown log, got %q", joined)
	}
}

func TestAuthInfraErrorDoesNotSetCooldownAndReturnsActualError(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		vals, err := challenge("", "", []string{"Password: "}, []bool{false})
		if err != nil || len(vals) != 1 || vals[0] != "right-pw" {
			return nil, errors.New("denied")
		}
		return nil, nil
	}
	fixture.server.PasswordCallback = func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if string(pw) == "right-pw" {
			return nil, nil
		}
		return nil, errors.New("denied")
	}

	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Nodes: map[string]node{
			"pw-node": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "password", KnownHosts: fixture.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	infraErr := errors.New("authentication requires an interactive terminal")
	var failFirst atomic.Bool
	failFirst.Store(true)
	var prompts atomic.Int32
	pool := newPool(cfg, func(_ context.Context, _ string, _ bool) (string, error) {
		prompts.Add(1)
		if failFirst.Load() {
			return "", infraErr
		}
		return "right-pw", nil
	})
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := pool.Run(ctx, "pw-node", "true", "", time.Second, true)
	if !errors.Is(err, infraErr) {
		t.Fatalf("expected actual infra error, got %v", err)
	}
	if prompts.Load() != 1 {
		t.Fatalf("expected single prompt on infra error, got %d", prompts.Load())
	}

	// Because no cooldown was set on infra error, fixing the prompt succeeds immediately.
	failFirst.Store(false)
	res, err := pool.Run(ctx, "pw-node", "true", "", time.Second, true)
	if err != nil || res.Stdout != "ok\n" {
		t.Fatalf("expected recovery without cooldown, got %#v, %v", res, err)
	}
}

func TestInteractivePasswordToleranceAndConfiguredPasswordImmediateRefusal(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	var serverChecks atomic.Int32
	fixture.server.PasswordCallback = func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		serverChecks.Add(1)
		if string(pw) == "good-pw" {
			return nil, nil
		}
		return nil, errors.New("bad password")
	}

	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Nodes: map[string]node{
			"interactive": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "password", KnownHosts: fixture.trust},
			"configured":  {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "password", Password: "wrong-config-pw", KnownHosts: fixture.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	answers := []string{"typo-1", "typo-2", "typo-3", "good-pw"}
	var idx atomic.Int32
	pool := newPool(cfg, func(_ context.Context, _ string, _ bool) (string, error) {
		i := int(idx.Add(1)) - 1
		if i < len(answers) {
			return answers[i], nil
		}
		return "good-pw", nil
	})
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Configured password rejected once -> immediately refused without re-dialing.
	if _, err := pool.Run(ctx, "configured", "true", "", time.Second, true); err == nil {
		t.Fatal("expected configured wrong password to fail")
	}
	checksAfterFirst := serverChecks.Load()
	if _, err := pool.Run(ctx, "configured", "true", "", time.Second, true); err == nil {
		t.Fatal("expected second configured attempt to stay refused")
	}
	if serverChecks.Load() != checksAfterFirst {
		t.Fatalf("configured bad password was replayed: checks %d -> %d", checksAfterFirst, serverChecks.Load())
	}

	// Interactive typed password allows 3 consecutive failures before recording refusal.
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := pool.Run(ctx, "interactive", "true", "", time.Second, true); err == nil {
			t.Fatalf("attempt %d unexpectedly succeeded", attempt)
		}
	}
	if idx.Load() != 3 {
		t.Fatalf("expected 3 interactive prompts, got %d", idx.Load())
	}
	// 4th attempt should be refused without prompting again.
	if _, err := pool.Run(ctx, "interactive", "true", "", time.Second, true); err == nil {
		t.Fatal("4th attempt should be refused after 3 failures")
	}
	if idx.Load() != 3 {
		t.Fatalf("4th attempt prompted despite refusal, prompts=%d", idx.Load())
	}

	// Clearing auth resets the failure count and allows success.
	pool.clearAuth(nodeAuthKey("interactive"), true)
	res, err := pool.Run(ctx, "interactive", "true", "", time.Second, true)
	if err != nil || res.Stdout != "ok\n" {
		t.Fatalf("expected interactive login after clearAuth, got %#v, %v", res, err)
	}
}

func TestBastionInteractivePasswordPromptsViaPasswordCallback(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.KeyboardInteractiveCallback = nil
	fixture.server.PasswordCallback = func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if string(pw) == "bastion-pw" {
			return nil, nil
		}
		return nil, errors.New("denied")
	}

	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Bastions: map[string]bastionConfig{
			defaultBastionName: {Host: host, Port: port, User: "fixture", Auth: "password", KnownHosts: fixture.trust},
		},
	}
	var seenPrompt string
	pool := newPool(cfg, func(_ context.Context, q string, echo bool) (string, error) {
		if echo {
			return "", errors.New("expected hidden password prompt")
		}
		seenPrompt = q
		return "bastion-pw", nil
	})
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := pool.getBastion(ctx, defaultBastionName); err != nil {
		t.Fatalf("bastion interactive password login failed: %v", err)
	}
	if !strings.Contains(seenPrompt, "password: ") {
		t.Fatalf("expected password prompt, got %q", seenPrompt)
	}
}

func TestTargetKeepAliveAndKeepaliveForDefaults(t *testing.T) {
	// Verify keepaliveFor selection rules.
	noBastion := &config{}
	iv, cnt := noBastion.keepaliveFor(node{Via: "direct"})
	if iv != 15*time.Second || cnt != 8 {
		t.Fatalf("default keepalive = %v/%d, want 15s/8", iv, cnt)
	}
	soleBastion := &config{Bastions: map[string]bastionConfig{
		"only": {KeepaliveInterval: 7, KeepaliveCountMax: 4},
	}}
	iv, cnt = soleBastion.keepaliveFor(node{Via: "direct"})
	if iv != 7*time.Second || cnt != 4 {
		t.Fatalf("sole bastion keepalive = %v/%d, want 7s/4", iv, cnt)
	}

	// Start an SSH server that counts keepalive requests and replies with SSH_MSG_REQUEST_FAILURE (ok=false) first,
	// then drops the connection to verify keepAlive exits cleanly when SendRequest returns err != nil.
	listener := loopbackListener(t)
	hostSigner := newSigner(t)
	keyFile := writePrivateKey(t)
	keyRaw, _ := os.ReadFile(keyFile)
	clientKey, _ := ssh.ParsePrivateKey(keyRaw)
	trust := filepath.Join(t.TempDir(), "known_hosts")
	fixtureFile(t, trust, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, hostSigner.PublicKey())+"\n"))

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && string(key.Marshal()) == string(clientKey.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	keepalives := make(chan struct{}, 8)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sConn, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
		if err != nil {
			return
		}
		defer sConn.Close()
		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.UnknownChannelType, "unused")
			}
		}()
		for r := range reqs {
			if r.Type == "keepalive@openssh.com" {
				// Reply with ok=false (SSH_MSG_REQUEST_FAILURE) — still alive!
				_ = r.Reply(false, nil)
				select {
				case keepalives <- struct{}{}:
				default:
				}
			} else if r.WantReply {
				_ = r.Reply(false, nil)
			}
		}
	}()

	host, port := hostPort(t, listener.Addr().String())
	cfg := &config{
		Bastions: map[string]bastionConfig{
			defaultBastionName: {Host: host, Port: port, User: "fixture", Auth: "key", Key: keyFile, KnownHosts: trust, KeepaliveInterval: 0.05, KeepaliveCountMax: 4},
		},
		Nodes: map[string]node{
			"direct-ka": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "key", Key: keyFile, KnownHosts: trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	link, _, err := pool.transport(ctx, "direct-ka", cfg.Nodes["direct-ka"])
	if err != nil {
		t.Fatal(err)
	}
	// Expect at least 2 keepalives to succeed even though server replies ok=false.
	for i := range 2 {
		select {
		case <-keepalives:
		case <-time.After(2 * time.Second):
			t.Fatalf("did not receive target keepalive #%d", i+1)
		}
	}
	if !linkLive(link) {
		t.Fatal("target link closed after SSH_MSG_REQUEST_FAILURE keepalive reply")
	}
}

func TestKeepAliveExitsCleanlyOnSendRequestError(t *testing.T) {
	// Verify keepAlive returns promptly and marks keepaliveFail when SendRequest returns an error.
	f := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	host, port := hostPort(t, f.listener.Addr().String())
	cfg := &config{
		Nodes: map[string]node{
			"ka-err": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "key", Key: f.key, KnownHosts: f.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	link, _, err := pool.transport(ctx, "ka-err", cfg.Nodes["ka-err"])
	if err != nil {
		t.Fatal(err)
	}
	// Close the client transport directly so SendRequest fails, while testing keepAlive exits cleanly.
	done := make(chan struct{})
	go func() {
		defer close(done)
		pool.keepAlive(link, 10*time.Millisecond, 2)
	}()
	_ = link.raw.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("keepAlive did not exit after transport error")
	}
}

func TestIdleLivenessProbeAndSFTPUpdatesLastUsed(t *testing.T) {
	// Part 1: Verify SFTP updates link.lastUsed.
	address, key, trusted, _, _ := startSSH(t)
	cfg := writeConfig(t, address, key, trusted, `allowed = ["*"]`)
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Seed a connection and backdate lastUsed.
	if err := pool.WithSFTP(ctx, "lab-1", false, func(_ context.Context, c *sftp.Client, _ node) error {
		_, err := c.Stat("/workspace/note.txt")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slot := pool.slotFor("lab-1", false)
	oldTime := time.Now().Add(-5 * time.Minute)
	pool.mu.Lock()
	slot.link.lastUsed = oldTime
	pool.mu.Unlock()
	if err := pool.WithSFTP(ctx, "lab-1", false, func(_ context.Context, c *sftp.Client, _ node) error {
		_, err := c.Stat("/workspace/note.txt")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pool.mu.RLock()
	updated := slot.link.lastUsed
	pool.mu.RUnlock()
	if !updated.After(oldTime) {
		t.Fatalf("WithSFTP did not update lastUsed: old=%v new=%v", oldTime, updated)
	}

	// Part 2: Idle liveness probe reuses healthy idle link and evicts stalled idle link.
	var stallKeepalive atomic.Bool
	listener := loopbackListener(t)
	hostSigner := newSigner(t)
	keyFile := writePrivateKey(t)
	keyRaw, _ := os.ReadFile(keyFile)
	clientKey, _ := ssh.ParsePrivateKey(keyRaw)
	trust := filepath.Join(t.TempDir(), "known_hosts")
	fixtureFile(t, trust, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, hostSigner.PublicKey())+"\n"))

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && string(key.Marshal()) == string(clientKey.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	srvCfg.AddHostKey(hostSigner)
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go func() {
					for ch := range chans {
						_ = ch.Reject(ssh.UnknownChannelType, "unused")
					}
				}()
				for r := range reqs {
					if r.Type == "keepalive@openssh.com" && stallKeepalive.Load() {
						// Simulate a half-open/blackholed connection by not replying.
						<-time.After(5 * time.Second)
						return
					}
					if r.WantReply {
						_ = r.Reply(true, nil)
					}
				}
			}(conn)
		}
	}()

	host, port := hostPort(t, listener.Addr().String())
	probeCfg := &config{
		Nodes: map[string]node{
			"idle-node": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "key", Key: keyFile, KnownHosts: trust},
		},
	}
	probeCfg.Hosts.Allowed = []string{"*"}
	probePool := newPool(probeCfg, nil)
	probePool.idleProbeAfter = 20 * time.Millisecond
	probePool.idleProbeWait = 120 * time.Millisecond
	defer probePool.Reset()

	link1, _, err := probePool.transport(ctx, "idle-node", probeCfg.Nodes["idle-node"])
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(35 * time.Millisecond)

	// Healthy idle link should be probed and reused.
	link2, _, err := probePool.transport(ctx, "idle-node", probeCfg.Nodes["idle-node"])
	if err != nil {
		t.Fatal(err)
	}
	if link2 != link1 || accepted.Load() != 1 {
		t.Fatalf("healthy idle link was not reused: same=%v accepted=%d", link2 == link1, accepted.Load())
	}

	// Now simulate blackholed keepalive; idle probe should time out, invalidate, and reconnect.
	stallKeepalive.Store(true)
	time.Sleep(35 * time.Millisecond)
	link3, _, err := probePool.transport(ctx, "idle-node", probeCfg.Nodes["idle-node"])
	if err != nil {
		t.Fatal(err)
	}
	if link3 == link1 || accepted.Load() != 2 {
		t.Fatalf("stale idle link was not replaced: same=%v accepted=%d", link3 == link1, accepted.Load())
	}
}

func TestHeartbeatDoesNotStackGoroutinesAndDoesNotBlockHealthyBastion(t *testing.T) {
	hung := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	healthy := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	hungHost, hungPort := hostPort(t, hung.listener.Addr().String())
	healthyHost, healthyPort := hostPort(t, healthy.listener.Addr().String())

	cfg := &config{
		Bastions: map[string]bastionConfig{
			"hung":    {Host: hungHost, Port: hungPort, User: "fixture", Auth: "key", Key: hung.key, KnownHosts: hung.trust},
			"healthy": {Host: healthyHost, Port: healthyPort, User: "fixture", Auth: "key", Key: healthy.key, KnownHosts: healthy.trust},
		},
	}
	var mu sync.Mutex
	var logs []string
	pool := newPool(cfg, nil, func(msg string) {
		mu.Lock()
		logs = append(logs, msg)
		mu.Unlock()
	})
	pool.heartbeatTimeout = 60 * time.Millisecond
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := pool.getBastion(ctx, "hung"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.getBastion(ctx, "healthy"); err != nil {
		t.Fatal(err)
	}

	// Cause the hung bastion to stall opening the heartbeat session.
	hung.stallOpen.Store(true)

	// Run 3 heartbeat rounds; hung bastion should only block once (subsequent ticks skip it),
	// while healthy bastion runs all 3 heartbeats.
	for range 3 {
		pool.heartbeat(ctx)
	}

	// Wait briefly for healthy heartbeats to finish recording.
	deadline := time.Now().Add(time.Second)
	for len(healthy.seen) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(healthy.seen) != 3 {
		t.Fatalf("healthy bastion got %d heartbeats, want 3", len(healthy.seen))
	}
	if len(hung.seen) != 0 {
		t.Fatalf("hung bastion should have 0 completed heartbeats, got %d", len(hung.seen))
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "心跳超时") || !strings.Contains(joined, "跳过本轮心跳") {
		t.Fatalf("expected timeout and skip logs, got:\n%s", joined)
	}
}

func TestReadFileAllowsLargeOffsetAndFallsBackToShellAbove1MiB(t *testing.T) {
	// Test 1: Large offset > 100,000 is allowed on hop/shell, while limit > 2000 is still rejected.
	jump := startAdminSSH(t, "", func(cmd string) testExecution {
		if strings.Contains(cmd, "awk") {
			return testExecution{known: true, stdout: "150000\tdeep-line\n"}
		}
		return testExecution{known: true}
	})
	host, port := hostPort(t, jump.listener.Addr().String())
	cfg := &config{
		Bastions: map[string]bastionConfig{
			defaultBastionName: {Host: host, Port: port, User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust},
		},
		Nodes: map[string]node{
			"hop-node": {Via: "hop", Access: "read_only", Node: "target"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	svc := &toolService{pool: newPool(cfg, nil), timeout: 5 * time.Second}
	defer svc.pool.Reset()

	offset := 150_000
	limit := 1
	got, err := svc.readFile(context.Background(), cfg.Nodes["hop-node"], readArgs{Host: "hop-node", Path: "big.log", Offset: &offset, Limit: &limit})
	if err != nil || got != "150000\tdeep-line\n" {
		t.Fatalf("large offset read got %q, %v", got, err)
	}
	requireCommand(t, jump, "NR>=150001{exit} NR>=150000")

	badLimit := maxLineCount + 1
	if _, err := svc.readFile(context.Background(), cfg.Nodes["hop-node"], readArgs{Host: "hop-node", Path: "big.log", Limit: &badLimit}); err == nil {
		t.Fatal("expected limit > 2000 to be rejected")
	}

	// Test 2: SFTP file > 1 MiB falls back to readShell on a server supporting both SFTP and exec.
	listener := loopbackListener(t)
	hostSigner := newSigner(t)
	keyFile := writePrivateKey(t)
	keyRaw, _ := os.ReadFile(keyFile)
	clientKey, _ := ssh.ParsePrivateKey(keyRaw)
	trust := filepath.Join(t.TempDir(), "known_hosts")
	fixtureFile(t, trust, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, hostSigner.PublicKey())+"\n"))

	handlers := sftp.InMemHandler()
	peer, seed := net.Pipe()
	go func() { defer peer.Close(); serveSFTP(peer, handlers) }()
	sc, err := sftp.NewClientPipe(seed, seed)
	if err != nil {
		t.Fatal(err)
	}
	f, err := sc.Create("/big.log")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(strings.Repeat("x", maxSFTPReadBytes+100))); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	_ = sc.Close()
	_ = seed.Close()

	var shellCalls atomic.Int32
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && string(key.Marshal()) == string(clientKey.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	srvCfg.AddHostKey(hostSigner)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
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
					go func(pending ssh.NewChannel) {
						stream, sreqs, err := pending.Accept()
						if err != nil {
							return
						}
						defer stream.Close()
						for r := range sreqs {
							switch r.Type {
							case "subsystem":
								var sub struct{ Name string }
								if ssh.Unmarshal(r.Payload, &sub) == nil && sub.Name == "sftp" {
									_ = r.Reply(true, nil)
									serveSFTP(stream, handlers)
									return
								}
								_ = r.Reply(false, nil)
							case "exec":
								shellCalls.Add(1)
								_ = r.Reply(true, nil)
								_, _ = io.WriteString(stream, "     1\tfrom-shell\n")
								_, _ = stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							default:
								if r.WantReply {
									_ = r.Reply(false, nil)
								}
							}
						}
					}(ch)
				}
			}(conn)
		}
	}()

	dHost, dPort := hostPort(t, listener.Addr().String())
	directCfg := &config{
		Nodes: map[string]node{
			"big-direct": {Via: "direct", Access: "read_only", Address: dHost, Port: dPort, User: "fixture", Auth: "key", Key: keyFile, KnownHosts: trust},
		},
	}
	directCfg.Hosts.Allowed = []string{"*"}
	directSvc := &toolService{pool: newPool(directCfg, nil), timeout: 5 * time.Second}
	defer directSvc.pool.Reset()

	got, err = directSvc.readFile(context.Background(), directCfg.Nodes["big-direct"], readArgs{Host: "big-direct", Path: "/big.log"})
	if err != nil || got != "     1\tfrom-shell\n" || shellCalls.Load() != 1 {
		t.Fatalf("expected shell fallback for >1MiB SFTP file: got=%q err=%v shellCalls=%d", got, err, shellCalls.Load())
	}
}

func TestTruncateOutputMultibyteAndBoundaries(t *testing.T) {
	exact := strings.Repeat("中", maxOutputRunes)
	if got := truncateOutput(exact); got != exact {
		t.Fatalf("exact %d runes should not be truncated", maxOutputRunes)
	}
	over := strings.Repeat("A", 15000) + "🚀" + strings.Repeat("中", 10) + strings.Repeat("Z", 15000)
	got := truncateOutput(over)
	if !strings.HasPrefix(got, strings.Repeat("A", 15000)+"\n…[truncated 11 chars]…\n") ||
		!strings.HasSuffix(got, strings.Repeat("Z", 15000)) ||
		!utf8.ValidString(got) {
		t.Fatalf("unexpected multibyte truncation result (len=%d)", len(got))
	}
}

func TestHopWriteCommandIsBusyBoxCompatible(t *testing.T) {
	jump := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{known: true}
	})
	host, port := hostPort(t, jump.listener.Addr().String())
	cfg := &config{
		Bastions: map[string]bastionConfig{
			defaultBastionName: {Host: host, Port: port, User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust},
		},
		Nodes: map[string]node{
			"alpine-hop": {Via: "hop", Access: "full", Node: "alpine"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	svc := &toolService{pool: newPool(cfg, nil), timeout: 5 * time.Second}
	defer svc.pool.Reset()

	if _, err := svc.writeFile(context.Background(), cfg.Nodes["alpine-hop"], writeArgs{
		Host: "alpine-hop", Path: "/tmp/out.txt", Content: "",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case cmd := <-jump.seen:
		if !strings.Contains(cmd, `mktemp -- "$d/.mcp-XXXXXX"`) {
			t.Fatalf("missing BusyBox-compatible mktemp in %q", cmd)
		}
		if strings.Contains(cmd, ".tmp") || strings.Contains(cmd, "mv -fT") {
			t.Fatalf("command still contains GNU-only mktemp suffix or mv -fT: %q", cmd)
		}
		if !strings.Contains(cmd, `[ ! -d "$t" ] || exit 1; mv -f -- "$tmp" "$t"`) {
			t.Fatalf("missing POSIX directory guard + mv -f in %q", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe hop write command")
	}
}

func TestPoolObservabilityLogsConnectAndDropHint(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Nodes: map[string]node{
			"obs-node": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "key", Key: fixture.key, KnownHosts: fixture.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	var mu sync.Mutex
	var logs []string
	doneDrop := make(chan struct{}, 1)
	pool := newPool(cfg, nil, func(msg string) {
		mu.Lock()
		logs = append(logs, msg)
		mu.Unlock()
		if strings.Contains(msg, "已断开") {
			select {
			case doneDrop <- struct{}{}:
			default:
			}
		}
	})
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pool.Run(ctx, "obs-node", "true", "", time.Second, true); err != nil {
		t.Fatal(err)
	}
	// Simulate remote peer dropping the connection.
	fixture.conns.Range(func(conn, _ any) bool {
		_ = conn.(net.Conn).Close()
		return true
	})

	select {
	case <-doneDrop:
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive drop log after remote disconnect")
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "SSH 连接已建立") || !strings.Contains(joined, "SSH 连接已断开") || !strings.Contains(joined, "存活") || !strings.Contains(joined, "空闲") {
		t.Fatalf("incomplete observability logs:\n%s", joined)
	}
}

func TestConfigErrorsActionableAndRedactPasswords(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.toml")
	if _, err := loadConfig(missing); err == nil || !strings.Contains(err.Error(), "does-not-exist.toml") {
		t.Fatalf("missing file error lacks path detail: %v", err)
	}

	if _, err := parseConfig("bad.toml", []byte("[daemon]\nport = 70000\n")); err == nil || !strings.Contains(err.Error(), "daemon.port") {
		t.Fatalf("bad daemon port error lacks field name: %v", err)
	}
	if _, err := parseConfig("bad.toml", []byte("[daemon]\nconnect_timeout = 0\n")); err == nil || !strings.Contains(err.Error(), "daemon.connect_timeout") {
		t.Fatalf("bad connect_timeout error lacks field name: %v", err)
	}
	if _, err := parseConfig("bad.toml", []byte("[daemon]\nheartbeat_interval = -1\n")); err == nil || !strings.Contains(err.Error(), "daemon.heartbeat_interval") {
		t.Fatalf("bad heartbeat_interval error lacks field name: %v", err)
	}
	if _, err := parseConfig("bad.toml", []byte("[host.\"-bad\"]\nvia = \"direct\"\naddress = \"127.0.0.1\"\nuser = \"u\"\n")); err == nil || !strings.Contains(err.Error(), "-bad") {
		t.Fatalf("bad host alias error lacks offending alias: %v", err)
	}

	secret := "TOP_SECRET_PW_98765"
	_, err := parseConfig("bad.toml", []byte("[host.lab]\nvia = \"direct\"\naddress = \"127.0.0.1\"\nuser = \"u\"\nauth = \"password\"\npassword = 12345\n"))
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "password") || strings.Contains(err.Error(), "12345") {
		t.Fatalf("expected password type error without value leak, got %v", err)
	}
	_, err = parseConfig("bad.toml", []byte("[host.lab]\npassword = \""+secret+"\n"))
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "line ") {
		t.Fatalf("syntax error either leaked secret or lacked line detail: %v", err)
	}
}

func TestEditFileSFTPCapsFileSize(t *testing.T) {
	prev := maxEditFileBytes
	maxEditFileBytes = 8
	t.Cleanup(func() { maxEditFileBytes = prev })

	address, key, trusted, _, _ := startSSH(t)
	cfg := writeConfig(t, address, key, trusted, `allowed = ["*"]`)
	svc := &toolService{pool: newPool(cfg, nil), timeout: 5 * time.Second}
	defer svc.pool.Reset()

	// Seeded /workspace/note.txt is "alpha\nbeta\ngamma" (16 bytes > 8 byte cap).
	_, err := svc.editFile(context.Background(), cfg.Nodes["lab-1"], editArgs{
		Host: "lab-1", Path: "note.txt", Old: "beta", New: "BETA",
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized editFile to fail cleanly, got %v", err)
	}
}
