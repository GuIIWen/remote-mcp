package main

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func decodeFleetResponse(t *testing.T, raw string) fleetStatusResponse {
	t.Helper()
	var resp fleetStatusResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("failed to decode fleet_status JSON: %v\nraw:\n%s", err, raw)
	}
	return resp
}

func TestFleetStatusPhysicalHostDedupAllRoutes(t *testing.T) {
	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 300},
		Bastions: map[string]bastionConfig{
			"jump": {Host: "10.0.0.1", Port: 22, User: "jump", Auth: "key"},
		},
		Nodes: map[string]node{
			// Direct aliases pointing to the same physical machine (port 0 -> 22 vs explicit 22)
			"d-alpha":     {Via: "direct", Address: "192.168.10.20", Port: 22, User: "u", Auth: "key", Access: "full"},
			"d-beta":      {Via: "direct", Address: "192.168.10.20", User: "u", Auth: "key", Access: "read_only"},
			"d-otherport": {Via: "direct", Address: "192.168.10.20", Port: 2222, User: "u", Auth: "key", Access: "full"},
			"d-denied":    {Via: "direct", Address: "192.168.10.20", Port: 22, User: "u", Auth: "key", Access: "full"},
			// Bastion aliases pointing to the same physical machine
			"b-host":     {Via: "bastion", Bastion: "jump", Address: "10.1.0.5", Port: 22, User: "u", Auth: "key", Access: "full"},
			"b-host-alt": {Via: "bastion", Bastion: "jump", Address: "10.1.0.5", User: "u", Auth: "key", Access: "full"},
			// Hop aliases (host + alias + container) pointing to the same physical machine
			"nmz28":     {Via: "hop", Bastion: "jump", Node: "nmz28", Access: "full"},
			"nmz28-dev": {Via: "hop", Bastion: "jump", Node: "nmz28", Access: "full"},
			"nmz28-ctr": {Via: "hop", Bastion: "jump", Node: "nmz28", Container: "sglang-box", Access: "full"},
			// Container-only hop host
			"solo-ctr": {Via: "hop", Bastion: "jump", Node: "solo-host", Container: "box1", Access: "full"},
		},
	}
	cfg.Hosts.Allowed = []string{"d-alpha", "d-beta", "d-otherport", "b-*", "nmz28*", "solo-ctr"}

	pool := newPool(cfg, nil)
	svc := &toolService{pool: pool, timeout: 10 * time.Second}

	raw, err := svc.fleetStatus(context.Background(), fleetStatusArgs{})
	if err != nil {
		t.Fatalf("fleetStatus failed: %v", err)
	}
	resp := decodeFleetResponse(t, raw)
	if len(resp.PhysicalHosts) != 5 {
		t.Fatalf("expected 5 normalized physical hosts, got %d: %+v", len(resp.PhysicalHosts), resp.PhysicalHosts)
	}

	byHost := map[string]fleetHostStatus{}
	for _, h := range resp.PhysicalHosts {
		byHost[h.PhysicalHost] = h
	}

	if h, ok := byHost["d-alpha"]; !ok || strings.Join(h.Aliases, ",") != "d-alpha,d-beta" || h.Route != "direct" {
		t.Fatalf("direct dedup mismatch: %+v", h)
	}
	if _, ok := byHost["d-otherport"]; !ok {
		t.Fatalf("direct different port should stay distinct: %+v", byHost)
	}
	if h, ok := byHost["b-host"]; !ok || strings.Join(h.Aliases, ",") != "b-host,b-host-alt" || h.Route != "bastion" || h.Bastion != "jump" {
		t.Fatalf("bastion dedup mismatch: %+v", h)
	}
	if h, ok := byHost["nmz28"]; !ok || strings.Join(h.Aliases, ",") != "nmz28,nmz28-ctr,nmz28-dev" || h.Route != "hop" {
		t.Fatalf("hop dedup mismatch: %+v", h)
	}
	if h, ok := byHost["solo-ctr"]; !ok || strings.Join(h.Aliases, ",") != "solo-ctr" {
		t.Fatalf("container-only dedup mismatch: %+v", h)
	}

	// Filtering by container alias matches its physical host; unknown/disallowed names produce warnings.
	rawFiltered, err := svc.fleetStatus(context.Background(), fleetStatusArgs{
		Hosts: []string{"nmz28-ctr", "d-denied", "no-such-host"},
	})
	if err != nil {
		t.Fatalf("filtered fleetStatus failed: %v", err)
	}
	filtered := decodeFleetResponse(t, rawFiltered)
	if len(filtered.PhysicalHosts) != 1 || filtered.PhysicalHosts[0].PhysicalHost != "nmz28" {
		t.Fatalf("expected nmz28 via nmz28-ctr filter, got %+v", filtered.PhysicalHosts)
	}
	if len(filtered.Warnings) != 2 {
		t.Fatalf("expected 2 warnings for denied+unknown hosts, got %v", filtered.Warnings)
	}

	// Requesting ONLY invalid/disallowed hosts returns an error.
	if _, err := svc.fleetStatus(context.Background(), fleetStatusArgs{Hosts: []string{"d-denied", "missing"}}); err == nil {
		t.Fatal("expected error when all requested hosts are invalid/disallowed")
	}
}

func TestFleetStatusFreshnessStatesAndProcesses(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 450}, // stale threshold = max(900s, 600s) = 900s
		Nodes: map[string]node{
			"h-known": {Via: "direct", Address: "10.0.0.1", Port: 22, User: "u", Auth: "key", Access: "full"},
			"h-stale": {Via: "direct", Address: "10.0.0.2", Port: 22, User: "u", Auth: "key", Access: "full"},
			"h-error": {Via: "direct", Address: "10.0.0.3", Port: 22, User: "u", Auth: "key", Access: "full"},
			"h-never": {Via: "direct", Address: "10.0.0.4", Port: 22, User: "u", Auth: "key", Access: "full"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, nil)
	pool.mu.Lock()
	pool.gpuStatus["h-known"] = GPUStatus{
		Known:     true,
		Vendor:    gpuVendorHygon,
		Available: 1,
		Total:     2,
		UpdatedAt: now.Add(-120 * time.Second),
		Cards: []GPUCard{
			{Index: 0, UsedMiB: 4, TotalMiB: 98288, UsedPct: -1, Free: true},
			{Index: 1, UsedMiB: 80000, TotalMiB: 98288, UsedPct: -1, Free: false},
		},
		Processes: []GPUProcess{
			{PID: 1001, Cards: []int{1}, UsedMiB: 40000, User: "bob", Container: "ctr-b", Command: "python train.py"},
			{PID: 1002, Cards: []int{1}, UsedMiB: 40000, User: "alice", Container: "ctr-a", Command: "python eval.py"},
		},
	}
	pool.gpuStatus["h-stale"] = GPUStatus{
		Known:     true,
		Vendor:    gpuVendorNV,
		Available: 1,
		Total:     1,
		UpdatedAt: now.Add(-1000 * time.Second), // > 900s stale threshold
		Cards:     []GPUCard{{Index: 0, UsedMiB: 0, TotalMiB: 46068, UsedPct: -1, Free: true}},
	}
	pool.gpuStatus["h-error"] = GPUStatus{
		Known:     false,
		UpdatedAt: now.Add(-30 * time.Second),
		Error:     "ssh timeout",
	}
	pool.mu.Unlock()

	svc := &toolService{
		pool:    pool,
		now:     func() time.Time { return now },
		timeout: 10 * time.Second,
	}

	// Default include_processes=false
	raw, err := svc.fleetStatus(context.Background(), fleetStatusArgs{})
	if err != nil {
		t.Fatalf("fleetStatus failed: %v", err)
	}
	resp := decodeFleetResponse(t, raw)
	if resp.StaleAfterSec != 900 {
		t.Fatalf("StaleAfterSec = %d, want 900", resp.StaleAfterSec)
	}
	if !strings.Contains(resp.Advisory, "vram_low_heuristic") || !strings.Contains(resp.Advisory, "observational only") {
		t.Fatalf("advisory missing non-preemption warning: %q", resp.Advisory)
	}

	byHost := map[string]fleetHostStatus{}
	for _, h := range resp.PhysicalHosts {
		byHost[h.PhysicalHost] = h
	}

	// Verify all 4 freshness states
	hk := byHost["h-known"]
	if hk.State != "known" || hk.ObservedAt == "" || hk.AgeSeconds == nil || *hk.AgeSeconds != 120 {
		t.Fatalf("h-known freshness mismatch: %+v", hk)
	}
	if hk.Processes != nil {
		t.Fatalf("processes should be omitted when include_processes=false: %+v", hk.Processes)
	}
	if len(hk.Cards) != 2 {
		t.Fatalf("expected 2 cards on h-known, got %+v", hk.Cards)
	}
	if !hk.Cards[0].Candidate || !hk.Cards[0].VRAMLowHeuristic || len(hk.CandidateGPUIDs) != 1 || hk.CandidateGPUIDs[0] != 0 {
		t.Fatalf("card 0 mismatch: %+v (cand=%v)", hk.Cards[0], hk.CandidateGPUIDs)
	}
	if hk.Cards[1].ProcessOwner != "alice, bob" || hk.Cards[1].Container != "ctr-a, ctr-b" || hk.Cards[1].Candidate || len(hk.BlockedGPUIDs) != 1 || hk.BlockedGPUIDs[0] != 1 {
		t.Fatalf("card 1 mismatch: %+v (blocked=%v)", hk.Cards[1], hk.BlockedGPUIDs)
	}
	if hk.Cards[1].MemoryUsedPct == nil || *hk.Cards[1].MemoryUsedPct != 81 {
		t.Fatalf("card 1 memory_used_pct mismatch: %+v", hk.Cards[1].MemoryUsedPct)
	}

	hs := byHost["h-stale"]
	if hs.State != "stale" || hs.AgeSeconds == nil || *hs.AgeSeconds != 1000 {
		t.Fatalf("h-stale freshness mismatch: %+v", hs)
	}
	// Stale GPU snapshot must classify its card into unknown_gpu_ids (NEVER candidate_gpu_ids).
	if len(hs.Cards) != 1 || hs.Cards[0].Candidate {
		t.Fatalf("h-stale card mismatch: %+v", hs.Cards)
	}
	if len(hs.CandidateGPUIDs) != 0 || len(hs.UnknownGPUIDs) != 1 || hs.UnknownGPUIDs[0] != 0 {
		t.Fatalf("h-stale must classify stale card as unknown, got cand=%v unknown=%v", hs.CandidateGPUIDs, hs.UnknownGPUIDs)
	}

	he := byHost["h-error"]
	if he.State != "error" || he.Error != "ssh timeout" || he.AgeSeconds == nil || *he.AgeSeconds != 30 {
		t.Fatalf("h-error freshness mismatch: %+v", he)
	}

	hn := byHost["h-never"]
	if hn.State != "never_polled" || hn.ObservedAt != "" || hn.AgeSeconds != nil {
		t.Fatalf("h-never freshness mismatch: %+v", hn)
	}

	// Verify include_processes=true populates processes array
	rawWithProcs, err := svc.fleetStatus(context.Background(), fleetStatusArgs{
		Hosts:            []string{"h-known"},
		IncludeProcesses: true,
	})
	if err != nil {
		t.Fatalf("fleetStatus(include_processes=true) failed: %v", err)
	}
	respProcs := decodeFleetResponse(t, rawWithProcs)
	if len(respProcs.PhysicalHosts) != 1 || respProcs.PhysicalHosts[0].Processes == nil || len(*respProcs.PhysicalHosts[0].Processes) != 2 {
		t.Fatalf("expected 2 processes when include_processes=true, got %+v", respProcs.PhysicalHosts)
	}
}

func TestFleetStatusRefreshDedupsTarget(t *testing.T) {
	var gpuProbes atomic.Int32
	srv := startAdminSSH(t, "", func(cmd string) testExecution {
		gpuProbes.Add(1)
		return testExecution{
			known:  true,
			stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,4\ncard1,98288,4\n",
		}
	})
	h, pStr, err := net.SplitHostPort(srv.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, _ := strconv.ParseUint(pStr, 10, 16)

	var promptCalls atomic.Int32
	prompt := func(context.Context, string, bool) (string, error) {
		promptCalls.Add(1)
		return "", context.Canceled
	}

	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 300},
		Nodes: map[string]node{
			"gpu-a": {Via: "direct", Address: h, Port: uint16(portNum), User: "fixture", Auth: "key", Key: srv.key, KnownHosts: srv.trust, Access: "full"},
			"gpu-b": {Via: "direct", Address: h, Port: uint16(portNum), User: "fixture", Auth: "key", Key: srv.key, KnownHosts: srv.trust, Access: "full"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, prompt)
	defer pool.Reset()

	svc := &toolService{pool: pool, timeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Passing both aliases of the same physical host triggers only ONE SSH GPU probe.
	raw, err := svc.fleetStatus(ctx, fleetStatusArgs{
		Hosts:   []string{"gpu-a", "gpu-b"},
		Refresh: true,
	})
	if err != nil {
		t.Fatalf("fleetStatus(refresh=true) failed: %v", err)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("refresh triggered %d interactive prompts, want 0", promptCalls.Load())
	}
	if gpuProbes.Load() != 1 {
		t.Fatalf("expected 1 deduplicated GPU probe for 2 aliases of same host, got %d", gpuProbes.Load())
	}
	resp := decodeFleetResponse(t, raw)
	if len(resp.PhysicalHosts) != 1 || resp.PhysicalHosts[0].State != "known" {
		t.Fatalf("unexpected refreshed response: %+v", resp)
	}
	if len(resp.PhysicalHosts[0].Cards) != 2 || len(resp.PhysicalHosts[0].CandidateGPUIDs) != 2 {
		t.Fatalf("expected 2 candidate cards after refresh: %+v", resp.PhysicalHosts[0])
	}

	// When PollGPU is already in progress, refresh=true with empty hosts returns cached snapshot + warning instead of hard-failing.
	pool.gpuPolling.Store(true)
	rawBusy, err := svc.fleetStatus(ctx, fleetStatusArgs{Refresh: true})
	pool.gpuPolling.Store(false)
	if err != nil {
		t.Fatalf("fleetStatus(refresh=true) during in-flight poll should return cached snapshot, got err: %v", err)
	}
	busyResp := decodeFleetResponse(t, rawBusy)
	if len(busyResp.Warnings) == 0 || len(busyResp.PhysicalHosts) != 1 || busyResp.PhysicalHosts[0].State != "known" {
		t.Fatalf("expected cached snapshot with warning when poll busy: %+v", busyResp)
	}
}

// Item 15: Previously observed host preserves UpdatedAt -> state="error" when bastion disconnects,
// while never-polled host stays state="never_polled".
func TestFleetStatusPreservesObservationHistoryOnBastionDisconnect(t *testing.T) {
	jump := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{
			known:  true,
			stdout: "__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,4\n",
		}
	})
	jh, jpStr, err := net.SplitHostPort(jump.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	jp, _ := strconv.ParseUint(jpStr, 10, 16)

	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 300},
		Bastions: map[string]bastionConfig{
			"jump":    {Host: jh, Port: uint16(jp), User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust},
			"offline": {Host: jh, Port: uint16(jp), User: "fixture", Auth: "password", KnownHosts: jump.trust},
		},
		Nodes: map[string]node{
			"seen-node":  {Via: "hop", Bastion: "jump", Node: "seen-node", Access: "full"},
			"never-node": {Via: "hop", Bastion: "offline", Node: "never-node", Access: "full"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}

	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Connect "jump" and observe seen-node once.
	if _, _, err := pool.getBastion(ctx, "jump"); err != nil {
		t.Fatalf("getBastion failed: %v", err)
	}
	if _, err := pool.PollGPU(ctx); err != nil {
		t.Fatalf("initial PollGPU failed: %v", err)
	}
	svc := &toolService{pool: pool, timeout: 10 * time.Second}
	raw1, err := svc.fleetStatus(ctx, fleetStatusArgs{})
	if err != nil {
		t.Fatalf("initial fleetStatus failed: %v", err)
	}
	resp1 := decodeFleetResponse(t, raw1)
	byHost1 := map[string]fleetHostStatus{}
	for _, h := range resp1.PhysicalHosts {
		byHost1[h.PhysicalHost] = h
	}
	if byHost1["seen-node"].State != "known" || byHost1["seen-node"].ObservedAt == "" {
		t.Fatalf("seen-node should start known, got %+v", byHost1["seen-node"])
	}
	if byHost1["never-node"].State != "never_polled" || byHost1["never-node"].ObservedAt != "" {
		t.Fatalf("never-node should be never_polled, got %+v", byHost1["never-node"])
	}
	firstObservedAt := byHost1["seen-node"].ObservedAt

	// Simulate bastion disconnect without resetting gpuStatus, then poll again.
	pool.mu.Lock()
	if slot := pool.bastions["jump"]; slot != nil && slot.link != nil {
		slot.link.close()
		slot.link = nil
	}
	pool.mu.Unlock()

	if _, err := pool.PollGPU(ctx); err != nil {
		t.Fatalf("second PollGPU failed: %v", err)
	}
	raw2, err := svc.fleetStatus(ctx, fleetStatusArgs{})
	if err != nil {
		t.Fatalf("second fleetStatus failed: %v", err)
	}
	resp2 := decodeFleetResponse(t, raw2)
	byHost2 := map[string]fleetHostStatus{}
	for _, h := range resp2.PhysicalHosts {
		byHost2[h.PhysicalHost] = h
	}
	seenAfter := byHost2["seen-node"]
	if seenAfter.State != "error" || seenAfter.ObservedAt != firstObservedAt || seenAfter.AgeSeconds == nil || seenAfter.Error == "" {
		t.Fatalf("seen-node must preserve UpdatedAt and report state=error on bastion disconnect, got %+v", seenAfter)
	}
	neverAfter := byHost2["never-node"]
	if neverAfter.State != "never_polled" || neverAfter.ObservedAt != "" || neverAfter.AgeSeconds != nil {
		t.Fatalf("never-node with zero history must remain never_polled, got %+v", neverAfter)
	}
	// Disconnected bastion must populate structured auth_required & next_action.
	if !seenAfter.AuthRequired || seenAfter.AuthMode != "local_interactive" || !strings.Contains(seenAfter.NextAction, "jump") {
		t.Fatalf("expected structured local_interactive auth guidance on disconnected bastion, got %+v", seenAfter)
	}
	pool.SetRemoteAuth(true)
	raw3, err := svc.fleetStatus(ctx, fleetStatusArgs{Hosts: []string{"seen-node"}})
	if err != nil {
		t.Fatalf("third fleetStatus failed: %v", err)
	}
	resp3 := decodeFleetResponse(t, raw3)
	if !resp3.PhysicalHosts[0].AuthRequired || resp3.PhysicalHosts[0].AuthMode != "remote_mfa" || !strings.Contains(resp3.PhysicalHosts[0].NextAction, "authenticate_bastion") {
		t.Fatalf("expected structured remote_mfa auth guidance when remote_auth=true, got %+v", resp3.PhysicalHosts[0])
	}
}

func TestFleetStatusProcessProbeIncompleteNeverMarksCandidate(t *testing.T) {
	now := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 300},
		Nodes: map[string]node{
			"h-inc": {Via: "direct", Address: "10.0.0.9", Port: 22, User: "u", Auth: "key", Access: "full"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	parsed, err := parseGPUProbeOutput("__HY_PCT__\nHCU[0] : HCU memory use (%): 2\n__GPU_PROC_ERR__\n", 0, "")
	if err != nil || !parsed.ProcessProbeIncomplete {
		t.Fatalf("expected ProcessProbeIncomplete=true on __GPU_PROC_ERR__, got %+v err=%v", parsed, err)
	}
	parsed.UpdatedAt = now.Add(-10 * time.Second)
	pool.mu.Lock()
	pool.gpuStatus["h-inc"] = parsed
	pool.mu.Unlock()

	svc := &toolService{pool: pool, now: func() time.Time { return now }, timeout: 10 * time.Second}
	raw, err := svc.fleetStatus(context.Background(), fleetStatusArgs{})
	if err != nil {
		t.Fatalf("fleetStatus failed: %v", err)
	}
	resp := decodeFleetResponse(t, raw)
	h := resp.PhysicalHosts[0]
	if h.ProcessProbeComplete || len(h.CandidateGPUIDs) != 0 || len(h.UnknownGPUIDs) != 1 || h.UnknownGPUIDs[0] != 0 {
		t.Fatalf("incomplete process probe must NEVER mark card candidate, got %+v", h)
	}
	if len(h.Cards) != 1 || h.Cards[0].VRAMMeasurement != "percent_only" || h.Cards[0].Candidate {
		t.Fatalf("expected percent_only & Candidate=false, got %+v", h.Cards)
	}
}

func TestFleetStatusUnidentifiedPIDAndUnmappedProcessNeverCandidate(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cfg := &config{
		Daemon: daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 300}, // stale threshold = 600s
		Nodes: map[string]node{
			"h-anon-pid": {Via: "direct", Address: "10.0.1.1", Port: 22, User: "u", Auth: "key", Access: "full"},
			"h-unmapped": {Via: "direct", Address: "10.0.1.2", Port: 22, User: "u", Auth: "key", Access: "full"},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	pool.mu.Lock()
	pool.gpuStatus["h-anon-pid"] = GPUStatus{
		Known: true, Vendor: gpuVendorHygon, Available: 1, Total: 1, UpdatedAt: now.Add(-15 * time.Second),
		Cards:     []GPUCard{{Index: 0, UsedMiB: 16, TotalMiB: 65520, UsedPct: -1, Free: true}},
		Processes: []GPUProcess{{PID: 9988, Cards: []int{0}, UsedMiB: 16}}, // empty User, OSUser, Container, ContainerID!
	}
	pool.gpuStatus["h-unmapped"] = GPUStatus{
		Known: true, Vendor: gpuVendorHygon, Available: 1, Total: 1, UpdatedAt: now.Add(-15 * time.Second),
		Cards:     []GPUCard{{Index: 0, UsedMiB: 16, TotalMiB: 65520, UsedPct: -1, Free: true}},
		Processes: []GPUProcess{{PID: 7766, Cards: nil, UsedMiB: 16}},
	}
	pool.mu.Unlock()

	svc := &toolService{pool: pool, now: func() time.Time { return now }, timeout: 10 * time.Second}
	raw, err := svc.fleetStatus(context.Background(), fleetStatusArgs{})
	if err != nil {
		t.Fatalf("fleetStatus failed: %v", err)
	}
	resp := decodeFleetResponse(t, raw)
	byHost := map[string]fleetHostStatus{}
	for _, h := range resp.PhysicalHosts {
		byHost[h.PhysicalHost] = h
	}

	if h := byHost["h-anon-pid"]; len(h.CandidateGPUIDs) != 0 || len(h.BlockedGPUIDs) != 1 || h.BlockedGPUIDs[0] != 0 || h.Cards[0].ProcessOwner != "unknown_pid" {
		t.Fatalf("unidentified-owner PID must block card and never be candidate, got %+v", h)
	}
	if h := byHost["h-unmapped"]; len(h.CandidateGPUIDs) != 0 || len(h.UnknownGPUIDs) != 1 || h.UnknownGPUIDs[0] != 0 {
		t.Fatalf("unmapped GPU PID must keep cards unknown, got %+v", h)
	}
}
