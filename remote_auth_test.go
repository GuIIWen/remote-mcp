package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestPasswordPromptHandlesHostnamesWithCodeMarker(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   bool
	}{
		{"Password: ", true},
		{"LDAP Password: ", true},
		{"user@code-bastion's password: ", true},
		{"ops@mfa-jump's password:", true},
		{"请输入密码：", true},
		{"请输入登录口令：", true},
		{"Verification code: ", false},
		{"Google Authenticator code: ", false},
		{"One-time password: ", false},
		{"请输入动态口令：", false},
		{"MFA passcode: ", false},
	} {
		if got := passwordPrompt(tc.prompt); got != tc.want {
			t.Errorf("passwordPrompt(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}
}

func TestBastionConfiguredPasswordReusedOnOTPRetryAndReconnect(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.PasswordCallback = nil
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		// Simulate PAM bastion retrying password + OTP inside the same handshake when first OTP fails.
		for round := 0; round < 2; round++ {
			pwVals, err := challenge("", "", []string{"Password: "}, []bool{false})
			if err != nil || len(pwVals) != 1 || pwVals[0] != "static-secret" {
				return nil, errors.New("bad password")
			}
			otpVals, err := challenge("", "", []string{"Verification code: "}, []bool{true})
			if err != nil || len(otpVals) != 1 {
				return nil, errors.New("missing otp")
			}
			if otpVals[0] == "222222" || otpVals[0] == "333333" {
				return nil, nil
			}
		}
		return nil, errors.New("otp rejected")
	}

	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Bastions: map[string]bastionConfig{
			defaultBastionName: {
				Host: host, Port: port, User: "fixture", Auth: "password",
				Password: "static-secret", KnownHosts: fixture.trust,
			},
		},
	}

	var mu sync.Mutex
	var prompts []string
	otps := []string{"111111", "222222", "333333"}
	var idx atomic.Int32
	pool := newPool(cfg, func(_ context.Context, q string, _ bool) (string, error) {
		mu.Lock()
		prompts = append(prompts, q)
		mu.Unlock()
		i := int(idx.Add(1)) - 1
		if i < len(otps) {
			return otps[i], nil
		}
		return "333333", nil
	})
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1) Initial connect: first OTP fails inside same handshake, PAM asks Password + OTP again.
	// Configured static password must be reused automatically (only OTP prompts shown).
	if _, _, err := pool.getBastion(ctx, defaultBastionName); err != nil {
		t.Fatalf("expected bastion connect to succeed on 2nd OTP round, got %v", err)
	}

	// 2) Drop and reconnect: static password must still be reused automatically.
	pool.Reset()
	if _, _, err := pool.getBastion(ctx, defaultBastionName); err != nil {
		t.Fatalf("expected bastion reconnect to succeed, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 3 {
		t.Fatalf("expected exactly 3 OTP prompts (never password prompt), got %d: %v", len(prompts), prompts)
	}
	for _, p := range prompts {
		if strings.Contains(strings.ToLower(p), "password") {
			t.Fatalf("unexpected manual password prompt despite config password: %q", p)
		}
	}
}

func TestBastionWrongStaticPasswordDoesNotLoopWithoutOTP(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.PasswordCallback = nil
	var pwAttempts atomic.Int32
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		for round := 0; round < 3; round++ {
			vals, err := challenge("", "", []string{"Password: "}, []bool{false})
			if err != nil {
				return nil, err
			}
			pwAttempts.Add(1)
			if len(vals) == 1 && vals[0] == "real-pw" {
				return nil, nil
			}
		}
		return nil, errors.New("denied")
	}

	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		Bastions: map[string]bastionConfig{
			defaultBastionName: {
				Host: host, Port: port, User: "fixture", Auth: "password",
				Password: "wrong-static-password", KnownHosts: fixture.trust,
			},
		},
	}
	cfg.Daemon.RemoteAuth = true

	pool := newPool(cfg, nil)
	defer pool.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := pool.getBastion(ctx, defaultBastionName)
	if !errors.Is(err, ErrStaticPasswordRequired) {
		t.Fatalf("expected ErrStaticPasswordRequired when wrong static password is rejected before OTP, got %v", err)
	}
	if pwAttempts.Load() != 1 {
		t.Fatalf("expected wrong static password to be tried only once to avoid lockout, got %d", pwAttempts.Load())
	}
}

func TestRemoteAuthModeEndToEndAndRedactsOTP(t *testing.T) {
	fixture := startAdminSSH(t, "", func(cmd string) testExecution {
		if strings.Contains(cmd, "echo hello") {
			return testExecution{stdout: "hello\n", known: true}
		}
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.PasswordCallback = nil
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		pwVals, err := challenge("", "", []string{"Password: "}, []bool{false})
		if err != nil || len(pwVals) != 1 || pwVals[0] != "static-secret" {
			return nil, errors.New("bad password")
		}
		otpVals, err := challenge("", "", []string{"Verification code: "}, []bool{true})
		if err != nil || len(otpVals) != 1 || otpVals[0] != "654321" {
			return nil, errors.New("bad otp")
		}
		return nil, nil
	}

	dir := t.TempDir()
	auditPath := filepath.Join(dir, "audit.jsonl")
	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		ConfigPath: filepath.Join(dir, "config.toml"),
		Bastions: map[string]bastionConfig{
			defaultBastionName: {
				Host: host, Port: port, User: "fixture", Auth: "password",
				Password: "static-secret", KnownHosts: fixture.trust,
			},
		},
		Nodes: map[string]node{
			"gpu01": {Via: "hop", Bastion: defaultBastionName, Access: "full"},
		},
	}
	cfg.Daemon.Port = 8765
	cfg.Daemon.ConnectTimeout = 10
	cfg.Daemon.AuditLog = auditPath
	cfg.Daemon.RemoteAuth = false
	cfg.Hosts.Allowed = []string{"*"}

	var promptCalls atomic.Int32
	var logMu sync.Mutex
	var logs []string
	pool := newPool(cfg, func(_ context.Context, _ string, _ bool) (string, error) {
		promptCalls.Add(1)
		return "", errors.New("should not invoke local prompt in remote auth mode")
	}, func(line string) {
		logMu.Lock()
		logs = append(logs, line)
		logMu.Unlock()
	})
	defer pool.Reset()

	svc := &toolService{pool: pool, configFile: cfg.ConfigPath, timeout: 10 * time.Second}
	handler := serviceHandler(svc, nil, "127.0.0.1:8765")

	callTool := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/mcp", bytes.NewReader(body))
		req.Host = "127.0.0.1:8765"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/call %s returned HTTP %d: %s", name, rec.Code, rec.Body.String())
		}
		var rpc struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
			t.Fatalf("decode rpc: %v (%s)", err, rec.Body.String())
		}
		text := ""
		if len(rpc.Result.Content) > 0 {
			text = rpc.Result.Content[0].Text
		}
		return text, rpc.Result.IsError
	}

	// 1) When remote_auth is disabled, authenticate_bastion must be refused.
	text, isErr := callTool("authenticate_bastion", map[string]any{"code": "654321"})
	if !isErr || !strings.Contains(text, "disabled") {
		t.Fatalf("expected disabled error when remote_auth=false, got isErr=%v text=%q", isErr, text)
	}

	// 2) Enable remote_auth live: exec returns MFA required immediately without calling local prompt.
	pool.SetRemoteAuth(true)
	text, isErr = callTool("exec", map[string]any{"host": "gpu01", "command": "echo hello"})
	if !isErr || !strings.Contains(text, "authenticate_bastion") {
		t.Fatalf("expected MFA guidance error, got isErr=%v text=%q", isErr, text)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("local prompt should not be called in remote_auth mode, got %d", promptCalls.Load())
	}

	// 3) Wrong OTP fails cleanly and does not leak the code.
	text, isErr = callTool("authenticate_bastion", map[string]any{"code": "999999"})
	if !isErr || !strings.Contains(text, "rejected") || strings.Contains(text, "999999") {
		t.Fatalf("unexpected wrong OTP result: isErr=%v text=%q", isErr, text)
	}

	// 4) Correct OTP connects bastion immediately using configured static password + live OTP.
	text, isErr = callTool("authenticate_bastion", map[string]any{"code": "654321"})
	if isErr || !strings.Contains(text, "authenticated and connected") {
		t.Fatalf("expected authenticate_bastion success, got isErr=%v text=%q", isErr, text)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("local prompt should still be 0, got %d", promptCalls.Load())
	}

	// 5) Subsequent exec succeeds on the connected bastion!
	text, isErr = callTool("exec", map[string]any{"host": "gpu01", "command": "echo hello"})
	if isErr || !strings.Contains(text, "hello") {
		t.Fatalf("expected exec success after authenticate_bastion, got isErr=%v text=%q", isErr, text)
	}

	// 6) Verify neither app logs nor audit log contain the OTP codes or static password.
	logMu.Lock()
	joinedLogs := strings.Join(logs, "\n")
	logMu.Unlock()
	auditBytes, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	for _, secret := range []string{"654321", "999999", "static-secret"} {
		if strings.Contains(joinedLogs, secret) {
			t.Fatalf("app logs leaked secret %q: %s", secret, joinedLogs)
		}
		if strings.Contains(string(auditBytes), secret) {
			t.Fatalf("audit log leaked secret %q: %s", secret, string(auditBytes))
		}
	}
}

func TestRemoteAuthHotReloadsWithoutRestartAndDesktopBackendToggles(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	raw := "[daemon]\nport = 8765\nremote_auth = false\n[hosts]\nallowed = []\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	if pool.RemoteAuth() {
		t.Fatal("expected remote_auth=false initially")
	}

	nextRaw := "[daemon]\nport = 8765\nremote_auth = true\n[hosts]\nallowed = []\n"
	nextCfg, err := parseConfig(cfgPath, []byte(nextRaw))
	if err != nil {
		t.Fatal(err)
	}
	res, err := pool.Apply(nextCfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restart) != 0 {
		t.Fatalf("toggling daemon.remote_auth should hot-apply without restart, got restart=%v", res.Restart)
	}
	if !pool.RemoteAuth() {
		t.Fatal("expected pool.RemoteAuth() == true after hot reload")
	}

	backend := newDesktopBackend(context.Background(), cfgPath, "127.0.0.1:0", 10*time.Second, true, false)
	if backend.Status().RemoteAuth {
		t.Fatal("expected backend initial RemoteAuth=false from config.toml")
	}
	if err := backend.SetRemoteAuth(true); err != nil {
		t.Fatal(err)
	}
	if !backend.Status().RemoteAuth {
		t.Fatal("expected backend Status().RemoteAuth=true after SetRemoteAuth(true)")
	}
	if _, err := backend.Start(nil, nil); err != nil {
		t.Fatal(err)
	}
	defer backend.Stop()
	if !backend.Status().RemoteAuth {
		t.Fatal("expected running service to inherit UI RemoteAuth=true override")
	}
	if err := backend.SetRemoteAuth(false); err != nil {
		t.Fatal(err)
	}
	if backend.Status().RemoteAuth {
		t.Fatal("expected live SetRemoteAuth(false) to turn off remote auth immediately")
	}
}

func TestPoolApplyFailureLeavesRemoteAuthUnchanged(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	initialRaw := "[daemon]\nport = 8765\nremote_auth = false\n[hosts]\nallowed = [\"*\"]\n"
	initialCfg, err := parseConfig(cfgPath, []byte(initialRaw))
	if err != nil {
		t.Fatal(err)
	}
	pool := newPool(initialCfg, nil)
	defer pool.Reset()
	if pool.RemoteAuth() {
		t.Fatal("expected remote_auth=false initially")
	}

	// Changing remote_auth while introducing a new bastion and a host referencing it
	// fails validateRoutes() because bastion changes are deferred until restart.
	failingRaw := strings.Join([]string{
		"[daemon]",
		"port = 8765",
		"remote_auth = true",
		"[hosts]",
		`allowed = ["*"]`,
		"[bastion.corp]",
		`host = "127.0.0.1"`,
		"port = 22",
		`user = "jump"`,
		"[host.gpu01]",
		`via = "bastion"`,
		`bastion = "corp"`,
		`address = "10.0.0.1"`,
		"port = 22",
		`user = "dev"`,
	}, "\n")
	nextCfg, err := parseConfig(cfgPath, []byte(failingRaw))
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if _, err := pool.Apply(nextCfg); err == nil {
		t.Fatal("expected Pool.Apply to fail when a new host references a restart-deferred bastion")
	}
	if pool.RemoteAuth() {
		t.Fatal("Pool.Apply mutated pool.remoteAuth despite returning an error")
	}
	if pool.Snapshot().Daemon.RemoteAuth {
		t.Fatal("Pool.Apply mutated snapshot Daemon.RemoteAuth despite returning an error")
	}
}

func TestForceLocalAuthReconnectBastionPromptsLocallyWhileRemoteAuthEnabled(t *testing.T) {
	fixture := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	fixture.server.PublicKeyCallback = nil
	fixture.server.PasswordCallback = nil
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		pwVals, err := challenge("", "", []string{"Password: "}, []bool{false})
		if err != nil || len(pwVals) != 1 || pwVals[0] != "static-secret" {
			return nil, errors.New("bad password")
		}
		otpVals, err := challenge("", "", []string{"Verification code: "}, []bool{true})
		if err != nil || len(otpVals) != 1 || otpVals[0] != "246810" {
			return nil, errors.New("bad otp")
		}
		return nil, nil
	}

	dir := t.TempDir()
	host, port := hostPort(t, fixture.listener.Addr().String())
	cfg := &config{
		ConfigPath: filepath.Join(dir, "config.toml"),
		Bastions: map[string]bastionConfig{
			defaultBastionName: {
				Host: host, Port: port, User: "fixture", Auth: "password",
				Password: "static-secret", KnownHosts: fixture.trust,
			},
		},
		Nodes: map[string]node{
			"gpu01": {Via: "hop", Bastion: defaultBastionName, Access: "full"},
		},
	}
	cfg.Daemon.Port = 8765
	cfg.Daemon.ConnectTimeout = 10
	cfg.Daemon.RemoteAuth = true
	cfg.Hosts.Allowed = []string{"*"}

	var promptCalls atomic.Int32
	pool := newPool(cfg, func(_ context.Context, _ string, _ bool) (string, error) {
		promptCalls.Add(1)
		return "246810", nil
	})
	defer pool.Reset()

	// Normal dial with RemoteAuth=true must NOT invoke local prompt and must return ErrMFARequired.
	if _, _, err := pool.getBastion(context.Background(), defaultBastionName); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("expected ErrMFARequired in remote_auth mode, got %v", err)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("expected 0 local prompts during remote_auth dial, got %d", promptCalls.Load())
	}

	// Explicit local reconnect (triggered by desktop button "本地输入动态码") MUST prompt locally and succeed!
	msg, err := pool.ReconnectBastion(withForceLocalAuth(context.Background()), defaultBastionName)
	if err != nil {
		t.Fatalf("ReconnectBastion(withForceLocalAuth) failed: %v", err)
	}
	if !strings.Contains(msg, "connected") {
		t.Fatalf("unexpected ReconnectBastion message: %q", msg)
	}
	if promptCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 local OTP prompt, got %d", promptCalls.Load())
	}
	if !pool.RemoteAuth() {
		t.Fatal("local reconnect must not disable RemoteAuth for MCP clients")
	}
}
