package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pkg/sftp"
)

var maxEditFileBytes int64 = maxRequestBytes

type keyedLockEntry struct {
	ch   chan struct{}
	refs int
}

// keyedLocker serializes operations per string key with reference-counted
// cleanup and context cancellation while waiting.
type keyedLocker struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
}

func (k *keyedLocker) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLockEntry)
	}
	entry := k.locks[key]
	if entry == nil {
		entry = &keyedLockEntry{ch: make(chan struct{}, 1)}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	releaseRef := func() {
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}

	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func fileLockKey(host, canonicalPath string) string {
	return host + "\x00" + canonicalPath
}

func normalizeLockHost(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return strings.ToLower(h)
}

func fileLockHostKey(cfg *config, alias string, n node) string {
	if n.Via == "direct" {
		host := normalizeLockHost(n.Address)
		if host == "" {
			host = normalizeLockHost(alias)
		}
		port := n.Port
		if port == 0 {
			port = 22
		}
		return fmt.Sprintf("direct\x00%s\x00%d\x00%s", host, port, n.Container)
	}
	bastionID := ""
	if cfg != nil {
		if bName, err := cfg.routeBastion(n); err == nil {
			if b, ok := cfg.Bastions[bName]; ok {
				bPort := b.Port
				if bPort == 0 {
					bPort = 22
				}
				bastionID = fmt.Sprintf("%s:%d", normalizeLockHost(b.Host), bPort)
			} else {
				bastionID = bName
			}
		}
	}
	if bastionID == "" {
		bastionID = n.Bastion
	}
	target := n.Node
	if n.Via == "bastion" {
		target = n.Address
	}
	if target == "" {
		target = alias
	}
	port := n.Port
	if port == 0 && n.Via != "hop" {
		port = 22
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", n.Via, bastionID, normalizeLockHost(target), port, n.Container)
}

func cleanTildePath(value string) string {
	prefix := tildePath.FindString(value)
	if prefix == "" {
		return path.Clean(value)
	}
	base := strings.TrimSuffix(prefix, "/")
	rest := strings.TrimPrefix(value[len(prefix):], "/")
	if rest == "" {
		return base
	}
	cleaned := path.Clean("/" + rest)
	if cleaned == "/" {
		return base
	}
	return base + cleaned
}

func normalizeHopLockPath(cwd, filename string) string {
	if path.IsAbs(filename) {
		return path.Clean(filename)
	}
	if tildePath.MatchString(filename) {
		return cleanTildePath(filename)
	}
	if cwd == "" || cwd == "." {
		return path.Clean(filename)
	}
	if tildePath.MatchString(cwd) {
		return cleanTildePath(strings.TrimSuffix(cwd, "/") + "/" + filename)
	}
	return path.Clean(path.Join(cwd, filename))
}

func maxHopReadStdoutBytes(limit int64) int {
	if limit < 0 {
		limit = 0
	}
	encoded := ((limit + 2) / 3) * 4
	total := encoded + encoded/32 + 4096
	if total > math.MaxInt {
		return math.MaxInt
	}
	return int(total)
}

func (s *toolService) readFile(ctx context.Context, n node, a readArgs) (string, error) {
	offset, limit := 1, maxLineCount
	if a.Offset != nil {
		offset = *a.Offset
	}
	if a.Limit != nil {
		limit = *a.Limit
	}
	if offset < 1 || limit < 1 || limit > maxLineCount || offset > math.MaxInt-limit {
		return "", fmt.Errorf("offset must be >= 1 and limit must be 1–%d", maxLineCount)
	}
	if a.Path == "" {
		return "", errors.New("file path is required")
	}
	if n.Via == "hop" {
		return s.readShell(ctx, n, a.Host, a.Path, offset, limit)
	}
	var value string
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	err := s.pool.WithSFTP(opCtx, a.Host, false, func(ctx context.Context, c *sftp.Client, _ node) error {
		resolved, err := checkedFilePath(c, n.DefaultCWD, a.Path)
		if err != nil {
			return err
		}
		info, err := c.Stat(resolved)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("path is not a regular remote file")
		}
		if info.Size() > maxSFTPReadBytes {
			return errReadViaShell
		}
		f, err := c.Open(resolved)
		if err != nil {
			return err
		}
		defer f.Close()
		value, err = numberedLines(f, offset, limit)
		return err
	})
	if errors.Is(err, errSFTPUnavailable) || errors.Is(err, errReadViaShell) {
		return s.readShell(opCtx, n, a.Host, a.Path, offset, limit)
	}
	return value, err
}

func (s *toolService) readShell(ctx context.Context, n node, alias, filename string, offset, limit int) (string, error) {
	if strings.ContainsRune(filename, 0) {
		return "", errors.New("invalid remote file path")
	}
	if !path.IsAbs(filename) && !tildePath.MatchString(filename) {
		filename = "./" + filename
	}
	cmd := fmt.Sprintf("%sawk 'NR>=%d{exit} NR>=%d{printf \"%%6d\\t%%s\\n\", NR, $0}' %s",
		changeDir(n.DefaultCWD), offset+limit, offset, quotePath(filename))
	r, err := s.pool.Run(ctx, alias, cmd, "", s.timeout, false)
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return formatCommand(r), nil
	}
	if r.Stdout == "" {
		return "(empty)", nil
	}
	if r.StdoutTruncated {
		return r.Stdout, nil
	}
	return truncateOutput(r.Stdout), nil
}

func checkedFilePath(c *sftp.Client, cwd, name string) (string, error) {
	if name == "" {
		return "", errors.New("file path is required")
	}
	if err := checkRemotePath(name); err != nil {
		return "", err
	}
	if err := checkRemotePath(cwd); err != nil {
		return "", errors.New("invalid default_cwd")
	}
	return remotePath(c, cwd, name)
}

func resolveWriteTarget(c *sftp.Client, name string) (string, error) {
	info, err := c.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if dir := path.Dir(name); dir != "" && dir != "." {
			if realDir, derr := c.RealPath(dir); derr == nil && realDir != "" {
				return path.Join(realDir, path.Base(name)), nil
			}
		}
		return name, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return c.RealPath(name)
	}
	if realPath, rerr := c.RealPath(name); rerr == nil && realPath != "" {
		return realPath, nil
	}
	return name, nil
}

func fileMode(c *sftp.Client, name string) (os.FileMode, error) {
	info, err := c.Stat(name)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("path is not a regular remote file")
	}
	const preserved = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	return info.Mode() & preserved, nil
}

func (s *toolService) atomicSFTP(ctx context.Context, c *sftp.Client, host, name, content string, mode os.FileMode) error {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	temp := path.Join(path.Dir(name), ".mcp-"+hex.EncodeToString(suffix[:])+".tmp")
	if err := s.pool.CheckRequest(ctx, host, true); err != nil {
		return err
	}
	f, err := c.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = c.Remove(temp)
		}
	}()
	if err = s.pool.CheckRequest(ctx, host, true); err == nil {
		_, err = io.WriteString(f, content)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = s.pool.CheckRequest(ctx, host, true); err != nil {
		return err
	}
	if err = c.Chmod(temp, mode); err != nil {
		return err
	}
	if err = s.pool.CheckRequest(ctx, host, true); err != nil {
		return err
	}
	if err = c.PosixRename(temp, name); err != nil {
		return err
	}
	committed = true
	return nil
}

func hopTarget(cwd, filename string) string {
	q := quotePath(filename)
	return changeDir(cwd) + "if [ -L " + q + " ]; then t=$(readlink -f -- " + q + ") || exit 1; else t=" + q + "; fi; "
}

func (s *toolService) readHopRaw(ctx context.Context, n node, alias, filename string) (string, int, error) {
	limit := maxEditFileBytes
	cmd := hopTarget(n.DefaultCWD, filename) +
		fmt.Sprintf(`[ -f "$t" ] || exit 3; sz=$(stat -c %%s -- "$t") || exit 1; [ "$sz" -le %d ] || exit 4; stat -c %%a -- "$t" && base64 -- "$t"`, limit)
	r, err := s.pool.runWithLimits(ctx, alias, cmd, "", s.timeout, true, false, runOutputLimits{
		stdoutBytes:    maxHopReadStdoutBytes(limit),
		stdoutKeepTail: false,
		stderrBytes:    defaultMaxOutputBytes,
		stderrKeepTail: true,
	})
	if err != nil {
		return "", 0, err
	}
	if r.Code == 3 {
		return "", 0, fmt.Errorf("file not found: %s", filename)
	}
	if r.Code == 4 || r.StdoutTruncated {
		return "", 0, fmt.Errorf("file %s exceeds the %d byte edit size limit", filename, limit)
	}
	if r.Code != 0 {
		return "", 0, fmt.Errorf("hop read failed: %s", formatCommand(r))
	}
	mode, encoded, ok := strings.Cut(r.Stdout, "\n")
	if !ok {
		return "", 0, errors.New("hop read returned an invalid file header")
	}
	bits, err := strconv.ParseUint(strings.TrimSpace(mode), 8, 12)
	if err != nil {
		return "", 0, errors.New("hop read returned an invalid file mode")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", 0, errors.New("hop read returned invalid file content")
	}
	if int64(len(data)) > limit {
		return "", 0, fmt.Errorf("file %s exceeds the %d byte edit size limit", filename, limit)
	}
	if !utf8.Valid(data) {
		return "", 0, errors.New("remote file is not valid UTF-8")
	}
	return string(data), int(bits), nil
}

var errHopCASConflict = errors.New("remote file was modified concurrently")

func (s *toolService) resolveHopCanonicalPath(ctx context.Context, n node, alias, filename string) string {
	fallback := normalizeHopLockPath(n.DefaultCWD, filename)
	q := quotePath(filename)
	cmd := changeDir(n.DefaultCWD) +
		`if command -v readlink >/dev/null 2>&1 && p=$(readlink -f -- ` + q + ` 2>/dev/null) && [ -n "$p" ]; then printf '%s\n' "$p"; ` +
		`elif command -v realpath >/dev/null 2>&1 && p=$(realpath -- ` + q + ` 2>/dev/null) && [ -n "$p" ]; then printf '%s\n' "$p"; ` +
		`else p=` + q + `; case "$p" in /*) printf '%s\n' "$p";; *) printf '%s/%s\n' "$(pwd -P)" "$p";; esac; fi`
	r, err := s.pool.Run(ctx, alias, cmd, "", s.timeout, false)
	if err != nil || r.Code != 0 {
		return fallback
	}
	resolved := strings.TrimSpace(r.Stdout)
	if resolved == "" || strings.ContainsAny(resolved, "\r\n\x00") {
		return fallback
	}
	return path.Clean(resolved)
}

func isLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// shellVerifySHA256Script returns a fail-closed POSIX sh fragment that verifies
// the regular file at varRef (e.g. "$t" or "$f") has SHA-256 digest equal to
// expectedHex. Missing/non-regular file or digest mismatch exits 42; missing
// sha256 tools, command failure, or malformed digest output exits 1.
func shellVerifySHA256Script(varRef, expectedHex string) string {
	expected := strings.ToLower(strings.TrimSpace(expectedHex))
	if !isLowerHexSHA256(expected) {
		return `echo "invalid expected sha256 digest" >&2; exit 1; `
	}
	return `if [ ! -f "` + varRef + `" ]; then exit 42; fi; ` +
		`__out=""; __cur=""; ` +
		`if command -v sha256sum >/dev/null 2>&1; then __out=$(sha256sum -- "` + varRef + `") || exit 1; __cur=${__out%%[[:space:]]*}; case "$__cur" in '\'*) __cur=${__cur#?};; esac; ` +
		`elif command -v shasum >/dev/null 2>&1; then __out=$(shasum -a 256 -- "` + varRef + `") || exit 1; __cur=${__out%%[[:space:]]*}; case "$__cur" in '\'*) __cur=${__cur#?};; esac; ` +
		`elif command -v openssl >/dev/null 2>&1; then __out=$(openssl dgst -sha256 -- "` + varRef + `" 2>/dev/null) || __out=$(openssl dgst -sha256 "` + varRef + `") || exit 1; __cur=${__out##* }; ` +
		`else echo "sha256 tool unavailable" >&2; exit 1; fi; ` +
		`__cur=$(printf '%s' "$__cur" | tr 'A-F' 'a-f') || exit 1; ` +
		`[ "${#__cur}" -eq 64 ] || exit 1; ` +
		`case "$__cur" in *[!0-9a-f]*) exit 1;; esac; ` +
		`if [ "$__cur" != "` + expected + `" ]; then exit 42; fi; `
}

// shellMkdirLockLoopScript returns a POSIX sh mkdir-based lock acquisition loop
// for hosts without flock, including race-free recovery of stale lock directories
// (older than 120 seconds with a dead/missing owner PID) serialized via an
// exclusive .reclaim guard directory.
func shellMkdirLockLoopScript() string {
	return `__lk_path="$__lkf.d"; __lk_reclaim_path="$__lk_path.reclaim"; __n=0; ` +
		`__lk_is_stale() { ` +
		`[ -d "$1" ] || return 1; ` +
		`[ -r "$1" ] && [ -w "$1" ] && [ -x "$1" ] || return 1; ` +
		`__now=$(date +%s 2>/dev/null || true); ` +
		`__mt=$(stat -c %Y -- "$1" 2>/dev/null || stat -f %m -- "$1" 2>/dev/null || true); ` +
		`case "$__now" in ''|*[!0-9]*) __now="";; esac; ` +
		`case "$__mt" in ''|*[!0-9]*) __mt="";; esac; ` +
		`if [ -n "$__now" ] && [ -n "$__mt" ]; then ` +
		`[ $((__now - __mt)) -ge 120 ] || return 1; ` +
		`else ` +
		`find "$1" -maxdepth 0 -mmin +2 2>/dev/null | grep -q . || return 1; ` +
		`fi; ` +
		`if [ -e "$1/pid" ] && [ ! -r "$1/pid" ]; then return 1; fi; ` +
		`__pid=""; [ -r "$1/pid" ] && read -r __pid < "$1/pid" 2>/dev/null || true; ` +
		`case "$__pid" in ''|*[!0-9]*|0) ;; *) ` +
		`if [ -d "/proc/$__pid" ] 2>/dev/null; then return 1; fi; ` +
		`if ps -p "$__pid" >/dev/null 2>&1; then return 1; fi; ` +
		`if __kerr=$(LC_ALL=C kill -0 "$__pid" 2>&1); then return 1; fi; ` +
		`case "$__kerr" in *[Pp]erm*|*EPERM*) return 1;; esac; ` +
		`;; esac; ` +
		`return 0; ` +
		`}; ` +
		`while true; do ` +
		`if mkdir -- "$__lk_path" 2>/dev/null; then __lkd="$__lk_path"; printf '%s\n' "$$" > "$__lkd/pid" 2>/dev/null || true; break; fi; ` +
		`__n=$((__n + 1)); [ "$__n" -lt 200 ] || exit 1; ` +
		`if __lk_is_stale "$__lk_path"; then ` +
		`if mkdir -- "$__lk_reclaim_path" 2>/dev/null; then ` +
		`__lk_reclaim="$__lk_reclaim_path"; ` +
		`printf '%s\n' "$$" > "$__lk_reclaim/pid" 2>/dev/null || true; ` +
		`if __lk_is_stale "$__lk_path"; then ` +
		`if mv -- "$__lk_path" "$__lk_path.stale.$$.$__n" 2>/dev/null; then ` +
		`rm -f -- "$__lk_path.stale.$$.$__n/pid" 2>/dev/null || true; ` +
		`rmdir -- "$__lk_path.stale.$$.$__n" 2>/dev/null || true; ` +
		`if mkdir -- "$__lk_path" 2>/dev/null; then __lkd="$__lk_path"; printf '%s\n' "$$" > "$__lkd/pid" 2>/dev/null || true; fi; ` +
		`fi; ` +
		`fi; ` +
		`rm -f -- "$__lk_reclaim/pid" 2>/dev/null || true; ` +
		`rmdir -- "$__lk_reclaim" 2>/dev/null || true; ` +
		`__lk_reclaim=""; ` +
		`if [ -n "$__lkd" ]; then break; fi; ` +
		`elif __lk_is_stale "$__lk_reclaim_path"; then ` +
		`printf 'stale lock reclaim directory %s; remove manually after confirming no writer is active\n' "$__lk_reclaim_path" >&2; ` +
		`exit 1; ` +
		`fi; ` +
		`fi; ` +
		`sleep 0.05 2>/dev/null || sleep 1; ` +
		`done; `
}

func hopCASCheckScript(expectedSHA256 string) string {
	if expectedSHA256 == "" {
		return ""
	}
	return shellVerifySHA256Script("$t", expectedSHA256)
}

func buildHopWriteCommand(cwd, filename string, mode *int, expectedSHA256 string) string {
	modeScript := `if [ -e "$t" ]; then m=$(stat -c %a -- "$t") || exit 1; else m=644; fi; `
	if mode != nil {
		modeScript = fmt.Sprintf("m=%o; ", *mode)
	}
	return hopTarget(cwd, filename) +
		`d=$(dirname -- "$t") || exit 1; b=$(basename -- "$t") || exit 1; ` +
		`tmp=$(mktemp -- "$d/.mcp-XXXXXX") || exit 1; ` +
		`__lkf=""; __lkd=""; __lk_reclaim=""; __lk_held=0; ` +
		`__cleanup() { rm -f -- "$tmp"; if [ "$__lk_held" = 1 ]; then rm -f -- "$__lkf"; exec 9>&- 2>/dev/null || true; __lk_held=0; fi; if [ -n "$__lkd" ]; then rm -f -- "$__lkd/pid" 2>/dev/null || true; rmdir -- "$__lkd" 2>/dev/null || true; __lkd=""; fi; if [ -n "$__lk_reclaim" ]; then rm -f -- "$__lk_reclaim/pid" 2>/dev/null || true; rmdir -- "$__lk_reclaim" 2>/dev/null || true; __lk_reclaim=""; fi; }; ` +
		`trap '__cleanup' EXIT; trap '__cleanup; exit 130' INT; trap '__cleanup; exit 143' TERM; ` +
		`base64 -d > "$tmp" || exit 1; ` +
		`__lk=""; ` +
		`if command -v sha256sum >/dev/null 2>&1 && __out=$(printf '%s' "$b" | sha256sum 2>/dev/null); then __lk=${__out%%[[:space:]]*}; case "$__lk" in '\'*) __lk=${__lk#?};; esac; ` +
		`elif command -v shasum >/dev/null 2>&1 && __out=$(printf '%s' "$b" | shasum -a 256 2>/dev/null); then __lk=${__out%%[[:space:]]*}; case "$__lk" in '\'*) __lk=${__lk#?};; esac; ` +
		`elif command -v openssl >/dev/null 2>&1 && __out=$(printf '%s' "$b" | openssl dgst -sha256 2>/dev/null); then __lk=${__out##* }; ` +
		`elif command -v cksum >/dev/null 2>&1 && __out=$(printf '%s' "$b" | cksum 2>/dev/null); then __lk=$(printf '%s' "$__out" | awk '{print $1 "-" $2}'); fi; ` +
		`case "$__lk" in ""|*[!A-Za-z0-9._-]*) __lk=$(printf '%s' "$b" | tr -c 'A-Za-z0-9._-' '_' | cut -c1-120);; esac; ` +
		`[ -n "$__lk" ] || exit 1; ` +
		`__lkf="$d/.mcp-lock-$__lk"; ` +
		`if command -v flock >/dev/null 2>&1 && [ -e /proc/self/fd/0 ] && stat -c '%d:%i' -L /proc/self/fd/0 >/dev/null 2>&1; then ` +
		`__n=0; while [ "$__n" -lt 60 ]; do ` +
		`exec 9>>"$__lkf" || exit 1; ` +
		`flock 9 || { exec 9>&- 2>/dev/null || true; exit 1; }; ` +
		`__i1=$(stat -c '%d:%i' -- "$__lkf" 2>/dev/null || true); ` +
		`__i2=$(stat -c '%d:%i' -L /proc/self/fd/0 <&9 2>/dev/null || true); ` +
		`if [ -n "$__i1" ] && [ "$__i1" = "$__i2" ]; then __lk_held=1; break; fi; ` +
		`exec 9>&- 2>/dev/null || true; __n=$((__n + 1)); done; ` +
		`[ "$__lk_held" = 1 ] || exit 1; ` +
		`else ` +
		shellMkdirLockLoopScript() +
		`fi; ` +
		modeScript +
		`chmod -- "$m" "$tmp" || exit 1; ` +
		hopCASCheckScript(expectedSHA256) +
		`[ ! -d "$t" ] || exit 1; mv -f -- "$tmp" "$t"`
}

func (s *toolService) writeHopRaw(ctx context.Context, n node, alias, filename, content string, mode *int, expectedSHA256 string) error {
	cmd := buildHopWriteCommand(n.DefaultCWD, filename, mode, expectedSHA256)
	r, err := s.pool.Run(ctx, alias, cmd, base64.StdEncoding.EncodeToString([]byte(content)), s.timeout, true)
	if err != nil {
		return err
	}
	if expectedSHA256 != "" && r.Code == 42 {
		return errHopCASConflict
	}
	if r.Code != 0 {
		return fmt.Errorf("hop write failed: %s", formatCommand(r))
	}
	return nil
}

func (s *toolService) writeFile(ctx context.Context, n node, a writeArgs) (string, error) {
	if a.Path == "" || strings.ContainsRune(a.Path, 0) {
		return "", errors.New("valid file path is required")
	}
	s.audit(a.Host, "write_file", a.Path)
	var err error
	if n.Via == "hop" {
		opCtx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		hostKey := fileLockHostKey(s.pool.Snapshot(), a.Host, n)
		unlock, lockErr := s.fileLocks.lock(opCtx, fileLockKey(hostKey, normalizeHopLockPath(n.DefaultCWD, a.Path)))
		if lockErr != nil {
			return "", lockErr
		}
		defer unlock()
		err = s.writeHopRaw(opCtx, n, a.Host, a.Path, a.Content, nil, "")
	} else {
		opCtx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		err = s.pool.WithSFTP(opCtx, a.Host, true, func(ctx context.Context, c *sftp.Client, target node) error {
			name, e := checkedFilePath(c, target.DefaultCWD, a.Path)
			if e != nil {
				return e
			}
			name, e = resolveWriteTarget(c, name)
			if e != nil {
				return e
			}
			hostKey := sftpHostLockID(ctx, fileLockHostKey(s.pool.Snapshot(), a.Host, target))
			unlock, e := s.fileLocks.lock(ctx, fileLockKey(hostKey, name))
			if e != nil {
				return e
			}
			defer unlock()
			mode, e := fileMode(c, name)
			if errors.Is(e, os.ErrNotExist) {
				mode = 0644
			} else if e != nil {
				return e
			}
			return s.atomicSFTP(ctx, c, a.Host, name, a.Content, mode)
		})
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ok: wrote %d bytes to %s", len(a.Content), a.Path), nil
}

func replacedText(original string, a editArgs) (string, int, error) {
	if !utf8.ValidString(original) {
		return "", 0, errors.New("remote file is not valid UTF-8")
	}
	count := strings.Count(original, a.Old)
	if count == 0 {
		return "", 0, fmt.Errorf("old_str not found in %s", a.Path)
	}
	if count > 1 && !a.ReplaceAll {
		return "", 0, fmt.Errorf("old_str appears %d times; set replace_all=true or provide more context", count)
	}
	return strings.ReplaceAll(original, a.Old, a.New), count, nil
}

func (s *toolService) editFile(ctx context.Context, n node, a editArgs) (string, error) {
	if a.Old == "" {
		return "", errors.New("old_str must not be empty")
	}
	if a.Path == "" || strings.ContainsRune(a.Path, 0) {
		return "", errors.New("valid file path is required")
	}
	s.audit(a.Host, "edit_file", a.Path)
	var count int
	if n.Via == "hop" {
		opCtx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		hostKey := fileLockHostKey(s.pool.Snapshot(), a.Host, n)
		lockPath := s.resolveHopCanonicalPath(opCtx, n, a.Host, a.Path)
		unlock, err := s.fileLocks.lock(opCtx, fileLockKey(hostKey, lockPath))
		if err != nil {
			return "", err
		}
		defer unlock()
		const maxCASRetries = 3
		for attempt := 0; attempt < maxCASRetries; attempt++ {
			original, mode, err := s.readHopRaw(opCtx, n, a.Host, a.Path)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256([]byte(original))
			expectedHash := hex.EncodeToString(sum[:])
			updated, matched, err := replacedText(original, a)
			if err != nil {
				return "", err
			}
			err = s.writeHopRaw(opCtx, n, a.Host, a.Path, updated, &mode, expectedHash)
			if errors.Is(err, errHopCASConflict) && attempt+1 < maxCASRetries {
				continue
			}
			if err != nil {
				return "", err
			}
			count = matched
			break
		}
	} else {
		opCtx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		err := s.pool.WithSFTP(opCtx, a.Host, true, func(ctx context.Context, c *sftp.Client, target node) error {
			name, err := checkedFilePath(c, target.DefaultCWD, a.Path)
			if err != nil {
				return err
			}
			name, err = resolveWriteTarget(c, name)
			if err != nil {
				return err
			}
			hostKey := sftpHostLockID(ctx, fileLockHostKey(s.pool.Snapshot(), a.Host, target))
			unlock, err := s.fileLocks.lock(ctx, fileLockKey(hostKey, name))
			if err != nil {
				return err
			}
			defer unlock()
			mode, err := fileMode(c, name)
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("file not found: %s", a.Path)
			}
			if err != nil {
				return err
			}
			f, err := c.Open(name)
			if err != nil {
				return err
			}
			raw, err := io.ReadAll(io.LimitReader(f, maxEditFileBytes+1))
			closeErr := f.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
			if int64(len(raw)) > maxEditFileBytes {
				return fmt.Errorf("file %s exceeds the %d byte edit size limit", a.Path, maxEditFileBytes)
			}
			updated, matched, err := replacedText(string(raw), a)
			if err != nil {
				return err
			}
			if err = s.atomicSFTP(ctx, c, a.Host, name, updated, mode); err != nil {
				return err
			}
			count = matched
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("ok: replaced %d occurrence(s) in %s", count, a.Path), nil
}
