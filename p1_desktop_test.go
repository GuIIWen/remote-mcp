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
	want = []string{"-desktop", "-config", `C:\cfg\config.toml`, "-timeout", "1m30s", "-lazy"}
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
	text := string(raw)
	for _, want := range []string{"start-app.bat", "-H=windowsgui", "list_hosts", "reload_config", "reset_connections", "read_file", "write_file", "edit_file", "grep", "glob_files", "exec"} {
		if !strings.Contains(text, want) {
			t.Fatalf("bundled SKILL.md missing %q", want)
		}
	}
	if strings.Contains(text, "start-go.bat") {
		t.Fatal("bundled SKILL.md still references removed start-go.bat")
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
