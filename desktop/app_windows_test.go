//go:build windows

package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lxn/walk"
)

func TestProbeMCPBypassesProxyAndRequiresListHosts(t *testing.T) {
	// Point HTTP(S)_PROXY at a dead loopback port to verify probeMCP ignores proxy env vars.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	includeListHosts := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"extensions":{"io.modelcontextprotocol/skills":{}}}}}`))
		case "tools/list":
			if includeListHosts {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"list_hosts"},{"name":"exec"}]}}`))
			} else {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"exec"}]}}`))
			}
		default:
			http.Error(w, "unknown method", http.StatusNotFound)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	summary, err := probeMCP(ctx, server.URL)
	if err != nil {
		t.Fatalf("probeMCP failed with HTTP_PROXY set: %v", err)
	}
	if !strings.Contains(summary, "2 个工具") || !strings.Contains(summary, "Skills 扩展已启用") {
		t.Fatalf("unexpected probeMCP summary: %q", summary)
	}

	includeListHosts = false
	if _, err := probeMCP(ctx, server.URL); err == nil || !strings.Contains(err.Error(), "list_hosts") {
		t.Fatalf("expected error when list_hosts is missing, got %v", err)
	}
}

func TestStatusAppearanceUptimeAndSupportingFilesHelpers(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  string
	}{
		{"stopped", "● 未启动"},
		{"starting", "● 启动中…"},
		{"running", "● 运行中"},
		{"stopping", "● 停止中…"},
	} {
		label, _ := statusAppearance(tc.state)
		if label != tc.want {
			t.Fatalf("statusAppearance(%q) = %q, want %q", tc.state, label, tc.want)
		}
	}

	now := time.Now()
	if got := formatUptime(now.Add(-20*time.Second), now); got != "<1m" {
		t.Fatalf("uptime 20s = %q", got)
	}
	if got := formatUptime(now.Add(-17*time.Minute), now); got != "17m" {
		t.Fatalf("uptime 17m = %q", got)
	}
	if got := formatUptime(now.Add(-125*time.Minute), now); got != "2h5m" {
		t.Fatalf("uptime 125m = %q", got)
	}

	if got := formatSupportingFiles(nil); !strings.Contains(got, "无") {
		t.Fatalf("empty supporting files = %q", got)
	}
	many := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	if got := formatSupportingFiles(many); !strings.Contains(got, "共 10 个") {
		t.Fatalf("many supporting files = %q", got)
	}
}

func TestEmbeddedAppIconLoadsCleanly(t *testing.T) {
	img32, err := decodeEmbeddedICOImage(appIconICO, 32)
	if err != nil {
		t.Fatalf("decodeEmbeddedICOImage(32) failed: %v", err)
	}
	if b := img32.Bounds(); b.Dx() != 32 || b.Dy() != 32 {
		t.Fatalf("expected 32x32 frame, got %dx%d", b.Dx(), b.Dy())
	}

	img256, err := decodeEmbeddedICOImage(appIconICO, 256)
	if err != nil {
		t.Fatalf("decodeEmbeddedICOImage(256) failed: %v", err)
	}
	if b := img256.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		t.Fatalf("expected 256x256 frame, got %dx%d", b.Dx(), b.Dy())
	}

	icon, err := loadAppIcon()
	if err != nil {
		t.Fatalf("loadAppIcon failed: %v", err)
	}
	defer icon.Dispose()
}

func TestGPUDisplayAndIntervalHelpers(t *testing.T) {
	if got := gpuText(Node{Connection: "connected", Access: "full", GPUKnown: true, GPUAvailable: 6, GPUTotal: 8}); got != "6/8" {
		t.Fatalf("gpuText active = %q, want 6/8", got)
	}
	if got := gpuText(Node{Connection: "connected", Access: "full", GPUKnown: true, GPUVendor: "hygon", GPUAvailable: 6, GPUTotal: 8}); got != "DCU 6/8" {
		t.Fatalf("gpuText hygon = %q, want DCU 6/8", got)
	}
	if got := gpuText(Node{Connection: "connected", Access: "full", GPUKnown: true, GPUVendor: "nv", GPUAvailable: 1, GPUTotal: 1}); got != "NV 1/1" {
		t.Fatalf("gpuText nv = %q, want NV 1/1", got)
	}
	if !gpuTextHasZeroAvail("0/8") || !gpuTextHasZeroAvail("DCU 0/8") || !gpuTextHasZeroAvail("NV 0/1") {
		t.Fatal("expected zero availability text to be detected")
	}
	if gpuTextHasZeroAvail("DCU 6/8") || gpuTextHasZeroAvail("NV 1/1") || gpuTextHasZeroAvail("—") {
		t.Fatal("expected non-zero availability text not to be flagged as zero")
	}
	if got := gpuText(Node{Connection: "offline", Access: "full", GPUKnown: true, GPUAvailable: 6, GPUTotal: 8}); got != "—" {
		t.Fatalf("gpuText offline = %q, want —", got)
	}
	if got := gpuText(Node{Connection: "connected", Access: "denied", GPUKnown: true, GPUAvailable: 6, GPUTotal: 8}); got != "—" {
		t.Fatalf("gpuText denied = %q, want —", got)
	}
	if got := gpuText(Node{Connection: "connected", Access: "full", GPUKnown: true, GPUAvailable: 0, GPUTotal: 0}); got != "—" {
		t.Fatalf("gpuText cpu-only = %q, want —", got)
	}
	if got := connectionText(Node{Connection: "via-bastion", Access: "full", ProbeAt: time.Now(), GPUKnown: true}); got != "探测通过" {
		t.Fatalf("connectionText direct GPU probed via-bastion = %q, want 探测通过", got)
	}
	if got := connectionText(Node{Connection: "via-bastion", Access: "full", GPUKnown: true}); got != "节点待验证" {
		t.Fatalf("connectionText stale GPUKnown after reconnect without ProbeAt = %q, want 节点待验证", got)
	}
	if got := connectionText(Node{Connection: "via-bastion", Access: "full", GPUKnown: true, GPUFromHost: "nmz28"}); got != "节点待验证" {
		t.Fatalf("connectionText inherited container GPU without own probe = %q, want 节点待验证", got)
	}

	if got := formatGPUIntervalButton(300); got != "每 5 分钟" {
		t.Fatalf("formatGPUIntervalButton(300) = %q", got)
	}
	if got := formatGPUIntervalButton(0); got != "刷新: 关" {
		t.Fatalf("formatGPUIntervalButton(0) = %q", got)
	}
	if got := formatGPUIntervalButton(30); got != "每 30 秒" {
		t.Fatalf("formatGPUIntervalButton(30) = %q", got)
	}
	if got := formatGPUIntervalInput(300); got != "5" {
		t.Fatalf("formatGPUIntervalInput(300) = %q", got)
	}
	if got := formatGPUIntervalInput(30); got != "0.5" {
		t.Fatalf("formatGPUIntervalInput(30) = %q", got)
	}

	if sec, err := parseGPUIntervalMinutes("5"); err != nil || sec != 300 {
		t.Fatalf("parseGPUIntervalMinutes(5) = %d, %v", sec, err)
	}
	if sec, err := parseGPUIntervalMinutes("0.5"); err != nil || sec != 30 {
		t.Fatalf("parseGPUIntervalMinutes(0.5) = %d, %v", sec, err)
	}
	if sec, err := parseGPUIntervalMinutes("0"); err != nil || sec != 0 {
		t.Fatalf("parseGPUIntervalMinutes(0) = %d, %v", sec, err)
	}
	if _, err := parseGPUIntervalMinutes("0.05"); err == nil {
		t.Fatal("expected <10s interval to be rejected")
	}
	if _, err := parseGPUIntervalMinutes("-1"); err == nil {
		t.Fatal("expected negative interval to be rejected")
	}
	if _, err := parseGPUIntervalMinutes("2000"); err == nil {
		t.Fatal("expected >24h interval to be rejected")
	}
}

func TestGPUOccupancyWindowHelpers(t *testing.T) {
	busyNode := Node{
		Alias:        "nmz7",
		Connection:   "via-bastion",
		Access:       "full",
		GPUKnown:     true,
		GPUVendor:    "hygon",
		GPUAvailable: 0,
		GPUTotal:     8,
		GPUCards: []GPUCard{
			{Index: 0, UsedMiB: 97786, TotalMiB: 98288, UsedPct: -1, Free: false},
			{Index: 1, UsedMiB: 97876, TotalMiB: 98288, UsedPct: -1, Free: false},
		},
		GPUProcesses: []GPUProcess{
			{PID: 693787, Cards: []int{0}, UsedMiB: 97783, User: "yongshk", OSUser: "root", Container: "yongshk_i3b", ContainerID: "4b8a5c8564ba", Command: "/usr/bin/python -u /public/home/yongshk/paired32_entry.py --tag a1"},
			{PID: 693788, Cards: []int{1}, UsedMiB: 97873, User: "yongshk", OSUser: "root", Container: "yongshk_i3b", ContainerID: "4b8a5c8564ba", Command: "/usr/bin/python -u /public/home/yongshk/paired32_entry.py --tag a1"},
		},
	}
	freeNode := Node{
		Alias:        "bw64",
		Connection:   "via-bastion",
		Access:       "full",
		GPUKnown:     true,
		GPUVendor:    "hygon",
		GPUAvailable: 8,
		GPUTotal:     8,
		GPUCards: []GPUCard{
			{Index: 0, UsedMiB: 2, TotalMiB: 65520, UsedPct: -1, Free: true},
		},
	}
	inheritedCtr := Node{
		Alias:        "nmz7-ctr",
		Connection:   "via-bastion",
		Access:       "full",
		GPUKnown:     true,
		GPUVendor:    "hygon",
		GPUAvailable: 0,
		GPUTotal:     8,
		GPUFromHost:  "nmz7",
	}
	cpuNode := Node{
		Alias:      "wx_02",
		Connection: "connected",
		Access:     "full",
		GPUKnown:   true,
		GPUTotal:   0,
	}

	all := []Node{busyNode, freeNode, inheritedCtr, cpuNode}
	summaryAll := gpuSummaryNodes(all, false)
	if len(summaryAll) != 2 || summaryAll[0].Alias != "nmz7" || summaryAll[1].Alias != "bw64" {
		t.Fatalf("unexpected gpuSummaryNodes(all): %+v", summaryAll)
	}
	summaryBusy := gpuSummaryNodes(all, true)
	if len(summaryBusy) != 1 || summaryBusy[0].Alias != "nmz7" {
		t.Fatalf("unexpected gpuSummaryNodes(onlyOccupied): %+v", summaryBusy)
	}
	if got := resolveGPUFocusAlias(all, "nmz7-ctr"); got != "nmz7" {
		t.Fatalf("resolveGPUFocusAlias(nmz7-ctr) = %q, want nmz7", got)
	}
	if got := formatGPUOverview(summaryAll); !strings.Contains(got, "共 2 个有卡节点") || !strings.Contains(got, "可候选 8/16 卡") || !strings.Contains(got, "占用 8 卡（1 节点在用）") {
		t.Fatalf("unexpected formatGPUOverview: %q", got)
	}
	offlineNode := Node{Alias: "bw99", Connection: "offline", Access: "full"}
	incompleteNode := Node{Alias: "bw98", Connection: "connected", Access: "full", GPUKnown: true, GPUVendor: "hygon", GPUAvailable: 8, GPUTotal: 8, GPUProcessIncomplete: true, GPUCards: []GPUCard{{Index: 0, UsedMiB: 4, TotalMiB: 65520, Free: true}}}
	if got := formatGPUOverview([]Node{freeNode, offlineNode, incompleteNode}); !strings.Contains(got, "未知 2 节点") || !strings.Contains(got, "可候选 8/16 卡") || !strings.Contains(got, "占用 0 卡（0 节点在用）") || !strings.Contains(got, "未知 8 卡") {
		t.Fatalf("disconnected/process-incomplete nodes must not inflate idle OR occupied count: %q", got)
	}
	if got := gpuOccupancySummary(incompleteNode); !strings.Contains(got, "状态未知") {
		t.Fatalf("gpuOccupancySummary(incompleteNode) = %q, must report 状态未知", got)
	}
	if got := gpuText(incompleteNode); got != "DCU 未知/8" {
		t.Fatalf("gpuText(incompleteNode) = %q, want DCU 未知/8", got)
	}
	if got := formatGPUDetailHeader(incompleteNode); strings.Contains(got, "可用") || !strings.Contains(got, "进程探测失败") {
		t.Fatalf("formatGPUDetailHeader(incompleteNode) must never claim 可用: %q", got)
	}
	if got := formatNodeGPUDetailLine(incompleteNode); strings.Contains(got, "可用") || !strings.Contains(got, "进程探测失败") {
		t.Fatalf("formatNodeGPUDetailLine(incompleteNode) must never claim 可用: %q", got)
	}
	incRows := gpuDetailRows(incompleteNode, false)
	if len(incRows) != 1 || incRows[0].UserText != "状态未知" || incRows[0].Kind != "unknown" {
		t.Fatalf("incomplete process probe card must NEVER say 空闲, got %+v", incRows)
	}
	if ph := emptyGPUDetailPlaceholder(incompleteNode, true); len(ph) < 5 || ph[2] != "未发现明确占用" || !strings.Contains(ph[4], "状态未知") {
		t.Fatalf("onlyBusy placeholder on unknown node must NOT claim 当前无占用卡, got %+v", ph)
	}

	// Unidentified-owner PID, managed active lease, and unknown lease state must NEVER say 空闲!
	gauntletNode := Node{
		Alias: "bw77", Connection: "connected", Access: "full", GPUKnown: true, GPUVendor: "hygon",
		GPUAvailable: 4, GPUTotal: 4,
		GPUCards: []GPUCard{
			{Index: 0, UsedMiB: 16, TotalMiB: 65520, Free: true, LeaseState: "none"},
			{Index: 1, UsedMiB: 4, TotalMiB: 65520, Free: true, LeaseState: "active", ManagedJobID: "j-act", LeaseOwner: "alice"},
			{Index: 2, UsedMiB: 4, TotalMiB: 65520, Free: true, LeaseState: "cleanup_pending", ManagedJobID: "j-pend", LeaseOwner: "bob"},
			{Index: 3, UsedMiB: 4, TotalMiB: 65520, Free: true, LeaseState: "unknown"},
		},
		GPUProcesses: []GPUProcess{{PID: 54321, Cards: []int{0}, UsedMiB: 16}},
	}
	cand, blk, unk := desktopNodeCardCounts(gauntletNode)
	if cand != 0 || blk != 3 || unk != 1 {
		t.Fatalf("gauntletNode counts = (%d, %d, %d), want (0, 3, 1)", cand, blk, unk)
	}
	gRows := gpuDetailRows(gauntletNode, false)
	if len(gRows) != 4 {
		t.Fatalf("expected 4 gauntlet detail rows, got %+v", gRows)
	}
	for _, r := range gRows {
		if r.UserText == "空闲" || r.Kind == "free" {
			t.Fatalf("gauntlet card must NEVER be reported 空闲: %+v", r)
		}
	}
	if !strings.Contains(gRows[1].UserText, "受管租约") || !strings.Contains(gRows[2].UserText, "待清理租约") || gRows[3].UserText != "状态未知" {
		t.Fatalf("unexpected gauntlet detail labels: %+v", gRows)
	}

	// Job table selection must follow job_id across reorders!
	jobsBefore := []ManagedJob{{JobID: "j-run", State: "running"}, {JobID: "j-other", State: "running"}}
	jobsAfter := []ManagedJob{{JobID: "j-cleanup", State: "cleanup_pending"}, {JobID: "j-other", State: "running"}, {JobID: "j-run", State: "running"}}
	if idx, id := resolveSelectedJobIndex(jobsBefore, "j-run"); idx != 0 || id != "j-run" {
		t.Fatalf("initial resolveSelectedJobIndex = (%d, %q), want (0, j-run)", idx, id)
	}
	if idx, id := resolveSelectedJobIndex(jobsAfter, "j-run"); idx != 2 || id != "j-run" {
		t.Fatalf("reordered resolveSelectedJobIndex = (%d, %q), want (2, j-run)", idx, id)
	}
	if idx, id := resolveSelectedJobIndex(jobsAfter, "j-gone"); idx != -1 || id != "" {
		t.Fatalf("removed job resolveSelectedJobIndex = (%d, %q), want (-1, \"\")", idx, id)
	}
	if got := remoteAuthCheckboxLabel(true, true); !strings.Contains(got, "本次运行") {
		t.Fatalf("unexpected runtime override remoteAuth label: %q", got)
	}
	if got := remoteAuthCheckboxLabel(true, false); !strings.Contains(got, "已写入配置") {
		t.Fatalf("unexpected saved remoteAuth label: %q", got)
	}
	mainSummary := formatMainOverview(Status{
		Nodes: []Node{busyNode, {Alias: "down1", Access: "full", Connection: "offline", Detail: "bastion disconnected"}},
		Jobs: []ManagedJob{
			{JobID: "j1", State: "running", LeaseState: "active"},
			{JobID: "j2", State: "cleanup_pending", LeaseState: "cleanup_pending"},
		},
	})
	if !strings.Contains(mainSummary, "已连接 1 台") || !strings.Contains(mainSummary, "待认证 1 台") || !strings.Contains(mainSummary, "运行任务 1 个") || !strings.Contains(mainSummary, "待清理 1 个") {
		t.Fatalf("unexpected formatMainOverview: %q", mainSummary)
	}

	if got := gpuOccupancySummary(busyNode); got != "yongshk (yongshk_i3b) · 2卡" {
		t.Fatalf("gpuOccupancySummary(busyNode) = %q", got)
	}
	if got := gpuOccupancySummary(freeNode); got != "空闲" {
		t.Fatalf("gpuOccupancySummary(freeNode) = %q", got)
	}
	unidentified := Node{GPUKnown: true, GPUAvailable: 6, GPUTotal: 8}
	if got := gpuOccupancySummary(unidentified); got != "占用 2 卡（未识别进程）" {
		t.Fatalf("gpuOccupancySummary(unidentified) = %q", got)
	}
	multiUser := Node{
		GPUKnown:     true,
		GPUAvailable: 1,
		GPUTotal:     4,
		GPUProcesses: []GPUProcess{
			{PID: 1, Cards: []int{0}, User: "lvzhen", OSUser: "lvzhen"},
			{PID: 2, Cards: []int{1}, User: "alice", OSUser: "root", Container: "alice-dev"},
			{PID: 3, Cards: []int{2}, User: "alice", OSUser: "root", Container: "alice-dev"},
		},
	}
	if got := gpuOccupancySummary(multiUser); got != "alice (alice-dev) · 2卡，lvzhen · 1卡" {
		t.Fatalf("gpuOccupancySummary(multiUser) = %q", got)
	}
	sharedOnlyCtr := Node{
		GPUKnown:     true,
		GPUAvailable: 7,
		GPUTotal:     8,
		GPUProcesses: []GPUProcess{{PID: 9, Cards: []int{0}, OSUser: "root", Container: "openpi-train-v1"}},
	}
	if got := gpuOccupancySummary(sharedOnlyCtr); got != "root (openpi-train-v1) · 1卡" {
		t.Fatalf("gpuOccupancySummary(sharedOnlyCtr) = %q", got)
	}
	if got := gpuProcessDisplayUser(sharedOnlyCtr.GPUProcesses[0]); got != "root" {
		t.Fatalf("gpuProcessDisplayUser(sharedOnlyCtr) = %q, want root", got)
	}
	uidCollisionCtr := Node{
		GPUKnown:     true,
		GPUAvailable: 7,
		GPUTotal:     8,
		GPUProcesses: []GPUProcess{{PID: 11, Cards: []int{0}, OSUser: "alice", Container: "anon-vllm"}},
	}
	if got := gpuOccupancySummary(uidCollisionCtr); got != "未知 (anon-vllm) · 1卡" {
		t.Fatalf("gpuOccupancySummary(uidCollisionCtr) = %q", got)
	}
	if got := gpuProcessDisplayUser(uidCollisionCtr.GPUProcesses[0]); got != "未知" {
		t.Fatalf("gpuProcessDisplayUser(uidCollisionCtr) = %q, want 未知", got)
	}
	dockerDenied := Node{
		GPUKnown:     true,
		GPUAvailable: 7,
		GPUTotal:     8,
		GPUProcesses: []GPUProcess{{PID: 10, Cards: []int{0}, User: "root", OSUser: "root", ContainerID: "227b78a0839b"}},
	}
	if got := gpuOccupancySummary(dockerDenied); got != "root (容器 227b78a0839b) · 1卡" {
		t.Fatalf("gpuOccupancySummary(dockerDenied) = %q", got)
	}

	mixed := Node{
		GPUKnown:     true,
		GPUAvailable: 1,
		GPUTotal:     3,
		GPUCards: []GPUCard{
			{Index: 0, UsedMiB: 59839, TotalMiB: 65520, UsedPct: -1, Free: false},
			{Index: 1, UsedMiB: 20480, TotalMiB: 65520, UsedPct: -1, Free: false},
			{Index: 2, UsedMiB: 4, TotalMiB: 65520, UsedPct: -1, Free: true},
		},
		GPUProcesses: []GPUProcess{
			{PID: 2325171, Cards: []int{0}, UsedMiB: 59839, User: "songjiajun", OSUser: "root", Container: "glm53-tune-eval", ContainerID: "86801e606d29", Command: "sglang::scheduler_TP0"},
		},
	}
	allRows := gpuDetailRows(mixed, false)
	if len(allRows) != 3 {
		t.Fatalf("expected 3 detail rows, got %d: %+v", len(allRows), allRows)
	}
	if allRows[0].CardLabel != "卡 0" || allRows[0].UserText != "songjiajun" || allRows[0].Container != "glm53-tune-eval" || allRows[0].Process != "sglang::scheduler_TP0 (PID 2325171)" {
		t.Fatalf("unexpected occupied detail row: %+v", allRows[0])
	}
	if allRows[1].CardLabel != "卡 1" || allRows[1].UserText != "未识别" || allRows[1].Kind != "unknown" {
		t.Fatalf("unexpected unidentified busy card row: %+v", allRows[1])
	}
	if allRows[2].CardLabel != "卡 2" || allRows[2].UserText != "空闲" || allRows[2].Kind != "free" {
		t.Fatalf("unexpected free card row: %+v", allRows[2])
	}
	busyOnlyRows := gpuDetailRows(mixed, true)
	if len(busyOnlyRows) != 2 {
		t.Fatalf("expected 2 busy-only detail rows, got %d", len(busyOnlyRows))
	}
	if got := shortProcessCommand("/usr/bin/python -u /public/home/yongshk/paired32_entry.py --tag a1", 693787); got != "python paired32_entry.py (PID 693787)" {
		t.Fatalf("shortProcessCommand = %q", got)
	}
	if allRows[0].Key != "card:0:pid:2325171" || allRows[1].Key != "card:1:unknown" || allRows[2].Key != "card:2:free" {
		t.Fatalf("unexpected stable detail keys: %q, %q, %q", allRows[0].Key, allRows[1].Key, allRows[2].Key)
	}
}

func TestGPUUsageWindowStateHelpers(t *testing.T) {
	t.Run("selectDetailEntryIndex matches stable key then card then index", func(t *testing.T) {
		entries := []gpuDetailEntry{
			{Key: "card:0:pid:100", CardLabel: "卡 0"},
			{Key: "card:0:pid:101", CardLabel: "卡 0"},
			{Key: "card:1:pid:200", CardLabel: "卡 1"},
			{Key: "card:2:free", CardLabel: "卡 2"},
		}
		// Exact key match even after row shifted from index 1 to index 2.
		if got := selectDetailEntryIndex(entries, "card:1:pid:200", "卡 1", 1); got != 2 {
			t.Fatalf("exact key match got %d, want 2", got)
		}
		// PID changed on 卡 1 -> falls back to matching CardLabel.
		if got := selectDetailEntryIndex(entries, "card:1:pid:999", "卡 1", 0); got != 2 {
			t.Fatalf("card label fallback got %d, want 2", got)
		}
		// Card removed (e.g. onlyBusyCards filtered it out) -> falls back to prevIdx if valid, else 0.
		if got := selectDetailEntryIndex(entries, "card:7:pid:777", "卡 7", 3); got != 3 {
			t.Fatalf("prevIdx fallback got %d, want 3", got)
		}
		if got := selectDetailEntryIndex(entries, "card:7:pid:777", "卡 7", 99); got != 0 {
			t.Fatalf("out-of-range fallback got %d, want 0", got)
		}
		if got := selectDetailEntryIndex(nil, "card:0:pid:100", "卡 0", 0); got != -1 {
			t.Fatalf("empty entries got %d, want -1", got)
		}
	})

	t.Run("sanitizeStatusText flattens newlines and whitespace", func(t *testing.T) {
		raw := "  ssh error:\r\n\tconnection reset\n   by peer  \n"
		if got := sanitizeStatusText(raw); got != "ssh error: connection reset by peer" {
			t.Fatalf("sanitizeStatusText = %q", got)
		}
		node := Node{GPUKnown: false, GPUError: "line1\r\n  line2\tline3"}
		if got := gpuOccupancySummary(node); got != "获取失败: line1 line2 line3" {
			t.Fatalf("gpuOccupancySummary multiline error = %q", got)
		}
	})

	t.Run("clampRectToWorkArea handles multi-monitor and small screens", func(t *testing.T) {
		primary := walk.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1040}
		if got := clampRectToWorkArea(walk.Rectangle{X: 1500, Y: 700, Width: 940, Height: 640}, primary); got != (walk.Rectangle{X: 980, Y: 400, Width: 940, Height: 640}) {
			t.Fatalf("right/bottom clamp = %+v", got)
		}
		leftMon := walk.Rectangle{X: -1920, Y: 0, Width: 1920, Height: 1040}
		if got := clampRectToWorkArea(walk.Rectangle{X: -2100, Y: -50, Width: 940, Height: 640}, leftMon); got != (walk.Rectangle{X: -1920, Y: 0, Width: 940, Height: 640}) {
			t.Fatalf("negative monitor clamp = %+v", got)
		}
		small := walk.Rectangle{X: 0, Y: 0, Width: 800, Height: 600}
		if got := clampRectToWorkArea(walk.Rectangle{X: 100, Y: 100, Width: 940, Height: 640}, small); got != (walk.Rectangle{X: 0, Y: 0, Width: 800, Height: 600}) {
			t.Fatalf("oversized window clamp = %+v", got)
		}
	})

	t.Run("focusAlias pre-store survives empty pre-poll renders and resolves container host", func(t *testing.T) {
		w := &gpuUsageWindow{}
		// Before first poll: nmz7-ctr does not have GPUFromHost yet and visibleNodes is empty.
		prePollNodes := []Node{
			{Alias: "bw64", Connection: "via-bastion", Access: "full"},
			{Alias: "nmz7", Connection: "via-bastion", Access: "full"},
			{Alias: "nmz7-ctr", Connection: "via-bastion", Access: "full"},
		}
		w.rememberFocusAlias(prePollNodes, "nmz7-ctr")
		if w.selectedAlias != "nmz7-ctr" || w.pendingFocus != "nmz7-ctr" {
			t.Fatalf("rememberFocusAlias = (%q, %q)", w.selectedAlias, w.pendingFocus)
		}

		// Empty render before poll completes must preserve selectedAlias & pendingFocus.
		idx, sel, pend := resolveNextSummarySelection(prePollNodes, nil, "", w.selectedAlias, w.pendingFocus)
		if idx != -1 || sel != "nmz7-ctr" || pend != "nmz7-ctr" {
			t.Fatalf("empty render lost focus: idx=%d sel=%q pend=%q", idx, sel, pend)
		}

		// Partial poll: only bw64 arrived -> displays bw64, keeps pendingFocus for nmz7-ctr.
		bw64 := Node{Alias: "bw64", Connection: "via-bastion", Access: "full", GPUKnown: true, GPUTotal: 8, GPUAvailable: 8}
		idx, sel, pend = resolveNextSummarySelection([]Node{bw64}, []Node{bw64}, "", sel, pend)
		if idx != 0 || sel != "bw64" || pend != "nmz7-ctr" {
			t.Fatalf("partial render = idx=%d sel=%q pend=%q", idx, sel, pend)
		}

		// Full poll: nmz7 and nmz7-ctr (with GPUFromHost=nmz7) arrive -> auto-selects nmz7 and clears pendingFocus.
		nmz7 := Node{Alias: "nmz7", Connection: "via-bastion", Access: "full", GPUKnown: true, GPUTotal: 8, GPUAvailable: 0}
		nmz7Ctr := Node{Alias: "nmz7-ctr", Connection: "via-bastion", Access: "full", GPUKnown: true, GPUTotal: 8, GPUAvailable: 0, GPUFromHost: "nmz7"}
		allPolled := []Node{bw64, nmz7, nmz7Ctr}
		visible := gpuSummaryNodes(allPolled, false)
		idx, sel, pend = resolveNextSummarySelection(allPolled, visible, "bw64", sel, pend)
		if idx != 1 || sel != "nmz7" || pend != "" {
			t.Fatalf("post-poll focus resolution = idx=%d sel=%q pend=%q, want idx=1 sel=nmz7 pend=\"\"", idx, sel, pend)
		}
	})

	t.Run("latestGPUUpdatedAt tracks newest timestamp for bg refresh status clear", func(t *testing.T) {
		t1 := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
		t2 := t1.Add(15 * time.Second)
		if got := latestGPUUpdatedAt(nil); !got.IsZero() {
			t.Fatalf("empty nodes latestGPUUpdatedAt = %v, want zero", got)
		}
		got := latestGPUUpdatedAt([]Node{
			{Alias: "a", GPUUpdatedAt: t1},
			{Alias: "b", GPUUpdatedAt: t2},
			{Alias: "c"},
		})
		if !got.Equal(t2) {
			t.Fatalf("latestGPUUpdatedAt = %v, want %v", got, t2)
		}
	})

	t.Run("beginAllRefresh and finishAllRefresh track background refresh baseline cleanly", func(t *testing.T) {
		t1 := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
		t2 := t1.Add(5 * time.Second)
		app := &application{data: Status{State: "running", Nodes: []Node{{Alias: "bw64", GPUUpdatedAt: t1}}}}
		w := &gpuUsageWindow{app: app}

		// Main-window or GPU-window refresh starts, collides with in-flight background poll before new data arrives.
		w.beginAllRefresh(app.data.Nodes)
		w.finishAllRefresh("", errors.New("卡状态正在刷新中，请稍候"))
		if !w.waitingBgRefresh || w.lastStatusMsg != "后台正在刷新卡状态，完成后将自动更新" || !w.bgRefreshBaseline.Equal(t1) {
			t.Fatalf("unexpected waitingBgRefresh state: waiting=%v msg=%q baseline=%v", w.waitingBgRefresh, w.lastStatusMsg, w.bgRefreshBaseline)
		}

		// If background poll already delivered newer timestamps before finishAllRefresh dispatched, do not get stuck.
		w.beginAllRefresh(app.data.Nodes)
		app.data.Nodes[0].GPUUpdatedAt = t2
		w.finishAllRefresh("", errors.New("卡状态正在刷新中，请稍候"))
		if w.waitingBgRefresh || w.lastStatusMsg != "" {
			t.Fatalf("expected bg refresh message cleared when newer timestamp already arrived, got waiting=%v msg=%q", w.waitingBgRefresh, w.lastStatusMsg)
		}
	})

	t.Run("rows bounds safety and same-length change notification", func(t *testing.T) {
		var model rows
		var resets, changes int
		model.RowsReset().Attach(func() { resets++ })
		model.RowsChanged().Attach(func(from, to int) { changes++ })

		if got := model.Value(-1, 0); got != "" {
			t.Fatalf("negative row Value = %v, want empty string", got)
		}
		if got := model.Value(0, 0); got != "" {
			t.Fatalf("empty model Value(0,0) = %v, want empty string", got)
		}

		// Initial populate (0 -> 2 rows): reset + redraw changed.
		if !model.set([][]string{{"a", "1"}, {"b", "2"}}) {
			t.Fatal("expected initial set to report change")
		}
		if resets != 1 || changes != 1 {
			t.Fatalf("after 0->2: resets=%d changes=%d, want 1, 1", resets, changes)
		}

		// Same length update (2 -> 2 rows): RowsChanged only, no RowsReset!
		if !model.set([][]string{{"a", "10"}, {"b", "20"}}) {
			t.Fatal("expected same-length update to report change")
		}
		if resets != 1 || changes != 2 {
			t.Fatalf("after 2->2: resets=%d changes=%d, want 1, 2", resets, changes)
		}

		// Identical data: no events.
		if model.set([][]string{{"a", "10"}, {"b", "20"}}) {
			t.Fatal("expected identical set to return false")
		}
		if resets != 1 || changes != 2 {
			t.Fatalf("after noop: resets=%d changes=%d, want 1, 2", resets, changes)
		}

		// Out-of-bounds row/col safety after shrinking (2 -> 1 rows).
		if !model.set([][]string{{"only", "1"}}) {
			t.Fatal("expected shrink to report change")
		}
		if resets != 2 || changes != 3 {
			t.Fatalf("after 2->1: resets=%d changes=%d, want 2, 3", resets, changes)
		}
		if got := model.Value(1, 0); got != "" {
			t.Fatalf("out-of-bounds row Value(1,0) = %v, want empty string", got)
		}
		if got := model.Value(0, 99); got != "" {
			t.Fatalf("out-of-bounds col Value(0,99) = %v, want empty string", got)
		}
	})

	t.Run("needsDetailRender skips unrelated node refreshes", func(t *testing.T) {
		n1 := Node{Alias: "bw63", GPUKnown: true, GPUTotal: 8, GPUAvailable: 0}
		n2 := Node{Alias: "bw64", GPUKnown: true, GPUTotal: 8, GPUAvailable: 8}
		w := &gpuUsageWindow{
			visibleNodes:   []Node{n1, n2},
			detailAlias:    "bw63",
			detailNode:     n1,
			detailHasNode:  true,
			detailOnlyBusy: false,
		}
		if w.needsDetailRender(0, false) {
			t.Fatal("unchanged selected node should not re-render detail table")
		}
		if !w.needsDetailRender(0, true) {
			t.Fatal("changing onlyBusyCards filter must re-render detail table")
		}
		if !w.needsDetailRender(1, false) {
			t.Fatal("switching selected node must re-render detail table")
		}
		n1Updated := n1
		n1Updated.GPUAvailable = 2
		w.visibleNodes[0] = n1Updated
		if !w.needsDetailRender(0, false) {
			t.Fatal("changed selected node GPU state must re-render detail table")
		}
	})

	t.Run("rows.Value clamps UTF-16 length below walk 264 buffer and strips NUL", func(t *testing.T) {
		var model rows
		longASCII := strings.Repeat("A", 500)
		cjkFits := strings.Repeat("卡", 200)     // 600 UTF-8 bytes, 200 UTF-16 units -> fits!
		cjkTooLong := strings.Repeat("卡", 260)  // 260 UTF-16 units -> truncated
		emojiLong := strings.Repeat("🔥", 140)   // 280 UTF-16 surrogate units -> truncated cleanly
		withNUL := "before\x00after\x00" + strings.Repeat("x", 300)

		model.set([][]string{{longASCII, cjkFits, cjkTooLong, emojiLong, withNUL}})

		for col, name := range []string{"longASCII", "cjkFits", "cjkTooLong", "emojiLong", "withNUL"} {
			got, ok := model.Value(0, col).(string)
			if !ok {
				t.Fatalf("%s: Value did not return string", name)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("%s: invalid UTF-8 after truncation", name)
			}
			if strings.IndexByte(got, 0) >= 0 {
				t.Fatalf("%s: NUL byte leaked into table cell", name)
			}
			utf16, err := syscall.UTF16FromString(got)
			if err != nil {
				t.Fatalf("%s: UTF16FromString failed: %v", name, err)
			}
			if len(utf16) > maxTableCellUTF16+1 {
				t.Fatalf("%s: UTF-16 length %d exceeds cap %d (walk limit 264)", name, len(utf16), maxTableCellUTF16+1)
			}
		}

		if got := model.Value(0, 1).(string); got != cjkFits {
			t.Fatalf("cjkFits should not be truncated: len=%d", len([]rune(got)))
		}
		if got := model.Value(0, 0).(string); !strings.HasSuffix(got, "…") {
			t.Fatalf("longASCII should end with ellipsis: %q", got[len(got)-10:])
		}
		if got := model.Value(0, 2).(string); !strings.HasSuffix(got, "…") {
			t.Fatalf("cjkTooLong should end with ellipsis")
		}
		if got := model.Value(0, 3).(string); !strings.HasSuffix(got, "…") {
			t.Fatalf("emojiLong should end with ellipsis")
		}
		if got := sanitizeWinText("a\x00b\x00c"); got != "a b c" {
			t.Fatalf("sanitizeWinText = %q, want %q", got, "a b c")
		}
	})
}
