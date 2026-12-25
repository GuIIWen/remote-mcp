package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRelaunchArgsAndAutoStartFlag(t *testing.T) {
	got := relaunchArgs(`C:\cfg\config.toml`, "127.0.0.1:8766", 60*time.Second, false, true)
	want := []string{"-desktop", "-config", `C:\cfg\config.toml`, "-listen", "127.0.0.1:8766", "-autostart"}
	if !slices.Equal(got, want) {
		t.Fatalf("relaunchArgs = %v, want %v", got, want)
	}

	got = relaunchArgs(`C:\cfg\config.toml`, "", 90*time.Second, true, false)
	want = []string{"-desktop", "-config", `C:\cfg\config.toml`, "-timeout", "1m30s", "-lazy", "-autostart=false"}
	if !slices.Equal(got, want) {
		t.Fatalf("relaunchArgs with timeout/lazy = %v, want %v", got, want)
	}

	b := newDesktopBackend(context.Background(), filepath.Join(t.TempDir(), "config.toml"), "127.0.0.1:8766", 60*time.Second, false, true)
	if !b.AutoStart() {
		t.Fatal("expected AutoStart() == true")
	}
}

func TestDesktopBackendStructuredSkillsPreservesFrontmatterAndSupportingFiles(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	b := newDesktopBackend(context.Background(), cfgPath, "", 60*time.Second, false, false)

	if err := b.SaveSkill("", "deploy-gpu", "初版描述", "# 步骤\r\n1. 检查节点\r\n"); err != nil {
		t.Fatalf("create skill failed: %v", err)
	}

	// Add an extra frontmatter key and a supporting file on disk.
	skillDir := filepath.Join(dir, "skills", "deploy-gpu")
	manifestPath := filepath.Join(skillDir, skillManifest)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	withExtra := strings.Replace(string(raw), "name: deploy-gpu\n", "name: deploy-gpu\nlicense: Apache-2.0\n", 1)
	if err := os.WriteFile(manifestPath, []byte(withExtra), 0600); err != nil {
		t.Fatal(err)
	}
	refDir := filepath.Join(skillDir, "references")
	if err := os.MkdirAll(refDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, "checklist.md"), []byte("check"), 0600); err != nil {
		t.Fatal(err)
	}

	items, err := b.ListSkills()
	if err != nil {
		t.Fatal(err)
	}
	var skillID string
	var foundSupporting []string
	for _, item := range items {
		if item.Name == "deploy-gpu" {
			skillID = item.ID
			foundSupporting = item.SupportingFiles
			if item.Description != "初版描述" || !item.Editable {
				t.Fatalf("unexpected listed skill: %#v", item)
			}
		}
	}
	if skillID == "" || !slices.Equal(foundSupporting, []string{"references/checklist.md"}) {
		t.Fatalf("missing skill or supporting files: id=%q files=%v", skillID, foundSupporting)
	}

	if err := b.SaveSkill(skillID, "deploy-gpu", "更新后的描述", "# 新正文\n- 完成"); err != nil {
		t.Fatalf("update skill failed: %v", err)
	}
	desc, body, err := b.ReadSkill(skillID)
	if err != nil || desc != "更新后的描述" || !strings.Contains(body, "# 新正文") {
		t.Fatalf("ReadSkill after update: desc=%q body=%q err=%v", desc, body, err)
	}
	updatedRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updatedRaw), "license: Apache-2.0") {
		t.Fatalf("extra frontmatter lost after structured SaveSkill:\n%s", updatedRaw)
	}
}

func TestBundledRemoteLinuxMCPSkillIsValidAndUpToDate(t *testing.T) {
	catalog := newSkillsCatalog("", nil)
	entries := catalog.List()
	if len(entries) != 1 || entries[0].Name != "remote-linux-mcp" {
		t.Fatalf("unexpected bundled entries: %#v", entries)
	}
	if n := utf8.RuneCountInString(entries[0].Description); n == 0 || n > 1024 {
		t.Fatalf("invalid bundled description length: %d", n)
	}
	_, raw, err := catalog.Read(entries[0].URI)
	if err != nil {
		t.Fatal(err)
	}
	_, setupRaw, err := catalog.Read("skill://remote-linux-mcp/references/setup-and-config.md")
	if err != nil {
		t.Fatal(err)
	}
	_, toolsRaw, err := catalog.Read("skill://remote-linux-mcp/references/tools-and-troubleshooting.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw) + "\n" + string(setupRaw) + "\n" + string(toolsRaw)
	for _, want := range []string{
		"start-app.bat", "-H=windowsgui",
		"list_hosts", "fleet_status", "reload_config", "reset_connections",
		"authenticate_bastion", "find_skills",
		"read_file", "write_file", "edit_file", "grep", "glob_files", "exec",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("bundled remote-linux-mcp skill missing %q", want)
		}
	}
	for _, forbidden := range []string{"start-go.bat", "job_start", "job_status", "job_stop", "job_list", "job_tail", "lease_state"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("bundled remote-linux-mcp skill still references removed %q", forbidden)
		}
	}
}

func TestDesktopBackendStatusPopulatesConnectedAtAndUnknownResultWarning(t *testing.T) {
	direct := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	host, port := hostPort(t, direct.listener.Addr().String())
	cfg := &config{
		Nodes: map[string]node{
			"node-a": {Via: "direct", Access: "full", Address: host, Port: port, User: "fixture", Auth: "key", Key: direct.key, KnownHosts: direct.trust},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tools := &toolService{pool: pool}
	if _, err := pool.Probe(ctx, "node-a"); err != nil {
		t.Fatal(err)
	}
	id := tools.beginActivity("node-a", "exec")
	tools.finishActivity(id, "结果未知")

	backend := &desktopBackend{service: &runningService{
		ctx: ctx, tools: tools, done: make(chan struct{}),
	}}
	status := backend.Status()
	if len(status.Nodes) != 1 || status.Nodes[0].ConnectedAt.IsZero() {
		t.Fatalf("expected ConnectedAt to be populated on connected node: %#v", status.Nodes)
	}
	if len(status.Activity) != 1 || !strings.Contains(status.Activity[0].Detail, "上一条操作结果未知") {
		t.Fatalf("expected unknown-result safety warning on Activity.Detail: %#v", status.Activity)
	}
}

func TestDesktopBackendDeleteNode(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	initial := `[daemon]
port = 8766

[hosts]
allowed = ["node-a", "node-b"]

[host.node-a]
via = "direct"
address = "127.0.0.1"
port = 22
user = "u"
access = "full"

[host.node-b]
via = "direct"
address = "127.0.0.2"
port = 22
user = "u"
access = "read_only"
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backend := newDesktopBackend(ctx, cfgPath, "127.0.0.1:0", 10*time.Second, true, false)
	if _, err := backend.Start(nil, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Stop() }()

	if msg, err := backend.DeleteNode(ctx, "node-a"); err != nil || !strings.Contains(msg, "已删除") {
		t.Fatalf("DeleteNode(node-a) = %q, %v", msg, err)
	}

	// Backup matches original file verbatim.
	bak, err := os.ReadFile(cfgPath + ".bak")
	if err != nil || string(bak) != initial {
		t.Fatalf("backup mismatch: err=%v", err)
	}

	// Service hot-reloaded and removed node-a.
	status := backend.Status()
	if len(status.Nodes) != 1 || status.Nodes[0].Alias != "node-b" {
		t.Fatalf("expected only node-b remaining, got %#v", status.Nodes)
	}

	// Reloaded config preserves explicit allowlist containing only node-b.
	reloaded, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.Nodes["node-a"]; ok {
		t.Fatal("node-a still present in config.toml")
	}
	if len(reloaded.Hosts.Allowed) != 1 || reloaded.Hosts.Allowed[0] != "node-b" {
		t.Fatalf("unexpected allowlist after deleting node-a: %#v", reloaded.Hosts.Allowed)
	}

	// Deleting the last allowed node must keep an explicit empty allowlist (deny-all, not nil/unrestricted).
	if _, err := backend.DeleteNode(ctx, "node-b"); err != nil {
		t.Fatalf("DeleteNode(node-b) failed: %v", err)
	}
	reloaded, err = loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Nodes) != 0 {
		t.Fatalf("expected 0 nodes after deleting node-b, got %#v", reloaded.Nodes)
	}
	if reloaded.Hosts.Allowed == nil || len(reloaded.Hosts.Allowed) != 0 {
		t.Fatalf("expected explicit empty allowlist [], got %#v", reloaded.Hosts.Allowed)
	}

	// Deleting an unknown node fails cleanly.
	if _, err := backend.DeleteNode(ctx, "missing"); err == nil {
		t.Fatal("expected error deleting nonexistent node")
	}
}
