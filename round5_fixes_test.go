package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh/knownhosts"
)

// toPOSIXShellPath converts a host path to a POSIX path understood by MSYS2/Git
// Bash sh on Windows (e.g. C:\foo\bar -> /c/foo/bar) while leaving Unix paths intact.
func toPOSIXShellPath(p string) string {
	slash := filepath.ToSlash(p)
	if len(slash) >= 2 && slash[1] == ':' {
		drive := strings.ToLower(slash[:1])
		return "/" + drive + slash[2:]
	}
	return slash
}

func makeStubScript(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// buildMinimalNoSHA256BinDir creates a directory containing thin sh wrappers for
// all utilities needed by hop/bastion write scripts EXCEPT sha256sum, shasum, and openssl.
func buildMinimalNoSHA256BinDir(t *testing.T, shPath string) string {
	t.Helper()
	binDir := t.TempDir()
	tools := []string{
		"dirname", "basename", "mktemp", "rm", "base64", "chmod", "mv",
		"stat", "mkdir", "rmdir", "tr", "cat", "date", "find", "grep",
		"sleep", "cut", "cksum", "awk", "touch", "tail", "readlink",
	}
	resolveCmd := `for c in ` + strings.Join(tools, " ") + `; do p=$(command -v "$c" 2>/dev/null || true); if [ -n "$p" ]; then printf '%s=%s\n' "$c" "$p"; fi; done`
	stdout, stderr, code := runShellScript(shPath, resolveCmd, "", nil)
	if code != 0 {
		t.Fatalf("failed to resolve coreutils for minimal PATH test (code=%d): %s", code, stderr)
	}
	for _, line := range strings.Split(stdout, "\n") {
		name, target, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" || target == "" {
			continue
		}
		makeStubScript(t, binDir, name, `exec `+shellQuote(target)+` "$@"`)
	}
	return binDir
}

func TestSHA256CASFailClosedHopAndBastion(t *testing.T) {
	shPath := findPOSIXShell(t)
	noSHA256Dir := buildMinimalNoSHA256BinDir(t, shPath)

	initialHop := "original-hop-content\n"
	initialHopSum := sha256.Sum256([]byte(initialHop))
	initialHopHex := hex.EncodeToString(initialHopSum[:])
	wrongHex := strings.Repeat("0", 64)

	initialKH := "host-a ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyDataForCASCheck\n"
	initialKHSum := sha256.Sum256([]byte(initialKH))
	initialKHHex := hex.EncodeToString(initialKHSum[:])

	runHopCase := func(t *testing.T, pathPrefix, expectedHex string, wantCode int) {
		t.Helper()
		dir := t.TempDir()
		shDir := toPOSIXShellPath(dir)
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte(initialHop), 0o644); err != nil {
			t.Fatal(err)
		}
		mode := 0o644
		script := pathPrefix + buildHopWriteCommand(shDir, "target.txt", &mode, expectedHex)
		stdin := base64.StdEncoding.EncodeToString([]byte("OVERWRITTEN-HOP\n"))
		_, stderr, code := runShellScript(shPath, script, stdin, nil)
		if code != wantCode {
			t.Fatalf("expected exit %d, got code=%d stderr=%q", wantCode, code, stderr)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if wantCode == 0 {
			if string(got) != "OVERWRITTEN-HOP\n" {
				t.Fatalf("expected overwrite on success, got %q", string(got))
			}
		} else if string(got) != initialHop {
			t.Fatalf("target file was overwritten despite CAS failure: got %q", string(got))
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mcp-") {
				t.Fatalf("left behind temp/lock artifact %q", e.Name())
			}
		}
	}

	runBastionCase := func(t *testing.T, pathPrefix, expectedHex string, wantCode int) {
		t.Helper()
		fakeHome := t.TempDir()
		sshDir := filepath.Join(fakeHome, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		khPath := filepath.Join(sshDir, "known_hosts")
		if err := os.WriteFile(khPath, []byte(initialKH), 0o600); err != nil {
			t.Fatal(err)
		}
		env := []string{"HOME=" + toPOSIXShellPath(fakeHome)}
		script := pathPrefix + buildBastionReplaceKnownHostScript(expectedHex)
		_, stderr, code := runShellScript(shPath, script, "OVERWRITTEN-KH\n", env)
		if code != wantCode {
			t.Fatalf("expected exit %d, got code=%d stderr=%q", wantCode, code, stderr)
		}
		got, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatal(err)
		}
		if wantCode == 0 {
			if string(got) != "OVERWRITTEN-KH\n" {
				t.Fatalf("expected overwrite on success, got %q", string(got))
			}
		} else if string(got) != initialKH {
			t.Fatalf("known_hosts was overwritten despite CAS failure: got %q", string(got))
		}
		entries, err := os.ReadDir(sshDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "known_hosts" {
				t.Fatalf("left behind temp/lock artifact %q", e.Name())
			}
		}
	}

	t.Run("stub-sha256sum-exits-1-empty-stdout", func(t *testing.T) {
		stubDir := t.TempDir()
		makeStubScript(t, stubDir, "sha256sum", `exit 1`)
		prefix := `PATH=` + shellQuote(toPOSIXShellPath(stubDir)) + `:"$PATH"; export PATH; `
		runHopCase(t, prefix, initialHopHex, 1)
		runBastionCase(t, prefix, initialKHHex, 1)
	})

	t.Run("stub-sha256sum-exits-1-nonempty-stdout", func(t *testing.T) {
		stubDir := t.TempDir()
		makeStubScript(t, stubDir, "sha256sum", `echo "sha256sum: I/O error"; exit 1`)
		prefix := `PATH=` + shellQuote(toPOSIXShellPath(stubDir)) + `:"$PATH"; export PATH; `
		runHopCase(t, prefix, initialHopHex, 1)
		runBastionCase(t, prefix, initialKHHex, 1)
	})

	t.Run("stub-sha256sum-invalid-or-short-digest", func(t *testing.T) {
		stubDir := t.TempDir()
		makeStubScript(t, stubDir, "sha256sum", `echo "not-a-valid-hex  target"`)
		prefix := `PATH=` + shellQuote(toPOSIXShellPath(stubDir)) + `:"$PATH"; export PATH; `
		runHopCase(t, prefix, initialHopHex, 1)
		runBastionCase(t, prefix, initialKHHex, 1)
	})

	t.Run("stub-sha256sum-64-non-hex-chars", func(t *testing.T) {
		stubDir := t.TempDir()
		makeStubScript(t, stubDir, "sha256sum", `echo "`+strings.Repeat("z", 64)+`  target"`)
		prefix := `PATH=` + shellQuote(toPOSIXShellPath(stubDir)) + `:"$PATH"; export PATH; `
		runHopCase(t, prefix, initialHopHex, 1)
		runBastionCase(t, prefix, initialKHHex, 1)
	})

	t.Run("no-sha256-tool-on-PATH", func(t *testing.T) {
		prefix := `PATH=` + shellQuote(toPOSIXShellPath(noSHA256Dir)) + `; export PATH; `
		runHopCase(t, prefix, initialHopHex, 1)
		runBastionCase(t, prefix, initialKHHex, 1)
	})

	t.Run("valid-mismatched-digest-exits-42", func(t *testing.T) {
		runHopCase(t, "", wrongHex, 42)
		runBastionCase(t, "", wrongHex, 42)
	})

	t.Run("uppercase-matching-digest-succeeds", func(t *testing.T) {
		stubHopDir := t.TempDir()
		makeStubScript(t, stubHopDir, "sha256sum", `printf '\\%s  target.txt\n' `+strings.ToUpper(initialHopHex))
		runHopCase(t, `PATH=`+shellQuote(toPOSIXShellPath(stubHopDir))+`:"$PATH"; export PATH; `, initialHopHex, 0)

		stubKHDir := t.TempDir()
		makeStubScript(t, stubKHDir, "sha256sum", `printf '%s  known_hosts\n' `+strings.ToUpper(initialKHHex))
		runBastionCase(t, `PATH=`+shellQuote(toPOSIXShellPath(stubKHDir))+`:"$PATH"; export PATH; `, initialKHHex, 0)
	})
}

func TestStaleMkdirLockdirRecovery(t *testing.T) {
	shPath := findPOSIXShell(t)
	staleTime := time.Now().Add(-3 * time.Minute)

	t.Run("hop-write-reclaims-stale-lockdir", func(t *testing.T) {
		dir := t.TempDir()
		shDir := toPOSIXShellPath(dir)
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		nameSum := sha256.Sum256([]byte("target.txt"))
		staleLockDir := filepath.Join(dir, ".mcp-lock-"+hex.EncodeToString(nameSum[:])+".d")
		if err := os.Mkdir(staleLockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		mode := 0o644
		beforeSum := sha256.Sum256([]byte("before\n"))
		script := buildHopWriteCommand(shDir, "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
		_, stderr, code := runShellScript(shPath, script, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
		if code != 0 {
			t.Fatalf("expected hop write to reclaim stale lockdir, got code=%d stderr=%q", code, stderr)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "after\n" {
			t.Fatalf("unexpected target content after stale lock recovery: got=%q err=%v", string(got), err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mcp-") {
				t.Fatalf("left behind stale/lock artifact %q", e.Name())
			}
		}
	})

	t.Run("bastion-known-hosts-reclaims-stale-lockdir", func(t *testing.T) {
		fakeHome := t.TempDir()
		sshDir := filepath.Join(fakeHome, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staleLockDir := filepath.Join(sshDir, ".known_hosts.remote-mcp.lock.d")
		if err := os.Mkdir(staleLockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}
		env := []string{"HOME=" + toPOSIXShellPath(fakeHome)}
		script := buildBastionReplaceKnownHostScript(bastionKnownHostsMissingSentinel)
		_, stderr, code := runShellScript(shPath, script, "host-new ssh-ed25519 AAAA\n", env)
		if code != 0 {
			t.Fatalf("expected bastion known_hosts write to reclaim stale lockdir, got code=%d stderr=%q", code, stderr)
		}
		got, err := os.ReadFile(filepath.Join(sshDir, "known_hosts"))
		if err != nil || string(got) != "host-new ssh-ed25519 AAAA\n" {
			t.Fatalf("unexpected known_hosts content: got=%q err=%v", string(got), err)
		}
		entries, err := os.ReadDir(sshDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != "known_hosts" {
				t.Fatalf("left behind artifact in .ssh: %q", e.Name())
			}
		}
	})
}

func TestConcurrentSFTPEditAndWriteAcrossLocalhostAnd127001(t *testing.T) {
	address, key, trusted := startConcurrentSFTPServer(t, map[string]string{
		"shared.txt": "line1=init\nline2=init\n",
	}, 60*time.Millisecond)
	_, portStr, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}

	// Build a known_hosts file trusting the SAME server key under both 127.0.0.1 and localhost.
	origKH, err := os.ReadFile(trusted)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Fields(strings.TrimSpace(string(origKH)))
	if len(parts) < 3 {
		t.Fatalf("unexpected known_hosts line: %q", string(origKH))
	}
	localhostEntry := knownhosts.Normalize("localhost:"+portStr) + " " + parts[1] + " " + parts[2] + "\n"
	combinedKH := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(combinedKH, append(origKH, []byte(localhostEntry)...), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config{
		Nodes: map[string]node{
			"aliasA": {
				Via: "direct", Access: "full", Address: "localhost", Port: uint16(port),
				User: "fixture", Auth: "key", Key: key, KnownHosts: combinedKH, DefaultCWD: "/workspace",
			},
			"aliasB": {
				Via: "direct", Access: "full", Address: "127.0.0.1", Port: uint16(port),
				User: "fixture", Auth: "key", Key: key, KnownHosts: combinedKH, DefaultCWD: "/workspace",
			},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	srv := startHTTP(t, cfg, 10*time.Second)

	// Verify both aliases resolve to the exact same SFTP host lock identity (SSH server host key FP).
	pool := newPool(cfg, nil)
	t.Cleanup(func() { pool.Reset() })
	var idA, idB string
	ctx := context.Background()
	if err := pool.WithSFTP(ctx, "aliasA", false, func(sftpCtx context.Context, _ *sftp.Client, _ node) error {
		idA = sftpHostLockID(sftpCtx, "fallback-a")
		return nil
	}); err != nil {
		t.Fatalf("WithSFTP aliasA failed: %v", err)
	}
	if err := pool.WithSFTP(ctx, "aliasB", false, func(sftpCtx context.Context, _ *sftp.Client, _ node) error {
		idB = sftpHostLockID(sftpCtx, "fallback-b")
		return nil
	}); err != nil {
		t.Fatalf("WithSFTP aliasB failed: %v", err)
	}
	if !strings.HasPrefix(idA, "sshkey\x00SHA256:") || idA != idB {
		t.Fatalf("expected matching sshkey hostLockIdentity for localhost vs 127.0.0.1, got idA=%q idB=%q", idA, idB)
	}

	// Run 5 consecutive iterations of concurrent edit_file on different lines via aliasA (localhost) and aliasB (127.0.0.1).
	for iter := 0; iter < 5; iter++ {
		initial := fmt.Sprintf("line1=oldA-%d\nline2=oldB-%d\nline3=keep\n", iter, iter)
		if val, bad := callTool(t, srv, "write_file", map[string]any{
			"host": "aliasA", "path": "shared.txt", "content": initial,
		}); bad {
			t.Fatalf("iter %d seed write_file failed: %s", iter, val)
		}

		start := make(chan struct{})
		errs := make([]string, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			val, bad := callTool(t, srv, "edit_file", map[string]any{
				"host":    "aliasA",
				"path":    "shared.txt",
				"old_str": fmt.Sprintf("line1=oldA-%d", iter),
				"new_str": fmt.Sprintf("line1=newA-%d", iter),
			})
			if bad {
				errs[0] = val
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			val, bad := callTool(t, srv, "edit_file", map[string]any{
				"host":    "aliasB",
				"path":    "/workspace/shared.txt",
				"old_str": fmt.Sprintf("line2=oldB-%d", iter),
				"new_str": fmt.Sprintf("line2=newB-%d", iter),
			})
			if bad {
				errs[1] = val
			}
		}()
		close(start)
		wg.Wait()
		if errs[0] != "" || errs[1] != "" {
			t.Fatalf("iter %d concurrent localhost/127.0.0.1 SFTP edits failed: %q / %q", iter, errs[0], errs[1])
		}

		got, bad := callTool(t, srv, "read_file", map[string]any{"host": "aliasB", "path": "shared.txt"})
		if bad {
			t.Fatalf("iter %d read_file failed: %s", iter, got)
		}
		want := fmt.Sprintf("     1\tline1=newA-%d\n     2\tline2=newB-%d\n     3\tline3=keep\n", iter, iter)
		if got != want {
			t.Fatalf("iter %d lost concurrent edit across localhost/127.0.0.1:\ngot:\n%s\nwant:\n%s", iter, got, want)
		}
	}

	// Verify concurrent write_file (aliasA) + edit_file (aliasB) serialize cleanly on the same lock key.
	if val, bad := callTool(t, srv, "write_file", map[string]any{
		"host": "aliasA", "path": "shared.txt", "content": "marker=base\n",
	}); bad {
		t.Fatalf("seed write_file failed: %s", val)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var writeBad, editBad bool
	go func() {
		defer wg.Done()
		<-start
		_, writeBad = callTool(t, srv, "write_file", map[string]any{
			"host": "aliasA", "path": "shared.txt", "content": "marker=base\nfrom=write\n",
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, editBad = callTool(t, srv, "edit_file", map[string]any{
			"host": "aliasB", "path": "shared.txt", "old_str": "marker=base", "new_str": "marker=edited",
		})
	}()
	close(start)
	wg.Wait()
	if writeBad || editBad {
		t.Fatalf("concurrent write_file + edit_file failed: writeBad=%v editBad=%v", writeBad, editBad)
	}
	got, bad := callTool(t, srv, "read_file", map[string]any{"host": "aliasA", "path": "shared.txt"})
	if bad {
		t.Fatalf("read_file after write+edit failed: %s", got)
	}
	validA := "     1\tmarker=base\n     2\tfrom=write\n"
	validB := "     1\tmarker=edited\n     2\tfrom=write\n"
	if got != validA && got != validB {
		t.Fatalf("unexpected interleaved content after concurrent write_file + edit_file:\n%s", got)
	}
}
