package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// buildMinimalBinDir creates a directory containing thin sh wrappers for
// the requested utilities so tests can control PATH deterministically.
func buildMinimalBinDir(t *testing.T, shPath string, tools []string) string {
	t.Helper()
	binDir := t.TempDir()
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

// buildMinimalNoSHA256BinDir creates a directory containing thin sh wrappers for
// all utilities needed by hop/bastion write scripts EXCEPT sha256sum, shasum, and openssl.
func buildMinimalNoSHA256BinDir(t *testing.T, shPath string) string {
	t.Helper()
	return buildMinimalBinDir(t, shPath, []string{
		"dirname", "basename", "mktemp", "rm", "base64", "chmod", "mv",
		"stat", "mkdir", "rmdir", "tr", "cat", "date", "find", "grep",
		"sleep", "cut", "cksum", "awk", "touch", "tail", "readlink", "ps",
	})
}

// buildNoFlockPathPrefix returns a POSIX sh PATH assignment prefix that
// guarantees `command -v flock` fails (forcing the mkdir fallback path even on
// Linux hosts with flock installed), using symlinks when possible to avoid
// per-invocation shell wrapper overhead.
func buildNoFlockPathPrefix(t *testing.T, shPath string) string {
	t.Helper()
	if _, _, code := runShellScript(shPath, `command -v flock >/dev/null 2>&1`, "", nil); code != 0 {
		return ""
	}
	tools := []string{
		"dirname", "basename", "mktemp", "rm", "base64", "chmod", "mv",
		"stat", "mkdir", "rmdir", "tr", "cat", "date", "find", "grep",
		"sleep", "cut", "cksum", "awk", "touch", "tail", "readlink", "ps",
		"sha256sum", "shasum", "openssl",
	}
	binDir := t.TempDir()
	resolveCmd := `for c in ` + strings.Join(tools, " ") + `; do p=$(command -v "$c" 2>/dev/null || true); if [ -n "$p" ]; then printf '%s=%s\n' "$c" "$p"; fi; done`
	stdout, stderr, code := runShellScript(shPath, resolveCmd, "", nil)
	if code != 0 {
		t.Fatalf("failed to resolve coreutils for no-flock PATH test (code=%d): %s", code, stderr)
	}
	for _, line := range strings.Split(stdout, "\n") {
		name, target, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" || target == "" {
			continue
		}
		if err := os.Symlink(target, filepath.Join(binDir, name)); err != nil {
			makeStubScript(t, binDir, name, `exec `+shellQuote(target)+` "$@"`)
		}
	}
	prefix := `PATH=` + shellQuote(toPOSIXShellPath(binDir)) + `; export PATH; `
	if _, _, checkCode := runShellScript(shPath, prefix+`command -v flock >/dev/null 2>&1`, "", nil); checkCode == 0 {
		t.Fatal("expected no-flock PATH prefix to hide flock")
	}
	return prefix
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
		env := []string{"HOME=" + filepath.ToSlash(fakeHome)}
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
	noFlockPrefix := buildNoFlockPathPrefix(t, shPath)
	staleTime := time.Now().Add(-5 * time.Minute)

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
		// Include a dead/non-existent PID file to prove dead owner PIDs are cleaned up.
		if err := os.WriteFile(filepath.Join(staleLockDir, "pid"), []byte("999999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		mode := 0o644
		beforeSum := sha256.Sum256([]byte("before\n"))
		script := noFlockPrefix + buildHopWriteCommand(shDir, "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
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
		env := []string{"HOME=" + filepath.ToSlash(fakeHome)}
		script := noFlockPrefix + buildBastionReplaceKnownHostScript(bastionKnownHostsMissingSentinel)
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

	t.Run("stale-mtime-lockdir-with-live-pid-is-not-stolen", func(t *testing.T) {
		dir := t.TempDir()
		shDir := toPOSIXShellPath(dir)
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		nameSum := sha256.Sum256([]byte("target.txt"))
		staleLockDir := filepath.Join(dir, ".mcp-lock-"+hex.EncodeToString(nameSum[:])+".d")
		shLockDir := toPOSIXShellPath(staleLockDir)
		if err := os.Mkdir(staleLockDir, 0o700); err != nil {
			t.Fatal(err)
		}

		mode := 0o644
		beforeSum := sha256.Sum256([]byte("before\n"))
		writeCmd := buildHopWriteCommand(shDir, "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
		staleTouchStamp := staleTime.Format("200601021504.05")
		wrapper := fmt.Sprintf(`
%s
__holder_pid="$$"
printf '%%s\n' "$__holder_pid" > %s/pid
touch -t %s -- %s
(
  sleep() { :; }
  %s
)
`, noFlockPrefix, shellQuote(shLockDir), staleTouchStamp, shellQuote(shLockDir), writeCmd)

		_, stderr, code := runShellScript(shPath, wrapper, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
		if code == 0 {
			t.Fatalf("expected hop write to refuse stealing stale-mtime lock held by live PID, got code=0 stderr=%q", stderr)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "before\n" {
			t.Fatalf("expected target file to remain untouched when live PID holds lock: got=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(staleLockDir); err != nil {
			t.Fatalf("expected live writer lockdir to remain intact, stat err=%v", err)
		}
	})

	t.Run("stale-mtime-lockdir-with-eperm-pid-is-not-stolen", func(t *testing.T) {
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
		// Non-existent PID ensures /proc/$pid does not exist; stub ps to fail
		// (simulating hidepid/restricted ps) and stub kill to return EPERM.
		if err := os.WriteFile(filepath.Join(staleLockDir, "pid"), []byte("999999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		mode := 0o644
		beforeSum := sha256.Sum256([]byte("before\n"))
		writeCmd := buildHopWriteCommand(shDir, "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
		epermWrapper := fmt.Sprintf(`
%s
ps() { return 1; }
kill() {
  echo "kill: ($2) - Operation not permitted" >&2
  return 1
}
sleep() { :; }
%s
`, noFlockPrefix, writeCmd)

		_, stderr, code := runShellScript(shPath, epermWrapper, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
		if code == 0 {
			t.Fatalf("expected hop write to treat EPERM from kill -0 as ALIVE and refuse stealing lock, got code=0 stderr=%q", stderr)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "before\n" {
			t.Fatalf("expected target file untouched when kill -0 returns EPERM: got=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(staleLockDir); err != nil {
			t.Fatalf("expected lockdir held by another user (EPERM) to remain intact, stat err=%v", err)
		}

		// Control check: when kill -0 instead reports ESRCH ("No such process")
		// with no /proc/$pid and failing ps, the stale lockdir IS reclaimed.
		esrchWrapper := fmt.Sprintf(`
%s
ps() { return 1; }
kill() {
  echo "kill: ($2) - No such process" >&2
  return 1
}
sleep() { :; }
%s
`, noFlockPrefix, writeCmd)
		_, stderr, code = runShellScript(shPath, esrchWrapper, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
		if code != 0 {
			t.Fatalf("expected ESRCH control check to reclaim stale lockdir, got code=%d stderr=%q", code, stderr)
		}
		got, err = os.ReadFile(target)
		if err != nil || string(got) != "after\n" {
			t.Fatalf("expected target file updated after ESRCH stale reclaim: got=%q err=%v", string(got), err)
		}
	})

	findBashForShim := func(t *testing.T) string {
		t.Helper()
		if p, err := exec.LookPath("bash"); err == nil {
			return p
		}
		if runtime.GOOS == "windows" {
			cand := filepath.Join(filepath.Dir(shPath), "bash.exe")
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
			for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`} {
				if _, err := os.Stat(p); err == nil {
					return p
				}
			}
		}
		return ""
	}

	t.Run("stale-mtime-lockdir-non-traversable-and-unreadable-pid-are-not-stolen", func(t *testing.T) {
		mode := 0o644
		beforeSum := sha256.Sum256([]byte("before\n"))

		// Verify the generated lock script is valid pure POSIX sh syntax under generic sh.
		syntaxCheckCmd := buildHopWriteCommand(toPOSIXShellPath(t.TempDir()), "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
		cmd := exec.Command(shPath, "-n", "-c", syntaxCheckCmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generated hop write command failed POSIX sh -n syntax check (%s): %v\n%s", shPath, err, string(out))
		}

		// Probe whether real POSIX chmod 0000 blocks owner access on this host
		// (true for non-root Unix; false on Windows NTFS or root).
		probeDir := t.TempDir()
		probeSub := filepath.Join(probeDir, "locked")
		if err := os.Mkdir(probeSub, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(probeSub, 0o000)
		_, _, permCode := runShellScript(shPath, fmt.Sprintf(`[ -x %s ]`, shellQuote(toPOSIXShellPath(probeSub))), "", nil)
		_ = os.Chmod(probeSub, 0o700)
		realChmodEnforced := permCode != 0

		runLockProtectionCase := func(t *testing.T, name string, chmodTarget func(lockDir, pidPath string), bashShim string) {
			t.Helper()
			t.Run(name, func(t *testing.T) {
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
				pidPath := filepath.Join(staleLockDir, "pid")
				if err := os.WriteFile(pidPath, []byte("999999\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = os.Chmod(staleLockDir, 0o700)
					_ = os.Chmod(pidPath, 0o600)
				})

				writeCmd := buildHopWriteCommand(shDir, "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
				var stderr string
				var code int
				if realChmodEnforced {
					chmodTarget(staleLockDir, pidPath)
					script := fmt.Sprintf("%s\nsleep() { :; }\n%s\n", noFlockPrefix, writeCmd)
					_, stderr, code = runShellScript(shPath, script, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
					_ = os.Chmod(staleLockDir, 0o700)
					_ = os.Chmod(pidPath, 0o600)
				} else {
					bashPath := findBashForShim(t)
					if bashPath == "" {
						t.Skip("host does not enforce chmod 0000 and bash is unavailable for shim")
					}
					script := fmt.Sprintf("%s\n%s\nsleep() { :; }\n%s\n", noFlockPrefix, bashShim, writeCmd)
					_, stderr, code = runShellScript(bashPath, script, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
				}

				if code == 0 || strings.TrimSpace(stderr) != "" {
					t.Fatalf("expected hop write to cleanly refuse stealing protected lockdir (code!=0, empty stderr), got code=%d stderr=%q", code, stderr)
				}
				got, err := os.ReadFile(target)
				if err != nil || string(got) != "before\n" {
					t.Fatalf("expected target file untouched when lockdir/pid is inaccessible: got=%q err=%v", string(got), err)
				}
				if _, err := os.Stat(staleLockDir); err != nil {
					t.Fatalf("expected protected lockdir to remain intact, stat err=%v", err)
				}

				// Control check: once readable/traversable, the exact same lockdir (dead PID 999999) IS reclaimed.
				readableWrapper := fmt.Sprintf("%s\nsleep() { :; }\n%s\n", noFlockPrefix, writeCmd)
				_, stderr, code = runShellScript(shPath, readableWrapper, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
				if code != 0 {
					t.Fatalf("expected accessible dead-PID control check to reclaim stale lockdir, got code=%d stderr=%q", code, stderr)
				}
				got, err = os.ReadFile(target)
				if err != nil || string(got) != "after\n" {
					t.Fatalf("expected target file updated after accessible dead-PID control check: got=%q err=%v", string(got), err)
				}
			})
		}

		// Case 1: Lockdir itself is non-traversable (chmod 0000 / another user's 0700),
		// so [ -r/-w/-x "$1" ] AND [ -e "$1/pid" ] all fail.
		runLockProtectionCase(
			t,
			"non-traversable-lockdir",
			func(lockDir, _ string) {
				if err := os.Chmod(lockDir, 0o000); err != nil {
					t.Fatal(err)
				}
			},
			`[() {
  case "$1:$2" in
    -r:*.d|-w:*.d|-x:*.d|-e:*/pid|-r:*/pid) return 1;;
  esac
  builtin [ "$@"
}`,
		)

		// Case 2: Lockdir is traversable, but $1/pid is unreadable (0600 owned by another user),
		// so [ -e "$1/pid" ] is true while [ -r "$1/pid" ] is false.
		runLockProtectionCase(
			t,
			"unreadable-pid-file",
			func(_, pidPath string) {
				if err := os.Chmod(pidPath, 0o000); err != nil {
					t.Fatal(err)
				}
			},
			`[() {
  if builtin [ "$1" = "!" ] && builtin [ "$2" = "-r" ]; then
    case "$3" in */pid) return 0;; esac
  fi
  if builtin [ "$1" = "-r" ]; then
    case "$2" in */pid) return 1;; esac
  fi
  builtin [ "$@"
}`,
		)
	})

	t.Run("hop-write-fails-closed-on-stale-reclaim", func(t *testing.T) {
		dir := t.TempDir()
		shDir := toPOSIXShellPath(dir)
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		nameSum := sha256.Sum256([]byte("target.txt"))
		staleLockDir := filepath.Join(dir, ".mcp-lock-"+hex.EncodeToString(nameSum[:])+".d")
		staleReclaimDir := staleLockDir + ".reclaim"
		for _, p := range []string{staleLockDir, staleReclaimDir} {
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, staleTime, staleTime); err != nil {
				t.Fatal(err)
			}
		}

		mode := 0o644
		beforeSum := sha256.Sum256([]byte("before\n"))
		script := noFlockPrefix + buildHopWriteCommand(shDir, "target.txt", &mode, hex.EncodeToString(beforeSum[:]))
		start := time.Now()
		_, stderr, code := runShellScript(shPath, script, base64.StdEncoding.EncodeToString([]byte("after\n")), nil)
		elapsed := time.Since(start)
		if code == 0 {
			t.Fatalf("expected hop write to fail closed on stale .reclaim dir, got code=0 stderr=%q", stderr)
		}
		if !strings.Contains(stderr, ".reclaim") {
			t.Fatalf("expected stderr to mention stale .reclaim directory, got %q", stderr)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("expected immediate fail-closed on stale .reclaim without spinning 200 retries, took %v", elapsed)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "before\n" {
			t.Fatalf("expected target file untouched on stale .reclaim fail-closed: got=%q err=%v", string(got), err)
		}
	})

	t.Run("bastion-known-hosts-fails-closed-on-stale-reclaim", func(t *testing.T) {
		fakeHome := t.TempDir()
		sshDir := filepath.Join(fakeHome, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staleLockDir := filepath.Join(sshDir, ".known_hosts.remote-mcp.lock.d")
		staleReclaimDir := staleLockDir + ".reclaim"
		for _, p := range []string{staleLockDir, staleReclaimDir} {
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, staleTime, staleTime); err != nil {
				t.Fatal(err)
			}
		}
		env := []string{"HOME=" + filepath.ToSlash(fakeHome)}
		script := noFlockPrefix + buildBastionReplaceKnownHostScript(bastionKnownHostsMissingSentinel)
		start := time.Now()
		_, stderr, code := runShellScript(shPath, script, "host-new ssh-ed25519 AAAA\n", env)
		elapsed := time.Since(start)
		if code == 0 {
			t.Fatalf("expected bastion known_hosts write to fail closed on stale .reclaim dir, got code=0 stderr=%q", stderr)
		}
		if !strings.Contains(stderr, ".reclaim") {
			t.Fatalf("expected stderr to mention stale .reclaim directory, got %q", stderr)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("expected immediate fail-closed on stale .reclaim without spinning 200 retries, took %v", elapsed)
		}
		if _, err := os.Stat(filepath.Join(sshDir, "known_hosts")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected known_hosts not to be created on stale .reclaim fail-closed, stat err=%v", err)
		}
	})
}

func TestStaleMkdirLockdirConcurrentReclaimPreservesMutualExclusion(t *testing.T) {
	shPath := findPOSIXShell(t)
	staleTime := time.Now().Add(-5 * time.Minute)

	realMkdirOut, stderr, code := runShellScript(shPath, `command -v mkdir`, "", nil)
	if code != 0 || strings.TrimSpace(realMkdirOut) == "" {
		t.Fatalf("failed to resolve mkdir binary (code=%d): %s", code, stderr)
	}
	realMkdir := strings.TrimSpace(realMkdirOut)

	buildLockerScript := func(lockBase, eventsPath, activeMarker, label, holdSleep, onEnterFile string) string {
		enterTouch := ""
		if onEnterFile != "" {
			enterTouch = fmt.Sprintf(`: > %s; `, shellQuote(onEnterFile))
		}
		return fmt.Sprintf(`set -e
__lkf=%s
__lkd=""
__lk_reclaim=""
__cleanup() {
  if [ -n "$__lkd" ]; then rm -f -- "$__lkd/pid" 2>/dev/null || true; rmdir -- "$__lkd" 2>/dev/null || true; __lkd=""; fi
  if [ -n "$__lk_reclaim" ]; then rm -f -- "$__lk_reclaim/pid" 2>/dev/null || true; rmdir -- "$__lk_reclaim" 2>/dev/null || true; __lk_reclaim=""; fi
}
trap '__cleanup' EXIT
trap '__cleanup; exit 130' INT
trap '__cleanup; exit 143' TERM
%sif ! %s -- %s 2>/dev/null; then
  echo "MUTEX_VIOLATION:%s" >&2
  exit 99
fi
printf 'ENTER %s\n' >> %s
%ssleep %s
rmdir -- %s
printf 'EXIT %s\n' >> %s
`, shellQuote(lockBase), shellMkdirLockLoopScript(), shellQuote(realMkdir), shellQuote(activeMarker), label, label, shellQuote(eventsPath), enterTouch, holdSleep, shellQuote(activeMarker), label, shellQuote(eventsPath))
	}

	verifySequentialEvents := func(t *testing.T, eventsPath string) []string {
		t.Helper()
		raw, err := os.ReadFile(eventsPath)
		if err != nil {
			t.Fatalf("read events log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 4 {
			t.Fatalf("expected 4 event lines, got %d: %q", len(lines), string(raw))
		}
		inCS := ""
		for _, line := range lines {
			parts := strings.Fields(line)
			if len(parts) != 2 {
				t.Fatalf("malformed event line %q", line)
			}
			switch parts[0] {
			case "ENTER":
				if inCS != "" {
					t.Fatalf("mutual exclusion violated: %s entered while %s still inside critical section:\n%s", parts[1], inCS, string(raw))
				}
				inCS = parts[1]
			case "EXIT":
				if inCS != parts[1] {
					t.Fatalf("mismatched EXIT %s while holder is %q:\n%s", parts[1], inCS, string(raw))
				}
				inCS = ""
			default:
				t.Fatalf("unexpected event verb %q", line)
			}
		}
		return lines
	}

	t.Run("paused-second-reclaimer-does-not-steal-fresh-lock", func(t *testing.T) {
		dir := t.TempDir()
		shDir := toPOSIXShellPath(dir)
		lockBase := shDir + "/.mcp-lock-race"
		staleLockDir := filepath.Join(dir, ".mcp-lock-race.d")
		if err := os.Mkdir(staleLockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		eventsPath := filepath.Join(dir, "events.log")
		shEvents := toPOSIXShellPath(eventsPath)
		shActive := shDir + "/active.dir"
		bDetected := filepath.Join(dir, "b_detected_stale")
		shBDetected := toPOSIXShellPath(bDetected)
		aEntered := filepath.Join(dir, "a_entered_cs")
		shAEntered := toPOSIXShellPath(aEntered)

		// Process B uses a wrapper for mkdir that pauses RIGHT AFTER initial stale
		// detection (on its first mkdir of *.reclaim) until Process A has reclaimed
		// the stale lock and entered its 300ms critical section.
		stubDir := t.TempDir()
		makeStubScript(t, stubDir, "mkdir", fmt.Sprintf(`
for arg in "$@"; do
  case "$arg" in
    *.reclaim)
      if [ ! -e %s ]; then
        : > %s
        __w=0
        while [ ! -e %s ] && [ "$__w" -lt 200 ]; do
          sleep 0.02
          __w=$((__w + 1))
        done
      fi
      ;;
  esac
done
exec %s "$@"
`, shellQuote(shBDetected), shellQuote(shBDetected), shellQuote(shAEntered), shellQuote(realMkdir)))

		scriptA := buildLockerScript(lockBase, shEvents, shActive, "A", "0.3", shAEntered)
		scriptB := `PATH=` + shellQuote(toPOSIXShellPath(stubDir)) + `:"$PATH"; export PATH; ` +
			buildLockerScript(lockBase, shEvents, shActive, "B", "0.05", "")

		var (
			wg               sync.WaitGroup
			codeA, codeB     int
			stderrA, stderrB string
		)

		// Start B first so it observes the 5-minute-old stale lock and pauses right before .reclaim.
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, stderrB, codeB = runShellScript(shPath, scriptB, "", nil)
		}()

		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(bDetected); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for process B to detect stale lockdir")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Now run A: it reclaims the stale lockdir, acquires a fresh lockdir, signals aEntered
		// (releasing B to attempt reclaim while A holds the fresh lock for 300ms), then exits.
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, stderrA, codeA = runShellScript(shPath, scriptA, "", nil)
		}()

		wg.Wait()
		if codeA != 0 {
			t.Fatalf("process A failed (code=%d): %s", codeA, stderrA)
		}
		if codeB != 0 {
			t.Fatalf("process B failed (code=%d): %s", codeB, stderrB)
		}
		if _, err := os.Stat(aEntered); err != nil {
			t.Fatalf("expected aEntered marker to exist: %v", err)
		}

		lines := verifySequentialEvents(t, eventsPath)
		want := []string{"ENTER A", "EXIT A", "ENTER B", "EXIT B"}
		for i := range want {
			if lines[i] != want[i] {
				t.Fatalf("unexpected event order: got %v, want %v", lines, want)
			}
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mcp-lock-") {
				t.Fatalf("left behind lock/reclaim artifact %q", e.Name())
			}
		}
	})

	t.Run("free-race-two-concurrent-reclaimers", func(t *testing.T) {
		dir := t.TempDir()
		shDir := toPOSIXShellPath(dir)
		lockBase := shDir + "/.mcp-lock-free"
		staleLockDir := filepath.Join(dir, ".mcp-lock-free.d")
		if err := os.Mkdir(staleLockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleLockDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		eventsPath := filepath.Join(dir, "events.log")
		shEvents := toPOSIXShellPath(eventsPath)
		shActive := shDir + "/active.dir"

		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, 2)
		stderrs := make([]string, 2)
		labels := []string{"A", "B"}
		for i, lbl := range labels {
			wg.Add(1)
			go func(idx int, label string) {
				defer wg.Done()
				script := buildLockerScript(lockBase, shEvents, shActive, label, "0.15", "")
				<-start
				_, stderrs[idx], codes[idx] = runShellScript(shPath, script, "", nil)
			}(i, lbl)
		}
		close(start)
		wg.Wait()

		for i, lbl := range labels {
			if codes[i] != 0 {
				t.Fatalf("process %s failed (code=%d): %s", lbl, codes[i], stderrs[i])
			}
		}
		verifySequentialEvents(t, eventsPath)

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mcp-lock-") {
				t.Fatalf("left behind lock/reclaim artifact %q", e.Name())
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
