package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func findPOSIXShell(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("sh"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		if gitPath, err := exec.LookPath("git"); err == nil {
			gitRoot := filepath.Dir(filepath.Dir(gitPath))
			for _, rel := range []string{filepath.Join("bin", "sh.exe"), filepath.Join("usr", "bin", "sh.exe")} {
				cand := filepath.Join(gitRoot, rel)
				if _, err := os.Stat(cand); err == nil {
					return cand
				}
			}
		}
		for _, cand := range []string{
			`C:\Program Files\Git\bin\sh.exe`,
			`C:\Program Files\Git\usr\bin\sh.exe`,
		} {
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
	}
	t.Skip("POSIX sh not available on this host")
	return ""
}

func runShellScript(shPath, script, stdin string, env []string) (stdout, stderr string, code int) {
	cmd := exec.Command(shPath, "-c", script)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return outBuf.String(), errBuf.String(), exitErr.ExitCode()
		}
		return outBuf.String(), errBuf.String() + err.Error(), 1
	}
	return outBuf.String(), errBuf.String(), 0
}

// extractHopInnerCommand extracts the final shell-quoted command argument from
// hopCommand's `ssh ... -- '<host>' '<cmd>'` line.
func extractHopInnerCommand(wrapped string) (string, error) {
	idx := strings.Index(wrapped, " -- ")
	if idx < 0 {
		return "", fmt.Errorf("unexpected hop command without --: %s", wrapped)
	}
	rest := wrapped[idx+4:]
	// Skip the shell-quoted host token.
	_, afterHost, err := unquoteSingleShellToken(rest)
	if err != nil {
		return "", err
	}
	cmd, _, err := unquoteSingleShellToken(strings.TrimLeft(afterHost, " "))
	return cmd, err
}

func unquoteSingleShellToken(s string) (token, rest string, err error) {
	if len(s) == 0 || s[0] != '\'' {
		return "", "", fmt.Errorf("expected single-quoted token, got %q", s)
	}
	var b strings.Builder
	i := 1
	for i < len(s) {
		if s[i] == '\'' {
			if strings.HasPrefix(s[i:], `'"'"'`) {
				b.WriteByte('\'')
				i += 5
				continue
			}
			if strings.HasPrefix(s[i:], `'\''`) {
				b.WriteByte('\'')
				i += 4
				continue
			}
			return b.String(), s[i+1:], nil
		}
		b.WriteByte(s[i])
		i++
	}
	return "", "", fmt.Errorf("unterminated single-quoted token in %q", s)
}

func TestWriteHopRawShellScriptRemoteLockAndCAS(t *testing.T) {
	shPath := findPOSIXShell(t)
	dir := t.TempDir()
	shDir := filepath.ToSlash(dir)
	targetPath := filepath.Join(dir, "target.txt")

	mode := 0o644
	// Race two concurrent invocations of the ACTUAL production buildHopWriteCommand
	// script against the exact same target file with the exact same expectedSHA256.
	// The remote lock wrapping CAS + mv must ensure exactly one succeeds (exit 0)
	// and the other sees CAS conflict (exit 42), leaving zero temp/lock artifacts.
	for iter := 0; iter < 5; iter++ {
		initial := fmt.Sprintf("iter-%d-initial\n", iter)
		if err := os.WriteFile(targetPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(initial))
		expectedHash := hex.EncodeToString(sum[:])

		script := buildHopWriteCommand(shDir, "target.txt", &mode, expectedHash)
		payloadA := fmt.Sprintf("iter-%d-writer-A\n", iter)
		payloadB := fmt.Sprintf("iter-%d-writer-B\n", iter)

		start := make(chan struct{})
		codes := make([]int, 2)
		stderrs := make([]string, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, stderrs[0], codes[0] = runShellScript(shPath, script, base64.StdEncoding.EncodeToString([]byte(payloadA)), nil)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, stderrs[1], codes[1] = runShellScript(shPath, script, base64.StdEncoding.EncodeToString([]byte(payloadB)), nil)
		}()
		close(start)
		wg.Wait()

		okCount, conflictCount := 0, 0
		for i, c := range codes {
			switch c {
			case 0:
				okCount++
			case 42:
				conflictCount++
			default:
				t.Fatalf("iter %d writer %d unexpected exit %d: %s", iter, i, c, stderrs[i])
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("iter %d expected 1 success (0) and 1 CAS conflict (42), got codes=%v stderrs=%q", iter, codes, stderrs)
		}

		gotBytes, err := os.ReadFile(targetPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(gotBytes)
		want := payloadA
		if codes[1] == 0 {
			want = payloadB
		}
		if got != want {
			t.Fatalf("iter %d target content mismatch: got %q, want %q (codes=%v)", iter, got, want, codes)
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mcp-") {
				t.Fatalf("iter %d left behind temp/lock entry %q", iter, e.Name())
			}
		}
	}

	// Verify write_file path (mode == nil, expectedSHA256 == "") also commits cleanly
	// under the same remote lock and leaves no temp/lock artifacts.
	writeScript := buildHopWriteCommand(shDir, "target.txt", nil, "")
	_, stderr, code := runShellScript(shPath, writeScript, base64.StdEncoding.EncodeToString([]byte("overwrite-via-write-file\n")), nil)
	if code != 0 {
		t.Fatalf("write_file hop script failed with code %d: %s", code, stderr)
	}
	gotWrite, err := os.ReadFile(targetPath)
	if err != nil || string(gotWrite) != "overwrite-via-write-file\n" {
		t.Fatalf("write_file content mismatch: got=%q err=%v", string(gotWrite), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".mcp-") {
			t.Fatalf("write_file left behind temp/lock entry %q", e.Name())
		}
	}
}

func TestConcurrentEditFileHopDNSvsIPRealShellScriptPreservesBothEdits(t *testing.T) {
	shPath := findPOSIXShell(t)
	workDir := t.TempDir()
	shWorkDir := filepath.ToSlash(workDir)
	targetFile := filepath.Join(workDir, "shared.txt")
	if err := os.WriteFile(targetFile, []byte("lineA=oldA\nlineB=oldB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	listener := loopbackListener(t)
	hostKey := newSigner(t)
	clientKeyPath := writePrivateKey(t)
	rawKey, err := os.ReadFile(clientKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ssh.ParsePrivateKey(rawKey)
	if err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(t.TempDir(), "known_hosts")
	fixtureFile(t, trust, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, hostKey.PublicKey())+"\n"))

	// Synchronize both concurrent writers so BOTH finish readHopRaw before either
	// runs writeHopRaw, guaranteeing a genuine race on the real shell lock + CAS.
	var readsArrived atomic.Int32
	bothRead := make(chan struct{})
	var bothReadOnce sync.Once
	var realCASConflicts atomic.Int32

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && bytes.Equal(k.Marshal(), clientKey.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostKey)

	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sConn, channels, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range channels {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(pending ssh.NewChannel) {
						channel, creqs, err := pending.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var payload struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
								_ = req.Reply(false, nil)
								return
							}
							_ = req.Reply(true, nil)

							innerCmd, err := extractHopInnerCommand(payload.Command)
							if err != nil {
								_, _ = io.WriteString(channel.Stderr(), err.Error())
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
								return
							}

							isRead := strings.Contains(innerCmd, "base64 --") && !strings.Contains(innerCmd, "mktemp")
							isWrite := strings.Contains(innerCmd, "mktemp")

							var stdinBytes []byte
							if isWrite {
								stdinBytes, _ = io.ReadAll(channel)
							}
							stdout, stderr, code := runShellScript(shPath, innerCmd, string(stdinBytes), nil)
							if isRead {
								if readsArrived.Add(1) == 2 {
									bothReadOnce.Do(func() { close(bothRead) })
								}
								select {
								case <-bothRead:
								case <-time.After(3 * time.Second):
								}
							}
							if isWrite && code == 42 {
								realCASConflicts.Add(1)
							}
							_, _ = io.WriteString(channel, stdout)
							_, _ = io.WriteString(channel.Stderr(), stderr)
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
							return
						}
					}(ch)
				}
			}(raw)
		}
	}()

	host, port, _ := net.SplitHostPort(listener.Addr().String())
	cfgPath := filepath.Join(t.TempDir(), "hop-dns-ip.toml")
	cfgText := fmt.Sprintf(`[hosts]
allowed = ["*"]
[bastion]
host = %q
port = %s
user = "fixture"
key = %q
known_hosts = %q
[host.hop-dns]
via = "hop"
node = "worker1.internal"
default_cwd = %q
access = "full"
[host.hop-ip]
via = "hop"
node = "10.0.0.42"
default_cwd = %q
access = "full"
`, host, port, filepath.ToSlash(clientKeyPath), filepath.ToSlash(trust), shWorkDir, shWorkDir)
	fixtureFile(t, cfgPath, []byte(cfgText))
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := startHTTP(t, cfg, 10*time.Second)

	var wg sync.WaitGroup
	errs := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop-dns", "path": "shared.txt", "old_str": "lineA=oldA", "new_str": "lineA=newA",
		})
		if bad {
			errs[0] = val
		}
	}()
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop-ip", "path": "shared.txt", "old_str": "lineB=oldB", "new_str": "lineB=newB",
		})
		if bad {
			errs[1] = val
		}
	}()
	wg.Wait()

	if errs[0] != "" || errs[1] != "" {
		t.Fatalf("concurrent hop DNS vs IP edit_file failed: %q / %q", errs[0], errs[1])
	}
	if realCASConflicts.Load() < 1 {
		t.Fatalf("expected at least 1 real shell CAS conflict (exit 42), got %d", realCASConflicts.Load())
	}
	got, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "lineA=newA\nlineB=newB\n"
	if string(got) != want {
		t.Fatalf("lost concurrent edit across DNS vs IP aliases:\ngot:  %q\nwant: %q", string(got), want)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".mcp-") {
			t.Fatalf("left behind temp/lock entry %q", e.Name())
		}
	}
}
