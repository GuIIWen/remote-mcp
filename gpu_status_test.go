package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseGPUOutput(t *testing.T) {
	t.Run("nvidia csv mixed", func(t *testing.T) {
		out := "__NV__\n0, 46068\n4, 46068\n2048, 46068\n500, 8192\n100, 8192\n1024, 98288\n"
		avail, tot, vendor, err := parseGPUOutput(out, 0, "")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		// 0/46068 free, 4/46068 free, 2048 busy, 500/8192 (>5%) busy, 100/8192 free, 1024/98288 (>=1024 MiB) busy
		if avail != 3 || tot != 6 || vendor != gpuVendorNV {
			t.Fatalf("got %d/%d (%q), want 3/6 (%q)", avail, tot, vendor, gpuVendorNV)
		}
	})

	t.Run("hy-smi csv real nmz28", func(t *testing.T) {
		out := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,98288,82976
card1,98288,92810
card2,98288,4
card3,98288,4
card4,98288,4
card5,98288,4
card6,98288,4
card7,98288,4
`
		avail, tot, vendor, err := parseGPUOutput(out, 0, "")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if avail != 6 || tot != 8 || vendor != gpuVendorHygon {
			t.Fatalf("got %d/%d (%q), want 6/8 (%q)", avail, tot, vendor, gpuVendorHygon)
		}
	})

	t.Run("rocm-smi csv bytes unit", func(t *testing.T) {
		out := `__HY_CSV__
device,VRAM Total Memory (B),VRAM Total Used Memory (B)
card0,34359738368,10485760
card1,34359738368,17179869184
`
		avail, tot, vendor, err := parseGPUOutput(out, 0, "")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if avail != 1 || tot != 2 || vendor != gpuVendorHygon {
			t.Fatalf("got %d/%d (%q), want 1/2 (%q)", avail, tot, vendor, gpuVendorHygon)
		}
	})

	t.Run("hy-smi text fallback", func(t *testing.T) {
		out := `__HY_CSV__
__HY_TXT__
HCU[0]		: vram Total Memory (MiB): 98288
HCU[0]		: vram Total Used Memory (MiB): 82976
HCU[1]		: vram Total Memory (MiB): 98288
HCU[1]		: vram Total Used Memory (MiB): 4
`
		avail, tot, vendor, err := parseGPUOutput(out, 0, "")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if avail != 1 || tot != 2 || vendor != gpuVendorHygon {
			t.Fatalf("got %d/%d (%q), want 1/2 (%q)", avail, tot, vendor, gpuVendorHygon)
		}
	})

	t.Run("hy-smi percent fallback", func(t *testing.T) {
		out := `__HY_CSV__
__HY_TXT__
__HY_PCT__
HCU[0]		: HCU memory use (%): 84
HCU[1]		: HCU memory use (%): 0
HCU[2]		: HCU memory use (%): 3
`
		avail, tot, vendor, err := parseGPUOutput(out, 0, "")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if avail != 2 || tot != 3 || vendor != gpuVendorHygon {
			t.Fatalf("got %d/%d (%q), want 2/3 (%q)", avail, tot, vendor, gpuVendorHygon)
		}
	})

	t.Run("cpu only none", func(t *testing.T) {
		avail, tot, vendor, err := parseGPUOutput("__NONE__\n", 0, "")
		if err != nil || avail != 0 || tot != 0 || vendor != "" {
			t.Fatalf("got %d/%d (%q), err=%v, want 0/0 \"\" nil", avail, tot, vendor, err)
		}
	})

	t.Run("nvidia no devices", func(t *testing.T) {
		avail, tot, vendor, err := parseGPUOutput("__NV__\nNo devices were found\n", 6, "")
		if err != nil || avail != 0 || tot != 0 || vendor != "" {
			t.Fatalf("got %d/%d (%q), err=%v, want 0/0 \"\" nil", avail, tot, vendor, err)
		}
	})
}

func TestPollGPUAutoConnectDirectReuseHostAndSkipOfflineBastion(t *testing.T) {
	directGPU := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{
			known:  true,
			stdout: "__NV__\n0, 46068\n4, 46068\n12000, 46068\n30000, 46068\n",
		}
	})

	var nmz28Calls, nmz28CtrCalls, soloCtrCalls atomic.Int32
	onlineJump := startAdminSSH(t, "", func(cmd string) testExecution {
		if strings.Contains(cmd, "docker exec") && strings.Contains(cmd, "08bf") {
			nmz28CtrCalls.Add(1)
			return testExecution{known: true, stdout: "__NV__\n0, 10000\n"}
		}
		if strings.Contains(cmd, "docker exec") && strings.Contains(cmd, "solo-box") {
			soloCtrCalls.Add(1)
			return testExecution{known: true, stdout: "__NV__\n0, 46068\n20000, 46068\n"}
		}
		if strings.Contains(cmd, "'nmz28'") {
			nmz28Calls.Add(1)
			return testExecution{
				known:  true,
				stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,80000\ncard1,98288,4\ncard2,98288,4\n",
			}
		}
		return testExecution{known: true}
	})

	offlineJump := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{known: true}
	})

	addrOf := func(l net.Listener) (string, uint16) {
		h, p, err := net.SplitHostPort(l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		n, _ := strconv.ParseUint(p, 10, 16)
		return h, uint16(n)
	}
	dh, dp := addrOf(directGPU.listener)
	oh, op := addrOf(onlineJump.listener)
	fh, fp := addrOf(offlineJump.listener)

	var promptCount atomic.Int32
	prompt := func(context.Context, string, bool) (string, error) {
		promptCount.Add(1)
		return "", context.Canceled
	}

	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, HeartbeatInterval: 60, GPUPollInterval: 300},
		Bastions: map[string]bastionConfig{
			"online":  {Host: oh, Port: op, User: "fixture", Auth: "key", Key: onlineJump.key, KnownHosts: onlineJump.trust},
			"offline": {Host: fh, Port: fp, User: "fixture", Auth: "password", KnownHosts: offlineJump.trust},
		},
		Nodes: map[string]node{
			"direct-gpu": {Via: "direct", Access: "full", Auth: "key", User: "fixture", Address: dh, Port: dp, Key: directGPU.key, KnownHosts: directGPU.trust},
			"direct-pw":  {Via: "direct", Access: "full", Auth: "password", User: "fixture", Address: dh, Port: dp, KnownHosts: directGPU.trust},
			"nmz28":      {Via: "hop", Bastion: "online", Access: "full", Node: "nmz28"},
			"nmz28-ctr":  {Via: "hop", Bastion: "online", Access: "full", Node: "nmz28", Container: "08bf"},
			"solo-ctr":   {Via: "hop", Bastion: "online", Access: "full", Node: "solo", Container: "solo-box"},
			"off-node":   {Via: "hop", Bastion: "offline", Access: "full", Node: "off-node"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, prompt)
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Connect ONLY the "online" bastion beforehand; leave "direct-gpu" disconnected
	// and "offline" bastion disconnected.
	if _, _, err := pool.getBastion(ctx, "online"); err != nil {
		t.Fatalf("getBastion(online) failed: %v", err)
	}

	summary, err := pool.PollGPU(ctx)
	if err != nil {
		t.Fatalf("PollGPU failed: %v", err)
	}
	if promptCount.Load() != 0 {
		t.Fatalf("PollGPU triggered %d interactive prompts, want 0", promptCount.Load())
	}
	if nmz28Calls.Load() != 1 {
		t.Fatalf("nmz28 probed %d times, want 1", nmz28Calls.Load())
	}
	if nmz28CtrCalls.Load() != 0 {
		t.Fatalf("nmz28-ctr should reuse nmz28 without SSH probe, got %d calls", nmz28CtrCalls.Load())
	}
	if soloCtrCalls.Load() != 1 {
		t.Fatalf("solo-ctr without host should probe inside container, got %d calls", soloCtrCalls.Load())
	}
	if summary.WithCards != 3 || summary.Skipped != 2 || summary.Failed != 0 ||
		summary.HygonNodes != 1 || summary.HygonAvail != 2 || summary.HygonTotal != 3 ||
		summary.NVNodes != 2 || summary.NVAvail != 3 || summary.NVTotal != 6 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if got := formatGPUPollSummary(summary); got != "DCU 2/3（1 节点） · NV 3/6（2 节点） · 跳过 2" {
		t.Fatalf("formatGPUPollSummary = %q", got)
	}

	byAlias := map[string]NodeStatus{}
	for _, row := range pool.Status() {
		if row.Kind == "node" {
			byAlias[row.Alias] = row
		}
	}

	if g := byAlias["direct-gpu"].GPU; !g.Known || g.Vendor != gpuVendorNV || g.Available != 2 || g.Total != 4 {
		t.Fatalf("direct-gpu GPU = %+v, want nv 2/4", g)
	}
	if byAlias["direct-gpu"].State != "connected" {
		t.Fatalf("direct-gpu should auto-connect, state = %q", byAlias["direct-gpu"].State)
	}
	if g := byAlias["nmz28"].GPU; !g.Known || g.Vendor != gpuVendorHygon || g.Available != 2 || g.Total != 3 || g.FromHost != "" {
		t.Fatalf("nmz28 GPU = %+v, want hygon 2/3", g)
	}
	if byAlias["nmz28"].Probe.at.IsZero() {
		t.Fatal("nmz28 should record probe pass after successful direct GPU probe")
	}
	if g := byAlias["nmz28-ctr"].GPU; !g.Known || g.Vendor != gpuVendorHygon || g.Available != 2 || g.Total != 3 || g.FromHost != "nmz28" {
		t.Fatalf("nmz28-ctr GPU = %+v, want inherited hygon 2/3 from nmz28", g)
	}
	if !byAlias["nmz28-ctr"].Probe.at.IsZero() {
		t.Fatal("nmz28-ctr inherited GPU status without running inside container, so Probe.at should remain zero")
	}
	if g := byAlias["solo-ctr"].GPU; !g.Known || g.Vendor != gpuVendorNV || g.Available != 1 || g.Total != 2 || g.FromHost != "" {
		t.Fatalf("solo-ctr GPU = %+v, want nv 1/2 from container", g)
	}
	if byAlias["solo-ctr"].Probe.at.IsZero() {
		t.Fatal("solo-ctr should record probe pass after successful direct GPU probe")
	}
	if g := byAlias["off-node"].GPU; g.Known || g.Total != 0 {
		t.Fatalf("off-node GPU should be empty, got %+v", g)
	}
	if g := byAlias["direct-pw"].GPU; g.Known || g.Total != 0 {
		t.Fatalf("direct-pw GPU should be empty, got %+v", g)
	}
}

func TestGPUPollIntervalConfigAndHotReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	raw := `[daemon]
port = 8765

[hosts]
allowed = ["*"]

[host.dev1]
via = "direct"
address = "127.0.0.1"
user = "fixture"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Daemon.GPUPollInterval != 300 {
		t.Fatalf("default GPUPollInterval = %v, want 300", cfg.Daemon.GPUPollInterval)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "", 60*time.Second, true, false)
	if got := b.CurrentGPUPollInterval(); got != 300 {
		t.Fatalf("CurrentGPUPollInterval = %d, want 300", got)
	}
	msg, err := b.SetGPUPollInterval(120)
	if err != nil || !strings.Contains(msg, "2 分钟") {
		t.Fatalf("SetGPUPollInterval(120) = %q, %v", msg, err)
	}
	if got := b.CurrentGPUPollInterval(); got != 120 {
		t.Fatalf("CurrentGPUPollInterval after update = %d, want 120", got)
	}

	// Verify Pool.Apply hot-reloads gpu_poll_interval without flagging daemon restart.
	pool := newPool(cfg, nil)
	updatedCfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := pool.Apply(updatedCfg)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(res.Restart, "daemon") {
		t.Fatalf("changing gpu_poll_interval should not require daemon restart: %+v", res.Restart)
	}
	if got := pool.GPUPollInterval(); got != 120 {
		t.Fatalf("pool.GPUPollInterval() after Apply = %v, want 120", got)
	}

	if msg, err := b.SetGPUPollInterval(0); err != nil || !strings.Contains(msg, "关闭") {
		t.Fatalf("SetGPUPollInterval(0) = %q, %v", msg, err)
	}
	if got := b.CurrentGPUPollInterval(); got != 0 {
		t.Fatalf("CurrentGPUPollInterval after disable = %d, want 0", got)
	}
}

func TestFormatGPUPollSummary(t *testing.T) {
	if got := formatGPUPollSummary(GPUPollSummary{
		WithCards: 9, TotalAvail: 67, TotalCards: 72,
		HygonNodes: 8, HygonAvail: 60, HygonTotal: 64,
		NVNodes: 1, NVAvail: 7, NVTotal: 8,
		Failed: 4, Skipped: 6,
	}); got != "DCU 60/64（8 节点） · NV 7/8（1 节点） · 失败 4 · 跳过 6" {
		t.Fatalf("mixed summary = %q", got)
	}
	if got := formatGPUPollSummary(GPUPollSummary{
		WithCards: 2, TotalAvail: 14, TotalCards: 16,
		HygonNodes: 2, HygonAvail: 14, HygonTotal: 16,
	}); got != "DCU 14/16（2 节点）" {
		t.Fatalf("hygon-only summary = %q", got)
	}
	if got := formatGPUPollSummary(GPUPollSummary{
		NoCards: 2, Failed: 1,
	}); got != "有卡节点 0 · 无卡 2 · 失败 1" {
		t.Fatalf("empty summary = %q", got)
	}
}

func TestContainerHostMapIsolatesSSHPortsAndVia(t *testing.T) {
	cfg := &config{
		Bastions: map[string]bastionConfig{
			"jump": {Host: "10.0.0.1", Port: 22, User: "jump", Auth: "key"},
		},
		Nodes: map[string]node{
			"hop-2222":     {Via: "hop", Bastion: "jump", Access: "full", Node: "10.0.0.5", Port: 2222},
			"ctr-2222":     {Via: "hop", Bastion: "jump", Access: "full", Node: "10.0.0.5", Port: 2222, Container: "c1"},
			"ctr-2223":     {Via: "hop", Bastion: "jump", Access: "full", Node: "10.0.0.5", Port: 2223, Container: "c2"},
			"hop-default":  {Via: "hop", Bastion: "jump", Access: "full", Node: "10.0.0.6"},
			"ctr-port22":   {Via: "hop", Bastion: "jump", Access: "full", Node: "10.0.0.6", Port: 22, Container: "c3"},
			"bast-2222":    {Via: "bastion", Bastion: "jump", Access: "full", Address: "10.0.0.5", Port: 2222},
			"bast-ctr-22":  {Via: "bastion", Bastion: "jump", Access: "full", Address: "10.0.0.7", Port: 22, Container: "c4"},
			"bast-host-0":  {Via: "bastion", Bastion: "jump", Access: "full", Address: "10.0.0.7"},
			"bast-ctr-223": {Via: "bastion", Bastion: "jump", Access: "full", Address: "10.0.0.7", Port: 2223, Container: "c5"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	got := containerHostMap(cfg)
	if got["ctr-2222"] != "hop-2222" {
		t.Fatalf("ctr-2222 should match hop-2222 on same port, got %q", got["ctr-2222"])
	}
	if _, ok := got["ctr-2223"]; ok {
		t.Fatalf("ctr-2223 on port 2223 must not inherit GPU status from port 2222 host, got %q", got["ctr-2223"])
	}
	if _, ok := got["ctr-port22"]; ok {
		t.Fatalf("hop container with explicit port 22 must not match hop host with implicit port 0, got %q", got["ctr-port22"])
	}
	if got["bast-ctr-22"] != "bast-host-0" {
		t.Fatalf("bastion container on port 22 should match bastion host with default port 22, got %q", got["bast-ctr-22"])
	}
	if _, ok := got["bast-ctr-223"]; ok {
		t.Fatalf("bastion container on port 2223 must not match bastion host on port 22, got %q", got["bast-ctr-223"])
	}
}

func TestLazyServiceSkipsAutoGPUPollButAllowsManualRefresh(t *testing.T) {
	var gpuCmdCalls atomic.Int32
	directGPU := startAdminSSH(t, "", func(cmd string) testExecution {
		gpuCmdCalls.Add(1)
		return testExecution{
			known:  true,
			stdout: "__NV__\n0, 46068\n4, 46068\n",
		}
	})
	dh, dpStr, err := net.SplitHostPort(directGPU.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	raw := `[daemon]
port = 8765
gpu_poll_interval = 1

[hosts]
allowed = ["*"]

[host.lazy-gpu]
via = "direct"
address = "` + dh + `"
port = ` + dpStr + `
user = "fixture"
auth = "key"
key = "` + filepath.ToSlash(directGPU.key) + `"
known_hosts = "` + filepath.ToSlash(directGPU.trust) + `"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := newDesktopBackend(ctx, cfgPath, "127.0.0.1:0", 10*time.Second, true, false)
	if _, err := b.Start(nil, nil); err != nil {
		t.Fatalf("Start(lazy=true) failed: %v", err)
	}
	defer func() { _ = b.Stop() }()

	time.Sleep(300 * time.Millisecond)
	if calls := gpuCmdCalls.Load(); calls != 0 {
		t.Fatalf("expected 0 eager GPU poll connections in -lazy mode, got %d", calls)
	}

	msg, err := b.RefreshGPU(ctx)
	if err != nil {
		t.Fatalf("manual RefreshGPU failed in -lazy mode: %v", err)
	}
	if !strings.Contains(msg, "NV 2/2") {
		t.Fatalf("unexpected manual RefreshGPU summary: %q", msg)
	}
	if calls := gpuCmdCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 GPU probe after manual RefreshGPU, got %d", calls)
	}
}

func TestPollGPUDiscardsStaleResultAfterHotReload(t *testing.T) {
	oldStarted := make(chan struct{})
	stableStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	releaseStable := make(chan struct{})
	var oldOnce, stableOnce sync.Once

	jump := startAdminSSH(t, "", func(cmd string) testExecution {
		if strings.Contains(cmd, "'worker-old'") {
			oldOnce.Do(func() { close(oldStarted) })
			<-releaseOld
			return testExecution{
				known:  true,
				stdout: "__NV__\n0, 46068\n4, 46068\n",
			}
		}
		if strings.Contains(cmd, "'worker-stable'") {
			stableOnce.Do(func() { close(stableStarted) })
			<-releaseStable
			return testExecution{
				known:  true,
				stdout: "__NV__\n0, 46068\n4, 46068\n",
			}
		}
		return testExecution{known: true}
	})

	jh, jpStr, err := net.SplitHostPort(jump.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	jp, _ := strconv.ParseUint(jpStr, 10, 16)

	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, HeartbeatInterval: 60, GPUPollInterval: 300},
		Bastions: map[string]bastionConfig{
			"online": {Host: jh, Port: uint16(jp), User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust},
		},
		Nodes: map[string]node{
			"gpu-node":     {Via: "hop", Bastion: "online", Access: "full", Node: "worker-old"},
			"gpu-ctr":      {Via: "hop", Bastion: "online", Access: "full", Node: "worker-old", Container: "box1"},
			"stable-host":  {Via: "hop", Bastion: "online", Access: "full", Node: "worker-stable"},
			"reloaded-ctr": {Via: "hop", Bastion: "online", Access: "full", Node: "worker-stable", Container: "box2"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, nil)
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := pool.getBastion(ctx, "online"); err != nil {
		t.Fatalf("getBastion failed: %v", err)
	}

	pollDone := make(chan error, 1)
	go func() {
		_, err := pool.PollGPU(ctx)
		pollDone <- err
	}()

	select {
	case <-oldStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worker-old GPU probe to start")
	}
	select {
	case <-stableStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worker-stable GPU probe to start")
	}

	// Hot-reload gpu-node to a different worker and reloaded-ctr to a different container
	// while probes for worker-old and worker-stable are still in flight.
	next := pool.Snapshot()
	updatedHost := next.Nodes["gpu-node"]
	updatedHost.Node = "worker-new"
	next.Nodes["gpu-node"] = updatedHost
	updatedCtr := next.Nodes["reloaded-ctr"]
	updatedCtr.Container = "box2-new"
	next.Nodes["reloaded-ctr"] = updatedCtr
	if _, err := pool.Apply(next); err != nil {
		t.Fatalf("Pool.Apply failed: %v", err)
	}

	close(releaseOld)
	close(releaseStable)

	if err := <-pollDone; err != nil {
		t.Fatalf("PollGPU failed: %v", err)
	}

	byAlias := map[string]NodeStatus{}
	for _, row := range pool.Status() {
		if row.Kind == "node" {
			byAlias[row.Alias] = row
		}
	}

	if g := byAlias["gpu-node"].GPU; g.Known || g.Total != 0 || g.Error != "" {
		t.Fatalf("hot-reloaded gpu-node received stale GPU status: %+v", g)
	}
	if !byAlias["gpu-node"].Probe.at.IsZero() {
		t.Fatalf("hot-reloaded gpu-node should not be marked verified by stale probe: %+v", byAlias["gpu-node"].Probe)
	}
	if g := byAlias["gpu-ctr"].GPU; g.Known || g.Total != 0 || g.FromHost != "" {
		t.Fatalf("gpu-ctr received stale inherited GPU status from hot-reloaded parent: %+v", g)
	}
	if g := byAlias["stable-host"].GPU; !g.Known || g.Vendor != gpuVendorNV || g.Available != 2 || g.Total != 2 {
		t.Fatalf("unchanged stable-host did not receive its GPU status: %+v", g)
	}
	if byAlias["stable-host"].Probe.at.IsZero() {
		t.Fatal("unchanged stable-host should record probe pass")
	}
	if g := byAlias["reloaded-ctr"].GPU; g.Known || g.Total != 0 || g.FromHost != "" {
		t.Fatalf("hot-reloaded container received stale inherited GPU status: %+v", g)
	}
}

func TestParseGPUProbeOutputOccupancy(t *testing.T) {
	t.Run("hygon real docker mounts and skip launcher pid", func(t *testing.T) {
		out := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,98288,97786
card1,98288,97876
card2,98288,4
__GPU_HY_PROCS__
PIDs for KFD processes:

PID: 693326
	HCU Index: 
	VRAM USED(MiB): 0

PID: 693787
	HCU Index: ['0'] 
	VRAM USED(MiB): 97783

PID: 693788
	HCU Index: ['1'] 
	VRAM USED(MiB): 97873
__GPU_PS__
693326	root	4b8a5c8564bae4284580d5ec009dadd9fcddd764bea1a58dfe2705077b051ab3	python -m torch.distributed.run
693787	root	4b8a5c8564bae4284580d5ec009dadd9fcddd764bea1a58dfe2705077b051ab3	/usr/bin/python -u /public/home/yongshk/2026/paired32_entry.py
693788	root	4b8a5c8564bae4284580d5ec009dadd9fcddd764bea1a58dfe2705077b051ab3	/usr/bin/python -u /public/home/yongshk/2026/paired32_entry.py
__GPU_DOCKER__
4b8a5c8564bae4284580d5ec009dadd9fcddd764bea1a58dfe2705077b051ab3	/yongshk_i3b	root	/opt/hyhal;/public/home/yongshk/2026;	/public/home/yongshk/2026=yongshk;
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if st.Available != 1 || st.Total != 3 || st.Vendor != gpuVendorHygon {
			t.Fatalf("unexpected summary: %+v", st)
		}
		if len(st.Cards) != 3 || st.Cards[0].Free || !st.Cards[2].Free {
			t.Fatalf("unexpected cards: %+v", st.Cards)
		}
		if len(st.Processes) != 2 {
			t.Fatalf("expected 2 active processes (launcher skipped), got %d: %+v", len(st.Processes), st.Processes)
		}
		p0 := st.Processes[0]
		if p0.PID != 693787 || !slices.Equal(p0.Cards, []int{0}) || p0.User != "yongshk" || p0.OSUser != "root" || p0.Container != "yongshk_i3b" || p0.ContainerID != "4b8a5c8564ba" {
			t.Fatalf("unexpected process[0]: %+v", p0)
		}
	})

	t.Run("hygon and rocm preserve unmapped unknown-VRAM PID while skipping explicit 0 MiB launcher", func(t *testing.T) {
		now := time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC)
		hyOut := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,65520,4
__GPU_HY_PROCS__
PID: 10001
	HCU Index: 
	VRAM USED(MiB): 0

PID: 10002
	HCU Index: 
`
		st, err := parseGPUProbeOutput(hyOut, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		st.UpdatedAt = now
		if len(st.Processes) != 1 || st.Processes[0].PID != 10002 || st.Processes[0].UsedMiB != -1 || len(st.Processes[0].Cards) != 0 {
			t.Fatalf("expected unknown-VRAM unmapped PID 10002 preserved and 0-MiB launcher 10001 skipped, got %+v", st.Processes)
		}
		eval := evaluateHostGPU(st, now, 10*time.Minute, nil, now, true, false)
		if !eval.HasUnmappedProcess || len(eval.CandidateGPUIDs) != 0 || len(eval.UnknownGPUIDs) != 1 || eval.Cards[0].UnknownReason != "unmapped_process" {
			t.Fatalf("unmapped unknown-VRAM PID must prevent candidate classification, got %+v", eval)
		}

		rocmProcs := parseHygonPIDs("PID   PROCESS NAME   GPU(s)   VRAM USED   SDMA USED   CU OCCUPANCY\n20001 python 0 0 0 0\n20002 worker 0 N/A 0 0\n", "")
		if len(rocmProcs) != 1 || rocmProcs[0].PID != 20002 || rocmProcs[0].UsedMiB != -1 {
			t.Fatalf("rocm-smi parser must keep unknown-VRAM PID 20002 and drop 0-byte 20001, got %+v", rocmProcs)
		}
	})

	t.Run("hygon chmod 700 mount path skips shared model dir", func(t *testing.T) {
		out := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,65520,59839
__GPU_HY_PROCS__
PID: 2325171
	HCU Index: ['0']
	VRAM USED(MiB): 59839
__GPU_PS__
2325171	root	86801e606d29786f7784841809777272074e48483206ce8032ce41243af8fff3	sglang::scheduler_TP0
__GPU_DOCKER__
86801e606d29786f7784841809777272074e48483206ce8032ce41243af8fff3	/glm53-tune-eval		/opt/hyhal;/public/opendas/DL_DATA/llm-models/GLM-5.3;/parastor/share/songjiajun/glm53;	/public/opendas/DL_DATA/llm-models/GLM-5.3=modeladmin;
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if len(st.Processes) != 1 {
			t.Fatalf("expected 1 process, got %+v", st.Processes)
		}
		if st.Processes[0].User != "songjiajun" || st.Processes[0].Container != "glm53-tune-eval" {
			t.Fatalf("expected songjiajun/glm53-tune-eval, got %+v", st.Processes[0])
		}
	})

	t.Run("hygon docker denied and shared-only container fallbacks", func(t *testing.T) {
		out := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,98288,50000
card1,98288,50000
card2,98288,50000
__GPU_HY_PROCS__
PID: 1001
	HCU Index: ['0']
	VRAM USED(MiB): 50000
PID: 1002
	HCU Index: ['1']
	VRAM USED(MiB): 50000
PID: 1003
	HCU Index: ['2']
	VRAM USED(MiB): 50000
__GPU_PS__
1001	root	aaaaaaaaaaaa111111111111	python /public/home/alice/run.py
1002	root	bbbbbbbbbbbb222222222222	sglang::scheduler_TP0
1003	root	cccccccccccc333333333333	python train.py
__GPU_DOCKER__
cccccccccccc333333333333	/openpi-train-v1		/opt/hyhal;/public/opendas/DL_DATA/zhijia;	
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if len(st.Processes) != 3 {
			t.Fatalf("expected 3 processes, got %+v", st.Processes)
		}
		if st.Processes[0].User != "alice" || st.Processes[0].Container != "" || st.Processes[0].ContainerID != "aaaaaaaaaaaa" {
			t.Fatalf("unexpected docker-denied path-inferred process: %+v", st.Processes[0])
		}
		if st.Processes[1].User != "root" || st.Processes[1].Container != "" || st.Processes[1].ContainerID != "bbbbbbbbbbbb" {
			t.Fatalf("unexpected docker-denied root fallback process: %+v", st.Processes[1])
		}
		if st.Processes[2].User != "" || st.Processes[2].OSUser != "root" || st.Processes[2].Container != "openpi-train-v1" {
			t.Fatalf("unexpected shared-only container process: %+v", st.Processes[2])
		}
	})

	t.Run("nvidia 4-column csv bare-metal and mount-owner container", func(t *testing.T) {
		out := `__NV__
0, GPU-aaa, 20000, 46068
1, GPU-bbb, 4, 46068
2, GPU-ccc, 30000, 46068
__GPU_NV_PROCS__
501, GPU-aaa, /usr/bin/python3, 19800
502, GPU-ccc, vllm, [N/A]
__GPU_PS__
501	lvzhen		/usr/bin/python3 train.py
502	root	dddddddddddd444444444444	vllm serve
__GPU_DOCKER__
dddddddddddd444444444444	/vllm-eval		/data/bob_work;	/data/bob_work=bob;
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if st.Available != 1 || st.Total != 3 || st.Vendor != gpuVendorNV || len(st.Cards) != 3 {
			t.Fatalf("unexpected nvidia summary: %+v", st)
		}
		if len(st.Processes) != 2 {
			t.Fatalf("expected 2 nvidia processes, got %+v", st.Processes)
		}
		if st.Processes[0].PID != 501 || !slices.Equal(st.Processes[0].Cards, []int{0}) || st.Processes[0].User != "lvzhen" || st.Processes[0].Container != "" || st.Processes[0].UsedMiB != 19800 {
			t.Fatalf("unexpected nvidia bare-metal process: %+v", st.Processes[0])
		}
		if st.Processes[1].PID != 502 || !slices.Equal(st.Processes[1].Cards, []int{2}) || st.Processes[1].User != "bob" || st.Processes[1].Container != "vllm-eval" || st.Processes[1].UsedMiB != -1 {
			t.Fatalf("unexpected nvidia container process: %+v", st.Processes[1])
		}
	})

	t.Run("rocm-smi tabular fallback with showpidgpus", func(t *testing.T) {
		out := `__HY_CSV__
device,VRAM Total Memory (B),VRAM Total Used Memory (B)
card0,34359738368,17179869184
card1,34359738368,17179869184
__GPU_HY_PROCS__
PID     PROCESS NAME    GPU(s)  VRAM USED       SDMA USED       CU OCCUPANCY
9001    python3         2       17179869184     0               UNKNOWN
__GPU_ROCM_PIDGPUS__
PID 9001 is using 2 DRM device(s): 0 1
__GPU_PS__
9001	charlie		python3 train.py
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if len(st.Processes) != 1 || !slices.Equal(st.Processes[0].Cards, []int{0, 1}) || st.Processes[0].User != "charlie" || st.Processes[0].UsedMiB != 16384 {
			t.Fatalf("unexpected rocm-smi fallback process: %+v", st.Processes)
		}
	})
}

func TestPollNodeGPUAndBackendStatusMapping(t *testing.T) {
	hostSSH := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{
			known: true,
			stdout: `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,98288,60000
card1,98288,4
__GPU_HY_PROCS__
PID: 777
	HCU Index: ['0']
	VRAM USED(MiB): 59900
__GPU_PS__
777	root	1122334455667788	sglang::scheduler_TP0
__GPU_DOCKER__
1122334455667788	/alice-sglang		/public/home/alice/work;	/public/home/alice/work=alice;
`,
		}
	})
	hostAddr, hostPortStr, err := net.SplitHostPort(hostSSH.listener.Addr().String())
	if err != nil {
		t.Fatalf("split host addr: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	raw := `[daemon]
port = 8765
gpu_poll_interval = 0

[hosts]
allowed = ["*"]

[host.dcu01]
via = "direct"
address = "` + hostAddr + `"
port = ` + hostPortStr + `
user = "fixture"
auth = "key"
key = "` + filepath.ToSlash(hostSSH.key) + `"
known_hosts = "` + filepath.ToSlash(hostSSH.trust) + `"
default_cwd = "/tmp"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	b := newDesktopBackend(context.Background(), cfgPath, "127.0.0.1:0", 10*time.Second, true, false)
	if _, err := b.Start(nil, nil); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = b.Stop() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msg, err := b.RefreshNodeGPU(ctx, "dcu01")
	if err != nil {
		t.Fatalf("RefreshNodeGPU failed: %v", err)
	}
	if !strings.Contains(msg, "dcu01 DCU 1/2 可用") {
		t.Fatalf("unexpected RefreshNodeGPU msg: %q", msg)
	}
	st := b.Status()
	if len(st.Nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(st.Nodes))
	}
	n := st.Nodes[0]
	if len(n.GPUCards) != 2 || len(n.GPUProcesses) != 1 {
		t.Fatalf("expected 2 cards and 1 process in desktop.Node, got cards=%+v procs=%+v", n.GPUCards, n.GPUProcesses)
	}
	if n.GPUProcesses[0].User != "alice" || n.GPUProcesses[0].Container != "alice-sglang" {
		t.Fatalf("unexpected mapped GPU process: %+v", n.GPUProcesses[0])
	}
}

func TestGPUAttributionEdgeCases(t *testing.T) {
	t.Run("shared mounts without trailing slash and top-level roots are ignored", func(t *testing.T) {
		sharedPaths := []string{
			"/",
			"/opt/hyhal",
			"/data",
			"/data0",
			"/data1",
			"/data2",
			"/mnt",
			"/storage",
			"/parastor",
			"/parastor/share",
			"/public",
			"/public/home",
			"/public4/home",
			"/data0/models",
			"/data1/datasets",
			"/data0/llm-models",
			"/public/opendas",
			"/dl_data",
			"/parastor/share/checkpoints",
			"/parastor/share/eval",
			"/parastor/share/results",
			"/parastor/share/scripts",
			"/parastor/share/bench",
			"/parastor/share/models",
			"/public/opendas/DL_DATA/llm-models/GLM-5.3",
		}
		for _, p := range sharedPaths {
			if !isSharedOrSystemMount(p) {
				t.Errorf("isSharedOrSystemMount(%q) = false, want true", p)
			}
		}
		personalPaths := []string{
			"/data/bob_work",
			"/data0/alice_exp",
			"/public/home/alice/work",
			"/public/home/alice/models",
			"/home/bob/datasets",
			"/home/bob/hf_cache",
			"/users/charlie/models",
			"/parastor/share/songjiajun/glm53",
			"/parastor/share/songjiajun/weights",
		}
		for _, p := range personalPaths {
			if isSharedOrSystemMount(p) {
				t.Errorf("isSharedOrSystemMount(%q) = true, want false", p)
			}
		}

		// End-to-end parse check: container mounting only /data0/models (no trailing slash) owned by modeladmin
		// and /data0 owned by ops must NOT blame modeladmin or ops.
		out := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,98288,50000
__GPU_HY_PROCS__
PID: 4001
	HCU Index: ['0']
	VRAM USED(MiB): 50000
__GPU_PS__
4001	root	aaaa1111bbbb2222cccc3333	vllm serve /models/qwen
__GPU_DOCKER__
aaaa1111bbbb2222cccc3333	/shared-vllm		/opt/hyhal;/data0;/data0/models;/data1/datasets;/data0/llm-models;/public/opendas;/dl_data;	/data0=ops;/data0/models=modeladmin;/data1/datasets=dataadmin;/public/opendas=ops;
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if len(st.Processes) != 1 {
			t.Fatalf("expected 1 process, got %+v", st.Processes)
		}
		if st.Processes[0].User != "" || st.Processes[0].Container != "shared-vllm" {
			t.Fatalf("shared-only mounts misattributed user: %+v", st.Processes[0])
		}
	})

	t.Run("container UID 1000 collision does not trust host osUser", func(t *testing.T) {
		// Host stat -c '%U' returns "alice" (host UID 1000), while container is bob-vllm mounting /public/home/bob/work.
		out := `__HY_CSV__
device,vram Total Memory (MiB),vram Total Used Memory (MiB)
card0,98288,50000
card1,98288,50000
__GPU_HY_PROCS__
PID: 5001
	HCU Index: ['0']
	VRAM USED(MiB): 50000
PID: 5002
	HCU Index: ['1']
	VRAM USED(MiB): 50000
__GPU_PS__
5001	alice	1111aaaa2222bbbb3333cccc	vllm serve /models/glm
5002	alice	4444dddd5555eeee6666ffff	vllm serve /models/glm
__GPU_DOCKER__
1111aaaa2222bbbb3333cccc	/bob-vllm		/data0/models;/public/home/bob/work;	/data0/models=modeladmin;/public/home/bob/work=bob;
4444dddd5555eeee6666ffff	/anon-vllm		/data0/models;	/data0/models=modeladmin;
`
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if len(st.Processes) != 2 {
			t.Fatalf("expected 2 processes, got %+v", st.Processes)
		}
		if st.Processes[0].User != "bob" || st.Processes[0].OSUser != "alice" || st.Processes[0].Container != "bob-vllm" {
			t.Fatalf("expected bob (not colliding host alice), got %+v", st.Processes[0])
		}
		if st.Processes[1].User != "" || st.Processes[1].OSUser != "alice" || st.Processes[1].Container != "anon-vllm" {
			t.Fatalf("expected empty user (display container name) on shared-only colliding UID, got %+v", st.Processes[1])
		}
	})

	t.Run("multi-user container disambiguation and conflict refusal", func(t *testing.T) {
		sharedMounts := []string{"/public/home/alice/work", "/public/home/bob/work"}
		owners := map[string]string{"/public/home/alice/work": "alice", "/public/home/bob/work": "bob"}

		// 1. Command personal path resolves shared container process directly.
		if got := resolveGPUProcessUser("root", "python /public/home/bob/eval.py", true, &gpuDockerInfo{
			name: "team-shared", mounts: sharedMounts, mountOwners: owners,
		}); got != "bob" {
			t.Fatalf("command personal path got %q, want bob", got)
		}

		// 2. Container name disambiguates conflicting mounts (boundary-aware: "lin-vllm" matches "lin", not "li").
		if got := resolveGPUProcessUser("root", "python train.py", true, &gpuDockerInfo{
			name: "lin-vllm",
			mounts: []string{"/public/home/li/work", "/public/home/lin/work"},
		}); got != "lin" {
			t.Fatalf("container name disambiguation got %q, want lin", got)
		}

		// 3. Named configUser disambiguates conflicting mounts when container name is generic.
		if got := resolveGPUProcessUser("root", "python train.py", true, &gpuDockerInfo{
			name: "team-shared", configUser: "bob:1000", mounts: sharedMounts, mountOwners: owners,
		}); got != "bob" {
			t.Fatalf("configUser disambiguation got %q, want bob", got)
		}

		// 4. Unresolvable multi-user conflict returns "" rather than blaming the first mount ("alice").
		if got := resolveGPUProcessUser("root", "python train.py", true, &gpuDockerInfo{
			name: "team-shared", mounts: sharedMounts, mountOwners: owners,
		}); got != "" {
			t.Fatalf("unresolvable multi-user mount conflict got %q, want empty", got)
		}

		// 5. Unresolvable multi-user mountOwners conflict also returns "".
		if got := resolveGPUProcessUser("root", "python train.py", true, &gpuDockerInfo{
			name:        "team-data",
			mounts:      []string{"/data/exp_a", "/data/exp_b"},
			mountOwners: map[string]string{"/data/exp_a": "alice", "/data/exp_b": "bob"},
		}); got != "" {
			t.Fatalf("unresolvable multi-user owner conflict got %q, want empty", got)
		}
	})

	t.Run("parastor share command flags do not hijack container attribution", func(t *testing.T) {
		// Defect A: /alice-sglang mounting /public/home/alice/work and serving a model from /parastor/share/Qwen3-235B
		// must attribute to alice, NOT Qwen3-235B.
		aliceCtr := &gpuDockerInfo{
			name:        "alice-sglang",
			mounts:      []string{"/opt/hyhal", "/public/home/alice/work"},
			mountOwners: map[string]string{"/public/home/alice/work": "alice"},
		}
		if got := resolveGPUProcessUser("root", "python3 -m sglang.launch_server --model-path /parastor/share/Qwen3-235B", true, aliceCtr); got != "alice" {
			t.Fatalf("alice-sglang with --model-path /parastor/share/Qwen3-235B got %q, want alice", got)
		}

		// Container with only shared mounts and --model-path /parastor/share/Qwen3-235B must return "" (display container name).
		sharedCtr := &gpuDockerInfo{
			name:   "shared-sglang",
			mounts: []string{"/opt/hyhal", "/data0/models"},
		}
		if got := resolveGPUProcessUser("root", "python3 -m sglang.launch_server --model-path /parastor/share/Qwen3-235B", true, sharedCtr); got != "" {
			t.Fatalf("shared-sglang with --model-path /parastor/share/Qwen3-235B got %q, want empty", got)
		}
		// Even a lowercase uncorroborated /parastor/share/ path in command alone must not invent a username.
		if got := resolveGPUProcessUser("root", "python3 /parastor/share/some_project/run.py", true, sharedCtr); got != "" {
			t.Fatalf("shared-sglang with uncorroborated /parastor/share/ command got %q, want empty", got)
		}

		// Mounting /parastor/share/Qwen3-235B: without stat owner -> ""; with stat owner "bob" -> "bob".
		if got := resolveGPUProcessUser("root", "vllm serve", true, &gpuDockerInfo{
			name:   "qwen-serve",
			mounts: []string{"/parastor/share/Qwen3-235B"},
		}); got != "" {
			t.Fatalf("unowned /parastor/share/Qwen3-235B mount got %q, want empty", got)
		}
		if got := resolveGPUProcessUser("root", "vllm serve", true, &gpuDockerInfo{
			name:        "qwen-serve",
			mounts:      []string{"/parastor/share/Qwen3-235B"},
			mountOwners: map[string]string{"/parastor/share/Qwen3-235B": "bob"},
		}); got != "bob" {
			t.Fatalf("owned /parastor/share/Qwen3-235B mount got %q, want bob", got)
		}

		// Multi-user mount conflict CAN still use /parastor/share/<candidate> in command when it matches a candidate.
		if got := resolveGPUProcessUser("root", "python3 /parastor/share/bob/eval.py --model-path /parastor/share/Qwen3-235B", true, &gpuDockerInfo{
			name:   "team-shared",
			mounts: []string{"/public/home/alice/work", "/public/home/bob/work"},
		}); got != "bob" {
			t.Fatalf("multi-user conflict disambiguated by /parastor/share/bob got %q, want bob", got)
		}

		// Personal subdirectories containing models/datasets/hf_cache/weights still attribute to their user.
		for _, tc := range []struct {
			mount string
			want  string
		}{
			{"/public/home/alice/models", "alice"},
			{"/home/bob/datasets", "bob"},
			{"/home/bob/hf_cache", "bob"},
			{"/parastor/share/songjiajun/weights", "songjiajun"},
		} {
			got := resolveGPUProcessUser("root", "vllm serve", true, &gpuDockerInfo{
				name:   "serve-box",
				mounts: []string{"/opt/hyhal", tc.mount},
			})
			if got != tc.want {
				t.Errorf("personal subdir mount %q got %q, want %q", tc.mount, got, tc.want)
			}
		}

		// Docker denied with /parastor/share/Qwen3-235B in command must not treat Qwen3-235B as user.
		if got := resolveGPUProcessUser("root", "python3 -m sglang.launch_server --model-path /parastor/share/Qwen3-235B", true, nil); got != "root" {
			t.Fatalf("docker-denied /parastor/share/Qwen3-235B got %q, want root", got)
		}
	})

	t.Run("parastor share generic segments and owner cross-check", func(t *testing.T) {
		for _, pathStr := range []string{
			"/parastor/share/checkpoints/model.pt",
			"/parastor/share/eval/run.py",
			"/parastor/share/results/out.json",
			"/parastor/share/output/log.txt",
			"/parastor/share/scripts/bench.sh",
			"/parastor/share/configs/a.yaml",
			"/parastor/share/images/img.sif",
			"/parastor/share/bench/polyglot",
		} {
			if got := extractWeakShareMountUser(pathStr); got != "" {
				t.Errorf("extractWeakShareMountUser(%q) = %q, want empty", pathStr, got)
			}
		}

		// Arbitrary project folder under /parastor/share/ with stat owner cross-validation.
		ctr := &gpuDockerInfo{
			name:        "glm-eval",
			mounts:      []string{"/parastor/share/checkpoints", "/parastor/share/glm53_proj"},
			mountOwners: map[string]string{"/parastor/share/glm53_proj": "songjiajun"},
		}
		if got := resolveGPUProcessUser("root", "sglang::scheduler_TP0", true, ctr); got != "songjiajun" {
			t.Fatalf("parastor project folder owner cross-check got %q, want songjiajun", got)
		}

		// Docker denied in container: strict command home path beats potentially colliding osUser.
		if got := resolveGPUProcessUser("alice", "python /public/home/bob/run.py", true, nil); got != "bob" {
			t.Fatalf("docker-denied command path got %q, want bob", got)
		}
		if got := resolveGPUProcessUser("alice", "sglang::scheduler_TP0", true, nil); got != "alice" {
			t.Fatalf("docker-denied osUser fallback got %q, want alice", got)
		}
	})

	t.Run("hy-smi percent VRAM line does not overwrite MiB", func(t *testing.T) {
		out := strings.Join([]string{
			"__HY_CSV__",
			"device,vram Total Memory (MiB),vram Total Used Memory (MiB)",
			"card0,147440,146370",
			"__GPU_HY_PROCS__",
			"PID: 1897397",
			"\tHCU Index: ['0']",
			"\tVRAM USED(MiB): 145",
			"\tVRAM USED(%): 0",
			"PID: 1898531",
			"\tHCU Index: ['0']",
			"\tVRAM USED(MiB): 146238",
			"\tVRAM USED(%): 99",
			"__GPU_PS__",
			"1897397\troot\tc82bc76a7fa5a09ff8408b5aa\t/usr/bin/python3 /usr/local/bin/sglang serve",
			"1898531\troot\tc82bc76a7fa5a09ff8408b5aa\tsglang::scheduler_ATTN_CP0_TP0_EP0",
			"__GPU_DOCKER__",
			"c82bc76a7fa5a09ff8408b5aa\t/hqd-w4a8-dp8ep8\t\t/opt/hyhal;\t",
		}, "\n")
		st, err := parseGPUProbeOutput(out, 0, "")
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v", err)
		}
		if len(st.Processes) != 2 {
			t.Fatalf("expected 2 processes, got %+v", st.Processes)
		}
		if st.Processes[0].UsedMiB != 145 || st.Processes[1].UsedMiB != 146238 {
			t.Fatalf("percent line overwrote MiB: %+v", st.Processes)
		}
	})
}

func TestPollGPUAndPollNodeGPUCancelPreservesExistingStatus(t *testing.T) {
	var callNum atomic.Int32
	blockStarted := make(chan struct{}, 4)
	releaseBlock := make(chan struct{})

	jump := startAdminSSH(t, "", func(cmd string) testExecution {
		n := callNum.Add(1)
		if n == 1 {
			return testExecution{
				known:  true,
				stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,60000\ncard1,98288,4\n",
			}
		}
		blockStarted <- struct{}{}
		<-releaseBlock
		return testExecution{
			known:  true,
			stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,4\ncard1,98288,4\n",
		}
	})
	defer close(releaseBlock)

	jh, jpStr, err := net.SplitHostPort(jump.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	jp, _ := strconv.ParseUint(jpStr, 10, 16)

	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, HeartbeatInterval: 60, GPUPollInterval: 300},
		Bastions: map[string]bastionConfig{
			"online": {Host: jh, Port: uint16(jp), User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust},
		},
		Nodes: map[string]node{
			"dcu01":     {Via: "hop", Bastion: "online", Access: "full", Node: "dcu01"},
			"dcu01-ctr": {Via: "hop", Bastion: "online", Access: "full", Node: "dcu01", Container: "box1"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, nil)
	defer pool.Reset()

	baseCtx, baseCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer baseCancel()
	if _, _, err := pool.getBastion(baseCtx, "online"); err != nil {
		t.Fatalf("getBastion failed: %v", err)
	}

	// Seed valid status on dcu01 and dcu01-ctr.
	if _, _, err := pool.PollNodeGPU(baseCtx, "dcu01"); err != nil {
		t.Fatalf("initial PollNodeGPU failed: %v", err)
	}
	assertValid := func(stage string) {
		t.Helper()
		byAlias := map[string]NodeStatus{}
		for _, row := range pool.Status() {
			if row.Kind == "node" {
				byAlias[row.Alias] = row
			}
		}
		for _, alias := range []string{"dcu01", "dcu01-ctr"} {
			g := byAlias[alias].GPU
			if !g.Known || g.Available != 1 || g.Total != 2 || g.Error != "" {
				t.Fatalf("%s: %s GPU status clobbered: %+v", stage, alias, g)
			}
		}
	}
	assertValid("initial")

	// Cancel PollNodeGPU mid-flight (simulates app/service shutdown canceling caller ctx).
	nodeCtx, nodeCancel := context.WithCancel(baseCtx)
	nodeErrCh := make(chan error, 1)
	go func() {
		_, _, err := pool.PollNodeGPU(nodeCtx, "dcu01")
		nodeErrCh <- err
	}()
	select {
	case <-blockStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second PollNodeGPU to reach SSH")
	}
	nodeCancel()
	if err := <-nodeErrCh; err == nil {
		t.Fatal("expected canceled PollNodeGPU to return error")
	}
	assertValid("after canceled PollNodeGPU")

	// Because the test SSH fixture blocks inside the handler without honoring SIGTERM, canceling
	// ctx may trigger watchOperation's transport close; reconnect bastion before testing PollGPU cancel.
	if _, _, err := pool.getBastion(baseCtx, "online"); err != nil {
		t.Fatalf("getBastion before PollGPU failed: %v", err)
	}
	pollCtx, pollCancel := context.WithCancel(baseCtx)
	pollErrCh := make(chan error, 1)
	go func() {
		_, err := pool.PollGPU(pollCtx)
		pollErrCh <- err
	}()
	select {
	case <-blockStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PollGPU to reach SSH")
	}
	pollCancel()
	if err := <-pollErrCh; err == nil {
		t.Fatal("expected canceled PollGPU to return error")
	}
	assertValid("after canceled PollGPU")
}

func TestSlowPollGPUDoesNotOverwriteNewerPollNodeGPU(t *testing.T) {
	t.Run("slow success does not overwrite newer success", func(t *testing.T) {
		runSlowRace(t, testExecution{
			known:  true,
			stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,80000\ncard1,98288,4\n",
		})
	})

	t.Run("slow failure does not overwrite newer success", func(t *testing.T) {
		runSlowRace(t, testExecution{
			known:  true,
			code:   1,
			stderr: "late probe failure",
		})
	})
}

func runSlowRace(t *testing.T, slowResp testExecution) {
	t.Helper()
	var callNum atomic.Int32
	slowStarted := make(chan struct{}, 2)
	releaseSlow := make(chan struct{})

	directGPU := startAdminSSH(t, "", func(cmd string) testExecution {
		n := callNum.Add(1)
		switch n {
		case 1:
			slowStarted <- struct{}{}
			<-releaseSlow
			return slowResp
		case 2:
			return testExecution{
				known:  true,
				stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,4\ncard1,98288,4\n",
			}
		default:
			return testExecution{known: true, code: 1, stderr: "unexpected call"}
		}
	})

	dh, dpStr, err := net.SplitHostPort(directGPU.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dp, _ := strconv.ParseUint(dpStr, 10, 16)

	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, HeartbeatInterval: 60, GPUPollInterval: 300},
		Nodes: map[string]node{
			"gpu01": {Via: "direct", Access: "full", Auth: "key", User: "fixture", Address: dh, Port: uint16(dp), Key: directGPU.key, KnownHosts: directGPU.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, nil)
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pollDone := make(chan error, 1)
	go func() {
		_, err := pool.PollGPU(ctx)
		pollDone <- err
	}()

	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow PollGPU probe to start")
	}

	st, _, err := pool.PollNodeGPU(ctx, "gpu01")
	if err != nil {
		t.Fatalf("PollNodeGPU failed: %v", err)
	}
	if !st.Known || st.Available != 2 || st.Total != 2 {
		t.Fatalf("unexpected PollNodeGPU result: %+v", st)
	}

	close(releaseSlow)
	if err := <-pollDone; err != nil {
		t.Fatalf("PollGPU failed: %v", err)
	}

	for _, row := range pool.Status() {
		if row.Kind == "node" && row.Alias == "gpu01" {
			if !row.GPU.Known || row.GPU.Available != 2 || row.GPU.Total != 2 || row.GPU.Error != "" {
				t.Fatalf("slow earlier PollGPU overwrote newer PollNodeGPU: got %+v, want known 2/2", row.GPU)
			}
			return
		}
	}
	t.Fatal("gpu01 not found in pool.Status()")
}

func findTestBash() (bashPath string, posixDirs []string) {
	if p, err := exec.LookPath("bash"); err == nil {
		return p, []string{filepath.Dir(p)}
	}
	if runtime.GOOS == "windows" {
		var candidates []string
		if gitPath, err := exec.LookPath("git"); err == nil {
			gitRoot := filepath.Dir(filepath.Dir(gitPath))
			// Prefer usr\bin\bash.exe over bin\bash.exe because Git's bin\bash.exe wrapper
			// prepends /usr/bin ahead of PATH, shadowing test fake executables like stat/ps.
			candidates = append(candidates,
				filepath.Join(gitRoot, "usr", "bin", "bash.exe"),
				filepath.Join(gitRoot, "bin", "bash.exe"),
			)
		}
		candidates = append(candidates,
			`C:\Program Files\Git\usr\bin\bash.exe`,
			`C:\Program Files\Git\bin\bash.exe`,
			`C:\Program Files (x86)\Git\usr\bin\bash.exe`,
			`C:\Program Files (x86)\Git\bin\bash.exe`,
		)
		for _, cand := range candidates {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				dir := filepath.Dir(cand)
				var dirs []string
				dirs = append(dirs, dir)
				root := filepath.Dir(dir)
				if filepath.Base(dir) == "bin" && filepath.Base(root) != "usr" {
					usrBin := filepath.Join(root, "usr", "bin")
					if _, err := os.Stat(usrBin); err == nil {
						dirs = append([]string{usrBin}, dirs...)
					}
				}
				return cand, dirs
			}
		}
	}
	return "", nil
}

func writeFakeExecutable(t *testing.T, dir, name, body string) {
	t.Helper()
	// Always use LF line endings for POSIX shell scripts even on Windows.
	body = strings.ReplaceAll(body, "\r\n", "\n")
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

func runGPUProbeScriptWithFakeEnv(t *testing.T, bashPath string, posixDirs []string, binDir, procDir string) (string, string, int) {
	t.Helper()
	pathParts := append([]string{binDir}, posixDirs...)
	if runtime.GOOS != "windows" {
		pathParts = append(pathParts, "/usr/bin", "/bin")
	}
	env := []string{
		"PATH=" + strings.Join(pathParts, string(os.PathListSeparator)),
		"_GPU_PROC_ROOT=" + filepath.ToSlash(procDir),
		"LC_ALL=C",
	}
	if runtime.GOOS == "windows" {
		if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
			env = append(env, "SystemRoot="+sysRoot)
		}
		if tmp := os.Getenv("TEMP"); tmp != "" {
			env = append(env, "TEMP="+tmp, "TMP="+tmp)
		}
	}
	cmd := exec.Command(bashPath, "-c", gpuProbeScript)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("failed to run bash: %v (stderr=%q)", err, stderr.String())
		}
	}
	return stdout.String(), stderr.String(), exitCode
}

func TestGPUProbeScriptEndToEndWithBash(t *testing.T) {
	bashPath, posixDirs := findTestBash()
	if bashPath == "" {
		t.Skip("bash not available on this host")
	}

	t.Run("hy-smi block format with cgroup docker and UID collision", func(t *testing.T) {
		binDir := t.TempDir()
		procDir := t.TempDir()
		cid := "4b8a5c8564bae4284580d5ec009dadd9fcddd764bea1a58dfe2705077b051ab3"
		for _, pid := range []string{"693326", "693787"} {
			pdir := filepath.Join(procDir, pid)
			if err := os.MkdirAll(pdir, 0o755); err != nil {
				t.Fatal(err)
			}
			cg := "0::/system.slice/docker-" + cid + ".scope\n"
			if err := os.WriteFile(filepath.Join(pdir, "cgroup"), []byte(cg), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		writeFakeExecutable(t, binDir, "hy-smi", `
case "$*" in
  "--showmeminfo vram --csv")
    printf 'device,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,97786\ncard1,98288,4\n'
    ;;
  "--showpids")
    printf 'PIDs for KFD processes:\n\nPID: 693326\n\tHCU Index: \n\tVRAM USED(MiB): 0\n\nPID: 693787\n\tHCU Index: ['\''0'\''] \n\tVRAM USED(MiB): 97783\n'
    ;;
  *)
    exit 1
    ;;
esac`)
		writeFakeExecutable(t, binDir, "stat", `
# Simulate host UID 1000 colliding to "alice" on /proc/693787 while mount owners are bob and modeladmin.
target="$3"
case "$target" in
  */693326) echo "root" ;;
  */693787) echo "alice" ;;
  /public/home/bob/work) echo "bob" ;;
  /data0/models) echo "modeladmin" ;;
  *) echo "root" ;;
esac`)
		writeFakeExecutable(t, binDir, "ps", `
fmt="$2"
pid="$4"
case "$fmt:$pid" in
  args=:693326) echo "python -m torch.distributed.run" ;;
  args=:693787) echo "sglang::scheduler_TP0" ;;
  *) echo "" ;;
esac`)
		writeFakeExecutable(t, binDir, "docker", `
printf '%s|/bob-sglang||/opt/hyhal;/data0/models;/public/home/bob/work;\n' "`+cid+`"`)

		stdout, stderr, code := runGPUProbeScriptWithFakeEnv(t, bashPath, posixDirs, binDir, procDir)
		st, err := parseGPUProbeOutput(stdout, code, stderr)
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !st.Known || st.Vendor != gpuVendorHygon || st.Available != 1 || st.Total != 2 {
			t.Fatalf("unexpected hy-smi summary: %+v\nstdout:\n%s", st, stdout)
		}
		if len(st.Processes) != 1 {
			t.Fatalf("expected 1 active process (launcher skipped), got %+v\nstdout:\n%s", st.Processes, stdout)
		}
		p := st.Processes[0]
		if p.PID != 693787 || !slices.Equal(p.Cards, []int{0}) || p.User != "bob" || p.OSUser != "alice" || p.Container != "bob-sglang" || p.ContainerID != cid[:12] || p.Command != "sglang::scheduler_TP0" {
			t.Fatalf("unexpected end-to-end process: %+v\nstdout:\n%s", p, stdout)
		}
		if !strings.Contains(stdout, "/public/home/bob/work=bob;") || !strings.Contains(stdout, "/data0/models=modeladmin;") {
			t.Fatalf("expected fake stat mount owners in stdout:\n%s", stdout)
		}
	})

	t.Run("hy-smi tabular showpids fallback with showpidgpus", func(t *testing.T) {
		binDir := t.TempDir()
		procDir := t.TempDir()
		writeFakeExecutable(t, binDir, "hy-smi", `
case "$*" in
  "--showmeminfo vram --csv")
    printf 'device,VRAM Total Memory (B),VRAM Total Used Memory (B)\ncard0,34359738368,17179869184\ncard1,34359738368,17179869184\n'
    ;;
  "--showpids")
    printf 'PID     PROCESS NAME    GPU(s)  VRAM USED       SDMA USED       CU OCCUPANCY\n9001    python3         2       17179869184     0               UNKNOWN\n'
    ;;
  "--showpidgpus")
    printf 'PID 9001 is using 2 DRM device(s): 0 1\n'
    ;;
  *)
    exit 1
    ;;
esac`)
		writeFakeExecutable(t, binDir, "stat", `echo "charlie"`)
		writeFakeExecutable(t, binDir, "ps", `
if [ "$2" = "args=" ]; then
  echo "python3 train.py"
fi`)

		stdout, stderr, code := runGPUProbeScriptWithFakeEnv(t, bashPath, posixDirs, binDir, procDir)
		st, err := parseGPUProbeOutput(stdout, code, stderr)
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !st.Known || st.Vendor != gpuVendorHygon || st.Available != 0 || st.Total != 2 {
			t.Fatalf("unexpected tabular hy-smi summary: %+v", st)
		}
		if len(st.Processes) != 1 || st.Processes[0].PID != 9001 || !slices.Equal(st.Processes[0].Cards, []int{0, 1}) || st.Processes[0].User != "charlie" || st.Processes[0].UsedMiB != 16384 {
			t.Fatalf("unexpected tabular hy-smi process: %+v\nstdout:\n%s", st.Processes, stdout)
		}
	})

	t.Run("nvidia-smi end-to-end", func(t *testing.T) {
		binDir := t.TempDir()
		procDir := t.TempDir()
		writeFakeExecutable(t, binDir, "nvidia-smi", `
case "$*" in
  *--query-gpu=*)
    printf '0, GPU-aaa, 20000, 46068\n1, GPU-bbb, 4, 46068\n'
    ;;
  *--query-compute-apps=*)
    printf '501, GPU-aaa, /usr/bin/python3, 19800\n'
    ;;
  *)
    exit 1
    ;;
esac`)
		writeFakeExecutable(t, binDir, "stat", `echo "lvzhen"`)
		writeFakeExecutable(t, binDir, "ps", `
if [ "$2" = "args=" ]; then
  echo "/usr/bin/python3 train.py"
fi`)

		stdout, stderr, code := runGPUProbeScriptWithFakeEnv(t, bashPath, posixDirs, binDir, procDir)
		st, err := parseGPUProbeOutput(stdout, code, stderr)
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !st.Known || st.Vendor != gpuVendorNV || st.Available != 1 || st.Total != 2 {
			t.Fatalf("unexpected nvidia summary: %+v", st)
		}
		if len(st.Processes) != 1 || st.Processes[0].PID != 501 || !slices.Equal(st.Processes[0].Cards, []int{0}) || st.Processes[0].User != "lvzhen" || st.Processes[0].UsedMiB != 19800 {
			t.Fatalf("unexpected nvidia process: %+v\nstdout:\n%s", st.Processes, stdout)
		}
	})

	t.Run("no smi emits __NONE__", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			for _, dir := range append([]string{"/usr/local/bin", "/usr/bin", "/opt/hyhal/bin", "/opt/dtk/bin", "/opt/rocm/bin"}, posixDirs...) {
				for _, bin := range []string{"nvidia-smi", "hy-smi", "rocm-smi"} {
					if st, err := os.Stat(filepath.Join(dir, bin)); err == nil && !st.IsDir() {
						t.Skipf("host has real %s in default probe PATH; skipping __NONE__ assertion", filepath.Join(dir, bin))
					}
				}
			}
		}
		binDir := t.TempDir()
		procDir := t.TempDir()
		stdout, stderr, code := runGPUProbeScriptWithFakeEnv(t, bashPath, posixDirs, binDir, procDir)
		st, err := parseGPUProbeOutput(stdout, code, stderr)
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !st.Known || st.Total != 0 || st.Vendor != "" {
			t.Fatalf("expected known CPU-only node, got %+v", st)
		}
	})

	t.Run("idle hy-smi rejecting --showpidgpus must not mark process probe incomplete", func(t *testing.T) {
		binDir := t.TempDir()
		procDir := t.TempDir()
		writeFakeExecutable(t, binDir, "hy-smi", `
case "$*" in
  *"--showmeminfo vram --csv"*)
    printf 'device,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,65520,4\ncard1,65520,4\n'
    ;;
  *"--showpids"*)
    printf '\n================================= System Management Interface ==================================\nNo KFD PIDs currently running!\n======================================== End of SMI Log ========================================\n'
    ;;
  *"--showpidgpus"*)
    echo "Error: Invalid arguments: --showpidgpus" >&2
    exit 1
    ;;
  *)
    exit 1
    ;;
esac`)
		stdout, stderr, code := runGPUProbeScriptWithFakeEnv(t, bashPath, posixDirs, binDir, procDir)
		st, err := parseGPUProbeOutput(stdout, code, stderr)
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !st.Known || st.Vendor != gpuVendorHygon || st.Available != 2 || st.Total != 2 {
			t.Fatalf("unexpected idle hygon status: %+v", st)
		}
		if st.ProcessProbeIncomplete {
			t.Fatalf("idle hy-smi must NOT set ProcessProbeIncomplete=true, stdout:\n%s", stdout)
		}
		if len(st.Processes) != 0 {
			t.Fatalf("expected 0 processes on idle hy-smi, got %+v", st.Processes)
		}
	})

	t.Run("busy rocm-smi tabular PIDs still requires --showpidgpus and fails closed on error", func(t *testing.T) {
		binDir := t.TempDir()
		procDir := t.TempDir()
		writeFakeExecutable(t, binDir, "rocm-smi", `
case "$*" in
  *"--showmeminfo vram --csv"*)
    printf 'device,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,65520,4\n'
    ;;
  *"--showpids"*)
    printf 'PID   PROCESS NAME   GPU(s)   VRAM USED   SDMA USED   CU OCCUPANCY\n12345 python 1 8589934592 0 10\n'
    ;;
  *"--showpidgpus"*)
    exit 1
    ;;
  *)
    exit 1
    ;;
esac`)
		stdout, stderr, code := runGPUProbeScriptWithFakeEnv(t, bashPath, posixDirs, binDir, procDir)
		st, err := parseGPUProbeOutput(stdout, code, stderr)
		if err != nil {
			t.Fatalf("parseGPUProbeOutput failed: %v\nstdout:\n%s", err, stdout)
		}
		if !st.ProcessProbeIncomplete {
			t.Fatalf("busy rocm-smi tabular output with failing --showpidgpus MUST set ProcessProbeIncomplete=true, stdout:\n%s", stdout)
		}
	})
}
