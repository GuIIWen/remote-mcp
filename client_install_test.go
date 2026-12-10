package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

func TestUpdateConfigPortPreservesCommentsAndCreatesBackup(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	original := "# keep comment\n[daemon]\nport = 8765\nremote_auth = true\n\n[hosts]\nallowed = [\"*\"]\n"
	if err := os.WriteFile(cfgPath, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	if err := updateConfigPort(cfgPath, 0); err == nil {
		t.Fatal("expected error for port 0")
	}
	if err := updateConfigPort(cfgPath, 70000); err == nil {
		t.Fatal("expected error for port 70000")
	}

	if err := updateConfigPort(cfgPath, 9123); err != nil {
		t.Fatalf("updateConfigPort failed: %v", err)
	}
	bak, err := os.ReadFile(cfgPath + ".bak")
	if err != nil || string(bak) != original {
		t.Fatalf("backup mismatch: err=%v content=%q", err, string(bak))
	}
	updated, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "# keep comment") || !strings.Contains(string(updated), "remote_auth = true") {
		t.Fatalf("lost comments or sibling daemon keys: %s", string(updated))
	}
	parsed, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("reload updated config: %v", err)
	}
	if parsed.Daemon.Port != 9123 || !parsed.Daemon.RemoteAuth {
		t.Fatalf("unexpected parsed daemon config: %+v", parsed.Daemon)
	}

	// Config without [daemon] table should have [daemon] created cleanly.
	noDaemon := filepath.Join(dir, "no_daemon.toml")
	if err := os.WriteFile(noDaemon, []byte("[hosts]\nallowed = []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(noDaemon, 8888); err != nil {
		t.Fatalf("updateConfigPort without [daemon]: %v", err)
	}
	parsed2, err := loadConfig(noDaemon)
	if err != nil || parsed2.Daemon.Port != 8888 {
		t.Fatalf("expected port 8888, got %+v err=%v", parsed2, err)
	}

	// Config with Windows UTF-8 BOM must also parse and update cleanly.
	bomCfg := filepath.Join(dir, "bom.toml")
	if err := os.WriteFile(bomCfg, append([]byte{0xEF, 0xBB, 0xBF}, []byte("[daemon]\nport = 8765\n[hosts]\nallowed = []\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(bomCfg, 8899); err != nil {
		t.Fatalf("updateConfigPort with UTF-8 BOM: %v", err)
	}
	parsed3, err := loadConfig(bomCfg)
	if err != nil || parsed3.Daemon.Port != 8899 {
		t.Fatalf("expected BOM port 8899, got %+v err=%v", parsed3, err)
	}
}

func TestInstallMCPClientsFreshAndInPlacePreservesExisting(t *testing.T) {
	home := t.TempDir()

	// Pre-populate existing configs with other servers, keys, and comments.
	claudePath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudePath, []byte(`{
  "numStartups": 12,
  "mcpServers": {
    "other": {"command": "node", "args": ["a.js"]},
    "remote-linux": {"type": "http", "url": "http://127.0.0.1:8765/mcp"}
  }
}`), 0600); err != nil {
		t.Fatal(err)
	}

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(codexDir, "config.toml")
	codexInitial := "# user comment\nmodel = \"gpt-5\"\n\n[mcp_servers.remote-linux]\nurl = \"http://127.0.0.1:8765/mcp\"\n\n[mcp_servers.other]\ncommand = \"node\"\n"
	if err := os.WriteFile(codexPath, []byte(codexInitial), 0600); err != nil {
		t.Fatal(err)
	}

	agyDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(agyDir, 0700); err != nil {
		t.Fatal(err)
	}
	agyPath := filepath.Join(agyDir, "mcp_config.json")
	if err := os.WriteFile(agyPath, []byte(`{
  "mcpServers": {
    "chrome-devtools": {"command": "npx"},
    "remote-linux": {"serverUrl": "http://127.0.0.1:8765/mcp"}
  }
}`), 0600); err != nil {
		t.Fatal(err)
	}

	const nextURL = "http://127.0.0.1:8777/mcp"
	summary, err := installMCPClient(home, "all", nextURL)
	if err != nil {
		t.Fatalf("installMCPClient all failed: %v", err)
	}
	for _, want := range []string{"Claude Code", "Codex", "Antigravity", nextURL} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q: %s", want, summary)
		}
	}

	// Verify Claude JSON.
	var claudeDoc map[string]any
	rawClaude, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawClaude, &claudeDoc); err != nil {
		t.Fatal(err)
	}
	if claudeDoc["numStartups"] != float64(12) {
		t.Fatalf("lost top-level key in .claude.json: %v", claudeDoc)
	}
	claudeServers := claudeDoc["mcpServers"].(map[string]any)
	if _, ok := claudeServers["other"]; !ok {
		t.Fatalf("lost sibling server in .claude.json: %v", claudeServers)
	}
	rlClaude := claudeServers["remote-linux"].(map[string]any)
	if rlClaude["type"] != "http" || rlClaude["url"] != nextURL {
		t.Fatalf("unexpected claude remote-linux entry: %v", rlClaude)
	}

	// Verify Codex TOML preserved comments and sibling servers.
	rawCodex, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCodex), "# user comment") || !strings.Contains(string(rawCodex), "[mcp_servers.other]") {
		t.Fatalf("codex config lost comment or sibling table: %s", string(rawCodex))
	}
	var codexDoc map[string]any
	if err := toml.Unmarshal(rawCodex, &codexDoc); err != nil {
		t.Fatalf("codex config invalid TOML: %v\n%s", err, string(rawCodex))
	}
	codexServers := codexDoc["mcp_servers"].(map[string]any)
	rlCodex := codexServers["remote-linux"].(map[string]any)
	if rlCodex["url"] != nextURL {
		t.Fatalf("unexpected codex remote-linux url: %v", rlCodex)
	}

	// Verify Antigravity JSON updated url, dropped legacy serverUrl, preserved sibling.
	var agyDoc map[string]any
	rawAgy, err := os.ReadFile(agyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawAgy, &agyDoc); err != nil {
		t.Fatal(err)
	}
	agyServers := agyDoc["mcpServers"].(map[string]any)
	if _, ok := agyServers["chrome-devtools"]; !ok {
		t.Fatalf("lost sibling server in mcp_config.json: %v", agyServers)
	}
	rlAgy := agyServers["remote-linux"].(map[string]any)
	if rlAgy["url"] != nextURL {
		t.Fatalf("unexpected antigravity url: %v", rlAgy)
	}
	if _, hasLegacy := rlAgy["serverUrl"]; hasLegacy {
		t.Fatalf("legacy serverUrl should be removed: %v", rlAgy)
	}
	if _, hasType := rlAgy["type"]; hasType {
		t.Fatalf("antigravity entry should not include type field: %v", rlAgy)
	}

	// Fresh home directory (no pre-existing config files).
	freshHome := t.TempDir()
	if _, err := installMCPClient(freshHome, "all", "http://127.0.0.1:8765/mcp"); err != nil {
		t.Fatalf("fresh install all failed: %v", err)
	}
	for _, p := range []string{
		filepath.Join(freshHome, ".claude.json"),
		filepath.Join(freshHome, ".codex", "config.toml"),
		filepath.Join(freshHome, ".gemini", "config", "mcp_config.json"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected created file %s: %v", p, err)
		}
	}

	if _, err := installMCPClient(freshHome, "unknown", nextURL); err == nil {
		t.Fatal("expected error for unknown client")
	}
}

func TestDesktopBackendSetPortUpdatesListenAndConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[daemon]\nport = 8765\n[hosts]\nallowed = []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b := newDesktopBackend(context.Background(), cfgPath, "127.0.0.1:8766", 10*time.Second, true, false)
	if got := b.CurrentPort(); got != 8766 {
		t.Fatalf("CurrentPort() = %d, want 8766 (from listen override)", got)
	}
	if _, err := b.SetPort(8799); err != nil {
		t.Fatalf("SetPort failed: %v", err)
	}
	if got := b.CurrentPort(); got != 8799 {
		t.Fatalf("CurrentPort() after SetPort = %d, want 8799", got)
	}
	parsed, err := loadConfig(cfgPath)
	if err != nil || parsed.Daemon.Port != 8799 {
		t.Fatalf("config port after SetPort = %+v err=%v", parsed, err)
	}

	// SaveConfig changing [daemon].port should also sync listen override.
	if _, err := b.SaveConfig("[daemon]\nport = 8801\n[hosts]\nallowed = []\n"); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if got := b.CurrentPort(); got != 8801 {
		t.Fatalf("CurrentPort() after SaveConfig = %d, want 8801", got)
	}
}

func TestUpdateConfigPortWithTrailingHeaderComments(t *testing.T) {
	dir := t.TempDir()

	// Case 1: [daemon] omits port, next section has trailing `# comment` and its own `port = 22`.
	cfg1 := filepath.Join(dir, "trailing_comment.toml")
	raw1 := strings.Join([]string{
		"[daemon]",
		"remote_auth = false",
		"",
		"[host.fixture] # comment",
		`via = "direct"`,
		`address = "127.0.0.1"`,
		"port = 22",
		`user = "fixture"`,
		`auth = "key"`,
		"",
		"[hosts]",
		`allowed = ["*"]`,
		"",
	}, "\n")
	if err := os.WriteFile(cfg1, []byte(raw1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfg1, 9000); err != nil {
		t.Fatalf("updateConfigPort failed: %v", err)
	}
	parsed1, err := loadConfig(cfg1)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if parsed1.Daemon.Port != 9000 {
		t.Fatalf("[daemon].port = %d, want 9000", parsed1.Daemon.Port)
	}
	if parsed1.Nodes["fixture"].Port != 22 {
		t.Fatalf("[host.fixture].port = %d, want 22 (must not be overwritten)", parsed1.Nodes["fixture"].Port)
	}

	// Case 2: [daemon] itself has a trailing `# comment` and omits port, followed by
	// another commented header.
	cfg2 := filepath.Join(dir, "daemon_comment.toml")
	raw2 := strings.Join([]string{
		"[daemon] # daemon section comment",
		"remote_auth = true",
		"",
		`[host."node.1"] # quoted node name with trailing comment`,
		`via = "direct"`,
		`address = "127.0.0.1"`,
		"port = 2222",
		`user = "fixture"`,
		`auth = "key"`,
		"",
		"[hosts]",
		`allowed = ["*"]`,
		"",
	}, "\n")
	if err := os.WriteFile(cfg2, []byte(raw2), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfg2, 9100); err != nil {
		t.Fatalf("updateConfigPort with commented [daemon] failed: %v", err)
	}
	parsed2, err := loadConfig(cfg2)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if parsed2.Daemon.Port != 9100 {
		t.Fatalf("[daemon].port = %d, want 9100", parsed2.Daemon.Port)
	}
	if parsed2.Nodes["node.1"].Port != 2222 {
		t.Fatalf(`[host."node.1"].port = %d, want 2222`, parsed2.Nodes["node.1"].Port)
	}
	// Updating [daemon] # comment again when port already exists should update in-place.
	if err := updateConfigPort(cfg2, 9200); err != nil {
		t.Fatalf("second updateConfigPort failed: %v", err)
	}
	parsed2b, err := loadConfig(cfg2)
	if err != nil {
		t.Fatalf("loadConfig second time failed: %v", err)
	}
	if parsed2b.Daemon.Port != 9200 || parsed2b.Nodes["node.1"].Port != 2222 {
		t.Fatalf("unexpected ports after second update: daemon=%d node=%d", parsed2b.Daemon.Port, parsed2b.Nodes["node.1"].Port)
	}

	// Case 3: [[array_of_tables]] and quoted `#` inside table headers must also terminate [daemon].
	raw3 := "[daemon] # comment\nremote_auth = false\n\n[[extra]] # array table\nport = 22\n\n[other.\"a#b\"] # hash in quoted header\nport = 33\n"
	updated3 := updateTOMLSectionKey(raw3, "[daemon]", "port", "9300")
	var doc3 map[string]any
	if err := toml.Unmarshal([]byte(updated3), &doc3); err != nil {
		t.Fatalf("updated TOML invalid: %v\n%s", err, updated3)
	}
	if err := verifyTOMLSectionKey(updated3, "[daemon]", "port", int64(9300)); err != nil {
		t.Fatalf("verifyTOMLSectionKey failed: %v\n%s", err, updated3)
	}
	extras, ok := doc3["extra"].([]any)
	if !ok || len(extras) != 1 || extras[0].(map[string]any)["port"] != int64(22) {
		t.Fatalf("[[extra]].port was corrupted: %#v\n%s", doc3["extra"], updated3)
	}
	otherMap, ok := doc3["other"].(map[string]any)
	if !ok || otherMap["a#b"].(map[string]any)["port"] != int64(33) {
		t.Fatalf(`[other."a#b"].port was corrupted: %#v\n%s`, doc3["other"], updated3)
	}
}
