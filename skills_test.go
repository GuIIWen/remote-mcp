package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testSkillFile(t *testing.T, filename string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSkillCatalogPrecedenceAndDates(t *testing.T) {
	local, configured := t.TempDir(), t.TempDir()
	prefix := filepath.Join("billing", "refunds")
	manifest := []byte("---\r\nname: refunds\r\ndescription: Configured version\r\nmetadata:\r\n  published: 2026-12-02\r\n  nested: [2026-01-01T12:00:00Z, 3, true]\r\n---\r\n\r\n# Refunds\r\n")
	testSkillFile(t, filepath.Join(configured, prefix, skillManifest), manifest)
	testSkillFile(t, filepath.Join(configured, prefix, "new file &.txt"), []byte("extra"))
	testSkillFile(t, filepath.Join(local, prefix, skillManifest), []byte("---\nname: refunds\ndescription: Local version\n---\n"))
	testSkillFile(t, filepath.Join(configured, "invalid", skillManifest), []byte("---\nname: wrong\ndescription: Invalid\n---\n"))
	include := false
	cfg := SkillsConfig{Dirs: []string{configured}, IncludeBundled: &include}
	catalog := newSkillsCatalog(local, func() SkillsConfig { return cfg })
	entries := catalog.List()
	if len(entries) != 1 || entries[0].URI != "skill://billing/refunds/SKILL.md" || entries[0].Origin != "external" {
		t.Fatalf("unexpected catalog: %#v", entries)
	}
	meta := entries[0].Frontmatter["metadata"].(map[string]any)
	if meta["published"] != "2026-12-02" || meta["nested"].([]any)[0] != "2026-01-01T12:00:00Z" {
		t.Fatalf("metadata timestamps were not preserved as text: %#v", meta)
	}
	file, data, err := catalog.Read(entries[0].URI)
	if err != nil || !bytes.Equal(data, manifest) || file.Digest != skillDigest(manifest) {
		t.Fatalf("raw manifest or digest changed: %#v %v", file, err)
	}
	extraURI := "skill://billing/refunds/new%20file%20%26.txt"
	_, data, err = catalog.Read(extraURI)
	if err != nil || string(data) != "extra" {
		t.Fatalf("escaped supporting URI not readable: %q %v", data, err)
	}
	disabled := false
	cfg.Enabled = &disabled
	if len(catalog.List()) != 0 {
		t.Fatal("disabled skills are still served")
	}
}

func TestSharedSkillResourceUsesConfiguredRootPrecedence(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	uri := "skill://parent/child/SKILL.md"
	preferred := []byte("---\nname: child\ndescription: first root\n---\n")
	testSkillFile(t, filepath.Join(first, "parent", "child", skillManifest), preferred)
	testSkillFile(t, filepath.Join(second, "parent", skillManifest), []byte("---\nname: parent\ndescription: second root\n---\n"))
	testSkillFile(t, filepath.Join(second, "parent", "child", skillManifest), []byte("---\nname: child\ndescription: second root\n---\n"))
	catalog := newSkillsCatalog("", func() SkillsConfig { return SkillsConfig{Dirs: []string{first, second}} })
	for _, entry := range catalog.List() {
		for _, resource := range entry.Resources {
			if resource.URI == uri && resource.Digest != skillDigest(preferred) {
				t.Fatalf("%s advertised a different digest for shared resource %s", entry.URI, uri)
			}
		}
	}
	_, raw, err := catalog.Read(uri)
	if err != nil || !bytes.Equal(raw, preferred) {
		t.Fatalf("resource body did not follow configured root precedence: %q %v", raw, err)
	}
}

func TestSkillMutationsPreserveAndRestoreFiles(t *testing.T) {
	local, external := t.TempDir(), t.TempDir()
	catalog := newSkillsCatalog(local, nil)
	name := "my-skill"
	entry, err := catalog.Create(name, "v1", "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Create(name, "ignored", "ignored"); !errors.Is(err, errSkillExists) {
		t.Fatalf("duplicate create: %v", err)
	}
	oldResource := filepath.Join(entry.Dir, "extra.txt")
	testSkillFile(t, oldResource, []byte("keep me"))
	raw := []byte("---\r\nname: my-skill\r\ndescription: v2\r\nlicense: MIT\r\n---\r\n\r\nsecond\r\n")
	entry, err = catalog.SaveMarkdown(name, raw, true)
	if err != nil || len(entry.Resources) != 2 || entry.Frontmatter["license"] != "MIT" {
		t.Fatalf("new editor save missed resources: %#v %v", entry, err)
	}
	_, data, err := catalog.Read(entry.URI)
	if err != nil || !bytes.Equal(data, raw) {
		t.Fatalf("save changed bytes: %q %v", data, err)
	}
	if _, err := catalog.Update(name, "v3", strings.Repeat("a", skillMaxBytes)); err == nil {
		t.Fatal("oversized update was accepted")
	}
	data, err = os.ReadFile(filepath.Join(entry.Dir, skillManifest))
	if err != nil || !bytes.Equal(data, raw) {
		t.Fatal("rejected update replaced the original manifest")
	}
	src := filepath.Join(external, name)
	testSkillFile(t, filepath.Join(src, skillManifest), []byte("---\nname: my-skill\ndescription: imported\n---\n"))
	testSkillFile(t, filepath.Join(src, "replacement.txt"), []byte("replacement"))
	if _, err := catalog.Import(src, false); !errors.Is(err, errSkillExists) {
		t.Fatalf("duplicate import: %v", err)
	}
	candidate := filepath.Join(external, "candidate")
	if err := os.Mkdir(candidate, 0700); err != nil {
		t.Fatal(err)
	}
	forced := errors.New("injected publish failure")
	injectedRename := func(from, to string) error {
		if from == candidate {
			return forced
		}
		return os.Rename(from, to)
	}
	if err := installSkillDirectory(candidate, entry.Dir, true, injectedRename); !errors.Is(err, forced) {
		t.Fatalf("failed publish: %v", err)
	}
	if content, err := os.ReadFile(oldResource); err != nil || string(content) != "keep me" {
		t.Fatal("failed publish did not restore the original resource")
	}
	replacement, err := catalog.Import(src, true)
	if err != nil || replacement.Description != "imported" || len(replacement.Resources) != 2 {
		t.Fatalf("overwrite import: %#v %v", replacement, err)
	}
	if _, err := os.Stat(oldResource); !os.IsNotExist(err) {
		t.Fatal("old resource remains after successful whole-directory replacement")
	}
	if err := catalog.Delete(name); err != nil {
		t.Fatal(err)
	}
	if _, _, err := catalog.Read(entry.URI); err == nil {
		t.Fatal("deleted skills can still be read")
	}
}

func TestSkillsExtensionOverHTTP(t *testing.T) {
	local := t.TempDir()
	settings := SkillsConfig{PageSize: 1, TTLMS: 0, ttlConfigured: true}
	catalog := newSkillsCatalog(local, func() SkillsConfig { return settings })
	alpha, err := catalog.Create("alpha-skill", "alpha", "first")
	if err != nil {
		t.Fatal(err)
	}
	testSkillFile(t, filepath.Join(alpha.Dir, "refs", "pixel.png"), []byte{137, 80, 78, 71})
	server := mcp.NewServer(&mcp.Implementation{Name: "skills-test", Version: "0.1"}, &mcp.ServerOptions{Capabilities: skillsCapabilities()})
	catalog.Register(server)
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(catalog.Wrap(stream))
	defer httpServer.Close()

	modern := func(method string, args map[string]any) map[string]any {
		t.Helper()
		return testSkillsRPC(t, httpServer, modernSkillsProtocol, method, args)
	}
	readResult := func(response map[string]any) map[string]any {
		t.Helper()
		result, ok := response["result"].(map[string]any)
		if !ok {
			t.Fatalf("no result: %#v", response)
		}
		return result
	}

	discovery := readResult(modern("server/discover", nil))
	caps := discovery["capabilities"].(map[string]any)
	if caps["resources"] == nil || caps["extensions"].(map[string]any)[skillsExtensionID].(map[string]any)["directoryRead"] != true {
		t.Fatalf("missing advertised skills capabilities: %#v", caps)
	}
	page := readResult(modern("skills/list", nil))
	if page["resultType"] != "complete" || page["ttlMs"] != float64(0) || page["cacheScope"] != "private" || page["nextCursor"] != "1" {
		t.Fatalf("modern page fields: %#v", page)
	}
	second := readResult(modern("skills/list", map[string]any{"cursor": page["nextCursor"]}))
	if second["nextCursor"] != nil || second["skills"].([]any)[0].(map[string]any)["uri"] != "skill://remote-linux-mcp/SKILL.md" {
		t.Fatalf("pagination and bundled skill: %#v", second)
	}
	manifest := readResult(modern("skills/get", map[string]any{"uri": alpha.URI}))["skill"].(map[string]any)
	if len(manifest["resources"].([]any)) != 2 {
		t.Fatalf("unexpected manifest: %#v", manifest)
	}
	children := readResult(modern("resources/directory/read", map[string]any{"uri": "skill://alpha-skill/refs"}))["resources"].([]any)
	if len(children) != 1 || children[0].(map[string]any)["mimeType"] != "image/png" {
		t.Fatalf("unexpected directory: %#v", children)
	}
	binaryURI := children[0].(map[string]any)["uri"].(string)
	files := readResult(modern("resources/list", nil))["resources"].([]any)
	wantURIs := map[string]bool{
		"skill://alpha-skill/SKILL.md":                                         false,
		"skill://alpha-skill/refs/pixel.png":                                   false,
		"skill://remote-linux-mcp/SKILL.md":                                    false,
		"skill://remote-linux-mcp/references/setup-and-config.md":              false,
		"skill://remote-linux-mcp/references/tools-and-troubleshooting.md":     false,
	}
	for _, rawFile := range files {
		if m, ok := rawFile.(map[string]any); ok {
			if u, ok := m["uri"].(string); ok {
				if _, expected := wantURIs[u]; expected {
					wantURIs[u] = true
				}
			}
		}
	}
	for u, found := range wantURIs {
		if !found || len(files) != len(wantURIs) {
			t.Fatalf("dynamic resources/list unexpected (missing %q=%v, len=%d): %#v", u, !found, len(files), files)
		}
	}
	content := readResult(modern("resources/read", map[string]any{"uri": binaryURI}))["contents"].([]any)[0].(map[string]any)
	if content["mimeType"] != "image/png" || content["blob"] != "iVBORw==" {
		t.Fatalf("wrong binary content: %#v", content)
	}
	bad := modern("resources/directory/read", map[string]any{"uri": "skill://alpha-skill/%2e%2e"})
	if bad["error"].(map[string]any)["code"] != float64(-32602) {
		t.Fatalf("expected invalid directory parameters: %#v", bad)
	}
	legacyInit := readResult(testSkillsRPC(t, httpServer, legacySkillsProtocol, "initialize", map[string]any{
		"protocolVersion": legacySkillsProtocol, "clientInfo": map[string]any{"name": "skills-test", "version": "0.1"}, "capabilities": map[string]any{},
	}))
	if legacyInit["protocolVersion"] != legacySkillsProtocol {
		t.Fatalf("legacy initialize: %#v", legacyInit)
	}
	legacy := readResult(testSkillsRPC(t, httpServer, legacySkillsProtocol, "skills/list", nil))
	for _, field := range []string{"resultType", "ttlMs", "cacheScope"} {
		if _, has := legacy[field]; has {
			t.Fatalf("legacy result contains %s: %#v", field, legacy)
		}
	}
}

func testSkillsRPC(t *testing.T, server *httptest.Server, version, method string, params map[string]any) map[string]any {
	t.Helper()
	return testSkillsRPCStatus(t, server, version, method, params, http.StatusOK)
}

func testSkillsRPCStatus(t *testing.T, server *httptest.Server, version, method string, params map[string]any, wantStatus int) map[string]any {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	if version == modernSkillsProtocol {
		params["_meta"] = map[string]any{
			skillsVersionKey: version, "io.modelcontextprotocol/clientInfo": map[string]any{"name": "skills-test", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
	}
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", version)
	if version == modernSkillsProtocol {
		req.Header.Set("Mcp-Method", method)
		if method == "resources/read" {
			req.Header.Set("Mcp-Name", params["uri"].(string))
		} else if method == "prompts/get" || method == "tools/call" {
			if name, ok := params["name"].(string); ok {
				req.Header.Set("Mcp-Name", name)
			}
		}
	}
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != wantStatus {
		t.Fatal(fmt.Errorf("%s status %d (want %d): %q", method, response.StatusCode, wantStatus, raw))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("%s invalid body %q: %v", method, raw, err)
	}
	return payload
}

func TestNestedSkillMDIsSubTemplateNotExtraSkill(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent-skill")
	testSkillFile(t, filepath.Join(parent, skillManifest), []byte("---\nname: parent-skill\ndescription: Parent\n---\n# P\n"))
	childBytes := []byte("---\nname: child-skill\ndescription: Child\n---\n# C\n")
	testSkillFile(t, filepath.Join(parent, "examples", "child-skill", skillManifest), childBytes)
	testSkillFile(t, filepath.Join(parent, "examples", "deep", "x", skillManifest), []byte("# not a template\n"))

	include := false
	cat := newSkillsCatalog(filepath.Join(root, "__unused_local__"), func() SkillsConfig {
		return SkillsConfig{Dirs: []string{root}, IncludeBundled: &include}
	})
	entries := cat.List()
	if len(entries) != 1 || entries[0].Name != "parent-skill" {
		t.Fatalf("expected only parent-skill, got %#v", entries)
	}
	templates := skillTemplates(entries[0])
	if len(templates) != 1 || templates[0] != "child-skill" {
		t.Fatalf("unexpected sub-templates: %#v", templates)
	}
	_, data, err := cat.Read("skill://parent-skill/examples/child-skill/SKILL.md")
	if err != nil || !bytes.Equal(data, childBytes) {
		t.Fatalf("failed reading sub-template SKILL.md: %q %v", data, err)
	}
}

func TestSkillPromptsAndInstructionsOverHTTP(t *testing.T) {
	skillsRoot := t.TempDir()
	localDir := t.TempDir()

	testSkillFile(t, filepath.Join(skillsRoot, "alpha-skill", skillManifest), []byte("---\nname: alpha-skill\ndescription: Alpha test skill\n---\n\n# Alpha\n"))
	testSkillFile(t, filepath.Join(skillsRoot, "beta-skill", skillManifest), []byte("---\nname: beta-skill\ndescription: Beta test skill\n---\n\n# Beta\n"))
	testSkillFile(t, filepath.Join(skillsRoot, "beta-skill", "examples", "tpl-one", skillManifest), []byte("---\nname: tpl-one\ndescription: Template one\n---\n\n# Tpl One Body\n"))
	testSkillFile(t, filepath.Join(skillsRoot, "beta-skill", "examples", "tpl-two", skillManifest), []byte("# Tpl Two Without Frontmatter\n"))

	catalog := newSkillsCatalog(localDir, func() SkillsConfig {
		return SkillsConfig{Dirs: []string{skillsRoot}}
	})
	server := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: "0.2.0"}, &mcp.ServerOptions{Capabilities: skillsCapabilities()})
	catalog.Register(server, "remote-linux")
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(catalog.Wrap(stream))
	defer httpServer.Close()

	modern := func(method string, args map[string]any) map[string]any {
		t.Helper()
		return testSkillsRPC(t, httpServer, modernSkillsProtocol, method, args)
	}
	readResult := func(response map[string]any) map[string]any {
		t.Helper()
		res, ok := response["result"].(map[string]any)
		if !ok {
			t.Fatalf("expected result, got %#v", response)
		}
		return res
	}

	disc := readResult(modern("server/discover", nil))
	instr, _ := disc["instructions"].(string)
	for _, want := range []string{
		"ReadMcpResourceTool",
		"skill://<name>/SKILL.md",
		"- alpha-skill: Alpha test skill",
		"- beta-skill: Beta test skill [子模板: tpl-one, tpl-two]",
	} {
		if !strings.Contains(instr, want) {
			t.Fatalf("server/discover instructions missing %q:\n%s", want, instr)
		}
	}
	if strings.Contains(instr, "(skill://alpha-skill/SKILL.md)") {
		t.Fatalf("standard skill URI should not be repeated per line:\n%s", instr)
	}
	if strings.Contains(instr, "skill://beta-skill/examples/tpl-one/SKILL.md)") {
		t.Fatalf("sub-template should not be listed as top-level skill:\n%s", instr)
	}

	// Legacy initialize also carries live instructions.
	legacyInit := readResult(testSkillsRPC(t, httpServer, legacySkillsProtocol, "initialize", map[string]any{
		"protocolVersion": legacySkillsProtocol,
		"clientInfo":      map[string]any{"name": "legacy-client", "version": "1.0.0"},
		"capabilities":    map[string]any{},
	}))
	legacyInstr, _ := legacyInit["instructions"].(string)
	if !strings.Contains(legacyInstr, "- beta-skill: Beta test skill [子模板: tpl-one, tpl-two]") {
		t.Fatalf("legacy initialize instructions unexpected:\n%s", legacyInstr)
	}

	// prompts/list exposes each skill + optional template arg for beta-skill.
	promptsRaw := readResult(modern("prompts/list", nil))["prompts"].([]any)
	prompts := map[string]map[string]any{}
	for _, item := range promptsRaw {
		p := item.(map[string]any)
		prompts[p["name"].(string)] = p
	}
	for _, name := range []string{"alpha-skill", "beta-skill", "remote-linux-mcp"} {
		if _, ok := prompts[name]; !ok {
			t.Fatalf("prompts/list missing %q: %#v", name, prompts)
		}
	}
	if args, _ := prompts["alpha-skill"]["arguments"].([]any); len(args) != 0 {
		t.Fatalf("alpha-skill should have no arguments: %#v", args)
	}
	betaArgs := prompts["beta-skill"]["arguments"].([]any)
	if len(betaArgs) != 1 || betaArgs[0].(map[string]any)["name"] != "template" || !strings.Contains(betaArgs[0].(map[string]any)["description"].(string), "tpl-one, tpl-two") {
		t.Fatalf("unexpected beta-skill prompt arguments: %#v", betaArgs)
	}

	promptText := func(res map[string]any) string {
		msgs := readResult(res)["messages"].([]any)
		return msgs[0].(map[string]any)["content"].(map[string]any)["text"].(string)
	}

	body := promptText(modern("prompts/get", map[string]any{"name": "beta-skill"}))
	if !strings.Contains(strings.Split(body, "\n")[0], `uri="skill://beta-skill/<相对路径>"`) || !strings.Contains(body, "# Beta") || strings.Contains(body, "description:") {
		t.Fatalf("unexpected beta-skill prompt body:\n%s", body)
	}

	tplOne := promptText(modern("prompts/get", map[string]any{"name": "beta-skill", "arguments": map[string]any{"template": "tpl-one"}}))
	if !strings.Contains(strings.Split(tplOne, "\n")[0], `uri="skill://beta-skill/examples/tpl-one/<相对路径>"`) || !strings.Contains(tplOne, "# Tpl One Body") {
		t.Fatalf("unexpected tpl-one prompt body:\n%s", tplOne)
	}

	tplTwo := promptText(modern("prompts/get", map[string]any{"name": "beta-skill", "arguments": map[string]any{"template": "tpl-two"}}))
	if !strings.Contains(tplTwo, "# Tpl Two Without Frontmatter") {
		t.Fatalf("unexpected tpl-two prompt body:\n%s", tplTwo)
	}

	// Invalid template returns HTTP 400 + JSON-RPC -32602 listing valid templates.
	bad := testSkillsRPCStatus(t, httpServer, modernSkillsProtocol, "prompts/get", map[string]any{"name": "beta-skill", "arguments": map[string]any{"template": "nope"}}, http.StatusBadRequest)
	errObj, ok := bad["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32602) || !strings.Contains(errObj["message"].(string), "tpl-one, tpl-two") {
		t.Fatalf("expected invalid template error, got %#v", bad)
	}

	// Live update: newly created local skill appears immediately in prompts/list and next handshake instructions.
	if _, err := catalog.Create("gamma-skill", "Gamma live", "# G\n"); err != nil {
		t.Fatal(err)
	}
	foundGamma := false
	for _, item := range readResult(modern("prompts/list", nil))["prompts"].([]any) {
		if item.(map[string]any)["name"] == "gamma-skill" {
			foundGamma = true
		}
	}
	if !foundGamma {
		t.Fatal("newly created gamma-skill missing from live prompts/list")
	}
	nextInstr := readResult(modern("server/discover", nil))["instructions"].(string)
	if !strings.Contains(nextInstr, "- gamma-skill: Gamma live") {
		t.Fatalf("newly created gamma-skill missing from live instructions:\n%s", nextInstr)
	}
}

func TestCompactInstructionsGroupingAndDynamicChanges(t *testing.T) {
	makeEntry := func(name, desc string, templates ...string) SkillEntry {
		res := []SkillFile{{URI: "skill://" + name + "/SKILL.md", RelativePath: "SKILL.md"}}
		for _, tpl := range templates {
			res = append(res, SkillFile{
				URI:          "skill://" + name + "/examples/" + tpl + "/SKILL.md",
				RelativePath: "examples/" + tpl + "/SKILL.md",
			})
		}
		return SkillEntry{
			URI:         "skill://" + name + "/SKILL.md",
			Name:        name,
			Description: desc,
			Resources:   res,
		}
	}

	entries := []SkillEntry{
		makeEntry("alpha-tool", "Alpha standalone engineering tool for diagnostics."),
		makeEntry("nuwa", "Generate personas automatically.", "t1", "t2", "t3", "t4"),
		makeEntry("research", "Main research workflow."),
		makeEntry("research-deep", "Run deep research."),
		makeEntry("research-report", "Write research report."),
		makeEntry("dcu-a", "DCU check A."),
		makeEntry("dcu-b", "DCU check B."),
		makeEntry("dcu-c", "DCU check C."),
		makeEntry("pua", "PUA mode."),
		makeEntry("p7", "P7 mode."),
		makeEntry("pua-p9", "P9 alias."),
		makeEntry("munger-perspective", "Munger lens."),
		makeEntry("jobs-perspective", "Jobs lens."),
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].URI < entries[j].URI })

	got := formatCompactInstructions("remote-linux", entries, instructionsMaxRunes)
	for _, want := range []string{
		"以下 13 个 Agent Skills 通过 remote-linux MCP 提供",
		"- alpha-tool: Alpha standalone engineering tool for diagnostics.",
		"- nuwa: Generate personas automatically. [4 个子模板]",
		"- [research 系列 (3)] research: Main research workflow. | 子技能: research-deep(Run deep research.)；research-report(Write research report.)",
		"- [dcu-* 系列 (3)] dcu-a(DCU check A.)；dcu-b(DCU check B.)；dcu-c(DCU check C.)",
		"- [PUA / P7-P10 模式 (3)]",
		"p7, pua, pua-p9",
		"- [人物思维视角 *-perspective (2)]",
		"jobs-perspective, munger-perspective",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("compact instructions missing %q:\n%s", want, got)
		}
	}

	// Deleting group members down to 1 dissolves single-item groups cleanly.
	shrunk := []SkillEntry{
		makeEntry("alpha-tool", "Alpha standalone engineering tool."),
		makeEntry("jobs-perspective", "Jobs standalone lens."),
		makeEntry("pua", "Single PUA entry."),
		makeEntry("research", "Main research."),
		makeEntry("research-deep", "Single research child."),
	}
	sort.Slice(shrunk, func(i, j int) bool { return shrunk[i].URI < shrunk[j].URI })
	gotShrunk := formatCompactInstructions("remote-linux", shrunk, instructionsMaxRunes)
	for _, forbidden := range []string{"- [人物思维视角", "- [PUA / P7-P10", "- [research 系列"} {
		if strings.Contains(gotShrunk, forbidden) {
			t.Fatalf("single-member or below-threshold group should dissolve, found %q:\n%s", forbidden, gotShrunk)
		}
	}
	for _, want := range []string{
		"- jobs-perspective: Jobs standalone lens.",
		"- pua: Single PUA entry.",
		"- research: Main research.",
		"- research-deep: Single research child.",
	} {
		if !strings.Contains(gotShrunk, want) {
			t.Fatalf("dissolved entry missing %q:\n%s", want, gotShrunk)
		}
	}
}

func TestCompactInstructionsAdaptiveBudgetAndExtremeCap(t *testing.T) {
	// 90 standalone skills with long descriptions must degrade descriptions rather than dropping names.
	many := make([]SkillEntry, 0, 90)
	longDesc := strings.Repeat("这是一段较长的技能描述用于验证自适应预算降级逻辑不会丢掉任何技能名称。", 4)
	for i := range 90 {
		name := fmt.Sprintf("tool%03d-runner", i)
		many = append(many, SkillEntry{
			URI:         "skill://" + name + "/SKILL.md",
			Name:        name,
			Description: longDesc,
		})
	}
	gotMany := formatCompactInstructions("remote-linux", many, instructionsMaxRunes)
	if n := utf8.RuneCountInString(gotMany); n > instructionsMaxRunes {
		t.Fatalf("90-skill compact instructions exceeded budget: %d > %d", n, instructionsMaxRunes)
	}
	for _, entry := range many {
		if !strings.Contains(gotMany, entry.Name) {
			t.Fatalf("90-skill compact instructions dropped %q", entry.Name)
		}
	}

	// Extreme scale (300 skills): must still honor maxRunes cap cleanly with truncation marker.
	extreme := make([]SkillEntry, 0, 300)
	for i := range 300 {
		name := fmt.Sprintf("s%03d-unique-skill-name", i)
		extreme = append(extreme, SkillEntry{
			URI:         "skill://" + name + "/SKILL.md",
			Name:        name,
			Description: "desc",
		})
	}
	gotExtreme := formatCompactInstructions("remote-linux", extreme, instructionsMaxRunes)
	if n := utf8.RuneCountInString(gotExtreme); n > instructionsMaxRunes {
		t.Fatalf("300-skill compact instructions exceeded hard cap: %d > %d", n, instructionsMaxRunes)
	}
	if !strings.Contains(gotExtreme, "已截断，共 300 个 skill") {
		t.Fatalf("expected extreme truncation notice:\n%s", gotExtreme)
	}
}

func TestSkillSourcesIncludeFilterDomainAndConfigParsing(t *testing.T) {
	dir := t.TempDir()
	hubDir := filepath.Join(dir, "skillhub")
	localDir := filepath.Join(dir, "skills")

	for _, s := range []struct{ name, desc string }{
		{"gemm-tuning", "DCU GEMM 算子调优指南"},
		{"hcu-aiter-moe-tuning", "HCU AITER MoE kernel tuning"},
		{"excluded-skill", "Should not be exposed due to include allowlist"},
	} {
		testSkillFile(t, filepath.Join(hubDir, s.name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n# %s\n", s.name, s.desc, s.name)))
	}
	testSkillFile(t, filepath.Join(localDir, "experiment-manifest", skillManifest),
		[]byte("---\nname: experiment-manifest\ndescription: Record experiment conditions\n---\n\n# Manifest\n"))

	cfgPath := filepath.Join(dir, "config.toml")
	rawTOML := fmt.Sprintf(`[hosts]
allowed = ["*"]

[skills]
include_bundled = false
core = ["experiment-manifest", "gemm-tuning"]
list_mode = "auto"

[[skills.sources]]
dir = %q
domain = "dcu"
include = ["gemm-tuning", "hcu-aiter-moe-tuning"]
`, filepath.ToSlash(hubDir))
	if err := os.WriteFile(cfgPath, []byte(rawTOML), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if len(cfg.Skills.Core) != 2 || len(cfg.Skills.Sources) != 1 || !cfg.Skills.Sources[0].readOnly() {
		t.Fatalf("unexpected [skills] config (readonly must default true): %+v", cfg.Skills)
	}

	catalog := newSkillsCatalog(localDir, func() SkillsConfig { return cfg.Skills })
	entries := catalog.List()
	names := make([]string, 0, len(entries))
	byName := map[string]SkillEntry{}
	for _, e := range entries {
		names = append(names, e.Name)
		byName[e.Name] = e
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"experiment-manifest", "gemm-tuning", "hcu-aiter-moe-tuning"}) {
		t.Fatalf("include filter mismatch: got %v", names)
	}
	if !byName["gemm-tuning"].ReadOnly || byName["gemm-tuning"].Domain != "dcu" || byName["gemm-tuning"].Tier != "core" {
		t.Fatalf("unexpected gemm-tuning metadata: %+v", byName["gemm-tuning"])
	}
	if !byName["hcu-aiter-moe-tuning"].ReadOnly || byName["hcu-aiter-moe-tuning"].Tier != "on-demand" {
		t.Fatalf("unexpected hcu-aiter-moe-tuning metadata: %+v", byName["hcu-aiter-moe-tuning"])
	}
	if byName["experiment-manifest"].ReadOnly || byName["experiment-manifest"].Tier != "core" {
		t.Fatalf("unexpected experiment-manifest metadata: %+v", byName["experiment-manifest"])
	}
}

func TestSkillTieredExposureAndContextOverheadMeasurement(t *testing.T) {
	localDir := t.TempDir()
	hubDir := t.TempDir()

	// Build a realistic 48-skill catalog:
	// 4 core + 16 perspectives + 8 PUA + 12 local engineering + 8 SkillHub DCU skills.
	coreNames := []string{"experiment-manifest", "regression-evidence", "precision-triage", "sglang-pd-deploy"}
	for _, name := range coreNames {
		testSkillFile(t, filepath.Join(localDir, name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: Core engineering workflow for %s with strict validation and reproducible reporting.\n---\n\n# %s body\n", name, name, name)))
		testSkillFile(t, filepath.Join(localDir, name, "references", "guide.md"), []byte("# Guide\n"))
	}
	for i := range 16 {
		name := fmt.Sprintf("thinker%02d-perspective", i)
		testSkillFile(t, filepath.Join(localDir, name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: Think through complex product and engineering decisions using thinker%02d mental models and heuristics.\n---\n\n# Perspective %02d\n", name, i, i)))
	}
	for _, name := range []string{"pua", "p7", "p8", "p9", "p10", "pua-p7", "pua-p8", "pua-p9"} {
		testSkillFile(t, filepath.Join(localDir, name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: End-to-end execution role playbook for %s delivery discipline.\n---\n\n# %s\n", name, name, name)))
	}
	for i := range 12 {
		name := fmt.Sprintf("ops-tool-%02d", i)
		testSkillFile(t, filepath.Join(localDir, name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: Specialized operational workflow #%02d for cluster diagnostics, logs, and telemetry.\n---\n\n# Ops %02d\n", name, i, i)))
		testSkillFile(t, filepath.Join(localDir, name, "scripts", "run.sh"), []byte("#!/bin/sh\necho ok\n"))
	}
	for i := range 8 {
		name := fmt.Sprintf("dcu-kernel-%02d", i)
		testSkillFile(t, filepath.Join(hubDir, name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: DCU 算子调优与性能分析 #%02d（GEMM/MoE/FlashAttention 性能剖析与压测）。\n---\n\n# DCU Kernel %02d Body\n", name, i, i)))
		testSkillFile(t, filepath.Join(hubDir, name, "references", "tuning.md"), []byte("tuning notes"))
	}

	includeBundled := false
	measure := func(cfg SkillsConfig) (instrBytes, instrRunes, promptsBytes, promptsCount, resBytes, resCount int, httpServer *httptest.Server) {
		cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg })
		srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: "0.3.0"}, &mcp.ServerOptions{Capabilities: skillsCapabilities()})
		cat.Register(srv, "remote-linux")
		stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
		httpServer = httptest.NewServer(cat.Wrap(stream))
		t.Cleanup(httpServer.Close)

		initResp := testSkillsRPC(t, httpServer, legacySkillsProtocol, "initialize", map[string]any{
			"protocolVersion": legacySkillsProtocol,
			"clientInfo":      map[string]any{"name": "bench", "version": "1"},
			"capabilities":    map[string]any{},
		})
		instr := initResp["result"].(map[string]any)["instructions"].(string)
		instrBytes = len(instr)
		instrRunes = utf8.RuneCountInString(instr)

		promptsResp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "prompts/list", nil)
		pRaw, _ := json.Marshal(promptsResp["result"])
		promptsBytes = len(pRaw)
		promptsCount = len(promptsResp["result"].(map[string]any)["prompts"].([]any))

		resResp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "resources/list", nil)
		rRaw, _ := json.Marshal(resResp["result"])
		resBytes = len(rRaw)
		resCount = len(resResp["result"].(map[string]any)["resources"].([]any))
		return
	}

	flatCfg := SkillsConfig{
		IncludeBundled: &includeBundled,
		Sources:        []SkillSourceConfig{{Dir: hubDir, Domain: "dcu"}},
	}
	tieredCfg := SkillsConfig{
		IncludeBundled: &includeBundled,
		Core:           coreNames,
		ListMode:       "auto",
		Sources:        []SkillSourceConfig{{Dir: hubDir, Domain: "dcu"}},
	}
	allOverrideCfg := tieredCfg
	allOverrideCfg.ListMode = "all"

	fIB, fIR, fPB, fPC, fRB, fRC, _ := measure(flatCfg)
	tIB, tIR, tPB, tPC, tRB, tRC, tieredSrv := measure(tieredCfg)
	_, _, aPB, aPC, _, aRC, _ := measure(allOverrideCfg)

	t.Logf("Context overhead measurement (48-skill catalog):")
	t.Logf("  initialize.instructions : flat=%d bytes (%d runes) -> tiered=%d bytes (%d runes) (%.1f%% byte reduction)",
		fIB, fIR, tIB, tIR, 100.0*(1.0-float64(tIB)/float64(fIB)))
	t.Logf("  prompts/list            : flat=%d bytes (%d prompts) -> tiered=%d bytes (%d prompts) (%.1f%% byte reduction)",
		fPB, fPC, tPB, tPC, 100.0*(1.0-float64(tPB)/float64(fPB)))
	t.Logf("  resources/list          : flat=%d bytes (%d resources) -> tiered=%d bytes (%d resources) (%.1f%% byte reduction)",
		fRB, fRC, tRB, tRC, 100.0*(1.0-float64(tRB)/float64(fRB)))

	if fPC != 48 || tPC != 4 || aPC != 48 {
		t.Fatalf("prompts/list counts unexpected: flat=%d tiered=%d all_override=%d", fPC, tPC, aPC)
	}
	if aPB != fPB || aRC != fRC {
		t.Fatalf("list_mode=all should match flat exposure: prompts(%d vs %d) resources(%d vs %d)", aPB, fPB, aRC, fRC)
	}
	if tIB >= fIB || tPB >= fPB/3 || tRB >= fRB/3 {
		t.Fatalf("expected significant context reduction across all 3 surfaces: instr(%d->%d) prompts(%d->%d) resources(%d->%d)",
			fIB, tIB, fPB, tPB, fRB, tRB)
	}

	// Verify non-core on-demand skills remain directly readable via resources/read, prompts/get, skills/list, and skills/get!
	readNonCore := testSkillsRPC(t, tieredSrv, modernSkillsProtocol, "resources/read", map[string]any{"uri": "skill://dcu-kernel-03/SKILL.md"})
	body := readNonCore["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(body, "# DCU Kernel 03 Body") {
		t.Fatalf("non-core skill should remain readable via resources/read: %q", body)
	}
	promptNonCore := testSkillsRPC(t, tieredSrv, modernSkillsProtocol, "prompts/get", map[string]any{"name": "dcu-kernel-03"})
	pText := promptNonCore["result"].(map[string]any)["messages"].([]any)[0].(map[string]any)["content"].(map[string]any)["text"].(string)
	if !strings.Contains(pText, "# DCU Kernel 03 Body") {
		t.Fatalf("non-core skill should remain callable via prompts/get: %q", pText)
	}
	skillsList := testSkillsRPC(t, tieredSrv, modernSkillsProtocol, "skills/list", nil)["result"].(map[string]any)["skills"].([]any)
	if len(skillsList) != 48 {
		t.Fatalf("skills/list must serve entire catalog (48), got %d", len(skillsList))
	}

	// Verify tiered instructions mention find_skills and read_resource.
	tieredInit := testSkillsRPC(t, tieredSrv, modernSkillsProtocol, "server/discover", nil)
	tieredInstr := tieredInit["result"].(map[string]any)["instructions"].(string)
	for _, want := range []string{"find_skills", "read_resource", "experiment-manifest", "44 个技能"} {
		if !strings.Contains(tieredInstr, want) {
			t.Fatalf("tiered instructions missing %q:\n%s", want, tieredInstr)
		}
	}
}

func TestSkillFindSkillsMatchingChineseEnglishDomainAndMax5(t *testing.T) {
	localDir := t.TempDir()
	hubDir := t.TempDir()

	for i := range 7 {
		name := fmt.Sprintf("dcu-tune-%02d", i)
		testSkillFile(t, filepath.Join(hubDir, name, skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: 海光 DCU 算子调优与 GEMM 性能分析 #%02d\n---\n# Body\n", name, i)))
	}
	testSkillFile(t, filepath.Join(localDir, "sglang-triage", skillManifest),
		[]byte("---\nname: sglang-triage\ndescription: SGLang production incident triage and precision debugging\ndomain: serving\n---\n# Triage\n"))
	testSkillFile(t, filepath.Join(localDir, "munger-perspective", skillManifest),
		[]byte("---\nname: munger-perspective\ndescription: 查理芒格逆向思维分析问题\n---\n# Munger\n"))

	includeBundled := false
	cfg := SkillsConfig{
		IncludeBundled: &includeBundled,
		Core:           []string{"sglang-triage"},
		Sources:        []SkillSourceConfig{{Dir: hubDir, Domain: "dcu"}},
	}
	cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg })
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: "0.3.0"}, &mcp.ServerOptions{Capabilities: skillsCapabilities()})
	cat.Register(srv, "remote-linux")
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(cat.Wrap(stream))
	defer httpServer.Close()

	callFind := func(args map[string]any) findSkillsResponse {
		t.Helper()
		resp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "tools/call", map[string]any{"name": "find_skills", "arguments": args})
		txt := resp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var out findSkillsResponse
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("failed decoding find_skills: %v\n%s", err, txt)
		}
		return out
	}

	// Chinese query caps at 5 matches while reporting total_matches=7 and total_catalog=9.
	zh := callFind(map[string]any{"query": "算子调优"})
	if len(zh.Matches) != 5 || zh.TotalMatches != 7 || zh.TotalCatalog != 9 {
		t.Fatalf("Chinese query unexpected: matches=%d total_matches=%d total_catalog=%d", len(zh.Matches), zh.TotalMatches, zh.TotalCatalog)
	}
	if !zh.Matches[0].ReadOnly || zh.Matches[0].Tier != "on-demand" || zh.Matches[0].Origin != "external" || zh.Matches[0].URI == "" {
		t.Fatalf("unexpected match metadata: %+v", zh.Matches[0])
	}

	// Domain filter restricts results to serving.
	en := callFind(map[string]any{"query": "precision triage", "domain": "serving"})
	if len(en.Matches) != 1 || en.Matches[0].Name != "sglang-triage" || en.Matches[0].Tier != "core" {
		t.Fatalf("domain-filtered English query unexpected: %+v", en)
	}

	// Perspective domain inferred automatically.
	persp := callFind(map[string]any{"query": "逆向思维", "domain": "perspective"})
	if len(persp.Matches) != 1 || persp.Matches[0].Name != "munger-perspective" {
		t.Fatalf("perspective domain query unexpected: %+v", persp)
	}
}

func TestSkillConflictReportingAndReloadConfig(t *testing.T) {
	dir := t.TempDir()
	extDir := filepath.Join(dir, "ext-skills")
	localDir := filepath.Join(dir, "skills")

	testSkillFile(t, filepath.Join(extDir, "shared-skill", skillManifest),
		[]byte("---\nname: shared-skill\ndescription: External readonly version\n---\n# Ext\n"))
	testSkillFile(t, filepath.Join(localDir, "shared-skill", skillManifest),
		[]byte("---\nname: shared-skill\ndescription: Local shadowed version\n---\n# Local\n"))

	cfgPath := filepath.Join(dir, "config.toml")
	rawTOML := fmt.Sprintf(`[hosts]
allowed = ["*"]

[skills]
include_bundled = false

[[skills.sources]]
dir = %q
readonly = true
domain = "hub"
`, filepath.ToSlash(extDir))
	if err := os.WriteFile(cfgPath, []byte(rawTOML), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	pool := newPool(cfg, nil)
	cat := newSkillsCatalog(localDir, func() SkillsConfig { return pool.Snapshot().Skills })
	svc := &toolService{pool: pool, catalog: cat, configFile: cfgPath, timeout: 5 * time.Second}

	// 1. catalog.Conflicts() reports active vs shadowed explicitly.
	conflicts := cat.Conflicts()
	if len(conflicts) != 1 || conflicts[0].Name != "shared-skill" || conflicts[0].ActiveOrigin != "external" || conflicts[0].ShadowedOrigin != "local" {
		t.Fatalf("unexpected conflicts: %+v", conflicts)
	}

	// 2. Instructions includes concise conflict warning line.
	instr := cat.Instructions("remote-linux")
	if !strings.Contains(instr, "同名 Skill 冲突") || !strings.Contains(instr, "shared-skill") {
		t.Fatalf("Instructions missing conflict warning:\n%s", instr)
	}

	// 3. find_skills surfaces conflicts.
	found := cat.FindSkills("shared-skill", "")
	if len(found.Conflicts) != 1 || found.Conflicts[0].Name != "shared-skill" {
		t.Fatalf("find_skills missing conflicts: %+v", found)
	}

	// 4. reload_config surfaces conflicts explicitly.
	reloadMsg, err := svc.reload()
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if !strings.Contains(reloadMsg, "skill conflict") || !strings.Contains(reloadMsg, "shared-skill") || !strings.Contains(reloadMsg, "shadowed=local") {
		t.Fatalf("reload_config output missing conflict warning:\n%s", reloadMsg)
	}
}

func TestSkillReadOnlyEnforcementCatalogAndDesktopBackend(t *testing.T) {
	dir := t.TempDir()
	roSourceDir := filepath.Join(dir, "readonly-hub")
	localDir := filepath.Join(dir, "skills")
	importSrc := filepath.Join(dir, "import-stage", "hub-skill")

	testSkillFile(t, filepath.Join(roSourceDir, "hub-skill", skillManifest),
		[]byte("---\nname: hub-skill\ndescription: Readonly external skill\n---\n# Original Hub\n"))
	testSkillFile(t, filepath.Join(importSrc, skillManifest),
		[]byte("---\nname: hub-skill\ndescription: Attempted overwrite\n---\n# Hijack\n"))

	cfgPath := filepath.Join(dir, "config.toml")
	rawTOML := fmt.Sprintf(`[hosts]
allowed = ["*"]

[skills]
[[skills.sources]]
dir = %q
readonly = true
domain = "dcu"
`, filepath.ToSlash(roSourceDir))
	if err := os.WriteFile(cfgPath, []byte(rawTOML), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Part 1: Catalog mutations reject modifying/overwriting/deleting a skill owned by a readonly source.
	cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg.Skills })
	if _, err := cat.Create("hub-skill", "x", "y"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Create on readonly skill name = %v, want errSkillReadOnly", err)
	}
	if _, err := cat.Update("hub-skill", "x", "y"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Update on readonly skill name = %v, want errSkillReadOnly", err)
	}
	if _, err := cat.SaveMarkdown("hub-skill", []byte("---\nname: hub-skill\ndescription: x\n---\n"), true); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("SaveMarkdown on readonly skill name = %v, want errSkillReadOnly", err)
	}
	if _, err := cat.Import(importSrc, true); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Import overwriting readonly skill name = %v, want errSkillReadOnly", err)
	}
	if err := cat.Delete("hub-skill"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Delete on readonly skill name = %v, want errSkillReadOnly", err)
	}

	// Part 2: When localDir itself overlaps a readonly=true source, ALL mutations (even brand-new skill names) are rejected!
	overlapCat := newSkillsCatalog(roSourceDir, func() SkillsConfig { return cfg.Skills })
	if _, err := overlapCat.Create("brand-new-skill", "x", "y"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Create in overlapping readonly localDir = %v, want errSkillReadOnly", err)
	}
	if _, err := overlapCat.SaveMarkdown("brand-new-skill", []byte("---\nname: brand-new-skill\ndescription: x\n---\n"), true); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("SaveMarkdown in overlapping readonly localDir = %v, want errSkillReadOnly", err)
	}
	if err := overlapCat.Delete("hub-skill"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Delete in overlapping readonly localDir = %v, want errSkillReadOnly", err)
	}
	if _, err := os.Stat(filepath.Join(roSourceDir, "hub-skill", skillManifest)); err != nil {
		t.Fatalf("readonly source file was altered/deleted: %v", err)
	}

	// Part 3: Desktop backend enforces ReadOnly=true, Editable=false and rejects SaveSkill/DeleteSkill.
	backend := newDesktopBackend(t.Context(), cfgPath, "", 30*time.Second, true, false)
	items, err := backend.ListSkills()
	if err != nil {
		t.Fatalf("ListSkills failed: %v", err)
	}
	var hubID, bundledID string
	for _, item := range items {
		switch item.Name {
		case "hub-skill":
			hubID = item.ID
			if !item.ReadOnly || item.Editable {
				t.Fatalf("hub-skill should be ReadOnly=true, Editable=false: %+v", item)
			}
		case "remote-linux-mcp":
			bundledID = item.ID
			if !item.ReadOnly || item.Editable {
				t.Fatalf("bundled skill should be ReadOnly=true, Editable=false: %+v", item)
			}
		}
	}
	if hubID == "" || bundledID == "" {
		t.Fatalf("missing hub-skill (%q) or remote-linux-mcp (%q)", hubID, bundledID)
	}
	if err := backend.SaveSkill(hubID, "hub-skill", "hacked", "# hacked"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("desktop SaveSkill on readonly external skill = %v, want errSkillReadOnly", err)
	}
	if err := backend.DeleteSkill(hubID); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("desktop DeleteSkill on readonly external skill = %v, want errSkillReadOnly", err)
	}
	if err := backend.DeleteSkill(bundledID); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("desktop DeleteSkill on bundled skill = %v, want errSkillReadOnly", err)
	}
}

// Item 16: Bidirectional path-containment protection for nested readonly sources inside a local skill directory.
func TestSkillBidirectionalReadOnlyContainmentNestedSource(t *testing.T) {
	dir := t.TempDir()
	localDir := filepath.Join(dir, "skills")
	nestedHub := filepath.Join(localDir, "parent", "references", "hub")

	testSkillFile(t, filepath.Join(localDir, "parent", skillManifest),
		[]byte("---\nname: parent\ndescription: Parent skill containing nested readonly source\n---\n# Parent\n"))
	testSkillFile(t, filepath.Join(nestedHub, "nested-ro", skillManifest),
		[]byte("---\nname: nested-ro\ndescription: Nested readonly hub skill\n---\n# Nested RO\n"))
	testSkillFile(t, filepath.Join(localDir, "sibling", skillManifest),
		[]byte("---\nname: sibling\ndescription: Unrelated sibling local skill\n---\n# Sibling\n"))

	importStage := filepath.Join(dir, "import-stage", "parent")
	testSkillFile(t, filepath.Join(importStage, skillManifest),
		[]byte("---\nname: parent\ndescription: Replacement parent\n---\n# Replaced\n"))

	cfgPath := filepath.Join(dir, "config.toml")
	rawTOML := fmt.Sprintf(`[hosts]
allowed = ["*"]

[skills]
include_bundled = false

[[skills.sources]]
dir = %q
readonly = true
domain = "hub"
`, filepath.ToSlash(nestedHub))
	if err := os.WriteFile(cfgPath, []byte(rawTOML), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg.Skills })
	// All destructive/write mutations on "parent" must be rejected because it contains nested readonly source!
	if err := cat.Delete("parent"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Delete(parent) = %v, want errSkillReadOnly", err)
	}
	if _, err := cat.Import(importStage, true); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Import overwrite(parent) = %v, want errSkillReadOnly", err)
	}
	if _, err := cat.Update("parent", "new desc", "# new"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("Update(parent) = %v, want errSkillReadOnly", err)
	}
	if _, err := cat.SaveMarkdown("parent", []byte("---\nname: parent\ndescription: x\n---\n"), true); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("SaveMarkdown(parent) = %v, want errSkillReadOnly", err)
	}
	// Nested readonly hub must still be intact on disk!
	if _, err := os.Stat(filepath.Join(nestedHub, "nested-ro", skillManifest)); err != nil {
		t.Fatalf("nested readonly skill was damaged: %v", err)
	}

	// Desktop backend must mark parent Editable=false & ReadOnly=true while keeping sibling Editable=true.
	backend := newDesktopBackend(t.Context(), cfgPath, "", 30*time.Second, true, false)
	items, err := backend.ListSkills()
	if err != nil {
		t.Fatalf("ListSkills failed: %v", err)
	}
	var parentID string
	var sawParent, sawSibling bool
	for _, item := range items {
		switch item.Name {
		case "parent":
			sawParent = true
			parentID = item.ID
			if !item.ReadOnly || item.Editable {
				t.Fatalf("parent containing nested readonly source must have ReadOnly=true, Editable=false: %+v", item)
			}
		case "sibling":
			sawSibling = true
			if item.ReadOnly || !item.Editable {
				t.Fatalf("unrelated sibling skill should remain Editable=true: %+v", item)
			}
		}
	}
	if !sawParent || !sawSibling {
		t.Fatalf("missing expected skills (parent=%v sibling=%v): %+v", sawParent, sawSibling, items)
	}
	if err := backend.SaveSkill(parentID, "parent", "mutated", "# mutated"); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("desktop SaveSkill(parent) = %v, want errSkillReadOnly", err)
	}
	if err := backend.DeleteSkill(parentID); !errors.Is(err, errSkillReadOnly) {
		t.Fatalf("desktop DeleteSkill(parent) = %v, want errSkillReadOnly", err)
	}
}

// Item 17: Deduplicate equivalent skill roots before scanning so [[skills.sources]] pointing
// at c.localDir with include=[...] does NOT leak excluded skills via an unfiltered implicit local scan.
func TestSkillCanonicalRootDedupPreservesIncludeFilter(t *testing.T) {
	dir := t.TempDir()
	localDir := filepath.Join(dir, "skills")

	testSkillFile(t, filepath.Join(localDir, "allowed-skill", skillManifest),
		[]byte("---\nname: allowed-skill\ndescription: Explicitly allowed skill\n---\n# Allowed\n"))
	testSkillFile(t, filepath.Join(localDir, "excluded-skill", skillManifest),
		[]byte("---\nname: excluded-skill\ndescription: Must stay excluded\n---\n# Excluded\n"))

	includeBundled := false
	cfg := SkillsConfig{
		IncludeBundled: &includeBundled,
		Sources: []SkillSourceConfig{{
			Dir:     localDir,
			Domain:  "dcu",
			Include: []string{"allowed-skill"},
		}},
	}
	cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg })
	entries := cat.List()
	if len(entries) != 1 || entries[0].Name != "allowed-skill" {
		t.Fatalf("excluded-skill leaked past include filter! got %#v", entries)
	}
	if !entries[0].ReadOnly || entries[0].Domain != "dcu" {
		t.Fatalf("configured source policy lost after dedup: %+v", entries[0])
	}
	if found := cat.FindSkills("excluded", ""); len(found.Matches) != 0 || found.TotalCatalog != 1 {
		t.Fatalf("find_skills must not expose excluded skill: %+v", found)
	}
	if instr := cat.Instructions("remote-linux"); strings.Contains(instr, "excluded-skill") {
		t.Fatalf("Instructions must not expose excluded skill:\n%s", instr)
	}
}

func TestSkillRegistryHierarchyCategoriesAndReadmeReading(t *testing.T) {
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "dcu_skill")
	localDir := filepath.Join(dir, "local_skills")

	registryJSON := `{
  "schema_version": 1,
  "repository": "dcu_skill",
  "skills": [
    {"name": "node-setup", "path": "deploy/node-setup", "tier": "infra", "version": "0.2.0"},
    {"name": "dcu-serve-deploy", "path": "inference/dcu-serve-deploy", "tier": "infra", "version": "0.1.0"},
    {"name": "sglang-pd-deploy", "path": "inference/sglang-pd-deploy", "tier": "infra", "version": "0.2.0"},
    {"name": "precision-triage", "path": "inference/precision-triage", "tier": "methodology", "version": "0.1.8"},
    {"name": "experiment-manifest", "path": "eval/experiment-manifest", "tier": "methodology", "version": "0.2.0"},
    {"name": "aider-benchmark", "path": "eval/aider-benchmark", "tier": "benchmark", "version": "0.2.0"}
  ]
}`
	testSkillFile(t, filepath.Join(repoDir, "registry.json"), []byte(registryJSON))
	testSkillFile(t, filepath.Join(repoDir, ".git", "ignored-skill", skillManifest),
		[]byte("---\nname: ignored-skill\ndescription: Must be skipped inside .git\n---\n"))
	testSkillFile(t, filepath.Join(repoDir, "deploy", "README.md"), []byte("# Deploy 类目\n\n负责节点初始化与底座环境部署。\n"))
	testSkillFile(t, filepath.Join(repoDir, "inference", "README.md"), []byte("# Inference 类目\n\n涵盖推理部署与正确性排错。\n"))
	testSkillFile(t, filepath.Join(repoDir, "eval", "README.md"), []byte("# Eval 类目\n\n涵盖实验清单、回归验收与基准评测。\n"))

	specs := []struct{ rel, name, desc string }{
		{"deploy/node-setup", "node-setup", "DCU 节点系统初始化与环境检查"},
		{"inference/dcu-serve-deploy", "dcu-serve-deploy", "通用 DCU 推理服务部署与释卡护栏"},
		{"inference/sglang-pd-deploy", "sglang-pd-deploy", "SGLang PD 分离推理服务渲染部署"},
		{"inference/precision-triage", "precision-triage", "推理精度异常分层排错方法论"},
		{"eval/experiment-manifest", "experiment-manifest", "记录实验条件并判断可比性"},
		{"eval/aider-benchmark", "aider-benchmark", "运行 aider polyglot 基准评测"},
	}
	for _, s := range specs {
		testSkillFile(t, filepath.Join(repoDir, filepath.FromSlash(s.rel), skillManifest),
			[]byte(fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n# %s body\n", s.name, s.desc, s.name)))
	}

	includeBundled := false
	cfg := SkillsConfig{
		IncludeBundled: &includeBundled,
		Sources:        []SkillSourceConfig{{Dir: repoDir}},
	}
	cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg })
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: "0.4.0"}, &mcp.ServerOptions{Capabilities: skillsCapabilities()})
	cat.Register(srv, "remote-linux")
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(cat.Wrap(stream))
	defer httpServer.Close()

	entries, categories, conflicts, _ := cat.ListFull()
	if len(conflicts) != 0 || len(entries) != 6 || len(categories) != 3 {
		t.Fatalf("unexpected catalog snapshot: entries=%d categories=%d conflicts=%d", len(entries), len(categories), len(conflicts))
	}
	// Canonical category ordering: deploy -> inference -> eval.
	if categories[0].Category != "deploy" || categories[1].Category != "inference" || categories[2].Category != "eval" {
		t.Fatalf("categories order unexpected: %+v", categories)
	}
	if categories[1].OverviewURI != "skill://inference/README.md" || !slices.Equal(categories[1].Layers, []string{"infra", "methodology"}) {
		t.Fatalf("inference category metadata unexpected: %+v", categories[1])
	}

	byName := map[string]SkillEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if e := byName["dcu-serve-deploy"]; e.Layer != "infra" || e.Category != "inference" || e.Version != "0.1.0" || e.Domain != "dcu_skill" || e.URI != "skill://inference/dcu-serve-deploy/SKILL.md" {
		t.Fatalf("dcu-serve-deploy metadata unexpected: %+v", e)
	}

	// 1. Handshake instructions group by infra -> methodology -> benchmark + category README overview.
	disc := testSkillsRPC(t, httpServer, modernSkillsProtocol, "server/discover", nil)
	instr := disc["result"].(map[string]any)["instructions"].(string)
	for _, want := range []string{
		"[infra · 基础设施与部署 (3)]",
		"deploy/node-setup",
		"inference/dcu-serve-deploy",
		"[methodology · 通用方法论 (2)]",
		"inference/precision-triage",
		"eval/experiment-manifest",
		"[benchmark · 评测套件 (1)]",
		"eval/aider-benchmark",
		"[类目总览 README (3)]",
		"skill://deploy/README.md",
		"skill://inference/README.md",
		"skill://eval/README.md",
	} {
		if !strings.Contains(instr, want) {
			t.Fatalf("hierarchical instructions missing %q:\n%s", want, instr)
		}
	}
	if strings.Index(instr, "[infra ·") > strings.Index(instr, "[methodology ·") || strings.Index(instr, "[methodology ·") > strings.Index(instr, "[benchmark ·") {
		t.Fatalf("instructions layer ordering violated:\n%s", instr)
	}

	// 2. resources/read reads category README, canonical nested URI, AND friendly short-name alias.
	readText := func(uri string) string {
		t.Helper()
		resp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "resources/read", map[string]any{"uri": uri})
		return resp["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string)
	}
	if body := readText("skill://inference/README.md"); !strings.Contains(body, "涵盖推理部署与正确性排错") {
		t.Fatalf("category README body unexpected: %q", body)
	}
	if body := readText("skill://inference/dcu-serve-deploy/SKILL.md"); !strings.Contains(body, "# dcu-serve-deploy body") {
		t.Fatalf("canonical nested skill read failed: %q", body)
	}
	if body := readText("skill://dcu-serve-deploy/SKILL.md"); !strings.Contains(body, "# dcu-serve-deploy body") {
		t.Fatalf("short-name alias skill read failed: %q", body)
	}

	// 3. resources/directory/read supports category directories (skill://inference).
	dirResp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "resources/directory/read", map[string]any{"uri": "skill://inference"})
	dirItems := dirResp["result"].(map[string]any)["resources"].([]any)
	if len(dirItems) != 4 {
		t.Fatalf("expected README.md + 3 inference skill dirs, got %d: %#v", len(dirItems), dirItems)
	}
	if first := dirItems[0].(map[string]any); first["name"] != "README.md" || first["uri"] != "skill://inference/README.md" {
		t.Fatalf("expected README.md first in category directory, got %#v", first)
	}

	// 4. skills/list wire entries expose category, layer, version, domain.
	wireSkills := testSkillsRPC(t, httpServer, modernSkillsProtocol, "skills/list", nil)["result"].(map[string]any)["skills"].([]any)
	foundWire := false
	for _, raw := range wireSkills {
		m := raw.(map[string]any)
		if m["uri"] == "skill://inference/dcu-serve-deploy/SKILL.md" {
			foundWire = true
			if m["category"] != "inference" || m["layer"] != "infra" || m["version"] != "0.1.0" || m["domain"] != "dcu_skill" {
				t.Fatalf("wire entry missing hierarchy fields: %#v", m)
			}
		}
	}
	if !foundWire {
		t.Fatal("dcu-serve-deploy not found in skills/list")
	}

	// 5. find_skills filters by layer and category and returns category overview URIs.
	callFind := func(args map[string]any) findSkillsResponse {
		t.Helper()
		resp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "tools/call", map[string]any{"name": "find_skills", "arguments": args})
		txt := resp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var out findSkillsResponse
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("failed decoding find_skills: %v\n%s", err, txt)
		}
		return out
	}

	infraOnly := callFind(map[string]any{"layer": "infra"})
	if infraOnly.TotalMatches != 3 || len(infraOnly.Matches) != 3 {
		t.Fatalf("layer=infra expected 3 matches, got %+v", infraOnly)
	}
	if infraOnly.Matches[0].Layer != "infra" || infraOnly.Matches[0].OverviewURI == "" {
		t.Fatalf("expected layer and overview_uri on match: %+v", infraOnly.Matches[0])
	}
	if len(infraOnly.Categories) != 2 { // deploy + inference
		t.Fatalf("layer=infra expected 2 categories (deploy, inference), got %+v", infraOnly.Categories)
	}

	evalBench := callFind(map[string]any{"category": "eval", "layer": "benchmark"})
	if evalBench.TotalMatches != 1 || evalBench.Matches[0].Name != "aider-benchmark" || evalBench.Matches[0].OverviewURI != "skill://eval/README.md" {
		t.Fatalf("category=eval layer=benchmark unexpected: %+v", evalBench)
	}
}

func TestSkillCoreLayersAndSourceLayerCategoryFilters(t *testing.T) {
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "dcu_skill")
	localDir := filepath.Join(dir, "local_skills")

	registryJSON := `{
  "schema_version": 1,
  "repository": "dcu_skill",
  "skills": [
    {"name": "node-setup", "path": "deploy/node-setup", "tier": "infra", "version": "0.2.0"},
    {"name": "precision-triage", "path": "inference/precision-triage", "tier": "methodology", "version": "0.1.8"},
    {"name": "aider-benchmark", "path": "eval/aider-benchmark", "tier": "benchmark", "version": "0.2.0"}
  ]
}`
	testSkillFile(t, filepath.Join(repoDir, "registry.json"), []byte(registryJSON))
	testSkillFile(t, filepath.Join(repoDir, "deploy", "README.md"), []byte("# Deploy\n节点初始化\n"))
	testSkillFile(t, filepath.Join(repoDir, "inference", "README.md"), []byte("# Inference\n推理与排错\n"))
	testSkillFile(t, filepath.Join(repoDir, "eval", "README.md"), []byte("# Eval\n评测\n"))
	testSkillFile(t, filepath.Join(repoDir, "deploy", "node-setup", skillManifest), []byte("---\nname: node-setup\ndescription: Node setup\n---\n# Node\n"))
	testSkillFile(t, filepath.Join(repoDir, "inference", "precision-triage", skillManifest), []byte("---\nname: precision-triage\ndescription: Precision triage\n---\n# Triage\n"))
	testSkillFile(t, filepath.Join(repoDir, "eval", "aider-benchmark", skillManifest), []byte("---\nname: aider-benchmark\ndescription: Aider benchmark\n---\n# Aider\n"))
	testSkillFile(t, filepath.Join(localDir, "munger-perspective", skillManifest), []byte("---\nname: munger-perspective\ndescription: Munger lens\n---\n# Munger\n"))

	// Part 1: core_layers = ["infra", "methodology"] puts infra+methodology in core and benchmark+perspective on-demand.
	cfgPath := filepath.Join(dir, "config.toml")
	rawTOML := fmt.Sprintf(`[hosts]
allowed = ["*"]

[skills]
include_bundled = true
core = ["remote-linux-mcp"]
core_layers = ["infra", "methodology"]
list_mode = "auto"

[[skills.sources]]
dir = %q
readonly = true
domain = "dcu_skill"
`, filepath.ToSlash(repoDir))
	if err := os.WriteFile(cfgPath, []byte(rawTOML), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	cat := newSkillsCatalog(localDir, func() SkillsConfig { return cfg.Skills })
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: "0.4.0"}, &mcp.ServerOptions{Capabilities: skillsCapabilities()})
	cat.Register(srv, "remote-linux")
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(cat.Wrap(stream))
	defer httpServer.Close()

	// prompts/list exposes ONLY the 3 core skills (node-setup, precision-triage, remote-linux-mcp).
	prompts := testSkillsRPC(t, httpServer, modernSkillsProtocol, "prompts/list", nil)["result"].(map[string]any)["prompts"].([]any)
	promptNames := make([]string, 0, len(prompts))
	for _, p := range prompts {
		promptNames = append(promptNames, p.(map[string]any)["name"].(string))
	}
	slices.Sort(promptNames)
	if !slices.Equal(promptNames, []string{"node-setup", "precision-triage", "remote-linux-mcp"}) {
		t.Fatalf("core_layers prompts/list unexpected: %v", promptNames)
	}

	// resources/list exposes core skills + deploy/README.md + inference/README.md (not eval/README.md since eval has no core skills).
	resList := testSkillsRPC(t, httpServer, modernSkillsProtocol, "resources/list", nil)["result"].(map[string]any)["resources"].([]any)
	resURIs := map[string]bool{}
	for _, r := range resList {
		resURIs[r.(map[string]any)["uri"].(string)] = true
	}
	if !resURIs["skill://deploy/README.md"] || !resURIs["skill://inference/README.md"] {
		t.Fatalf("missing visible category READMEs in resources/list: %#v", resURIs)
	}
	if resURIs["skill://eval/aider-benchmark/SKILL.md"] || resURIs["skill://eval/README.md"] {
		t.Fatalf("non-core eval skill/README should not expand in core resources/list: %#v", resURIs)
	}

	// Tiered instructions group core skills by infra & methodology and advertise on-demand benchmark/perspective.
	instr := testSkillsRPC(t, httpServer, modernSkillsProtocol, "server/discover", nil)["result"].(map[string]any)["instructions"].(string)
	for _, want := range []string{
		"[infra · 基础设施与部署 (1)]",
		"[methodology · 通用方法论 (1)]",
		"- remote-linux-mcp:",
		"[类目总览 README (3)]",
		"分层: benchmark",
		"find_skills(query?, domain?, category?, layer?)",
	} {
		if !strings.Contains(instr, want) {
			t.Fatalf("tiered core_layers instructions missing %q:\n%s", want, instr)
		}
	}

	// On-demand benchmark skill and eval README remain directly readable.
	benchResp := testSkillsRPC(t, httpServer, modernSkillsProtocol, "resources/read", map[string]any{"uri": "skill://eval/aider-benchmark/SKILL.md"})
	if !strings.Contains(benchResp["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string), "# Aider") {
		t.Fatalf("on-demand benchmark skill not readable: %#v", benchResp)
	}

	// Part 2: [[skills.sources]] layers + categories filter restricts imported catalog.
	includeBundled := false
	filteredCfg := SkillsConfig{
		IncludeBundled: &includeBundled,
		Sources: []SkillSourceConfig{{
			Dir:        repoDir,
			Layers:     []string{"infra"},
			Categories: []string{"deploy"},
		}},
	}
	filteredCat := newSkillsCatalog(filepath.Join(dir, "empty_local"), func() SkillsConfig { return filteredCfg })
	filteredEntries := filteredCat.List()
	if len(filteredEntries) != 1 || filteredEntries[0].Name != "node-setup" {
		t.Fatalf("source layers+categories filter unexpected: %+v", filteredEntries)
	}
}
