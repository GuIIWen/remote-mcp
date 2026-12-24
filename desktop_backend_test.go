package main

import (
	"context"
	"errors"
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

	"remote-mcp/go-mvp/desktop"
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

func TestDesktopBackendSaveConfigNeverOverwritesExampleTemplate(t *testing.T) {
	dir := t.TempDir()
	examplePath := filepath.Join(dir, "config.example.toml")
	exampleContent := "[hosts]\nallowed = [\"fixture\"]\n"
	if err := os.WriteFile(examplePath, []byte(exampleContent), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := newDesktopBackend(context.Background(), examplePath, "", 5*time.Second, true, false)
	if !backend.Status().ConfigIsExample {
		t.Fatal("expected ConfigIsExample=true when backed by config.example.toml")
	}
	newTOML := "[hosts]\nallowed = [\"prod1\"]\n\n[host.prod1]\nvia = \"direct\"\naddress = \"10.0.0.10\"\nuser = \"alice\"\naccess = \"read_only\"\n"
	msg, err := backend.SaveConfig(newTOML)
	if err != nil {
		t.Fatalf("SaveConfig from example template failed: %v", err)
	}
	if !strings.Contains(msg, "config.toml") {
		t.Fatalf("expected redirect message mentioning config.toml, got %q", msg)
	}
	// Example template MUST remain byte-for-byte untouched!
	gotExample, err := os.ReadFile(examplePath)
	if err != nil || string(gotExample) != exampleContent {
		t.Fatalf("config.example.toml was mutated: %q (%v)", string(gotExample), err)
	}
	// Sibling config.toml MUST contain the saved config and become the active configFile!
	gotReal, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil || string(gotReal) != newTOML {
		t.Fatalf("sibling config.toml not written properly: %q (%v)", string(gotReal), err)
	}
	if backend.Status().ConfigIsExample {
		t.Fatal("expected ConfigIsExample=false after saving to config.toml")
	}

	// Direct CLI/low-level config writers must REFUSE to overwrite config.example.toml.
	if err := updateConfigPort(examplePath, 9123); err == nil {
		t.Fatal("updateConfigPort must refuse to overwrite config.example.toml")
	}
	if err := updateConfigGPUPollInterval(examplePath, 120); err == nil {
		t.Fatal("updateConfigGPUPollInterval must refuse to overwrite config.example.toml")
	}
	if err := atomicConfigWrite(examplePath, []byte("mutated")); err == nil {
		t.Fatal("atomicConfigWrite must refuse to overwrite config.example.toml")
	}

	// Desktop SetPort, SetGPUPollInterval, and DeleteNode launched with config.example.toml must redirect to sibling config.toml.
	dir2 := t.TempDir()
	ex2 := filepath.Join(dir2, "config.example.toml")
	ex2Content := "[daemon]\nport = 8765\ngpu_poll_interval = 300\n\n[hosts]\nallowed = [\"demo\"]\n\n[host.demo]\nvia = \"direct\"\naddress = \"10.0.0.2\"\nuser = \"alice\"\n"
	if err := os.WriteFile(ex2, []byte(ex2Content), 0o600); err != nil {
		t.Fatal(err)
	}
	b2 := newDesktopBackend(context.Background(), ex2, "", 5*time.Second, true, false)
	if _, err := b2.SetPort(8899); err != nil {
		t.Fatalf("SetPort from example failed: %v", err)
	}
	if _, err := b2.SetGPUPollInterval(60); err != nil {
		t.Fatalf("SetGPUPollInterval after redirect failed: %v", err)
	}
	if _, err := b2.DeleteNode(context.Background(), "demo"); err != nil {
		t.Fatalf("DeleteNode after redirect failed: %v", err)
	}
	if got, err := os.ReadFile(ex2); err != nil || string(got) != ex2Content {
		t.Fatalf("config.example.toml was modified by SetPort/SetGPUPollInterval/DeleteNode: %q (%v)", string(got), err)
	}
	if _, err := os.Stat(ex2 + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("must not create config.example.toml.bak, stat err=%v", err)
	}
	realCfg, err := loadConfig(filepath.Join(dir2, "config.toml"))
	if err != nil {
		t.Fatalf("load redirected config.toml failed: %v", err)
	}
	if realCfg.Daemon.Port != 8899 || int(realCfg.Daemon.GPUPollInterval) != 60 || len(realCfg.Nodes) != 0 {
		t.Fatalf("unexpected redirected config.toml values: port=%d poll=%.0f nodes=%d", realCfg.Daemon.Port, realCfg.Daemon.GPUPollInterval, len(realCfg.Nodes))
	}
}

func TestDesktopBackendStatusUsesUnifiedCardTruth(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	raw := "[daemon]\nport = 8765\ngpu_poll_interval = 300\n\n[hosts]\nallowed = [\"*\"]\n\n[host.n-inc]\nvia = \"direct\"\naddress = \"10.0.2.1\"\nuser = \"u\"\n\n[host.n-lease]\nvia = \"direct\"\naddress = \"10.0.2.2\"\nuser = \"u\"\n\n[host.n-lease-alt]\nvia = \"direct\"\naddress = \"10.0.2.2\"\nuser = \"u\"\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	pool.mu.Lock()
	pool.gpuStatus["n-inc"] = GPUStatus{
		Known: true, Vendor: gpuVendorHygon, Available: 2, Total: 2, UpdatedAt: now.Add(-10 * time.Second),
		ProcessProbeIncomplete: true,
		Cards: []GPUCard{
			{Index: 0, UsedMiB: 4, TotalMiB: 65520, UsedPct: -1, Free: true},
			{Index: 1, UsedMiB: 4, TotalMiB: 65520, UsedPct: -1, Free: true},
		},
	}
	pool.gpuStatus["n-lease"] = GPUStatus{
		Known: true, Vendor: gpuVendorHygon, Available: 2, Total: 2, UpdatedAt: now.Add(-10 * time.Second),
		Cards: []GPUCard{
			{Index: 0, UsedMiB: 4, TotalMiB: 65520, UsedPct: -1, Free: true},
			{Index: 1, UsedMiB: 4, TotalMiB: 65520, UsedPct: -1, Free: true},
		},
	}
	pool.mu.Unlock()

	svc := &toolService{pool: pool, configFile: cfgPath, now: func() time.Time { return now }, timeout: 5 * time.Second}
	mgr := svc.jobMgr()
	grpInc, _ := resolvePhysicalHostGroup(cfg, "n-inc")
	grpLease, _ := resolvePhysicalHostGroup(cfg, "n-lease")
	mgr.markLeaseSynced(grpInc.Key.stringKey(), now)
	mgr.markLeaseSynced(grpLease.Key.stringKey(), now)
	mgr.recordJob(JobRecord{
		JobID: "job-desktop-1", PhysicalHost: "n-lease", PhysicalKey: grpLease.Key.stringKey(),
		GPUIDs: []int{0}, Owner: "alice", State: "running", LeaseState: "active",
		ExpiresAt: now.Add(time.Hour).UTC().Format(time.RFC3339),
	})

	backend := newDesktopBackend(context.Background(), cfgPath, "", 5*time.Second, true, false)
	backend.service = &runningService{tools: svc, done: make(chan struct{})}
	st := backend.Status()
	byAlias := map[string]desktop.Node{}
	for _, n := range st.Nodes {
		byAlias[n.Alias] = n
	}

	inc := byAlias["n-inc"]
	if !inc.GPUTruthEvaluated || inc.GPUCandidateCount != 0 || inc.GPUBlockedCount != 0 || inc.GPUUnknownCount != 2 {
		t.Fatalf("desktop Status() on process-incomplete node must report 0 candidate / 2 unknown, got %+v", inc)
	}
	if len(inc.GPUCards) != 2 || inc.GPUCards[0].State != "unknown" || inc.GPUCards[0].UnknownReason != "process_probe_incomplete" {
		t.Fatalf("unexpected process-incomplete desktop card state: %+v", inc.GPUCards)
	}

	leased := byAlias["n-lease"]
	if !leased.GPUTruthEvaluated || leased.GPUCandidateCount != 1 || leased.GPUBlockedCount != 1 || leased.GPUUnknownCount != 0 {
		t.Fatalf("desktop Status() on leased node must report 1 candidate / 1 blocked, got %+v", leased)
	}
	if leased.GPUCards[0].State != "blocked" || leased.GPUCards[0].LeaseState != "active" || leased.GPUCards[0].ManagedJobID != "job-desktop-1" || leased.GPUCards[0].LeaseOwner != "alice" {
		t.Fatalf("desktop card 0 missing managed lease truth: %+v", leased.GPUCards[0])
	}
	if leased.GPUCards[1].State != "candidate" || leased.GPUCards[1].LeaseState != "none" {
		t.Fatalf("desktop card 1 should be candidate with lease_state=none: %+v", leased.GPUCards[1])
	}

	// Second alias on the same physical host must receive the EXACT same physical-host GPU snapshot & truth!
	leasedAlt := byAlias["n-lease-alt"]
	if !leasedAlt.GPUKnown || leasedAlt.GPUCandidateCount != 1 || leasedAlt.GPUBlockedCount != 1 || leasedAlt.GPUUnknownCount != 0 {
		t.Fatalf("same-physical-host alias n-lease-alt must mirror n-lease truth, got %+v", leasedAlt)
	}

	// Unified full refresh receipt must NEVER claim raw low-VRAM 4/4 when 2 cards are process-incomplete and 1 is leased!
	receipt := formatDesktopGPURefreshSummary(backend.service, GPUPollSummary{WithCards: 2, HygonNodes: 2, HygonAvail: 4, HygonTotal: 4})
	if !strings.Contains(receipt, "可候选 1/4") || !strings.Contains(receipt, "未知 2") || strings.Contains(receipt, "4/4") {
		t.Fatalf("full refresh receipt must reflect unified candidate/unknown counts, got %q", receipt)
	}

	// Simulate subsequent failed lease sync -> card 1 MUST flip to unknown immediately!
	mgr.markLeaseSyncFailed(grpLease.Key.stringKey(), "corrupt bad.json")
	st2 := backend.Status()
	for _, n := range st2.Nodes {
		if n.Alias == "n-lease" {
			if n.GPUCandidateCount != 0 || n.GPUBlockedCount != 1 || n.GPUUnknownCount != 1 || n.GPUCards[1].LeaseState != "unknown" || n.GPUCards[1].State != "unknown" {
				t.Fatalf("after failed lease sync, unleased card must flip to unknown while active lease stays blocked: %+v", n)
			}
		}
	}
	receipt2 := formatDesktopGPURefreshSummary(backend.service, GPUPollSummary{WithCards: 2, HygonNodes: 2, HygonAvail: 4, HygonTotal: 4})
	if !strings.Contains(receipt2, "可候选 0/4") || !strings.Contains(receipt2, "未知 3") {
		t.Fatalf("full refresh receipt after lease failure must report 0/4 candidate and 3 unknown, got %q", receipt2)
	}
}
