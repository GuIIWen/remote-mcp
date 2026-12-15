package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func stubStdinTerminal(t *testing.T, isTTY bool) {
	t.Helper()
	prev := isStdinTerminal
	isStdinTerminal = func() bool { return isTTY }
	t.Cleanup(func() { isStdinTerminal = prev })
}

func makeSignedCertFiles(t *testing.T, principal string) (caSigner ssh.Signer, keyFile, certFile string) {
	t.Helper()
	caSigner = newSigner(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := &ssh.Certificate{
		Key:             clientSigner.PublicKey(),
		Serial:          1,
		CertType:        ssh.UserCert,
		KeyId:           "test-cert",
		ValidPrincipals: []string{principal},
		ValidAfter:      uint64(time.Now().Add(-time.Minute).Unix()),
		ValidBefore:     uint64(time.Now().Add(time.Hour).Unix()),
		Permissions:     ssh.Permissions{Extensions: map[string]string{"permit-pty": ""}},
	}
	if err := cert.SignCert(rand.Reader, caSigner); err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test-cert-key")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile = filepath.Join(dir, "id_cert_ed25519")
	certFile = keyFile + "-cert.pub"
	fixtureFile(t, keyFile, pem.EncodeToMemory(block))
	fixtureFile(t, certFile, ssh.MarshalAuthorizedKey(cert))
	return caSigner, keyFile, certFile
}

func TestHeadlessModeAutoEnablesRemoteAuthAndPreservesAcrossReload(t *testing.T) {
	stubStdinTerminal(t, false)

	// Plaintext password SSH server
	pwSrv := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "pw-ok\n", known: true}
	})
	pwSrv.server.PublicKeyCallback = nil
	pwSrv.server.PasswordCallback = func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if string(pw) == "plain-secret" {
			return nil, nil
		}
		return nil, errors.New("bad password")
	}
	pwHost, pwPort := hostPort(t, pwSrv.listener.Addr().String())

	// Separate listener to prove passwordless node fast-fails before opening TCP.
	unreached := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "never\n", known: true}
	})
	unreached.server.PublicKeyCallback = nil
	unreachedHost, unreachedPort := hostPort(t, unreached.listener.Addr().String())

	// Key auth SSH server
	keySrv := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "key-ok\n", known: true}
	})
	keyHost, keyPort := hostPort(t, keySrv.listener.Addr().String())

	// Certificate auth SSH server
	caSigner, certKeyFile, certFile := makeSignedCertFiles(t, "fixture")
	certSrv := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "cert-ok\n", known: true}
	})
	checker := &ssh.CertChecker{
		IsUserAuthority: func(auth ssh.PublicKey) bool {
			return bytes.Equal(auth.Marshal(), caSigner.PublicKey().Marshal())
		},
	}
	certSrv.server.PublicKeyCallback = checker.Authenticate
	certHost, certPort := hostPort(t, certSrv.listener.Addr().String())

	// Bastion requiring static password + OTP MFA
	bastionSrv := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{stdout: "hop-ok\n", known: true}
	})
	bastionSrv.server.PublicKeyCallback = nil
	bastionSrv.server.PasswordCallback = nil
	bastionSrv.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		pwVals, err := challenge("", "", []string{"Password: "}, []bool{false})
		if err != nil || len(pwVals) != 1 || pwVals[0] != "bastion-static" {
			return nil, errors.New("bad password")
		}
		otpVals, err := challenge("", "", []string{"Verification code: "}, []bool{true})
		if err != nil || len(otpVals) != 1 || otpVals[0] != "246810" {
			return nil, errors.New("bad otp")
		}
		return nil, nil
	}
	bHost, bPort := hostPort(t, bastionSrv.listener.Addr().String())

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	initialTOML := fmt.Sprintf(`[daemon]
port = 8765
remote_auth = false

[hosts]
allowed = ["pw-missing", "pw-plain", "key-node", "cert-node", "hop-node"]

[bastion.mfa]
host = %q
port = %d
user = "fixture"
auth = "password"
password = "bastion-static"
known_hosts = %q

[bastion.nopw]
host = %q
port = %d
user = "fixture"
auth = "password"
known_hosts = %q

[host.pw-missing]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "password"
known_hosts = %q

[host.pw-denied]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "password"
known_hosts = %q

[host.pw-plain]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "password"
password = "plain-secret"
known_hosts = %q

[host.key-node]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "key"
key = %q
known_hosts = %q

[host.cert-node]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "key"
key = %q
cert = %q
known_hosts = %q

[host.hop-node]
via = "hop"
bastion = "mfa"
node = "worker-1"
`, bHost, bPort, filepath.ToSlash(bastionSrv.trust),
		unreachedHost, unreachedPort, filepath.ToSlash(unreached.trust),
		unreachedHost, unreachedPort, filepath.ToSlash(unreached.trust),
		unreachedHost, unreachedPort, filepath.ToSlash(unreached.trust),
		pwHost, pwPort, filepath.ToSlash(pwSrv.trust),
		keyHost, keyPort, filepath.ToSlash(keySrv.key), filepath.ToSlash(keySrv.trust),
		certHost, certPort, filepath.ToSlash(certKeyFile), filepath.ToSlash(certFile), filepath.ToSlash(certSrv.trust))
	fixtureFile(t, cfgPath, []byte(initialTOML))

	var logMu sync.Mutex
	var logs []string
	logf := func(msg string) {
		logMu.Lock()
		logs = append(logs, msg)
		logMu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, err := startCLIService(ctx, cliOptions{
		configFile: cfgPath,
		listen:     "127.0.0.1:0",
		timeout:    10 * time.Second,
		lazy:       true,
		logf:       logf,
	})
	if err != nil {
		t.Fatalf("startCLIService failed: %v", err)
	}
	defer func() {
		cancel()
		<-svc.done
	}()

	pool := svc.tools.pool
	if !pool.RemoteAuth() || !pool.ForceRemoteAuth() {
		t.Fatalf("expected headless CLI service to force remote_auth=true, got remoteAuth=%v forced=%v", pool.RemoteAuth(), pool.ForceRemoteAuth())
	}
	if pool.prompt != nil {
		t.Fatal("expected nil interactive prompt in headless CLI mode")
	}

	// Startup warnings should mention [bastion.nopw] and [host.pw-missing], but not denied or plaintext nodes.
	logMu.Lock()
	startupLogs := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(startupLogs, "[bastion.nopw]") || !strings.Contains(startupLogs, "[host.pw-missing]") {
		t.Fatalf("expected startup warnings for passwordless bastion and allowlisted node, got:\n%s", startupLogs)
	}
	if strings.Contains(startupLogs, "[host.pw-denied]") || strings.Contains(startupLogs, "[host.pw-plain]") {
		t.Fatalf("unexpected warning for non-allowlisted or plaintext-password node:\n%s", startupLogs)
	}

	// 1. Passwordless non-bastion node fast-fails with ErrStaticPasswordRequired without touching TCP.
	runCtx, runCancel := context.WithTimeout(ctx, 5*time.Second)
	defer runCancel()
	if _, err := pool.Run(runCtx, "pw-missing", "true", "", time.Second, true); !errors.Is(err, ErrStaticPasswordRequired) {
		t.Fatalf("expected ErrStaticPasswordRequired for pw-missing, got %v", err)
	}
	if unreached.accepted.Load() != 0 {
		t.Fatalf("expected fast-fail without dialing TCP, got %d accepted connections", unreached.accepted.Load())
	}

	// 2. Plaintext password, key, and cert nodes all work normally in headless mode.
	if res, err := pool.Run(runCtx, "pw-plain", "echo ok", "", time.Second, true); err != nil || res.Stdout != "pw-ok\n" {
		t.Fatalf("pw-plain failed: res=%+v err=%v", res, err)
	}
	if res, err := pool.Run(runCtx, "key-node", "echo ok", "", time.Second, true); err != nil || res.Stdout != "key-ok\n" {
		t.Fatalf("key-node failed: res=%+v err=%v", res, err)
	}
	if res, err := pool.Run(runCtx, "cert-node", "echo ok", "", time.Second, true); err != nil || res.Stdout != "cert-ok\n" {
		t.Fatalf("cert-node failed: res=%+v err=%v", res, err)
	}

	// 3. Bastion MFA fails with ErrMFARequired first, then succeeds via AuthenticateBastion.
	if _, err := pool.Run(runCtx, "hop-node", "echo ok", "", time.Second, true); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("expected ErrMFARequired before authenticate_bastion, got %v", err)
	}
	if msg, err := pool.AuthenticateBastion(runCtx, "mfa", "246810"); err != nil || !strings.Contains(msg, "authenticated and connected") {
		t.Fatalf("AuthenticateBastion failed: msg=%q err=%v", msg, err)
	}
	if res, err := pool.Run(runCtx, "hop-node", "echo ok", "", time.Second, true); err != nil || res.Stdout != "hop-ok\n" {
		t.Fatalf("hop-node after AuthenticateBastion failed: res=%+v err=%v", res, err)
	}

	// 4. Reload config where remote_auth = false and another allowlisted passwordless node is added:
	//    remote_auth MUST stay true and warning MUST be logged.
	reloadedTOML := strings.Replace(initialTOML,
		`allowed = ["pw-missing", "pw-plain", "key-node", "cert-node", "hop-node"]`,
		`allowed = ["pw-missing", "pw-denied", "pw-plain", "key-node", "cert-node", "hop-node"]`, 1)
	fixtureFile(t, cfgPath, []byte(reloadedTOML))

	logMu.Lock()
	beforeReload := len(logs)
	logMu.Unlock()
	if _, err := svc.tools.reload(); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if !pool.RemoteAuth() || !pool.Snapshot().Daemon.RemoteAuth {
		t.Fatal("expected remote_auth=true to persist after reload_config with remote_auth=false in config.toml")
	}
	logMu.Lock()
	reloadLogs := strings.Join(logs[beforeReload:], "\n")
	logMu.Unlock()
	if !strings.Contains(reloadLogs, "[host.pw-denied]") {
		t.Fatalf("expected reload warning for newly allowlisted passwordless node [host.pw-denied], got:\n%s", reloadLogs)
	}

	// Direct Pool.Apply with remote_auth=false and SetRemoteAuth(false) also keep remote_auth=true.
	nextCfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if nextCfg.Daemon.RemoteAuth {
		t.Fatal("expected fixture config file to have remote_auth=false")
	}
	if _, err := pool.Apply(nextCfg); err != nil {
		t.Fatal(err)
	}
	pool.SetRemoteAuth(false)
	if !pool.RemoteAuth() || !pool.Snapshot().Daemon.RemoteAuth {
		t.Fatal("forced remote_auth must remain true after Pool.Apply and SetRemoteAuth(false)")
	}
}

func TestBastionStaticPasswordUnavailableMessageAndExplicitFlagOnTTY(t *testing.T) {
	stubStdinTerminal(t, true)

	bastionSrv := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ok\n", known: true}
	})
	bastionSrv.server.PublicKeyCallback = nil
	bastionSrv.server.PasswordCallback = func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
		return nil, errors.New("denied")
	}
	bHost, bPort := hostPort(t, bastionSrv.listener.Addr().String())

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	raw := fmt.Sprintf(`[daemon]
port = 8765
remote_auth = false

[hosts]
allowed = ["pw-node"]

[bastion]
host = %q
port = %d
user = "fixture"
auth = "password"
known_hosts = %q

[host.pw-node]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "password"
known_hosts = %q
`, bHost, bPort, filepath.ToSlash(bastionSrv.trust), bHost, bPort, filepath.ToSlash(bastionSrv.trust))
	fixtureFile(t, cfgPath, []byte(raw))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, err := startCLIService(ctx, cliOptions{
		configFile: cfgPath,
		listen:     "127.0.0.1:0",
		timeout:    10 * time.Second,
		lazy:       true,
		remoteAuth: true,
		logf:       func(string) {},
	})
	if err != nil {
		t.Fatalf("startCLIService(-remote-auth) failed: %v", err)
	}
	defer func() {
		cancel()
		<-svc.done
	}()

	if !svc.tools.pool.RemoteAuth() || !svc.tools.pool.ForceRemoteAuth() {
		t.Fatal("expected -remote-auth flag to force remote_auth=true even on TTY")
	}
	if svc.tools.pool.prompt != nil {
		t.Fatal("expected nil prompt when -remote-auth is set")
	}

	reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
	defer reqCancel()
	if _, err := svc.tools.pool.Run(reqCtx, "pw-node", "true", "", time.Second, true); !errors.Is(err, ErrStaticPasswordRequired) {
		t.Fatalf("expected ErrStaticPasswordRequired for pw-node, got %v", err)
	}
	_, _, err = svc.tools.pool.getBastion(reqCtx, defaultBastionName)
	if !errors.Is(err, ErrStaticPasswordRequired) {
		t.Fatalf("expected ErrStaticPasswordRequired for passwordless bastion, got %v", err)
	}
	for _, hint := range []string{"ssh-agent", "[bastion] password", "authenticate_bastion"} {
		if !strings.Contains(err.Error(), hint) {
			t.Fatalf("bastion staticPasswordUnavailable message missing %q: %v", hint, err)
		}
	}
}

func TestHealthzEndpointAndSecurityHeaders(t *testing.T) {
	cfg := &config{
		Nodes: map[string]node{
			"secret-node": {Via: "direct", Address: "10.9.8.7", User: "secret-user", Auth: "password", Password: "super-secret-password"},
		},
	}
	handler := newHandler(cfg, "127.0.0.1:8765", time.Second)

	t.Run("GET ok", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil)
		req.Host = "127.0.0.1:8765"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /healthz status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		wantBody := fmt.Sprintf("{\"status\":\"ok\",\"version\":%q}\n", appVersion)
		if rec.Body.String() != wantBody {
			t.Fatalf("body = %q, want %q", rec.Body.String(), wantBody)
		}
		var payload map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if len(payload) != 2 || payload["status"] != "ok" || payload["version"] != appVersion {
			t.Fatalf("unexpected payload: %#v", payload)
		}
		for _, secret := range []string{"secret-node", "secret-user", "super-secret-password", "10.9.8.7"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("/healthz leaked %q", secret)
			}
		}
	})

	t.Run("HEAD ok empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "http://127.0.0.1:8765/healthz", nil)
		req.Host = "127.0.0.1:8765"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" || rec.Body.Len() != 0 {
			t.Fatalf("HEAD /healthz got status=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	})

	t.Run("POST rejected 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/healthz", nil)
		req.Host = "127.0.0.1:8765"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /healthz status = %d, want 405", rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
			t.Fatalf("Allow header = %q, want GET, HEAD", allow)
		}
	})

	t.Run("bad Host rejected 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil)
		req.Host = "evil.invalid:8765"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bad Host /healthz status = %d, want 403", rec.Code)
		}
	})

	t.Run("bad Origin rejected 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil)
		req.Host = "127.0.0.1:8765"
		req.Header.Set("Origin", "http://evil.invalid")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bad Origin /healthz status = %d, want 403", rec.Code)
		}
	})

	t.Run("same Origin allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil)
		req.Host = "127.0.0.1:8765"
		req.Header.Set("Origin", "http://127.0.0.1:8765")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("same Origin /healthz status = %d, want 200", rec.Code)
		}
	})
}

func TestOpenLogWriterAndVersionString(t *testing.T) {
	wantVersion := fmt.Sprintf("remote-mcp-go %s (%s/%s)", appVersion, runtime.GOOS, runtime.GOARCH)
	if got := versionString(); got != wantVersion {
		t.Fatalf("versionString() = %q, want %q", got, wantVersion)
	}

	logPath := filepath.Join(t.TempDir(), "nested", "logs", "daemon.log")
	var stderr1 bytes.Buffer
	w1, close1, err := openLogWriter(logPath, &stderr1)
	if err != nil {
		t.Fatalf("openLogWriter first open: %v", err)
	}
	if _, err := fmt.Fprintln(w1, "line-one"); err != nil {
		t.Fatal(err)
	}
	if err := close1(); err != nil {
		t.Fatal(err)
	}

	// Second open must append rather than truncate.
	var stderr2 bytes.Buffer
	w2, close2, err := openLogWriter(logPath, &stderr2)
	if err != nil {
		t.Fatalf("openLogWriter second open: %v", err)
	}
	if _, err := fmt.Fprintln(w2, "line-two"); err != nil {
		t.Fatal(err)
	}
	if err := close2(); err != nil {
		t.Fatal(err)
	}

	if stderr1.String() != "line-one\n" || stderr2.String() != "line-two\n" {
		t.Fatalf("stderr outputs unexpected: %q, %q", stderr1.String(), stderr2.String())
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "line-one\nline-two\n" {
		t.Fatalf("log file contents = %q, want appended two lines", string(raw))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("log file mode = %o, want 0600", perm)
		}
	}
}

func TestCLIHeadlessSkipsBackgroundGPUPollByDefaultAndOptInEnablesIt(t *testing.T) {
	stubStdinTerminal(t, false)

	var warmUpCalls atomic.Int32
	var gpuCalls atomic.Int32
	directGPU := startAdminSSH(t, "", func(cmd string) testExecution {
		if strings.Contains(cmd, "nvidia-smi") {
			gpuCalls.Add(1)
			return testExecution{known: true, stdout: "__NV__\n0, 46068\n"}
		}
		warmUpCalls.Add(1)
		return testExecution{known: true}
	})
	dh, dp := hostPort(t, directGPU.listener.Addr().String())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	raw := fmt.Sprintf(`[daemon]
port = 8765
gpu_poll_interval = 1

[hosts]
allowed = ["*"]

[host.gpu-direct]
via = "direct"
address = %q
port = %d
user = "fixture"
auth = "key"
key = %q
known_hosts = %q
`, dh, dp, filepath.ToSlash(directGPU.key), filepath.ToSlash(directGPU.trust))
	fixtureFile(t, cfgPath, []byte(raw))

	// Default CLI mode (gpuPoll=false): WarmUp runs, MaintainGPU does NOT run.
	ctx1, cancel1 := context.WithCancel(context.Background())
	svc1, err := startCLIService(ctx1, cliOptions{
		configFile: cfgPath,
		listen:     "127.0.0.1:0",
		timeout:    10 * time.Second,
		lazy:       false,
		gpuPoll:    false,
		logf:       func(string) {},
	})
	if err != nil {
		t.Fatalf("startCLIService(gpuPoll=false) failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for warmUpCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if warmUpCalls.Load() == 0 {
		cancel1()
		<-svc1.done
		t.Fatal("expected WarmUp to run in non-lazy CLI mode")
	}
	time.Sleep(350 * time.Millisecond)
	cancel1()
	<-svc1.done
	if got := gpuCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GPU polls in CLI mode with gpuPoll=false, got %d", got)
	}

	// Explicit opt-in (-gpu-poll): MaintainGPU runs after WarmUp.
	ctx2, cancel2 := context.WithCancel(context.Background())
	svc2, err := startCLIService(ctx2, cliOptions{
		configFile: cfgPath,
		listen:     "127.0.0.1:0",
		timeout:    10 * time.Second,
		lazy:       false,
		gpuPoll:    true,
		logf:       func(string) {},
	})
	if err != nil {
		t.Fatalf("startCLIService(gpuPoll=true) failed: %v", err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for gpuCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel2()
	<-svc2.done
	if got := gpuCalls.Load(); got < 1 {
		t.Fatalf("expected GPU poll to run when gpuPoll=true, got %d", got)
	}
}
