package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	legacyVersion = "2025-11-25"
	modernVersion = "2026-07-28"
)

func TestLegacyAndModernMCP(t *testing.T) {
	server := startHTTP(t, new(config), time.Second)
	legacy := rpc(t, server, legacyVersion, "initialize", map[string]any{
		"protocolVersion": legacyVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "fixture", "version": "1.0"},
	})
	if legacy.Result.ProtocolVersion != legacyVersion {
		t.Fatalf("initialize negotiated %q", legacy.Result.ProtocolVersion)
	}
	modern := rpc(t, server, modernVersion, "server/discover", nil)
	if !slices.Contains(modern.Result.SupportedVersions, modernVersion) {
		t.Fatalf("discover supported versions %v", modern.Result.SupportedVersions)
	}
	for _, version := range []string{legacyVersion, modernVersion} {
		listed := rpc(t, server, version, "tools/list", nil)
		var names []string
		for _, tool := range listed.Result.Tools {
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{
			"authenticate_bastion", "edit_file", "exec", "fleet_status", "glob_files", "grep",
			"list_hosts", "read_file", "reload_config", "reset_connections", "write_file",
		}) {
			t.Fatalf("%s tools = %v", version, names)
		}
	}

	// With skills catalog attached (production startService path), server exposes exactly 12 tools.
	cfgWithSkills := new(config)
	skillsEnabled := true
	cfgWithSkills.Skills.Enabled = &skillsEnabled
	cat := newSkillsCatalog(filepath.Join(t.TempDir(), "skills"), func() SkillsConfig { return cfgWithSkills.Skills })
	srvWithSkills := httptest.NewUnstartedServer(nil)
	srvWithSkills.Config.Handler = serviceHandler(&toolService{pool: newPool(cfgWithSkills, nil), timeout: time.Second}, cat, srvWithSkills.Listener.Addr().String())
	srvWithSkills.Start()
	defer srvWithSkills.Close()
	listed12 := rpc(t, srvWithSkills, modernVersion, "tools/list", nil)
	var names12 []string
	for _, tool := range listed12.Result.Tools {
		names12 = append(names12, tool.Name)
	}
	slices.Sort(names12)
	if !slices.Equal(names12, []string{
		"authenticate_bastion", "edit_file", "exec", "find_skills", "fleet_status", "glob_files", "grep",
		"list_hosts", "read_file", "reload_config", "reset_connections", "write_file",
	}) {
		t.Fatalf("full service tools = %v (count=%d, want 12)", names12, len(names12))
	}
}

func TestConfigIgnoresLegacyJobsSection(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "legacy.toml")
	raw := `[daemon]
port = 8765

[hosts]
allowed = ["lab-1"]

[jobs]
remote_state_dir = "/var/tmp/rmcp-jobs"
summary_path = "run-summary.md"

[host.lab-1]
via = "direct"
address = "10.0.0.1"
user = "alice"
`
	fixtureFile(t, filename, []byte(raw))
	cfg, err := loadConfig(filename)
	if err != nil {
		t.Fatalf("legacy [jobs] section should be ignored gracefully, got err: %v", err)
	}
	if cfg.Daemon.Port != 8765 || !cfg.allowed("lab-1") {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func TestMCPReadThroughSSHAndSFTP(t *testing.T) {
	address, key, trusted, hostKey, accepted := startSSH(t)
	cfg := writeConfig(t, address, key, trusted, `allowed = ["lab*"]`)
	server := startHTTP(t, cfg, 5*time.Second)

	hosts, failed := callTool(t, server, "list_hosts", map[string]any{})
	if failed || !strings.Contains(hosts, "lab-1: direct ") ||
		!strings.Contains(hosts, "access=full") || strings.Contains(hosts, key) {
		t.Fatalf("list_hosts returned %q error=%v", hosts, failed)
	}
	if accepted.Load() != 0 {
		t.Fatal("list_hosts opened an SSH connection")
	}
	args := map[string]any{"host": "lab-1", "path": "note.txt", "offset": 2, "limit": 2}
	got, failed := callTool(t, server, "read_file", args)
	if failed || got != "     2\tbeta\n     3\tgamma\n" {
		t.Fatalf("read_file got %q error=%v", got, failed)
	}
	args["path"] = "~/workspace/note.txt"
	args["offset"], args["limit"] = 1, 1
	got, failed = callTool(t, server, "read_file", args)
	if failed || got != "     1\talpha\n" {
		t.Fatalf("read_file home-relative path got %q error=%v", got, failed)
	}

	before := accepted.Load()
	args["host"] = "unknown"
	got, failed = callTool(t, server, "read_file", args)
	if !failed || !strings.Contains(got, "unknown host alias") {
		t.Fatalf("unknown host got %q error=%v", got, failed)
	}
	args["host"] = "lab-1"
	closed := startHTTP(t, writeConfig(t, address, key, trusted, "allowed = []"), 5*time.Second)
	got, failed = callTool(t, closed, "read_file", args)
	if !failed || !strings.Contains(got, "not in the allowed list") {
		t.Fatalf("empty allowlist got %q error=%v", got, failed)
	}
	omitted := startHTTP(t, writeConfig(t, address, key, trusted, ""), 5*time.Second)
	got, failed = callTool(t, omitted, "read_file", args)
	if !failed || !strings.Contains(got, "not in the allowed list") {
		t.Fatalf("omitted allowlist got %q error=%v", got, failed)
	}
	if accepted.Load() != before {
		t.Fatal("denied calls reached the SSH listener")
	}

	wrong := filepath.Join(t.TempDir(), "wrong_known_hosts")
	fixtureFile(t, wrong, []byte(knownhosts.Line([]string{knownhosts.Normalize(address)}, newSigner(t).PublicKey())+"\n"))
	untrusted := startHTTP(t, writeConfig(t, address, key, wrong, `allowed = ["*"]`), 5*time.Second)
	got, failed = callTool(t, untrusted, "read_file", args)
	if !failed || !strings.Contains(got, "host key is not trusted") || strings.Contains(got, hostKey) {
		t.Fatalf("untrusted SSH server got %q error=%v", got, failed)
	}
}

func TestSSHDeadlineClosesTransport(t *testing.T) {
	listener := loopbackListener(t)
	clientKey := writePrivateKey(t)
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, newSigner(t).PublicKey())
	fixtureFile(t, knownHosts, []byte(line+"\n"))
	cfg := writeConfig(t, listener.Addr().String(), clientKey, knownHosts, `allowed = ["*"]`)
	httpServer := startHTTP(t, cfg, 100*time.Millisecond)
	closed := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err = io.Copy(io.Discard, conn)
		}
		closed <- err
	}()

	got, failed := callTool(t, httpServer, "read_file", map[string]any{"host": "lab-1", "path": "note.txt"})
	if !failed || !strings.Contains(got, "timed out") {
		t.Fatalf("stalled handshake got %q error=%v", got, failed)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("the client did not close cleanly after its timeout: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the client did not close its connection after the timeout")
	}
}

func TestHTTPRejectsUnexpectedHostAndOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, host, origin, fetchSite string
	}{
		{name: "other host", host: "outside.invalid:8766"},
		{name: "cross origin", host: "127.0.0.1:8766", origin: "http://outside.invalid"},
		{name: "other local port", host: "127.0.0.1:8766", origin: "http://127.0.0.1:9000", fetchSite: "same-site"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := newHandler(new(config), "127.0.0.1:8766", time.Second)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8766/mcp", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusForbidden {
				t.Fatalf("got status %d", response.Code)
			}
		})
	}
}

func TestConfigurationUsesPythonFnmatchSemantics(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "fixture.toml")
	fixtureFile(t, filename, []byte("[hosts]\nallowed = [\"lab-[!a]\"]\n"))
	cfg, err := loadConfig(filename)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.allowed("lab-a") || !cfg.allowed("lab-b") {
		t.Fatal("Python-style allowlist negation did not match")
	}

	// Empty or omitted allowed denies all; ["*"] allows all.
	for _, raw := range []string{"", "[hosts]\n", "[hosts]\nallowed = []\n"} {
		f := filepath.Join(t.TempDir(), "deny.toml")
		fixtureFile(t, f, []byte(raw))
		c, err := loadConfig(f)
		if err != nil {
			t.Fatal(err)
		}
		if c.allowed("any-host") {
			t.Fatalf("expected deny-all for %q", raw)
		}
		if !strings.Contains(c.listHosts(), "allowed: []") {
			t.Fatalf("expected allowed: [] in listHosts for %q, got:\n%s", raw, c.listHosts())
		}
	}
	starFile := filepath.Join(t.TempDir(), "star.toml")
	fixtureFile(t, starFile, []byte("[hosts]\nallowed = [\"*\"]\n"))
	starCfg, err := loadConfig(starFile)
	if err != nil {
		t.Fatal(err)
	}
	if !starCfg.allowed("any-host") || !starCfg.allowed("dev-01") {
		t.Fatal("expected allowed = [\"*\"] to allow all hosts")
	}
}

func TestReadBudgetsAndUTF8(t *testing.T) {
	t.Run("offset after EOF", func(t *testing.T) {
		got, err := numberedLines(strings.NewReader("first\n"), 2, 1)
		if got != "(empty)" || err != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("skips beyond 1 MiB without aborting", func(t *testing.T) {
		got, err := numberedLines(strings.NewReader(strings.Repeat("a", maxSFTPReadBytes+1)), 2, 1)
		if got != "(empty)" || err != nil {
			t.Fatalf("got %q, %v", got, err)
		}
		large := strings.Repeat("a", maxSFTPReadBytes+1) + "\ntarget-line\n"
		got, err = numberedLines(strings.NewReader(large), 2, 1)
		if got != "     2\ttarget-line\n" || err != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("multibyte output truncation", func(t *testing.T) {
		got, err := numberedLines(strings.NewReader(strings.Repeat("中", maxOutputRunes)), 1, 1)
		if utf8.RuneCountInString(got) > maxOutputRunes || !strings.HasSuffix(got, "…[output truncated]\n") ||
			strings.ToValidUTF8(got, "?") != got || err != nil {
			t.Fatalf("got %d runes (%d bytes) and %v", utf8.RuneCountInString(got), len(got), err)
		}
	})
}

type rpcResponse struct {
	Error  json.RawMessage `json:"error"`
	Result struct {
		ProtocolVersion   string                  `json:"protocolVersion"`
		SupportedVersions []string                `json:"supportedVersions"`
		Tools             []struct{ Name string } `json:"tools"`
		Content           []struct{ Text string } `json:"content"`
		IsError           bool                    `json:"isError"`
	} `json:"result"`
}

func rpc(t *testing.T, server *httptest.Server, version, method string, params map[string]any) rpcResponse {
	t.Helper()
	if params == nil {
		params = make(map[string]any)
	}
	if version == modernVersion {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    version,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "fixture", "version": "1.0"},
		}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/mcp", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", version)
	if version == modernVersion {
		req.Header.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok {
			req.Header.Set("Mcp-Name", name)
		}
	}

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: HTTP %d: %s", version, method, resp.StatusCode, payload)
	}
	var decoded rpcResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode %s response %q: %v", method, payload, err)
	}
	if len(decoded.Error) != 0 {
		t.Fatalf("%s %s: %s", version, method, decoded.Error)
	}
	return decoded
}

func callTool(t *testing.T, server *httptest.Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	result := rpc(t, server, modernVersion, "tools/call", map[string]any{"name": name, "arguments": args}).Result
	if len(result.Content) != 1 {
		t.Fatalf("%s returned %d content entries", name, len(result.Content))
	}
	return result.Content[0].Text, result.IsError
}

func startHTTP(t *testing.T, cfg *config, timeout time.Duration) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = newHandler(cfg, server.Listener.Addr().String(), timeout)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func startSSH(t *testing.T) (address, key, trusted, publicHostKey string, accepted *atomic.Int32) {
	t.Helper()
	listener := loopbackListener(t)
	key = writePrivateKey(t)
	keyBytes, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := newSigner(t)
	server := &ssh.ServerConfig{PublicKeyCallback: func(user ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if user.User() != "fixture" || string(key.Marshal()) != string(clientKey.PublicKey().Marshal()) {
			return nil, errors.New("unexpected fixture user or key")
		}
		return nil, nil
	}}
	server.AddHostKey(hostKey)

	handlers := seededFilesystem(t)
	accepted = new(atomic.Int32)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go serveFixture(conn, server, handlers)
		}
	}()

	address = listener.Addr().String()
	trusted = filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(address)}, hostKey.PublicKey())
	fixtureFile(t, trusted, []byte(line+"\n"))
	return address, key, trusted, ssh.FingerprintSHA256(hostKey.PublicKey()), accepted
}

func serveFixture(conn net.Conn, server *ssh.ServerConfig, handlers sftp.Handlers) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	session, channels, requests, err := ssh.NewServerConn(conn, server)
	if err != nil {
		return
	}
	defer session.Close()
	go ssh.DiscardRequests(requests)
	for channel := range channels {
		if channel.ChannelType() != "session" {
			_ = channel.Reject(ssh.UnknownChannelType, "fixture permits only SFTP")
			continue
		}
		stream, requests, err := channel.Accept()
		if err != nil {
			return
		}
		for request := range requests {
			var payload struct{ Subsystem string }
			if request.Type != "subsystem" || ssh.Unmarshal(request.Payload, &payload) != nil || payload.Subsystem != "sftp" {
				_ = request.Reply(false, nil)
				continue
			}
			if err := request.Reply(true, nil); err == nil {
				serveSFTP(stream, handlers)
			}
			break
		}
		_ = stream.Close()
	}
}

func serveSFTP(stream io.ReadWriteCloser, handlers sftp.Handlers) {
	server := sftp.NewRequestServer(stream, handlers)
	defer server.Close()
	_ = server.Serve()
}

func seededFilesystem(t *testing.T) sftp.Handlers {
	t.Helper()
	handlers := sftp.InMemHandler()
	peer, seed := net.Pipe()
	defer seed.Close()
	go func() {
		defer peer.Close()
		serveSFTP(peer, handlers)
	}()
	client, err := sftp.NewClientPipe(seed, seed)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Mkdir("/workspace"); err != nil {
		t.Fatal(err)
	}
	file, err := client.Create("/workspace/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, "alpha\nbeta\ngamma"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return handlers
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func writePrivateKey(t *testing.T) string {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.MarshalPrivateKey(privateKey, "ephemeral test identity")
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "fixture_ed25519")
	fixtureFile(t, filename, pem.EncodeToMemory(key))
	return filename
}

func writeConfig(t *testing.T, address, key, knownHosts, allowed string) *config {
	t.Helper()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "fixture.toml")
	raw := fmt.Sprintf(`[hosts]
%s

[host.lab-1]
via = "direct"
address = %q
port = %s
user = "fixture"
key = %q
known_hosts = %q
default_cwd = "workspace"
`, allowed, host, port, filepath.ToSlash(key), filepath.ToSlash(knownHosts))
	fixtureFile(t, filename, []byte(raw))
	cfg, err := loadConfig(filename)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func fixtureFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
}
