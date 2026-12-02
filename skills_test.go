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
	"strings"
	"testing"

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
	if len(files) != 3 {
		t.Fatalf("dynamic resources/list missed files: %#v", files)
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
	if response.StatusCode != http.StatusOK {
		t.Fatal(fmt.Errorf("%s status %d: %q", method, response.StatusCode, raw))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("%s invalid body %q: %v", method, raw, err)
	}
	return payload
}
