package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestDesktopFullProbeReportsAll22Nodes(t *testing.T) {
	var recoverHop atomic.Bool
	direct := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	jump := startAdminSSH(t, "", func(command string) testExecution {
		if strings.Contains(command, "'hop-04'") && !recoverHop.Load() {
			return testExecution{known: true, code: 255}
		}
		return testExecution{known: true}
	})
	address := func(listener net.Listener) (string, uint16) {
		host, port, err := net.SplitHostPort(listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			t.Fatal(err)
		}
		return host, uint16(n)
	}
	directHost, directPort := address(direct.listener)
	jumpHost, jumpPort := address(jump.listener)
	cfg := &config{
		Nodes: make(map[string]node),
		Bastions: map[string]bastionConfig{defaultBastionName: {
			Host: jumpHost, Port: jumpPort, User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust,
		}},
	}
	for i := range 5 {
		cfg.Nodes[fmt.Sprintf("direct-%02d", i)] = node{
			Via: "direct", Access: "full", Auth: "key", User: "fixture",
			Address: directHost, Port: directPort, Key: direct.key, KnownHosts: direct.trust,
		}
	}
	for i := range 17 {
		alias := fmt.Sprintf("hop-%02d", i)
		cfg.Nodes[alias] = node{Via: "hop", Access: "read_only", Node: alias}
	}
	cfg.Hosts.Allowed = []string{"direct-*", "hop-0?", "hop-1[0-5]"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	backend := &desktopBackend{service: &runningService{
		ctx: ctx, tools: &toolService{pool: pool}, done: make(chan struct{}),
	}}

	first, err := backend.TestAll(ctx)
	if err != nil || !strings.Contains(first, "共 22 个节点 · 通过 20 · 失败 1 · 白名单外 1") ||
		!strings.Contains(first, "hop-04:") {
		t.Fatalf("first batch = %q, %v", first, err)
	}
	status := backend.Status()
	if len(status.Nodes) != 22 || len(status.Bastions) != 1 || !status.Bastions[0].Connected {
		t.Fatalf("unexpected desktop rows: %#v", status)
	}
	for _, row := range status.Nodes {
		switch row.Alias {
		case "hop-04":
			if row.Connection != "offline" || !row.ProbeAt.IsZero() || row.Detail == "" {
				t.Fatalf("failed hop: %#v", row)
			}
		case "hop-16":
			if row.Access != "denied" || !row.ProbeAt.IsZero() {
				t.Fatalf("excluded hop: %#v", row)
			}
		default:
			if row.ProbeAt.IsZero() {
				t.Fatalf("missing successful probe: %#v", row)
			}
		}
	}
	if got := len(jump.seen); got != 16 {
		t.Fatalf("batch submitted %d hop probes, expected 16", got)
	}
	recoverHop.Store(true)
	second, err := backend.ReconnectAll(ctx)
	if err != nil || !strings.Contains(second, "共 22 个节点 · 通过 21 · 失败 0 · 白名单外 1") {
		t.Fatalf("second batch = %q, %v", second, err)
	}
	if jump.accepted.Load() != 1 || direct.accepted.Load() != 5 {
		t.Fatalf("batch closed healthy transports: jump=%d, direct=%d", jump.accepted.Load(), direct.accepted.Load())
	}
}

func TestDesktopBatchSharesFailedBastionAuthentication(t *testing.T) {
	jump := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	var passwords atomic.Int32
	jump.server.PasswordCallback = func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
		passwords.Add(1)
		return nil, fmt.Errorf("fixture rejection")
	}
	host, port, _ := net.SplitHostPort(jump.listener.Addr().String())
	n, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{
		Nodes: map[string]node{"hop-a": {Via: "hop"}, "hop-b": {Via: "hop"}, "hop-c": {Via: "hop"}},
		Bastions: map[string]bastionConfig{defaultBastionName: {
			Host: host, Port: uint16(n), User: "fixture", Auth: "password", Password: "fixture-secret", KnownHosts: jump.trust,
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	backend := &desktopBackend{service: &runningService{
		ctx: ctx, tools: &toolService{pool: pool}, done: make(chan struct{}),
	}}
	msg, err := backend.TestAll(ctx)
	if err != nil || !strings.Contains(msg, "通过 0 · 失败 3") || passwords.Load() != 1 || len(jump.seen) != 0 {
		t.Fatalf("batch = %q, %v, passwords = %d, execs = %d", msg, err, passwords.Load(), len(jump.seen))
	}
}

func TestDraftConnectionTestsUnsavedNodeBastionAndReusesLiveBastion(t *testing.T) {
	direct := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	jump := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })

	splitAddr := func(ln net.Listener) (string, uint16) {
		t.Helper()
		h, pStr, err := net.SplitHostPort(ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		p, err := strconv.ParseUint(pStr, 10, 16)
		if err != nil {
			t.Fatal(err)
		}
		return h, uint16(p)
	}
	directHost, directPort := splitAddr(direct.listener)
	jumpHost, jumpPort := splitAddr(jump.listener)

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	origDisk := "[hosts]\nallowed = [\"existing\"]\n"
	if err := os.WriteFile(cfgPath, []byte(origDisk), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pre-populate live pool with an already-connected bastion.
	liveCfg := &config{
		Nodes: map[string]node{
			"existing": {Via: "hop", Access: "full", Node: "existing"},
		},
		Bastions: map[string]bastionConfig{
			"corp": {
				Host: jumpHost, Port: jumpPort, User: "fixture",
				Auth: "key", Key: jump.key, KnownHosts: jump.trust,
			},
		},
	}
	liveCfg.Hosts.Allowed = []string{"existing"}
	livePool := newPool(liveCfg, nil)
	defer livePool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := livePool.Probe(ctx, "existing"); err != nil {
		t.Fatalf("live bastion warmup failed: %v", err)
	}
	if jump.accepted.Load() != 1 {
		t.Fatalf("expected 1 bastion connection after warmup, got %d", jump.accepted.Load())
	}

	backend := &desktopBackend{
		parent:     ctx,
		configFile: cfgPath,
		service: &runningService{
			ctx: ctx, tools: &toolService{pool: livePool}, done: make(chan struct{}),
		},
	}

	draftTOML := fmt.Sprintf(`[daemon]
port = 8765
remote_auth = true

[hosts]
allowed = ["existing"]

[bastion.corp]
host = %q
port = %d
user = "fixture"
key = %q
known_hosts = %q

[host.existing]
via = "hop"
bastion = "corp"
access = "full"

[host.new-direct]
via = "direct"
address = %q
port = %d
user = "fixture"
key = %q
known_hosts = %q
access = "full"

[host.new-hop]
via = "hop"
bastion = "corp"
node = "worker-99"
access = "full"
`, jumpHost, jumpPort, filepath.ToSlash(jump.key), filepath.ToSlash(jump.trust),
		directHost, directPort, filepath.ToSlash(direct.key), filepath.ToSlash(direct.trust))

	// 1. Unsaved direct node succeeds even before being added to [hosts].allowed,
	//    includes allowlist hint, and does not touch config.toml on disk.
	msg, err := backend.TestDraftConnection(ctx, draftTOML, "host", "new-direct", nil)
	if err != nil {
		t.Fatalf("TestDraftConnection(new-direct) failed: %v", err)
	}
	if !strings.Contains(msg, "连接成功") || !strings.Contains(msg, "白名单") {
		t.Fatalf("expected success with allowlist hint, got %q", msg)
	}
	diskAfter, err := os.ReadFile(cfgPath)
	if err != nil || string(diskAfter) != origDisk {
		t.Fatalf("config.toml was modified during draft test: got=%q err=%v", string(diskAfter), err)
	}

	// 2. Unsaved hop node reuses the live connected bastion without redialing or closing it.
	msg, err = backend.TestDraftConnection(ctx, draftTOML, "host", "new-hop", nil)
	if err != nil {
		t.Fatalf("TestDraftConnection(new-hop) failed: %v", err)
	}
	if !strings.Contains(msg, "连接成功") || !strings.Contains(msg, "已复用跳板机 corp") {
		t.Fatalf("expected hop draft test to reuse live bastion corp, got %q", msg)
	}
	if jump.accepted.Load() != 1 {
		t.Fatalf("expected live bastion to be reused (accepted=1), got %d", jump.accepted.Load())
	}
	// Live bastion must remain alive and healthy after temporary testPool.Reset().
	if _, err := livePool.Probe(ctx, "existing"); err != nil {
		t.Fatalf("live bastion broke after draft test: %v", err)
	}
	if jump.accepted.Load() != 1 {
		t.Fatalf("live bastion had to reconnect after draft test (accepted=%d)", jump.accepted.Load())
	}

	// 3. Testing a bastion directly dials fresh using draft settings.
	msg, err = backend.TestDraftConnection(ctx, draftTOML, "bastion", "corp", nil)
	if err != nil {
		t.Fatalf("TestDraftConnection(bastion corp) failed: %v", err)
	}
	if !strings.Contains(msg, "跳板机连接成功") {
		t.Fatalf("unexpected bastion test message: %q", msg)
	}
	if jump.accepted.Load() != 2 {
		t.Fatalf("expected fresh bastion dial (accepted=2), got %d", jump.accepted.Load())
	}

	// 4. Draft with remote_auth=true still uses the interactive prompt callback
	//    for password nodes during config-editor tests.
	pwSrv := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	pwSrv.server.PublicKeyCallback = nil
	pwSrv.server.PasswordCallback = func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
		if string(pass) == "draft-secret" {
			return nil, nil
		}
		return nil, fmt.Errorf("bad password")
	}
	pwHost, pwPort := splitAddr(pwSrv.listener)
	pwDraft := fmt.Sprintf(`[daemon]
port = 8765
remote_auth = true

[hosts]
allowed = ["*"]

[host.pw-node]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "password"
known_hosts = %q
access = "full"
`, pwHost, pwPort, filepath.ToSlash(pwSrv.trust))
	var promptCalls atomic.Int32
	msg, err = backend.TestDraftConnection(ctx, pwDraft, "host", "pw-node", func(_ context.Context, _ string, _ bool) (string, error) {
		promptCalls.Add(1)
		return "draft-secret", nil
	})
	if err != nil {
		t.Fatalf("TestDraftConnection(pw-node) failed: %v", err)
	}
	if promptCalls.Load() != 1 || !strings.Contains(msg, "连接成功") {
		t.Fatalf("expected 1 interactive prompt and success, got calls=%d msg=%q", promptCalls.Load(), msg)
	}

	// 5. Hop permission-denied error appends an actionable hint about passwordless SSH / bastion mode.
	denyJump := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{known: true, code: 255, stderr: "songjiajun@bw62: Permission denied (publickey,password).\n"}
	})
	denyHost, denyPort := splitAddr(denyJump.listener)
	denyDraft := fmt.Sprintf(`[hosts]
allowed = ["*"]
[bastion.z]
host = %q
port = %d
user = "fixture"
key = %q
known_hosts = %q
[host.bw62]
via = "hop"
bastion = "z"
user = "songjiajun"
`, denyHost, denyPort, filepath.ToSlash(denyJump.key), filepath.ToSlash(denyJump.trust))
	if _, err := backend.TestDraftConnection(ctx, denyDraft, "host", "bw62", nil); err == nil || !strings.Contains(err.Error(), "不支持密码认证") || !strings.Contains(err.Error(), "bastion") {
		t.Fatalf("expected actionable hop permission-denied hint, got err=%v", err)
	}
}
