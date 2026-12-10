package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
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
	t.Setenv("CODEX_HOME", "")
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
	if err := verifyTOMLSectionKey(raw3, updated3, "[daemon]", "port", int64(9300)); err != nil {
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

func TestInstallCodexPreservesMultilineStringsContainingFakeSection(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	const devInstructions = "\n[mcp_servers.remote-linux]\nurl = \"http://example/mcp\"\n"
	const litInstructions = "\n[mcp_servers.remote-linux]\nurl = \"http://literal-example/mcp\"\n"

	makeCodexConfig := func(realURL string) string {
		return "developer_instructions = \"\"\"" + devInstructions + "\"\"\"\n" +
			"literal_notes = '''" + litInstructions + "'''\n\n" +
			"[mcp_servers.remote-linux]\n" +
			"url = \"" + realURL + "\"\n\n" +
			"[mcp_servers.other]\n" +
			"command = \"node\"\n"
	}

	// Case 1: real [mcp_servers.remote-linux] ALREADY matches target URL.
	// The fake section inside developer_instructions must remain byte-for-byte unchanged.
	home1 := t.TempDir()
	codexDir1 := filepath.Join(home1, ".codex")
	if err := os.MkdirAll(codexDir1, 0700); err != nil {
		t.Fatal(err)
	}
	codexPath1 := filepath.Join(codexDir1, "config.toml")
	initial1 := makeCodexConfig("http://127.0.0.1:8765/mcp")
	if err := os.WriteFile(codexPath1, []byte(initial1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := installMCPClient(home1, "codex", "http://127.0.0.1:8765/mcp"); err != nil {
		t.Fatalf("installMCPClient codex (matching URL) failed: %v", err)
	}
	got1Bytes, err := os.ReadFile(codexPath1)
	if err != nil {
		t.Fatal(err)
	}
	var doc1 map[string]any
	if err := toml.Unmarshal(got1Bytes, &doc1); err != nil {
		t.Fatalf("invalid TOML after codex install: %v\n%s", err, string(got1Bytes))
	}
	if doc1["developer_instructions"] != strings.TrimPrefix(devInstructions, "\n") {
		t.Fatalf("developer_instructions was mutated:\ngot:  %q\nwant: %q", doc1["developer_instructions"], strings.TrimPrefix(devInstructions, "\n"))
	}
	if doc1["literal_notes"] != strings.TrimPrefix(litInstructions, "\n") {
		t.Fatalf("literal_notes was mutated:\ngot:  %q\nwant: %q", doc1["literal_notes"], strings.TrimPrefix(litInstructions, "\n"))
	}
	if doc1["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)["url"] != "http://127.0.0.1:8765/mcp" {
		t.Fatalf("unexpected remote-linux url: %#v", doc1["mcp_servers"])
	}

	// Case 2: real [mcp_servers.remote-linux] has a DIFFERENT URL.
	// Only the real table is updated; both multi-line strings stay byte-for-byte identical.
	home2 := t.TempDir()
	codexDir2 := filepath.Join(home2, ".codex")
	if err := os.MkdirAll(codexDir2, 0700); err != nil {
		t.Fatal(err)
	}
	codexPath2 := filepath.Join(codexDir2, "config.toml")
	initial2 := makeCodexConfig("http://127.0.0.1:8765/mcp")
	if err := os.WriteFile(codexPath2, []byte(initial2), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := installMCPClient(home2, "codex", "http://127.0.0.1:9999/mcp"); err != nil {
		t.Fatalf("installMCPClient codex (different URL) failed: %v", err)
	}
	got2Bytes, err := os.ReadFile(codexPath2)
	if err != nil {
		t.Fatal(err)
	}
	var doc2 map[string]any
	if err := toml.Unmarshal(got2Bytes, &doc2); err != nil {
		t.Fatalf("invalid TOML after codex install: %v\n%s", err, string(got2Bytes))
	}
	if doc2["developer_instructions"] != strings.TrimPrefix(devInstructions, "\n") {
		t.Fatalf("developer_instructions was mutated:\ngot:  %q", doc2["developer_instructions"])
	}
	if doc2["literal_notes"] != strings.TrimPrefix(litInstructions, "\n") {
		t.Fatalf("literal_notes was mutated:\ngot:  %q", doc2["literal_notes"])
	}
	if doc2["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)["url"] != "http://127.0.0.1:9999/mcp" {
		t.Fatalf("real remote-linux url was not updated: %#v", doc2["mcp_servers"])
	}
	if !strings.Contains(string(got2Bytes), `url = "http://example/mcp"`) {
		t.Fatalf("raw developer_instructions text was modified:\n%s", string(got2Bytes))
	}

	// Case 3: verifyTOMLSectionKey rejects any edit that accidentally alters another key.
	corrupted := strings.Replace(initial1, "http://example/mcp", "http://127.0.0.1:8765/mcp", 1)
	if err := verifyTOMLSectionKey(initial1, corrupted, "[mcp_servers.remote-linux]", "url", "http://127.0.0.1:8765/mcp"); err == nil {
		t.Fatal("expected verifyTOMLSectionKey to reject unrelated mutation of developer_instructions")
	}
}

func TestUpdateConfigPortDottedKeyAndInlineTable(t *testing.T) {
	dir := t.TempDir()

	// Case 1: top-level dotted key `daemon.port = 8765`.
	cfg1 := filepath.Join(dir, "dotted.toml")
	raw1 := "daemon.port = 8765 # default\n[hosts]\nallowed = [\"*\"]\n"
	if err := os.WriteFile(cfg1, []byte(raw1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfg1, 9000); err != nil {
		t.Fatalf("updateConfigPort on dotted key failed: %v", err)
	}
	got1, err := os.ReadFile(cfg1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got1), "[daemon]") {
		t.Fatalf("unexpected duplicate [daemon] section appended:\n%s", string(got1))
	}
	parsed1, err := loadConfig(cfg1)
	if err != nil || parsed1.Daemon.Port != 9000 {
		t.Fatalf("expected parsed port 9000, got %+v err=%v\n%s", parsed1, err, string(got1))
	}

	// Case 2: sibling dotted key `daemon.gpu_poll_interval = 60` without `daemon.port`.
	cfg2 := filepath.Join(dir, "dotted_sibling.toml")
	raw2 := "daemon.gpu_poll_interval = 60\n[hosts]\nallowed = [\"*\"]\n"
	if err := os.WriteFile(cfg2, []byte(raw2), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfg2, 9001); err != nil {
		t.Fatalf("updateConfigPort on sibling dotted key failed: %v", err)
	}
	parsed2, err := loadConfig(cfg2)
	if err != nil || parsed2.Daemon.Port != 9001 || parsed2.Daemon.GPUPollInterval != 60 {
		t.Fatalf("unexpected parsed config for sibling dotted key: %+v err=%v", parsed2, err)
	}

	// Case 3: inline table `daemon = { host = "127.0.0.1", port = 8765 }`.
	cfg3 := filepath.Join(dir, "inline.toml")
	raw3 := "daemon = { host = \"127.0.0.1\", port = 8765 }\n[hosts]\nallowed = [\"*\"]\n"
	if err := os.WriteFile(cfg3, []byte(raw3), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfg3, 9000); err != nil {
		t.Fatalf("updateConfigPort on inline table failed: %v", err)
	}
	got3, err := os.ReadFile(cfg3)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got3), "[daemon]") {
		t.Fatalf("unexpected duplicate [daemon] section appended for inline table:\n%s", string(got3))
	}
	var doc3 map[string]any
	if err := toml.Unmarshal(got3, &doc3); err != nil {
		t.Fatalf("updated inline-table TOML invalid: %v\n%s", err, string(got3))
	}
	daemonMap := doc3["daemon"].(map[string]any)
	if daemonMap["host"] != "127.0.0.1" || daemonMap["port"] != int64(9000) {
		t.Fatalf("inline table not updated cleanly: %#v\n%s", daemonMap, string(got3))
	}
	parsed3, err := loadConfig(cfg3)
	if err != nil || parsed3.Daemon.Port != 9000 {
		t.Fatalf("loadConfig failed on updated inline table: %+v err=%v", parsed3, err)
	}

	// Case 4: inline table missing target key -> inserts key inside `{ ... }`.
	if err := updateConfigGPUPollInterval(cfg3, 120); err != nil {
		t.Fatalf("updateConfigGPUPollInterval on inline table failed: %v", err)
	}
	parsed4, err := loadConfig(cfg3)
	if err != nil || parsed4.Daemon.Port != 9000 || parsed4.Daemon.GPUPollInterval != 120 {
		t.Fatalf("unexpected parsed config after inline-table gpu_poll_interval insert: %+v err=%v", parsed4, err)
	}
}

func TestInstallCodexPreservesMixedLineEndingsInMultilineString(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(codexDir, "config.toml")

	// LF inside multi-line developer_instructions + CRLF in [mcp_servers.remote-linux].
	devBlock := "developer_instructions = \"\"\"\na\nb\n\"\"\"\n"
	initial := devBlock +
		"\r\n[mcp_servers.remote-linux]\r\n" +
		"url = \"http://old/mcp\"\r\n"
	if err := os.WriteFile(codexPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := installCodexMCPClient(codexPath, "http://127.0.0.1:9100/mcp"); err != nil {
		t.Fatalf("installCodexMCPClient failed on mixed LF/CRLF config: %v", err)
	}
	gotBytes, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.HasPrefix(got, devBlock) {
		t.Fatalf("developer_instructions bytes/LF were modified:\ngot:  %q\nwant prefix: %q", got, devBlock)
	}
	if !strings.Contains(got, "[mcp_servers.remote-linux]\r\nurl = \"http://127.0.0.1:9100/mcp\"\r\n") {
		t.Fatalf("CRLF section was not updated cleanly:\n%q", got)
	}

	var doc map[string]any
	if err := toml.Unmarshal(gotBytes, &doc); err != nil {
		t.Fatalf("updated mixed-EOL TOML failed to parse: %v\n%q", err, got)
	}
	if doc["developer_instructions"] != "a\nb\n" {
		t.Fatalf("developer_instructions decoded value changed: got %q, want %q", doc["developer_instructions"], "a\nb\n")
	}
	if doc["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)["url"] != "http://127.0.0.1:9100/mcp" {
		t.Fatalf("remote-linux url not updated: %#v", doc["mcp_servers"])
	}
}

func TestUpdateConfigPortWithUnrelatedNaNValue(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nan.toml")
	raw := "extra = nan\nnested = [nan, 1.5]\n\n[daemon]\nport = 8765\n\n[hosts]\nallowed = [\"*\"]\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfgPath, 9222); err != nil {
		t.Fatalf("updateConfigPort failed when config contains unrelated nan: %v", err)
	}
	gotBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := toml.Unmarshal(gotBytes, &doc); err != nil {
		t.Fatalf("invalid TOML after update: %v\n%s", err, string(gotBytes))
	}
	extra, ok := doc["extra"].(float64)
	if !ok || !math.IsNaN(extra) {
		t.Fatalf("expected extra=NaN to be preserved, got %#v", doc["extra"])
	}
	if doc["daemon"].(map[string]any)["port"] != int64(9222) {
		t.Fatalf("expected daemon.port = 9222, got %#v", doc["daemon"])
	}
}

func TestInstallCodexDottedMultilineKeyInsertsAfterClosingDelimiter(t *testing.T) {
	t.Run("basic-multiline-string", func(t *testing.T) {
		codexPath := filepath.Join(t.TempDir(), "config.toml")
		raw := "mcp_servers.remote-linux.note = \"\"\"\nline1\nline2\n\"\"\"\n\n[mcp_servers.other]\ncommand = \"node\"\n"
		if err := os.WriteFile(codexPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := installCodexMCPClient(codexPath, "http://127.0.0.1:9333/mcp"); err != nil {
			t.Fatalf("installCodexMCPClient failed on multiline dotted key: %v", err)
		}
		gotBytes, err := os.ReadFile(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(gotBytes)
		var doc map[string]any
		if err := toml.Unmarshal(gotBytes, &doc); err != nil {
			t.Fatalf("updated TOML invalid: %v\n%s", err, got)
		}
		rl := doc["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)
		if rl["note"] != "line1\nline2\n" {
			t.Fatalf("multiline dotted key note was corrupted: %q\n%s", rl["note"], got)
		}
		if rl["url"] != "http://127.0.0.1:9333/mcp" {
			t.Fatalf("expected url inserted after closing delimiter, got %#v\n%s", rl, got)
		}
		closeIdx := strings.Index(got, "\"\"\"\n")
		urlIdx := strings.Index(got, "mcp_servers.remote-linux.url = ")
		if closeIdx < 0 || urlIdx < 0 || urlIdx < closeIdx {
			t.Fatalf("expected url line after closing \"\"\", got:\n%s", got)
		}
	})

	t.Run("literal-multiline-string", func(t *testing.T) {
		codexPath := filepath.Join(t.TempDir(), "config.toml")
		raw := "mcp_servers.remote-linux.note = '''\nline1\nline2\n'''\n"
		if err := os.WriteFile(codexPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := installCodexMCPClient(codexPath, "http://127.0.0.1:9444/mcp"); err != nil {
			t.Fatalf("installCodexMCPClient failed on literal multiline dotted key: %v", err)
		}
		gotBytes, err := os.ReadFile(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := toml.Unmarshal(gotBytes, &doc); err != nil {
			t.Fatalf("updated TOML invalid: %v\n%s", err, string(gotBytes))
		}
		rl := doc["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)
		if rl["note"] != "line1\nline2\n" || rl["url"] != "http://127.0.0.1:9444/mcp" {
			t.Fatalf("unexpected parsed map: %#v\n%s", rl, string(gotBytes))
		}
	})

	t.Run("multiline-array", func(t *testing.T) {
		codexPath := filepath.Join(t.TempDir(), "config.toml")
		raw := "mcp_servers.remote-linux.enabled_tools = [\n  \"exec\",\n  \"read_file\"\n]\n"
		if err := os.WriteFile(codexPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := installCodexMCPClient(codexPath, "http://127.0.0.1:9555/mcp"); err != nil {
			t.Fatalf("installCodexMCPClient failed on multiline array dotted key: %v", err)
		}
		gotBytes, err := os.ReadFile(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := toml.Unmarshal(gotBytes, &doc); err != nil {
			t.Fatalf("updated TOML invalid: %v\n%s", err, string(gotBytes))
		}
		rl := doc["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)
		if rl["url"] != "http://127.0.0.1:9555/mcp" {
			t.Fatalf("expected url inserted after multiline array, got %#v\n%s", rl, string(gotBytes))
		}
	})
}

func TestInstallCodexRejectsConflictingStdioEntry(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "table-command-and-args",
			raw:  "[mcp_servers.remote-linux]\ncommand = \"npx\"\nargs = [\"-y\", \"remote-linux-mcp\"]\n",
		},
		{
			name: "dotted-args",
			raw:  "mcp_servers.remote-linux.args = [\n  \"--flag\",\n  \"value\"\n]\n",
		},
		{
			name: "table-cwd",
			raw:  "[mcp_servers.remote-linux]\ncwd = \"/tmp\"\n",
		},
		{
			name: "subtable-env",
			raw:  "[mcp_servers.remote-linux.env]\nFOO = \"bar\"\n",
		},
		{
			name: "table-env-vars",
			raw:  "[mcp_servers.remote-linux]\nenv_vars = [\"API_KEY\"]\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codexPath := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(codexPath, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := installCodexMCPClient(codexPath, "http://127.0.0.1:9666/mcp"); err == nil {
				t.Fatalf("expected error for conflicting stdio entry (%s), got nil", tc.name)
			}
			got, err := os.ReadFile(codexPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.raw {
				t.Fatalf("conflicting config was modified:\ngot:\n%s\nwant:\n%s", string(got), tc.raw)
			}
			if _, err := os.Stat(codexPath + ".bak"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no .bak file created on rejected install, stat err=%v", err)
			}
		})
	}
}

func TestUpdateConfigPortIgnoresBracketedArrayElementLookingLikeHeader(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	raw := strings.Join([]string{
		`matrix = [`,
		`  ["daemon"],`,
		`  ["other"]`,
		`]`,
		`[daemon]`,
		`port = 8765`,
		``,
		`[hosts]`,
		`allowed = ["*"]`,
		``,
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := updateConfigPort(cfgPath, 9000); err != nil {
		t.Fatalf("updateConfigPort failed: %v", err)
	}
	gotBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	var doc map[string]any
	if err := toml.Unmarshal(gotBytes, &doc); err != nil {
		t.Fatalf("updated config invalid TOML: %v\n%s", err, got)
	}
	daemonTbl, ok := doc["daemon"].(map[string]any)
	if !ok || daemonTbl["port"] != int64(9000) {
		t.Fatalf("expected [daemon].port = 9000, got %#v\n%s", doc["daemon"], got)
	}
	if !strings.Contains(got, "matrix = [\n  [\"daemon\"],\n  [\"other\"]\n]") {
		t.Fatalf("matrix array was unexpectedly modified:\n%s", got)
	}
}

func TestInstallMCPClientCodexRespectsCODEXHOME(t *testing.T) {
	const mcpURL = "http://127.0.0.1:9777/mcp"

	t.Run("target-codex-absolute-CODEX_HOME", func(t *testing.T) {
		home := t.TempDir()
		customDir := filepath.Join(t.TempDir(), "custom-codex")
		t.Setenv("CODEX_HOME", customDir)

		summary, err := installMCPClient(home, "codex", mcpURL)
		if err != nil {
			t.Fatalf("installMCPClient codex failed: %v", err)
		}
		customCfg := filepath.Join(customDir, "config.toml")
		if !strings.Contains(summary, customCfg) {
			t.Fatalf("summary did not mention %s: %s", customCfg, summary)
		}
		raw, err := os.ReadFile(customCfg)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", customCfg, err)
		}
		var doc map[string]any
		if err := toml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid TOML: %v\n%s", err, string(raw))
		}
		if doc["mcp_servers"].(map[string]any)["remote-linux"].(map[string]any)["url"] != mcpURL {
			t.Fatalf("unexpected codex url: %#v", doc["mcp_servers"])
		}
		defaultCfg := filepath.Join(home, ".codex", "config.toml")
		if _, err := os.Stat(defaultCfg); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("default %s should not be created when CODEX_HOME is set, stat err=%v", defaultCfg, err)
		}
	})

	t.Run("target-all-absolute-CODEX_HOME", func(t *testing.T) {
		home := t.TempDir()
		customDir := filepath.Join(t.TempDir(), "custom-codex-all")
		t.Setenv("CODEX_HOME", customDir)

		if _, err := installMCPClient(home, "all", mcpURL); err != nil {
			t.Fatalf("installMCPClient all failed: %v", err)
		}
		customCfg := filepath.Join(customDir, "config.toml")
		if _, err := os.Stat(customCfg); err != nil {
			t.Fatalf("expected %s to exist: %v", customCfg, err)
		}
		defaultCfg := filepath.Join(home, ".codex", "config.toml")
		if _, err := os.Stat(defaultCfg); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("default %s should not be created when CODEX_HOME is set, stat err=%v", defaultCfg, err)
		}
		for _, p := range []string{
			filepath.Join(home, ".claude.json"),
			filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		} {
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("expected sibling client file %s: %v", p, err)
			}
		}
	})

	t.Run("target-codex-tilde-CODEX_HOME", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("CODEX_HOME", "~/my-codex")

		if _, err := installMCPClient(home, "codex", mcpURL); err != nil {
			t.Fatalf("installMCPClient codex with ~/ CODEX_HOME failed: %v", err)
		}
		expectedCfg := filepath.Join(home, "my-codex", "config.toml")
		if _, err := os.Stat(expectedCfg); err != nil {
			t.Fatalf("expected %s to exist: %v", expectedCfg, err)
		}
		defaultCfg := filepath.Join(home, ".codex", "config.toml")
		if _, err := os.Stat(defaultCfg); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("default %s should not be created when CODEX_HOME is set, stat err=%v", defaultCfg, err)
		}
	})
}
