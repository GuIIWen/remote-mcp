package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"remote-mcp/go-mvp/desktop"
)

const (
	sshModeLocalDirect  = "local-direct"
	sshModeLocalBastion = "local-bastion"
	sshModeBastionHop   = "bastion-hop"
	sshProvisionTimeout = 20 * time.Second
)

func defaultLocalSSHKeyPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ssh", "id_ed25519")
}

func defaultLocalKnownHostsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ssh", "known_hosts")
}

func ensureLocalSSHKey(keyPath string, autoGen bool) (ssh.Signer, string, string, error) {
	keyPath = strings.TrimSpace(keyPath)
	if keyPath == "" {
		keyPath = defaultLocalSSHKeyPath()
	}
	if keyPath == "" {
		return nil, "", "", errors.New("无法确定本机 SSH 私钥路径")
	}
	if strings.HasPrefix(keyPath, "~/") || strings.HasPrefix(keyPath, "~\\") || keyPath == "~" {
		if home, homeErr := os.UserHomeDir(); homeErr == nil {
			keyPath = filepath.Join(home, strings.TrimLeft(keyPath[1:], "/\\"))
		}
	}
	data, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		if !autoGen {
			return nil, "", "", fmt.Errorf("本机私钥不存在: %s", keyPath)
		}
		if genErr := generateEd25519KeyPair(keyPath); genErr != nil {
			return nil, "", "", fmt.Errorf("自动生成本机密钥失败: %w", genErr)
		}
		data, err = os.ReadFile(keyPath)
	}
	if err != nil {
		return nil, "", "", fmt.Errorf("读取本机私钥失败: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, "", "", fmt.Errorf("解析本机私钥失败（不支持加密口令或格式无效）: %w", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	if pubRaw, pubErr := os.ReadFile(keyPath + ".pub"); pubErr == nil {
		if pk, _, opts, rest, parseErr := ssh.ParseAuthorizedKey(pubRaw); parseErr == nil &&
			len(opts) == 0 && len(bytes.TrimSpace(rest)) == 0 &&
			bytes.Equal(pk.Marshal(), signer.PublicKey().Marshal()) {
			candidate := strings.TrimSpace(string(pubRaw))
			if candidate != "" && !strings.ContainsAny(candidate, "\r\n\x00") {
				pubLine = candidate
			}
		}
	}
	return signer, pubLine, keyPath, nil
}

func generateEd25519KeyPair(privatePath string) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	block, err := ssh.MarshalPrivateKey(priv, "remote-mcp")
	if err != nil {
		return err
	}
	privBytes := pem.EncodeToMemory(block)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	pubBytes := ssh.MarshalAuthorizedKey(sshPub)
	if err := os.MkdirAll(filepath.Dir(privatePath), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(privatePath, privBytes, 0600); err != nil {
		return err
	}
	if err := os.WriteFile(privatePath+".pub", pubBytes, 0644); err != nil {
		return err
	}
	return nil
}

func authorizedKeyScript(pubLine string) string {
	quoted := shellQuote(pubLine)
	return "k=" + quoted + "\n" + `set -e
umask 077
d="$HOME/.ssh"
f="$d/authorized_keys"
mkdir -p "$d"
touch "$f"
chmod 700 "$d"
chmod 600 "$f"
if grep -qxF -e "$k" "$f"; then
  printf '%s\n' present
else
  if [ -s "$f" ] && [ -n "$(tail -c 1 "$f")" ]; then
    printf '\n' >> "$f"
  fi
  printf '%s\n' "$k" >> "$f"
  printf '%s\n' added
fi
if command -v restorecon >/dev/null 2>&1; then
  restorecon -F "$d" "$f" || true
fi
`
}

type localKnownHostsManager struct {
	mu          sync.Mutex
	path        string
	confirm     desktop.HostKeyConfirmFunc
	confirmSlot chan struct{}
}

type localKnownHostsPool struct {
	mu          sync.Mutex
	byPath      map[string]*localKnownHostsManager
	confirm     desktop.HostKeyConfirmFunc
	confirmSlot chan struct{}
}

func newLocalKnownHostsPool(confirm desktop.HostKeyConfirmFunc) *localKnownHostsPool {
	return &localKnownHostsPool{
		byPath:      map[string]*localKnownHostsManager{},
		confirm:     confirm,
		confirmSlot: make(chan struct{}, 1),
	}
}

func (p *localKnownHostsPool) forPath(path string) *localKnownHostsManager {
	path = strings.TrimSpace(path)
	if path == "" {
		path = defaultLocalKnownHostsPath()
	}
	path = filepath.Clean(path)
	p.mu.Lock()
	defer p.mu.Unlock()
	if mgr, ok := p.byPath[path]; ok {
		return mgr
	}
	mgr := &localKnownHostsManager{path: path, confirm: p.confirm, confirmSlot: p.confirmSlot}
	p.byPath[path] = mgr
	return mgr
}

func (m *localKnownHostsManager) ensureConfirmSlotLocked() chan struct{} {
	if m.confirmSlot == nil {
		m.confirmSlot = make(chan struct{}, 1)
	}
	return m.confirmSlot
}

func (m *localKnownHostsManager) checkLocked(hostname string, remote net.Addr, key ssh.PublicKey) (matched bool, mismatch *knownhosts.KeyError, err error) {
	check, err := knownhosts.New(m.path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("读取 known_hosts 失败: %w", err)
	}
	checkErr := check(hostname, remote, key)
	if checkErr == nil {
		return true, nil, nil
	}
	var keyErr *knownhosts.KeyError
	if !errors.As(checkErr, &keyErr) {
		return false, nil, fmt.Errorf("校验 known_hosts 失败: %w", checkErr)
	}
	if len(keyErr.Want) > 0 {
		return false, keyErr, nil
	}
	return false, nil, nil
}

func (m *localKnownHostsManager) callback(ctx context.Context, targetLabel string, onPrompt func(waiting bool)) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		endpoint := knownhosts.Normalize(hostname)

		m.mu.Lock()
		slot := m.ensureConfirmSlotLocked()
		matched, keyErr, err := m.checkLocked(hostname, remote, key)
		if err != nil {
			m.mu.Unlock()
			return err
		}
		if matched {
			m.mu.Unlock()
			return nil
		}
		if keyErr == nil {
			// accept-new: first-time host key is recorded automatically.
			appendErr := m.appendKey(endpoint, key)
			m.mu.Unlock()
			if appendErr != nil {
				return fmt.Errorf("写入 known_hosts 失败: %w", appendErr)
			}
			return nil
		}
		oldFP := ""
		if keyErr.Want[0].Key != nil {
			oldFP = ssh.FingerprintSHA256(keyErr.Want[0].Key)
		}
		m.mu.Unlock()

		// Release m.mu and pause handshake timeout BEFORE waiting on the
		// confirmation dialog slot so sibling nodes can check known_hosts
		// immediately and queued dialogs do not exhaust handshake timeouts.
		prompting := false
		startPrompt := func() {
			if !prompting && onPrompt != nil {
				prompting = true
				onPrompt(true)
			}
		}
		stopPrompt := func() {
			if prompting && onPrompt != nil {
				prompting = false
				onPrompt(false)
			}
		}
		defer stopPrompt()

		startPrompt()
		if err := take(ctx, slot); err != nil {
			return err
		}

		// Re-check under m.mu in case a sibling goroutine already approved this host.
		m.mu.Lock()
		matched, freshErr, checkErr := m.checkLocked(hostname, remote, key)
		m.mu.Unlock()
		if checkErr != nil {
			<-slot
			return checkErr
		}
		if matched {
			<-slot
			stopPrompt()
			return nil
		}
		if freshErr != nil && len(freshErr.Want) > 0 && freshErr.Want[0].Key != nil {
			oldFP = ssh.FingerprintSHA256(freshErr.Want[0].Key)
		}
		newFP := ssh.FingerprintSHA256(key)
		accepted := m.confirm != nil && m.confirm(ctx, desktop.HostKeyMismatch{
			Target:         targetLabel,
			Endpoint:       endpoint,
			Location:       m.path,
			OldFingerprint: oldFP,
			NewFingerprint: newFP,
		})
		<-slot
		stopPrompt()

		if !accepted {
			return errors.New("主机指纹已变更，用户拒绝连接")
		}

		// Re-acquire m.mu and re-read known_hosts so line numbers reflect any
		// concurrent updates performed while waiting for operator approval.
		m.mu.Lock()
		defer m.mu.Unlock()
		matched, finalErr, checkErr := m.checkLocked(hostname, remote, key)
		if checkErr != nil {
			return checkErr
		}
		if matched {
			return nil
		}
		if finalErr != nil && len(finalErr.Want) > 0 {
			removeLines := make(map[int]bool, len(finalErr.Want))
			for _, w := range finalErr.Want {
				if w.Line > 0 {
					removeLines[w.Line] = true
				}
			}
			if err := m.replaceLines(removeLines, endpoint, remote, key); err != nil {
				return fmt.Errorf("更新 known_hosts 指纹失败: %w", err)
			}
			return nil
		}
		if err := m.appendKey(endpoint, key); err != nil {
			return fmt.Errorf("写入 known_hosts 失败: %w", err)
		}
		return nil
	}
}

const (
	knownHostCertAuthorityMarker = "@cert-authority"
	knownHostRevokedMarker       = "@revoked"
)

func (m *localKnownHostsManager) knownKeyTypes(endpoint string) []string {
	m.mu.Lock()
	raw, err := os.ReadFile(m.path)
	m.mu.Unlock()
	if err != nil {
		return nil
	}
	norm := knownhosts.Normalize(endpoint)
	candidates := []string{norm}
	if endpoint != "" && endpoint != norm {
		candidates = append(candidates, endpoint)
	}
	var types []string
	hasCertAuthority := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		rest := strings.TrimSpace(rawLine)
		if rest == "" || strings.HasPrefix(rest, "#") {
			continue
		}
		if strings.HasPrefix(rest, "@") {
			fields := strings.Fields(rest)
			if len(fields) >= 4 && strings.EqualFold(fields[0], knownHostCertAuthorityMarker) && knownHostLineMatchesCandidates(fields[1], candidates) {
				hasCertAuthority = true
			}
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 3 {
			continue
		}
		if !knownHostLineMatchesCandidates(fields[0], candidates) {
			continue
		}
		keyBytes, decErr := base64.StdEncoding.DecodeString(fields[2])
		if decErr != nil {
			continue
		}
		pk, parseErr := ssh.ParsePublicKey(keyBytes)
		if parseErr != nil {
			continue
		}
		if kt := pk.Type(); kt != "" && !slices.Contains(types, kt) {
			types = append(types, kt)
		}
	}
	if hasCertAuthority {
		types = append([]string{knownHostCertAuthorityMarker}, types...)
	}
	return types
}

func knownHostLineMatchesCandidates(hostsField string, candidates []string) bool {
	tokens := strings.Split(hostsField, ",")
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		negated := false
		matched := false
		for _, rawTok := range tokens {
			tok := strings.TrimSpace(rawTok)
			if tok == "" {
				continue
			}
			if strings.HasPrefix(tok, "!") {
				if knownHostTokenMatches(tok[1:], cand) {
					negated = true
					break
				}
				continue
			}
			if knownHostTokenMatches(tok, cand) {
				matched = true
			}
		}
		if matched && !negated {
			return true
		}
	}
	return false
}

func (m *localKnownHostsManager) appendKey(endpoint string, key ssh.PublicKey) error {
	if err := os.MkdirAll(filepath.Dir(m.path), 0700); err != nil {
		return err
	}
	raw, err := os.ReadFile(m.path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var buf bytes.Buffer
	buf.Write(raw)
	if buf.Len() > 0 && raw[len(raw)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString(knownhosts.Line([]string{endpoint}, key))
	buf.WriteByte('\n')
	return atomicConfigWrite(m.path, buf.Bytes())
}

func (m *localKnownHostsManager) replaceLines(remove map[int]bool, endpoint string, remote net.Addr, key ssh.PublicKey) error {
	raw, err := os.ReadFile(m.path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	candidates := []string{endpoint}
	if remote != nil {
		if r := knownhosts.Normalize(remote.String()); r != "" && !slices.Contains(candidates, r) {
			candidates = append(candidates, r)
		}
	}
	out, err := replaceKnownHostsContent(string(raw), remove, candidates, []string{endpoint}, key)
	if err != nil {
		return err
	}
	return atomicConfigWrite(m.path, []byte(out))
}

func formatKnownHostEntryLine(specs []string, key ssh.PublicKey, literal bool) string {
	if literal {
		return strings.Join(specs, ",") + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	return knownhosts.Line(specs, key)
}

// replaceKnownHostsContent removes conflicting host entries for candidates while
// preserving sibling hosts on comma-separated lines, refuses to auto-delete
// shared wildcard patterns, and appends the new host key line. When removeLines
// is non-nil only those 1-based line numbers are processed; when nil all lines
// matching candidates are processed.
func replaceKnownHostsContent(raw string, removeLines map[int]bool, candidates, newSpecs []string, key ssh.PublicKey) (string, error) {
	return replaceKnownHostsContentWithOptions(raw, removeLines, candidates, newSpecs, key, false)
}

func replaceKnownHostsContentWithOptions(raw string, removeLines map[int]bool, candidates, newSpecs []string, key ssh.PublicKey, literalSpecs bool) (string, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var kept []string
	for i, line := range lines {
		if i == len(lines)-1 && line == "" {
			continue
		}
		if removeLines != nil {
			if !removeLines[i+1] {
				kept = append(kept, line)
				continue
			}
			rebuilt, keep, err := stripKnownHostFromLine(line, candidates, true)
			if err != nil {
				return "", err
			}
			if keep {
				kept = append(kept, rebuilt)
			}
			continue
		}
		rebuilt, keep, err := stripKnownHostFromLine(line, candidates, false)
		if err != nil {
			return "", err
		}
		if keep {
			kept = append(kept, rebuilt)
		}
	}
	kept = append(kept, formatKnownHostEntryLine(newSpecs, key, literalSpecs))
	return strings.Join(kept, "\n") + "\n", nil
}

// stripKnownHostsContent removes entries matching candidates from raw without
// appending a replacement key. It reports whether any line changed.
func stripKnownHostsContent(raw string, candidates []string) (string, bool, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var kept []string
	changed := false
	for i, line := range lines {
		if i == len(lines)-1 && line == "" {
			continue
		}
		rebuilt, keep, err := stripKnownHostFromLine(line, candidates, false)
		if err != nil {
			return "", false, err
		}
		if !keep || rebuilt != line {
			changed = true
		}
		if keep {
			kept = append(kept, rebuilt)
		}
	}
	if !changed {
		return raw, false, nil
	}
	if len(kept) == 0 {
		return "", true, nil
	}
	return strings.Join(kept, "\n") + "\n", true, nil
}

func stripKnownHostFromLine(line string, candidates []string, explicitTarget bool) (string, bool, error) {
	rest := strings.TrimLeft(line, " \t")
	if rest == "" || strings.HasPrefix(rest, "#") {
		if explicitTarget {
			return "", false, nil
		}
		return line, true, nil
	}
	// Preserve OpenSSH directive/marker lines (@cert-authority, @revoked, etc.)
	// untouched during normal host key rotation.
	if strings.HasPrefix(rest, "@") {
		return line, true, nil
	}
	ws := strings.IndexAny(rest, " \t")
	if ws <= 0 {
		if explicitTarget {
			return "", false, nil
		}
		return line, true, nil
	}
	hostsField := rest[:ws]
	tail := rest[ws:]

	tokens := strings.Split(hostsField, ",")
	// Respect OpenSSH !pattern negations: a candidate negated on this line does
	// not match this entry.
	activeCandidates := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		negated := false
		for _, rawTok := range tokens {
			tok := strings.TrimSpace(rawTok)
			if strings.HasPrefix(tok, "!") && knownHostTokenMatches(tok[1:], cand) {
				negated = true
				break
			}
		}
		if !negated {
			activeCandidates = append(activeCandidates, cand)
		}
	}

	kept := make([]string, 0, len(tokens))
	removedAny := false
	hasPositiveKept := false
	for _, tok := range tokens {
		trimmedTok := strings.TrimSpace(tok)
		if knownHostTokenMatchesAny(trimmedTok, activeCandidates) {
			if strings.ContainsAny(trimmedTok, "*?") {
				return "", false, fmt.Errorf("known_hosts 冲突条目包含共享通配符规则 %q，为避免误删其他主机指纹，请手动更新 known_hosts", trimmedTok)
			}
			removedAny = true
			continue
		}
		kept = append(kept, tok)
		if trimmedTok != "" && !strings.HasPrefix(trimmedTok, "!") {
			hasPositiveKept = true
		}
	}
	if !removedAny {
		if !explicitTarget {
			return line, true, nil
		}
		return "", false, nil
	}
	if !hasPositiveKept {
		return "", false, nil
	}
	hostPart := strings.Join(kept, ",")
	return hostPart + tail, true, nil
}

func knownHostTokenMatchesAny(tok string, candidates []string) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" || strings.HasPrefix(tok, "!") {
		return false
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if knownHostTokenMatches(tok, cand) {
			return true
		}
	}
	return false
}

func knownHostTokenMatches(tok, candidate string) bool {
	if strings.HasPrefix(tok, "|1|") {
		parts := strings.Split(tok, "|")
		if len(parts) != 4 || parts[0] != "" || parts[1] != "1" {
			return false
		}
		salt, err1 := base64.StdEncoding.DecodeString(parts[2])
		want, err2 := base64.StdEncoding.DecodeString(parts[3])
		if err1 != nil || err2 != nil {
			return false
		}
		mac := hmac.New(sha1.New, salt)
		mac.Write([]byte(candidate))
		if hmac.Equal(mac.Sum(nil), want) {
			return true
		}
		if lower := strings.ToLower(candidate); lower != candidate {
			mac.Reset()
			mac.Write([]byte(lower))
			return hmac.Equal(mac.Sum(nil), want)
		}
		return false
	}
	if strings.ContainsAny(tok, "*?") {
		return matchHostWildcard(strings.ToLower(tok), strings.ToLower(candidate))
	}
	return strings.EqualFold(tok, candidate) || strings.EqualFold(knownhosts.Normalize(tok), candidate)
}

func matchHostWildcard(pattern, text string) bool {
	p, t := 0, 0
	star, match := -1, 0
	for t < len(text) {
		if p < len(pattern) && (pattern[p] == '?' || pattern[p] == text[t]) {
			p++
			t++
		} else if p < len(pattern) && pattern[p] == '*' {
			star = p
			match = t
			p++
		} else if star != -1 {
			p = star + 1
			match++
			t = match
		} else {
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

func oneShotPasswordAuth(password string) []ssh.AuthMethod {
	if password == "" {
		return nil
	}
	used := false
	get := func() (string, error) {
		if used {
			return "", errors.New("password already submitted")
		}
		used = true
		return password, nil
	}
	return []ssh.AuthMethod{
		ssh.PasswordCallback(get),
		ssh.KeyboardInteractive(func(_, _ string, prompts []string, echoes []bool) ([]string, error) {
			if len(prompts) == 0 {
				return nil, nil
			}
			answers := make([]string, len(prompts))
			for i, q := range prompts {
				if (i < len(echoes) && echoes[i]) || !passwordPrompt(q) {
					return nil, fmt.Errorf("目标节点要求非密码交互认证: %s", strings.TrimSpace(q))
				}
				pw, err := get()
				if err != nil {
					return nil, err
				}
				answers[i] = pw
			}
			return answers, nil
		}),
	}
}

func dialAndRunSSH(
	ctx context.Context,
	dial func(context.Context, string) (net.Conn, error),
	endpoint, user string,
	auth []ssh.AuthMethod,
	buildVerify func(onPrompt func(waiting bool)) ssh.HostKeyCallback,
	hostKeyAlgos []string,
	command, stdin string,
	timeout time.Duration,
) (string, error) {
	if timeout <= 0 {
		timeout = sshProvisionTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	raw, err := dial(dialCtx, endpoint)
	dialCancel()
	if err != nil {
		return "", err
	}

	var (
		timerMu  sync.Mutex
		timer    *time.Timer
		timerGen uint64
		client   *ssh.Client
		session  *ssh.Session
		timedOut bool
		closed   bool
	)
	closeActive := func() {
		timerMu.Lock()
		s := session
		c := client
		timerMu.Unlock()
		if s != nil {
			_ = s.Close()
		}
		if c != nil {
			_ = c.Close()
		}
		_ = raw.Close()
	}
	startTimer := func() {
		timerMu.Lock()
		if closed || timedOut {
			timerMu.Unlock()
			return
		}
		if timer != nil {
			timer.Stop()
		}
		timerGen++
		myGen := timerGen
		timer = time.AfterFunc(timeout, func() {
			timerMu.Lock()
			if closed || timerGen != myGen {
				timerMu.Unlock()
				return
			}
			timedOut = true
			s := session
			c := client
			timerMu.Unlock()
			if s != nil {
				_ = s.Close()
			}
			if c != nil {
				_ = c.Close()
			}
			_ = raw.Close()
		})
		timerMu.Unlock()
		_ = raw.SetDeadline(time.Now().Add(timeout))
	}
	pauseTimer := func() {
		timerMu.Lock()
		timerGen++
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		timerMu.Unlock()
		_ = raw.SetDeadline(time.Time{})
	}
	stopTimer := func() {
		timerMu.Lock()
		closed = true
		timerGen++
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		timerMu.Unlock()
	}
	isTimedOut := func() bool {
		timerMu.Lock()
		defer timerMu.Unlock()
		return timedOut
	}

	stopCtx := context.AfterFunc(ctx, closeActive)
	defer func() {
		stopTimer()
		stopCtx()
		_ = raw.Close()
	}()

	startTimer()
	verify := buildVerify(func(waiting bool) {
		if waiting {
			// Pause timeout while operator reviews host-key mismatch dialog.
			pauseTimer()
		} else {
			startTimer()
		}
	})
	clientCfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: verify,
	}
	if len(hostKeyAlgos) > 0 {
		clientCfg.HostKeyAlgorithms = hostKeyAlgos
	}
	transport, chans, reqs, err := ssh.NewClientConn(raw, endpoint, clientCfg)
	if err != nil {
		if isTimedOut() && ctx.Err() == nil {
			return "", fmt.Errorf("SSH 握手超时 (%s): %w", timeout, context.DeadlineExceeded)
		}
		return "", err
	}
	c := ssh.NewClient(transport, chans, reqs)
	timerMu.Lock()
	client = c
	alreadyTimedOut := timedOut
	timerMu.Unlock()
	defer func() {
		timerMu.Lock()
		client = nil
		timerMu.Unlock()
		_ = c.Close()
	}()
	if alreadyTimedOut {
		return "", fmt.Errorf("SSH 握手超时 (%s): %w", timeout, context.DeadlineExceeded)
	}
	startTimer()

	s, err := c.NewSession()
	if err != nil {
		if isTimedOut() && ctx.Err() == nil {
			return "", fmt.Errorf("SSH 会话超时 (%s): %w", timeout, context.DeadlineExceeded)
		}
		return "", err
	}
	timerMu.Lock()
	session = s
	alreadyTimedOut = timedOut
	timerMu.Unlock()
	defer func() {
		timerMu.Lock()
		session = nil
		timerMu.Unlock()
		_ = s.Close()
	}()
	if alreadyTimedOut {
		return "", fmt.Errorf("SSH 会话超时 (%s): %w", timeout, context.DeadlineExceeded)
	}

	var stdout, stderr bytes.Buffer
	s.Stdout = &stdout
	s.Stderr = &stderr
	if stdin != "" {
		s.Stdin = strings.NewReader(stdin)
	}
	if err := s.Run(command); err != nil {
		if isTimedOut() && ctx.Err() == nil {
			return stdout.String(), fmt.Errorf("SSH 命令超时 (%s): %w", timeout, context.DeadlineExceeded)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func runOnBastionLink(ctx context.Context, link *poolLink, command, stdin string, timeout time.Duration) (string, string, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := runCtx.Err(); err != nil {
		return "", "", -1, err
	}
	stopOpen := context.AfterFunc(runCtx, link.close)
	session, err := link.client.NewSession()
	stopOpen()
	if runCtx.Err() != nil {
		if session != nil {
			_ = session.Close()
		}
		return "", "", -1, runCtx.Err()
	}
	if err != nil {
		return "", "", -1, err
	}
	defer session.Close()
	stopRun := watchOperation(runCtx, link, session, false)
	defer stopRun()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr
	if stdin != "" {
		session.Stdin = strings.NewReader(stdin)
	}
	err = session.Run(command)
	if err == nil {
		return stdout.String(), stderr.String(), 0, nil
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), stderr.String(), exitErr.ExitStatus(), nil
	}
	if runCtx.Err() != nil {
		return stdout.String(), stderr.String(), -1, runCtx.Err()
	}
	return stdout.String(), stderr.String(), -1, err
}

func ensureBastionPubKey(ctx context.Context, link *poolLink, autoGen bool) (string, error) {
	gen := "0"
	if autoGen {
		gen = "1"
	}
	script := fmt.Sprintf(`set -e
umask 077
mkdir -p "$HOME/.ssh"
chmod 700 "$HOME/.ssh"
for k in "$HOME/.ssh/id_ed25519.pub" "$HOME/.ssh/id_rsa.pub" "$HOME/.ssh/id_ecdsa.pub"; do
  if [ -s "$k" ]; then
    head -n 1 "$k"
    exit 0
  fi
done
if [ "%s" = "1" ]; then
  ssh-keygen -t ed25519 -N "" -f "$HOME/.ssh/id_ed25519" >/dev/null
  head -n 1 "$HOME/.ssh/id_ed25519.pub"
  exit 0
fi
echo "__NO_BASTION_KEY__" >&2
exit 1
`, gen)
	stdout, stderr, code, err := runOnBastionLink(ctx, link, "sh -s", script, sshProvisionTimeout)
	if err != nil {
		return "", fmt.Errorf("读取跳板机公钥失败: %w", err)
	}
	if code != 0 {
		if strings.Contains(stderr, "__NO_BASTION_KEY__") {
			return "", errors.New("跳板机未找到 SSH 公钥（可勾选自动生成密钥）")
		}
		return "", fmt.Errorf("读取或生成跳板机公钥失败: %s", strings.TrimSpace(stderr))
	}
	line := strings.TrimSpace(stdout)
	if _, _, _, _, parseErr := ssh.ParseAuthorizedKey([]byte(line)); parseErr != nil {
		return "", fmt.Errorf("跳板机公钥格式无效: %w", parseErr)
	}
	return line, nil
}

type resolvedHopTarget struct {
	sshTarget       string
	hostname        string
	port            int
	explicitPort    bool
	user            string
	hostKeyAlias    string
	knownHostsFile  string
	knownHostsFiles []string
	knownHostsErr   error
	hostKeyAlgos    []string
	hostKeyAlgosSet bool
	caSigAlgos      []string
	caSigAlgosSet   bool
}

func shouldPassBastionSSHPort(port int, explicitPort bool) bool {
	return port > 0 && (explicitPort || port != 22)
}

func bastionResolveArgs(targetHost string, port int, explicitPort bool, user string) []string {
	args := []string{"ssh", "-G"}
	if shouldPassBastionSSHPort(port, explicitPort) {
		args = append(args, "-p", strconv.Itoa(port))
	}
	if user != "" {
		args = append(args, "-l", shellQuote(user))
	}
	args = append(args, "--", shellQuote(targetHost))
	return args
}

func resolveBastionTarget(ctx context.Context, link *poolLink, targetHost string, port int, explicitPort bool, user string) resolvedHopTarget {
	out := resolvedHopTarget{
		sshTarget:    targetHost,
		hostname:     targetHost,
		port:         port,
		explicitPort: explicitPort,
		user:         user,
	}
	if out.port <= 0 {
		out.port = 22
	}
	args := bastionResolveArgs(targetHost, port, explicitPort, user)
	stdout, _, code, err := runOnBastionLink(ctx, link, strings.Join(args, " "), "", 8*time.Second)
	if err != nil || code != 0 {
		return out
	}
	for _, line := range strings.Split(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		key := strings.ToLower(fields[0])
		if key == "hostkeyalgorithms" {
			out.hostKeyAlgosSet = true
			out.hostKeyAlgos = nil
			if len(fields) >= 2 {
				for _, a := range strings.Split(fields[1], ",") {
					a = strings.TrimSpace(a)
					if a != "" {
						out.hostKeyAlgos = append(out.hostKeyAlgos, a)
					}
				}
			}
			continue
		}
		if key == "casignaturealgorithms" {
			out.caSigAlgosSet = true
			out.caSigAlgos = nil
			if len(fields) >= 2 {
				for _, a := range strings.Split(fields[1], ",") {
					a = strings.TrimSpace(a)
					if a != "" {
						out.caSigAlgos = append(out.caSigAlgos, a)
					}
				}
			}
			continue
		}
		if len(fields) < 2 {
			continue
		}
		switch key {
		case "hostname":
			out.hostname = fields[1]
		case "port":
			if p, convErr := strconv.Atoi(fields[1]); convErr == nil && p > 0 && p <= 65535 {
				out.port = p
			}
		case "user":
			if out.user == "" {
				out.user = fields[1]
			}
		case "hostkeyalias":
			if fields[1] != "" && !strings.EqualFold(fields[1], "none") {
				out.hostKeyAlias = fields[1]
			}
		case "userknownhostsfile":
			rawVal := strings.TrimSpace(trimmed[len(fields[0]):])
			files, khErr := resolveBastionKnownHostsFiles(rawVal)
			if khErr != nil {
				out.knownHostsErr = khErr
				out.knownHostsFiles = nil
				out.knownHostsFile = ""
			} else if len(files) > 0 {
				out.knownHostsErr = nil
				out.knownHostsFiles = files
				out.knownHostsFile = files[0]
			}
		}
	}
	return out
}

type parsedKnownHostsEntry struct {
	text           string
	ambiguousMerge bool
	split          []string
}

func isDefaultOpenSSHUserKnownHostsPrimary(p string) bool {
	if p == "" {
		return false
	}
	norm := strings.ReplaceAll(p, "\\", "/")
	if norm == "~/.ssh/known_hosts" {
		return true
	}
	if !strings.HasSuffix(norm, "/.ssh/known_hosts") {
		return false
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "~/") {
		return true
	}
	if len(norm) >= 3 && ((norm[0] >= 'A' && norm[0] <= 'Z') || (norm[0] >= 'a' && norm[0] <= 'z')) && norm[1] == ':' && norm[2] == '/' {
		return true
	}
	return false
}

// splitDefaultOpenSSHUserKnownHostsPair recognizes OpenSSH's built-in default
// UserKnownHostsFile pair (`~/.ssh/known_hosts ~/.ssh/known_hosts2` or the
// ssh -G tilde-expanded `<HOME>/.ssh/known_hosts <HOME>/.ssh/known_hosts2`,
// including $HOME directories that contain spaces).
func splitDefaultOpenSSHUserKnownHostsPair(s string) ([]string, bool) {
	if len(s) < 4 || (len(s)-2)%2 != 0 {
		return nil, false
	}
	half := (len(s) - 2) / 2
	if s[half] != ' ' && s[half] != '\t' {
		return nil, false
	}
	p1 := s[:half]
	p2 := s[half+1:]
	if p2 != p1+"2" || !isDefaultOpenSSHUserKnownHostsPrimary(p1) {
		return nil, false
	}
	return []string{p1, p2}, true
}

func parseSSHUserKnownHostsEntries(rawValue string) []parsedKnownHostsEntry {
	s := strings.TrimSpace(rawValue)
	if s == "" {
		return nil
	}
	type tokenSpan struct {
		start  int
		end    int
		text   string
		quoted bool
	}
	var spans []tokenSpan
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		if s[i] == '"' || s[i] == '\'' {
			q := s[i]
			i++
			valStart := i
			for i < len(s) && s[i] != q {
				i++
			}
			text := s[valStart:i]
			closed := false
			if i < len(s) && s[i] == q {
				i++
				closed = true
			}
			spans = append(spans, tokenSpan{start: start, end: i, text: text, quoted: closed})
			continue
		}
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		spans = append(spans, tokenSpan{start: start, end: i, text: s[start:i]})
	}
	if len(spans) == 0 {
		return nil
	}

	var rawEntries []parsedKnownHostsEntry
	appendEntry := func(text string) {
		text = strings.TrimSpace(text)
		if text == "" || strings.EqualFold(text, "none") || text == "/dev/null" {
			return
		}
		rawEntries = append(rawEntries, parsedKnownHostsEntry{text: text})
	}

	if len(spans) == 1 {
		appendEntry(spans[0].text)
		return rawEntries
	}

	allQuoted := true
	allUnquoted := true
	tokenTexts := make([]string, 0, len(spans))
	for _, sp := range spans {
		if sp.quoted {
			allUnquoted = false
		} else {
			allQuoted = false
		}
		tokenTexts = append(tokenTexts, sp.text)
	}

	// OpenSSH `ssh -G` strips quotes when printing UserKnownHostsFile, making
	// a single quoted path containing spaces (e.g. `"/tmp/cache /trust"`)
	// byte-for-byte identical to multiple paths (`/tmp/cache /trust`).
	// Only accept multi-token values when every token is explicitly quoted or
	// when the unquoted output is OpenSSH's exact built-in default pair
	// (either literal `~/` or tilde-expanded `<HOME>/.ssh/known_hosts{,2}`).
	if allQuoted {
		for _, tok := range tokenTexts {
			appendEntry(tok)
		}
		return rawEntries
	}
	if allUnquoted {
		if defPair, ok := splitDefaultOpenSSHUserKnownHostsPair(s); ok {
			for _, tok := range defPair {
				appendEntry(tok)
			}
			return rawEntries
		}
	}

	return []parsedKnownHostsEntry{{
		text:           s,
		ambiguousMerge: true,
		split:          tokenTexts,
	}}
}

// normalizeBastionKnownHostsPath removes only redundant '/' and '.' segments
// without collapsing '..' (which can change resolution across symlinked dirs).
func normalizeBastionKnownHostsPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	prefix := ""
	rest := p
	switch {
	case p == "~" || p == "~/":
		return "~"
	case strings.HasPrefix(p, "~/"):
		prefix = "~/"
		rest = strings.TrimPrefix(p, "~/")
	case strings.HasPrefix(p, "/"):
		prefix = "/"
		rest = strings.TrimLeft(p, "/")
	}
	var parts []string
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		switch prefix {
		case "~/":
			return "~"
		case "/":
			return "/"
		default:
			return "."
		}
	}
	return prefix + strings.Join(parts, "/")
}

func resolveBastionKnownHostsFiles(rawValue string) ([]string, error) {
	entries := parseSSHUserKnownHostsEntries(rawValue)
	if len(entries) == 0 {
		return nil, nil
	}
	var out []string
	var seen []string
	for _, e := range entries {
		if e.ambiguousMerge {
			return nil, fmt.Errorf(
				"跳板机 ssh -G 返回的 UserKnownHostsFile (%q) 存在歧义：无法区分包含空格的单个路径 %q 与多个路径 %v，请在跳板机 SSH 配置中避免在 UserKnownHostsFile 路径里使用空格并改用显式路径（如 ~/... 或 /...）",
				rawValue, e.text, e.split,
			)
		}
		norm := normalizeBastionKnownHostsPath(e.text)
		if !slices.Contains(seen, norm) {
			seen = append(seen, norm)
			out = append(out, e.text)
		}
	}
	return out, nil
}

func bastionKnownHostSpec(host string, port int) string {
	if port > 0 && port != 22 {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return host
}

func bastionKnownHostSpecs(target resolvedHopTarget) []string {
	if target.hostKeyAlias != "" {
		return []string{target.hostKeyAlias}
	}
	primary := bastionKnownHostSpec(target.hostname, target.port)
	specs := []string{primary}
	if target.sshTarget != "" && target.sshTarget != target.hostname {
		alt := bastionKnownHostSpec(target.sshTarget, target.port)
		if alt != primary {
			specs = append(specs, alt)
		}
	}
	return specs
}

func isDefaultBastionKnownHostsPath(p string) bool {
	norm := normalizeBastionKnownHostsPath(p)
	return norm == "" || norm == "~/.ssh/known_hosts"
}

func bastionKnownHostsPathExprFor(path string) string {
	if isDefaultBastionKnownHostsPath(path) {
		return `"$HOME/.ssh/known_hosts"`
	}
	if strings.HasPrefix(path, "~/") {
		return `"$HOME/"` + shellQuote(strings.TrimPrefix(path, "~/"))
	}
	return shellQuote(path)
}

func bastionPrimaryKnownHostsFile(target resolvedHopTarget) string {
	return bastionKnownHostsCheckFiles(target)[0]
}

func bastionKnownHostsPathExpr(target resolvedHopTarget) string {
	return bastionKnownHostsPathExprFor(bastionPrimaryKnownHostsFile(target))
}

func bastionKnownHostsLockExprFor(path string) string {
	if isDefaultBastionKnownHostsPath(path) {
		return `"$d/.known_hosts.remote-mcp.lock"`
	}
	return `"$d/.$(basename -- "$f").remote-mcp.lock"`
}

func bastionKnownHostsLockExpr(target resolvedHopTarget) string {
	return bastionKnownHostsLockExprFor(bastionPrimaryKnownHostsFile(target))
}

func bastionKnownHostsCheckFiles(target resolvedHopTarget) []string {
	if len(target.knownHostsFiles) > 0 {
		out := make([]string, 0, len(target.knownHostsFiles))
		seen := make([]string, 0, len(target.knownHostsFiles))
		for _, f := range target.knownHostsFiles {
			if f == "" || strings.EqualFold(f, "none") || f == "/dev/null" {
				continue
			}
			norm := normalizeBastionKnownHostsPath(f)
			if !slices.Contains(seen, norm) {
				seen = append(seen, norm)
				out = append(out, f)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if target.knownHostsFile != "" {
		return []string{target.knownHostsFile}
	}
	return []string{"~/.ssh/known_hosts"}
}

func bastionKnownHostsCheckExprs(target resolvedHopTarget) []string {
	files := bastionKnownHostsCheckFiles(target)
	exprs := make([]string, 0, len(files))
	for _, f := range files {
		exprs = append(exprs, bastionKnownHostsPathExprFor(f))
	}
	return exprs
}

func bastionKnownHostsLocation(bastionName string, target resolvedHopTarget) string {
	return "跳板机 " + bastionName + " (" + bastionPrimaryKnownHostsFile(target) + ")"
}

func buildBastionCheckKnownHostCmd(target resolvedHopTarget) string {
	specs := bastionKnownHostSpecs(target)
	exprs := bastionKnownHostsCheckExprs(target)
	var cmds []string
	for _, expr := range exprs {
		cmds = append(cmds, `f=`+expr)
		cmds = append(cmds, `if [ -f "$f" ]; then`)
		for _, spec := range specs {
			cmds = append(cmds, fmt.Sprintf(`  ssh-keygen -F %s -f "$f" 2>/dev/null || true`, shellQuote(spec)))
		}
		cmds = append(cmds, `fi`)
	}
	return strings.Join(cmds, "\n")
}

// checkBastionKnownHost verifies the server key against the bastion's known_hosts
// across HostKeyAlias (when configured) or both resolved hostname and SSH alias.
func checkBastionKnownHost(ctx context.Context, link *poolLink, target resolvedHopTarget, serverKey ssh.PublicKey) (bool, string, error) {
	return checkBastionKnownHostKeys(ctx, link, target, []ssh.PublicKey{serverKey})
}

func bastionHostCertSpecs(target resolvedHopTarget) []string {
	if target.hostKeyAlias != "" {
		return []string{target.hostKeyAlias}
	}
	if target.hostname != "" {
		return []string{bastionKnownHostSpec(target.hostname, target.port)}
	}
	return nil
}

func bastionHostCertPrincipalAddrs(target resolvedHopTarget) []string {
	port := target.port
	if port <= 0 {
		port = 22
	}
	portStr := strconv.Itoa(port)
	if target.hostKeyAlias != "" {
		return []string{net.JoinHostPort(target.hostKeyAlias, portStr)}
	}
	if target.hostname != "" {
		return []string{net.JoinHostPort(target.hostname, portStr)}
	}
	return nil
}

func checkBastionKnownHostKeys(ctx context.Context, link *poolLink, target resolvedHopTarget, serverKeys []ssh.PublicKey) (bool, string, error) {
	if target.knownHostsErr != nil {
		return false, "", target.knownHostsErr
	}
	stdout, _, _, err := runOnBastionLink(ctx, link, buildBastionCheckKnownHostCmd(target), "", 8*time.Second)
	if err != nil {
		return false, "", err
	}
	specs := bastionKnownHostSpecs(target)
	certSpecs := bastionHostCertSpecs(target)
	var (
		plainKeys   []ssh.PublicKey
		caKeys      []ssh.PublicKey
		revokedKeys [][]byte
	)
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "@") {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			marker := fields[0]
			isCA := strings.EqualFold(marker, knownHostCertAuthorityMarker)
			isRev := strings.EqualFold(marker, knownHostRevokedMarker)
			if !isCA && !isRev {
				continue
			}
			if isCA {
				if !knownHostLineMatchesCandidates(fields[1], certSpecs) {
					continue
				}
			} else if !knownHostLineMatchesCandidates(fields[1], specs) {
				continue
			}
			keyBytes, decErr := base64.StdEncoding.DecodeString(fields[3])
			if decErr != nil {
				continue
			}
			pk, parseErr := ssh.ParsePublicKey(keyBytes)
			if parseErr != nil {
				continue
			}
			if isCA {
				caKeys = append(caKeys, pk)
			} else {
				revokedKeys = append(revokedKeys, pk.Marshal())
			}
			continue
		}
		// known_hosts line format: <host> <type> <base64> [comment]
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		keyBytes, decErr := base64.StdEncoding.DecodeString(fields[2])
		if decErr != nil {
			continue
		}
		pk, parseErr := ssh.ParsePublicKey(keyBytes)
		if parseErr != nil {
			continue
		}
		plainKeys = append(plainKeys, pk)
	}

	isRevoked := func(pk ssh.PublicKey) bool {
		if pk == nil || len(revokedKeys) == 0 {
			return false
		}
		b := pk.Marshal()
		for _, rb := range revokedKeys {
			if bytes.Equal(b, rb) {
				return true
			}
		}
		return false
	}

	var (
		plainServerBytes [][]byte
		certCount        int
		plainCount       int
		revokedPlain     int
		lastCertErr      error
	)
	principalAddrs := bastionHostCertPrincipalAddrs(target)
	for _, sk := range serverKeys {
		if sk == nil {
			continue
		}
		if cert, ok := sk.(*ssh.Certificate); ok {
			certCount++
			if isRevoked(cert) || isRevoked(cert.Key) || isRevoked(cert.SignatureKey) {
				return false, "", errors.New("目标主机密钥已被跳板机 known_hosts 吊销 (@revoked)")
			}
			if target.caSigAlgosSet || len(target.caSigAlgos) > 0 {
				if cert.Signature == nil || !slices.Contains(target.caSigAlgos, cert.Signature.Format) {
					sigAlg := ""
					if cert.Signature != nil {
						sigAlg = cert.Signature.Format
					}
					lastCertErr = fmt.Errorf("主机证书的 CA 签名算法 (%s) 不在跳板机 CASignatureAlgorithms 允许列表中", sigAlg)
					continue
				}
			}
			checker := &ssh.CertChecker{
				IsHostAuthority: func(auth ssh.PublicKey, _ string) bool {
					if auth == nil {
						return false
					}
					authBytes := auth.Marshal()
					for _, ca := range caKeys {
						if bytes.Equal(authBytes, ca.Marshal()) {
							return true
						}
					}
					return false
				},
				IsRevoked: func(c *ssh.Certificate) bool {
					return isRevoked(c) || isRevoked(c.Key) || isRevoked(c.SignatureKey)
				},
			}
			if len(principalAddrs) == 0 {
				lastCertErr = errors.New("目标主机标识为空")
				continue
			}
			for _, addr := range principalAddrs {
				if checkErr := checker.CheckHostKey(addr, nil, cert); checkErr == nil {
					return true, "", nil
				} else {
					lastCertErr = checkErr
				}
			}
			continue
		}
		plainCount++
		if isRevoked(sk) {
			revokedPlain++
			continue
		}
		plainServerBytes = append(plainServerBytes, sk.Marshal())
	}

	if certCount > 0 && plainCount == 0 {
		if lastCertErr == nil {
			lastCertErr = errors.New("主机证书未被跳板机 known_hosts 中的 @cert-authority 信任")
		}
		return false, "", fmt.Errorf("跳板机 known_hosts 主机证书校验失败: %w", lastCertErr)
	}
	if plainCount > 0 && revokedPlain == plainCount {
		return false, "", errors.New("目标主机密钥已被跳板机 known_hosts 吊销 (@revoked)")
	}

	oldFP := ""
	for _, pk := range plainKeys {
		pkBytes := pk.Marshal()
		for _, sb := range plainServerBytes {
			if bytes.Equal(pkBytes, sb) {
				return true, "", nil
			}
		}
		if oldFP == "" {
			oldFP = ssh.FingerprintSHA256(pk)
		}
	}
	if len(plainKeys) == 0 {
		return false, "", nil
	}
	return false, oldFP, nil
}

func caKeyAllowedBySigAlgos(pk ssh.PublicKey, caSigAlgos []string, caSigAlgosSet bool) bool {
	if pk == nil {
		return false
	}
	if !caSigAlgosSet && len(caSigAlgos) == 0 {
		return true
	}
	kt := pk.Type()
	if kt == ssh.KeyAlgoRSA {
		return slices.Contains(caSigAlgos, ssh.KeyAlgoRSASHA512) ||
			slices.Contains(caSigAlgos, ssh.KeyAlgoRSASHA256) ||
			slices.Contains(caSigAlgos, ssh.KeyAlgoRSA)
	}
	return slices.Contains(caSigAlgos, kt)
}

func bastionKnownHostKeyTypes(ctx context.Context, link *poolLink, target resolvedHopTarget) []string {
	if target.knownHostsErr != nil {
		return nil
	}
	stdout, _, _, err := runOnBastionLink(ctx, link, buildBastionCheckKnownHostCmd(target), "", 8*time.Second)
	if err != nil {
		return nil
	}
	certSpecs := bastionHostCertSpecs(target)
	var types []string
	hasCertAuthority := false
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "@") {
			fields := strings.Fields(line)
			if len(fields) >= 4 && strings.EqualFold(fields[0], knownHostCertAuthorityMarker) && knownHostLineMatchesCandidates(fields[1], certSpecs) {
				if keyBytes, decErr := base64.StdEncoding.DecodeString(fields[3]); decErr == nil {
					if pk, parseErr := ssh.ParsePublicKey(keyBytes); parseErr == nil && caKeyAllowedBySigAlgos(pk, target.caSigAlgos, target.caSigAlgosSet) {
						hasCertAuthority = true
					}
				}
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		keyBytes, decErr := base64.StdEncoding.DecodeString(fields[2])
		if decErr != nil {
			continue
		}
		pk, parseErr := ssh.ParsePublicKey(keyBytes)
		if parseErr != nil {
			continue
		}
		if kt := pk.Type(); kt != "" && !slices.Contains(types, kt) {
			types = append(types, kt)
		}
	}
	if hasCertAuthority {
		types = append([]string{knownHostCertAuthorityMarker}, types...)
	}
	return types
}

const (
	bastionKnownHostsMissingSentinel = "__MISSING__"
	maxBastionKnownHostsRetries      = 4
)

func bastionKnownHostsTrapScript(lockExpr string) string {
	return `__lkf=` + lockExpr + `
__lkd=""
__lk_reclaim=""
__lk_held=0
__cleanup() {
  if [ -n "${tmp:-}" ]; then rm -f -- "$tmp"; fi
  if [ "$__lk_held" = 1 ]; then
    rm -f -- "$__lkf" || true
    exec 9>&- 2>/dev/null || true
    __lk_held=0
  fi
  if [ -n "$__lkd" ]; then
    rm -f -- "$__lkd/pid" 2>/dev/null || true
    rmdir -- "$__lkd" 2>/dev/null || true
    __lkd=""
  fi
  if [ -n "$__lk_reclaim" ]; then
    rm -f -- "$__lk_reclaim/pid" 2>/dev/null || true
    rmdir -- "$__lk_reclaim" 2>/dev/null || true
    __lk_reclaim=""
  fi
}
trap '__cleanup' EXIT
trap '__cleanup; exit 130' INT
trap '__cleanup; exit 143' TERM
`
}

func bastionKnownHostsAcquireLockScript() string {
	return `if command -v flock >/dev/null 2>&1 && [ -e /proc/self/fd/0 ] && stat -c '%d:%i' -L /proc/self/fd/0 >/dev/null 2>&1; then
  __n=0
  while [ "$__n" -lt 60 ]; do
    exec 9>>"$__lkf"
    flock 9
    __i1=$(stat -c '%d:%i' -- "$__lkf" 2>/dev/null || true)
    __i2=$(stat -c '%d:%i' -L /proc/self/fd/0 <&9 2>/dev/null || true)
    if [ -n "$__i1" ] && [ "$__i1" = "$__i2" ]; then
      __lk_held=1
      break
    fi
    exec 9>&- 2>/dev/null || true
    __n=$((__n + 1))
  done
  [ "$__lk_held" = 1 ] || exit 1
else
  ` + shellMkdirLockLoopScript() + `
fi
`
}

func buildBastionReplaceKnownHostScript(origHash string) string {
	return buildBastionReplaceKnownHostScriptForTarget(resolvedHopTarget{}, origHash)
}

func buildBastionReplaceKnownHostScriptForTarget(target resolvedHopTarget, origHash string) string {
	return buildBastionReplaceKnownHostScriptForTargetWithPrimary(target, "", origHash)
}

func buildBastionReplaceKnownHostScriptForTargetWithPrimary(target resolvedHopTarget, primaryPath, origHash string) string {
	var casCheck string
	if origHash == bastionKnownHostsMissingSentinel {
		casCheck = `if [ -e "$f" ]; then exit 42; fi
`
	} else {
		casCheck = shellVerifySHA256Script("$f", origHash) + "\n"
	}
	sameFileEarlyCheck := ""
	sameFileLockedCheck := ""
	if primaryPath != "" {
		sameFileEarlyCheck = `pf=` + bastionKnownHostsPathExprFor(primaryPath) + `
if [ "$f" -ef "$pf" ] 2>/dev/null; then exit 0; fi
`
		sameFileLockedCheck = `if [ "$f" -ef "$pf" ] 2>/dev/null; then exit 0; fi
`
	}
	return `set -e
umask 077
f=` + bastionKnownHostsPathExpr(target) + `
` + sameFileEarlyCheck + `d=$(dirname -- "$f")
mkdir -p "$d"
tmp=$(mktemp "$d/.known_hosts.XXXXXX")
` + bastionKnownHostsTrapScript(bastionKnownHostsLockExpr(target)) + `cat > "$tmp"
chmod 600 "$tmp"
` + bastionKnownHostsAcquireLockScript() + sameFileLockedCheck + casCheck + `mv -f -- "$tmp" "$f"
`
}

func buildBastionAppendKnownHostScript(keyLine string) string {
	return buildBastionAppendKnownHostScriptForTarget(resolvedHopTarget{}, keyLine)
}

func buildBastionAppendKnownHostScriptForTarget(target resolvedHopTarget, keyLine string) string {
	return fmt.Sprintf(`set -e
umask 077
f=%s
d=$(dirname -- "$f")
mkdir -p "$d"
tmp=""
%s%stouch "$f"
chmod 600 "$f"
if [ -s "$f" ] && [ -n "$(tail -c 1 "$f")" ]; then
  printf '\n' >> "$f"
fi
printf '%%s\n' %s >> "$f"
`, bastionKnownHostsPathExpr(target), bastionKnownHostsTrapScript(bastionKnownHostsLockExpr(target)), bastionKnownHostsAcquireLockScript(), shellQuote(keyLine))
}

func replaceBastionKnownHost(ctx context.Context, link *poolLink, target resolvedHopTarget, serverKey ssh.PublicKey) error {
	if target.knownHostsErr != nil {
		return target.knownHostsErr
	}
	specs := bastionKnownHostSpecs(target)
	files := bastionKnownHostsCheckFiles(target)
	literalSpecs := target.hostKeyAlias != ""
	// Update the primary file FIRST so a failure (e.g. read-only primary file)
	// never leaves secondary UserKnownHostsFile entries stripped.
	if err := replaceBastionKnownHostFile(ctx, link, files[0], "", specs, serverKey, true, literalSpecs); err != nil {
		return err
	}
	for _, secFile := range files[1:] {
		if err := replaceBastionKnownHostFile(ctx, link, secFile, files[0], specs, serverKey, false, literalSpecs); err != nil {
			return err
		}
	}
	return nil
}

func replaceBastionKnownHostFile(ctx context.Context, link *poolLink, filePath, primaryPath string, specs []string, serverKey ssh.PublicKey, appendNew bool, literalSpecs bool) error {
	fileTarget := resolvedHopTarget{knownHostsFile: filePath}
	readCmd := `f=` + bastionKnownHostsPathExpr(fileTarget) + `; `
	if primaryPath != "" {
		readCmd += `pf=` + bastionKnownHostsPathExprFor(primaryPath) + `; if [ "$f" -ef "$pf" ] 2>/dev/null; then exit 4; fi; `
	}
	readCmd += `if [ ! -e "$f" ]; then exit 3; fi; cat -- "$f"`
	for attempt := 0; attempt < maxBastionKnownHostsRetries; attempt++ {
		existing, stderr, code, err := runOnBastionLink(ctx, link, readCmd, "", 10*time.Second)
		if err != nil {
			return err
		}
		if code == 4 && primaryPath != "" {
			return nil
		}
		origHash := bastionKnownHostsMissingSentinel
		if code == 3 {
			if !appendNew {
				return nil
			}
			existing = ""
		} else if code != 0 {
			return fmt.Errorf("读取跳板机 known_hosts 失败: %s", strings.TrimSpace(stderr))
		} else {
			sum := sha256.Sum256([]byte(existing))
			origHash = hex.EncodeToString(sum[:])
		}
		var updated string
		if appendNew {
			updated, err = replaceKnownHostsContentWithOptions(existing, nil, specs, specs, serverKey, literalSpecs)
			if err != nil {
				return fmt.Errorf("更新跳板机 known_hosts 失败: %w", err)
			}
		} else {
			var changed bool
			updated, changed, err = stripKnownHostsContent(existing, specs)
			if err != nil {
				return fmt.Errorf("更新跳板机 known_hosts 失败: %w", err)
			}
			if !changed {
				return nil
			}
		}
		writeScript := buildBastionReplaceKnownHostScriptForTargetWithPrimary(fileTarget, primaryPath, origHash)
		_, stderr, code, err = runOnBastionLink(ctx, link, "sh -c "+shellQuote(writeScript), updated, 10*time.Second)
		if err != nil {
			return err
		}
		if code == 42 {
			if attempt+1 < maxBastionKnownHostsRetries {
				continue
			}
			return errors.New("更新跳板机 known_hosts 失败: 并发修改冲突，请重试")
		}
		if code != 0 {
			return fmt.Errorf("更新跳板机 known_hosts 失败: %s", strings.TrimSpace(stderr))
		}
		return nil
	}
	return errors.New("更新跳板机 known_hosts 失败: 并发修改冲突，请重试")
}

func appendBastionKnownHost(ctx context.Context, link *poolLink, target resolvedHopTarget, serverKey ssh.PublicKey) error {
	if target.knownHostsErr != nil {
		return target.knownHostsErr
	}
	specs := bastionKnownHostSpecs(target)
	keyLine := formatKnownHostEntryLine(specs, serverKey, target.hostKeyAlias != "")
	script := buildBastionAppendKnownHostScriptForTarget(target, keyLine)
	_, stderr, code, err := runOnBastionLink(ctx, link, "sh -s", script, 10*time.Second)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("写入跳板机 known_hosts 失败: %s", strings.TrimSpace(stderr))
	}
	return nil
}

func isUnsupportedStrictHostKeyOption(output string) bool {
	low := strings.ToLower(output)
	return strings.Contains(low, "unsupported option") || strings.Contains(low, "bad configuration option")
}

func bastionVerifyArgs(target resolvedHopTarget, strictOpt string) []string {
	args := []string{
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "StrictHostKeyChecking=" + strictOpt,
		"-o", "UpdateHostKeys=no",
		"-o", "CheckHostIP=no",
	}
	if shouldPassBastionSSHPort(target.port, target.explicitPort) {
		args = append(args, "-p", strconv.Itoa(target.port))
	}
	if target.user != "" {
		args = append(args, "-l", shellQuote(target.user))
	}
	args = append(args, "--", shellQuote(target.sshTarget), "true")
	return args
}

func verifyBastionHopBatch(ctx context.Context, link *poolLink, target resolvedHopTarget) (string, int, error) {
	args := bastionVerifyArgs(target, "yes")
	_, stderr, code, err := runOnBastionLink(ctx, link, strings.Join(args, " "), "", sshProvisionTimeout)
	return stderr, code, err
}

func isBastionUnknownHostKeyError(output string) bool {
	low := strings.ToLower(output)
	if strings.Contains(low, "remote host identification has changed") {
		return false
	}
	return strings.Contains(low, "host key verification failed")
}

func bastionPTYPortArg(target resolvedHopTarget) string {
	if shouldPassBastionSSHPort(target.port, target.explicitPort) {
		return strconv.Itoa(target.port)
	}
	return ""
}

func injectBastionKeyViaPTY(ctx context.Context, link *poolLink, target resolvedHopTarget, password, pubLine string) (string, error) {
	// Fallback when bastion disables AllowTcpForwarding: pass base64-encoded password and pubkey via stdin (never argv).
	pyScript := `import base64, os, pty, select, subprocess, sys, time
pw = base64.b64decode(sys.stdin.readline().strip()).decode("utf-8")
pub = base64.b64decode(sys.stdin.readline().strip()).decode("utf-8")
host = sys.argv[1]
port = sys.argv[2]
user = sys.argv[3]
strict_opt = sys.argv[4]
remote_cmd = (
    "umask 077; d=\"$HOME/.ssh\"; f=\"$d/authorized_keys\"; "
    "mkdir -p \"$d\"; touch \"$f\"; chmod 700 \"$d\"; chmod 600 \"$f\"; "
    "k=" + "'" + pub.replace("'", "'\"'\"'") + "'" + "; "
    "if grep -qxF -e \"$k\" \"$f\"; then echo __PRESENT__; "
    "else [ -s \"$f\" ] && [ -n \"$(tail -c 1 \"$f\")\" ] && printf '\\n' >> \"$f\"; "
    "printf '%s\\n' \"$k\" >> \"$f\"; echo __ADDED__; fi"
)
cmd = [
    "ssh",
    "-o", "ConnectTimeout=10",
    "-o", "ControlMaster=no",
    "-o", "ControlPath=none",
    "-o", "StrictHostKeyChecking=" + strict_opt,
    "-o", "UpdateHostKeys=no",
    "-o", "CheckHostIP=no",
    "-o", "PubkeyAuthentication=no",
    "-o", "PreferredAuthentications=password,keyboard-interactive",
    "-o", "NumberOfPasswordPrompts=1",
]
if port:
    cmd += ["-p", port]
if user:
    cmd += ["-l", user]
cmd += ["--", host, remote_cmd]
master, slave = pty.openpty()
proc = subprocess.Popen(cmd, stdin=slave, stdout=slave, stderr=slave, close_fds=True)
os.close(slave)
buf = b""
sent = False
deadline = time.time() + 18
while time.time() < deadline:
    r, _, _ = select.select([master], [], [], 0.3)
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            break
        if not chunk:
            break
        buf += chunk
        low = buf.lower()
        if not sent and b"password:" in low:
            os.write(master, (pw + "\n").encode("utf-8"))
            sent = True
    if proc.poll() is not None:
        break
rc = proc.wait()
os.close(master)
text = buf.decode("utf-8", errors="replace")
sys.stdout.write(text)
sys.exit(rc)
`
	portArg := bastionPTYPortArg(target)
	stdin := base64.StdEncoding.EncodeToString([]byte(password)) + "\n" +
		base64.StdEncoding.EncodeToString([]byte(pubLine)) + "\n"
	cmd := fmt.Sprintf("python3 -c %s %s %s %s %s",
		shellQuote(pyScript),
		shellQuote(target.sshTarget),
		shellQuote(portArg),
		shellQuote(target.user),
		shellQuote("yes"),
	)
	stdout, stderr, code, err := runOnBastionLink(ctx, link, cmd, stdin, sshProvisionTimeout)
	if err != nil {
		return "", err
	}
	combined := stdout + "\n" + stderr
	if strings.Contains(combined, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
		return "", errors.New("REMOTE HOST IDENTIFICATION HAS CHANGED")
	}
	if code != 0 {
		return "", fmt.Errorf("跳板机交互登录失败 (code %d): %s", code, strings.TrimSpace(combined))
	}
	if strings.Contains(combined, "__ADDED__") {
		return "added", nil
	}
	if strings.Contains(combined, "__PRESENT__") {
		return "present", nil
	}
	return "", fmt.Errorf("未收到预期的 authorized_keys 写入结果: %s", strings.TrimSpace(combined))
}

func bastionKeyscanTypeRank(keyType string) int {
	switch {
	case keyType == ssh.KeyAlgoED25519 || strings.HasPrefix(keyType, "ssh-ed25519"):
		return 0
	case strings.HasPrefix(keyType, "ecdsa-sha2-"):
		return 1
	case keyType == ssh.KeyAlgoRSA || strings.HasPrefix(keyType, "rsa-sha2-"):
		return 2
	default:
		return 3
	}
}

func parseBastionKeyscanKeys(ctx context.Context, link *poolLink, host string, port int) ([]ssh.PublicKey, error) {
	args := []string{"ssh-keyscan", "-T", "6"}
	if port > 0 && port != 22 {
		args = append(args, "-p", strconv.Itoa(port))
	}
	args = append(args, "--", shellQuote(host))
	stdout, _, code, err := runOnBastionLink(ctx, link, strings.Join(args, " "), "", 10*time.Second)
	if err != nil || code != 0 {
		return nil, errors.New("无法通过 ssh-keyscan 获取新主机指纹")
	}
	var keys []ssh.PublicKey
	var seen [][]byte
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		keyBytes, decErr := base64.StdEncoding.DecodeString(fields[2])
		if decErr != nil {
			continue
		}
		pk, parseErr := ssh.ParsePublicKey(keyBytes)
		if parseErr != nil {
			continue
		}
		marshaled := pk.Marshal()
		dup := false
		for _, prev := range seen {
			if bytes.Equal(prev, marshaled) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		seen = append(seen, marshaled)
		keys = append(keys, pk)
	}
	if len(keys) == 0 {
		return nil, errors.New("ssh-keyscan 未返回有效主机公钥")
	}
	slices.SortStableFunc(keys, func(a, b ssh.PublicKey) int {
		return bastionKeyscanTypeRank(a.Type()) - bastionKeyscanTypeRank(b.Type())
	})
	return keys, nil
}

var defaultGoCertHostKeyAlgos = []string{
	ssh.CertAlgoED25519v01,
	ssh.CertAlgoECDSA256v01,
	ssh.CertAlgoECDSA384v01,
	ssh.CertAlgoECDSA521v01,
	ssh.CertAlgoRSASHA512v01,
	ssh.CertAlgoRSASHA256v01,
	ssh.CertAlgoRSAv01,
}

var defaultGoHostKeyAlgos = []string{
	ssh.CertAlgoED25519v01,
	ssh.CertAlgoECDSA256v01,
	ssh.CertAlgoECDSA384v01,
	ssh.CertAlgoECDSA521v01,
	ssh.CertAlgoRSASHA512v01,
	ssh.CertAlgoRSASHA256v01,
	ssh.CertAlgoRSAv01,
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSA,
}

func sshPublicKeyMatchingAlgos(keyType string) []string {
	switch keyType {
	case knownHostCertAuthorityMarker:
		return defaultGoCertHostKeyAlgos
	case ssh.CertAlgoRSAv01:
		return []string{ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSAv01}
	case ssh.KeyAlgoED25519:
		return []string{ssh.KeyAlgoED25519}
	case ssh.KeyAlgoECDSA256:
		return []string{ssh.KeyAlgoECDSA256}
	case ssh.KeyAlgoECDSA384:
		return []string{ssh.KeyAlgoECDSA384}
	case ssh.KeyAlgoECDSA521:
		return []string{ssh.KeyAlgoECDSA521}
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	default:
		if keyType == "" {
			return nil
		}
		return []string{keyType}
	}
}

func selectPreferredBastionKey(keys []ssh.PublicKey, allowedAlgos []string) (ssh.PublicKey, error) {
	var validKeys []ssh.PublicKey
	for _, k := range keys {
		if k != nil {
			validKeys = append(validKeys, k)
		}
	}
	if len(validKeys) == 0 {
		return nil, errors.New("ssh-keyscan 未返回有效主机公钥")
	}
	if len(allowedAlgos) == 0 {
		return validKeys[0], nil
	}
	bestIdx := -1
	bestPos := len(allowedAlgos)
	for i, k := range validKeys {
		matching := sshPublicKeyMatchingAlgos(k.Type())
		for pos, algo := range allowedAlgos {
			if pos >= bestPos {
				break
			}
			if slices.Contains(matching, algo) {
				bestPos = pos
				bestIdx = i
				break
			}
		}
	}
	if bestIdx >= 0 {
		return validKeys[bestIdx], nil
	}
	return nil, errors.New("目标主机返回的公钥类型均不在跳板机允许的 HostKeyAlgorithms 范围内")
}

func filterKeysByAllowedAlgos(keys []ssh.PublicKey, allowedAlgos []string) []ssh.PublicKey {
	if len(keys) == 0 || len(allowedAlgos) == 0 {
		return keys
	}
	var filtered []ssh.PublicKey
	for _, k := range keys {
		if k == nil {
			continue
		}
		for _, a := range sshPublicKeyMatchingAlgos(k.Type()) {
			if slices.Contains(allowedAlgos, a) {
				filtered = append(filtered, k)
				break
			}
		}
	}
	return filtered
}

// prioritizeHostKeyAlgos builds a Go ssh.ClientConfig.HostKeyAlgorithms list
// that honors configuredAlgos (when set) and moves algorithms matching
// trustedKeyTypes already in known_hosts to the front so multi-key hosts do
// not trigger false mismatches while preserving host certificate and fallback
// algorithms for real key-type rotation.
func prioritizeHostKeyAlgos(trustedKeyTypes []string, configuredAlgos []string) ([]string, error) {
	if len(trustedKeyTypes) == 0 && len(configuredAlgos) == 0 {
		return nil, nil
	}
	var base []string
	if len(configuredAlgos) > 0 {
		for _, a := range configuredAlgos {
			if slices.Contains(defaultGoHostKeyAlgos, a) && !slices.Contains(base, a) {
				base = append(base, a)
			}
		}
		if len(base) == 0 {
			return nil, fmt.Errorf("跳板机 HostKeyAlgorithms (%s) 与 Go SSH 支持的主机密钥算法无交集", strings.Join(configuredAlgos, ","))
		}
	} else {
		base = append([]string(nil), defaultGoHostKeyAlgos...)
	}
	if len(trustedKeyTypes) == 0 {
		return base, nil
	}
	var preferred []string
	for _, kt := range trustedKeyTypes {
		for _, a := range sshPublicKeyMatchingAlgos(kt) {
			if slices.Contains(base, a) && !slices.Contains(preferred, a) {
				preferred = append(preferred, a)
			}
		}
	}
	if len(preferred) == 0 {
		return base, nil
	}
	out := make([]string, 0, len(base))
	out = append(out, preferred...)
	for _, a := range base {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (b *desktopBackend) SetupSSHKeys(
	ctx context.Context,
	req desktop.SSHKeySetupRequest,
	confirm desktop.HostKeyConfirmFunc,
	progress func(desktop.SSHKeyTargetResult),
) (desktop.SSHKeySetupSummary, error) {
	var summary desktop.SSHKeySetupSummary
	if len(req.Targets) == 0 {
		return summary, errors.New("请至少选择一个或导入一个目标节点")
	}
	if req.Mode != sshModeLocalDirect && req.Mode != sshModeLocalBastion && req.Mode != sshModeBastionHop {
		return summary, fmt.Errorf("不支持的免密模式: %q", req.Mode)
	}
	if req.DefaultPort <= 0 {
		req.DefaultPort = 22
	}
	if req.ConfigAccess == "" {
		req.ConfigAccess = "full"
	}
	if req.ConfigAuth == "" {
		req.ConfigAuth = "key"
	}

	cfg, cfgErr := loadConfig(b.configFile)
	if cfgErr != nil {
		cfg = &config{Nodes: map[string]node{}, Bastions: map[string]bastionConfig{}}
	}
	explicitPorts := loadExplicitHostPorts(b.configFile)

	summary.Total = len(req.Targets)
	summary.Results = make([]desktop.SSHKeyTargetResult, len(req.Targets))

	// Config-only batch import mode: skip SSH provisioning and directly write config.toml.
	if req.ConfigOnly {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		savedTargets := make([]resolvedSaveTarget, 0, len(req.Targets))
		results := make([]desktop.SSHKeyTargetResult, len(req.Targets))
		for i, t := range req.Targets {
			if err := ctx.Err(); err != nil {
				return summary, err
			}
			res := desktop.SSHKeyTargetResult{
				Alias:       t.Alias,
				Target:      formatTargetLabel(t, req.DefaultPort),
				OK:          true,
				Detail:      "仅写入配置",
				ConfigSaved: true,
			}
			results[i] = res
			savedTargets = append(savedTargets, resolvedSaveTarget{target: t, keyPath: req.KeyPath})
		}
		msg, err := b.upsertNodesToConfig(ctx, req, savedTargets)
		if err != nil {
			return summary, err
		}
		summary.Results = results
		summary.Succeeded = len(results)
		summary.ConfigSaved = len(savedTargets)
		summary.ConfigMsg = msg
		if progress != nil {
			for _, res := range results {
				progress(res)
			}
		}
		return summary, nil
	}

	var (
		localSigner   ssh.Signer
		localPubLine  string
		localKeyPath  string
		bastionLink   *poolLink
		bastionPubKey string
		bastionName   string
		bastionSync   = newBastionKnownHostsSync()
	)

	if req.Mode == sshModeLocalDirect || req.Mode == sshModeLocalBastion {
		var err error
		localSigner, localPubLine, localKeyPath, err = ensureLocalSSHKey(req.KeyPath, req.AutoGenKey)
		if err != nil {
			return summary, err
		}
	}

	if req.Mode == sshModeLocalBastion || req.Mode == sshModeBastionHop {
		service := b.current()
		if service == nil {
			return summary, errors.New("通过跳板机配置免密需要先启动 MCP 服务并连接跳板机")
		}
		bastionName = strings.TrimSpace(req.Bastion)
		if bastionName == "" {
			if _, ok := cfg.Bastions[defaultBastionName]; ok {
				bastionName = defaultBastionName
			} else if len(cfg.Bastions) == 1 {
				for only := range cfg.Bastions {
					bastionName = only
				}
			}
		}
		if bastionName == "" {
			return summary, errors.New("请先选择跳板机")
		}
		link, _, err := service.tools.pool.getBastion(ctx, bastionName)
		if err != nil {
			return summary, fmt.Errorf("连接跳板机 %s 失败: %w", bastionName, err)
		}
		bastionLink = link
		if req.Mode == sshModeBastionHop {
			bastionPubKey, err = ensureBastionPubKey(ctx, bastionLink, req.AutoGenKey)
			if err != nil {
				return summary, err
			}
		}
	}

	localKHPool := newLocalKnownHostsPool(confirm)

	concurrency := 4
	if req.Mode != sshModeLocalDirect {
		concurrency = 3
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var savedTargets []resolvedSaveTarget

	for idx, target := range req.Targets {
		wg.Add(1)
		go func(i int, t desktop.SSHKeyTarget) {
			defer wg.Done()
			if err := take(ctx, sem); err != nil {
				res := desktop.SSHKeyTargetResult{Alias: t.Alias, Target: formatTargetLabel(t, req.DefaultPort), Error: "已取消"}
				mu.Lock()
				summary.Results[i] = res
				summary.Failed++
				mu.Unlock()
				if progress != nil {
					progress(res)
				}
				return
			}
			defer func() { <-sem }()

			res := b.provisionOneTarget(
				ctx, cfg, explicitPorts, req, t,
				localSigner, localPubLine, localKHPool,
				bastionName, bastionLink, bastionPubKey, bastionSync, confirm,
			)
			mu.Lock()
			if res.OK {
				summary.Succeeded++
				if req.SaveToConfig {
					res.ConfigSaved = true
					savedTargets = append(savedTargets, resolvedSaveTarget{target: t, keyPath: localKeyPath})
				}
			} else {
				summary.Failed++
			}
			summary.Results[i] = res
			mu.Unlock()
			if progress != nil {
				progress(res)
			}
		}(idx, target)
	}
	wg.Wait()

	if req.SaveToConfig && len(savedTargets) > 0 {
		saveReq := req
		// Never write plaintext password during a passwordless key-provisioning run.
		saveReq.ConfigAuth = "key"
		saveReq.Password = ""
		msg, err := b.upsertNodesToConfig(context.Background(), saveReq, savedTargets)
		if err != nil {
			summary.ConfigMsg = "免密已完成，但写入 config.toml 失败: " + err.Error()
		} else {
			summary.ConfigSaved = len(savedTargets)
			summary.ConfigMsg = msg
		}
	}
	// Clear cached auth refusals for succeeded nodes so future probes use the newly configured key.
	if service := b.current(); service != nil {
		for _, res := range summary.Results {
			if res.OK && res.Alias != "" {
				service.tools.pool.clearAuth(nodeAuthKey(res.Alias), true)
			}
		}
	}
	return summary, nil
}

func (b *desktopBackend) provisionOneTarget(
	ctx context.Context,
	cfg *config,
	explicitPorts map[string]int,
	req desktop.SSHKeySetupRequest,
	t desktop.SSHKeyTarget,
	localSigner ssh.Signer,
	localPubLine string,
	localKHPool *localKnownHostsPool,
	bastionName string,
	bastionLink *poolLink,
	bastionPubKey string,
	bastionSync *bastionKnownHostsSync,
	confirm desktop.HostKeyConfirmFunc,
) desktop.SSHKeyTargetResult {
	existing, hasExisting := cfg.Nodes[t.Alias]

	host := strings.TrimSpace(t.Host)
	if host == "" && hasExisting {
		if existing.Address != "" {
			host = existing.Address
		} else if existing.Node != "" {
			host = existing.Node
		} else {
			host = t.Alias
		}
	}
	existingVia := ""
	existingPort := 0
	existingExplicitPort := false
	if hasExisting {
		existingVia = existing.Via
		existingPort = int(existing.Port)
		if ep, ok := explicitPorts[t.Alias]; ok {
			existingPort = ep
			existingExplicitPort = true
		} else if existing.Via == "hop" && existing.Port > 0 {
			existingExplicitPort = true
		} else if existing.Via != "hop" && existing.Port > 0 && existing.Port != 22 {
			existingExplicitPort = true
		}
	}
	port, explicitPort := resolveTargetPort(req.Mode, req.DefaultPort, t, existingVia, existingPort, existingExplicitPort)
	user := strings.TrimSpace(req.User)
	if user == "" {
		user = strings.TrimSpace(t.User)
	}
	if user == "" && hasExisting {
		user = existing.User
	}
	password := req.Password
	if password == "" && hasExisting && existing.Password != "" {
		password = existing.Password
	}

	label := formatTargetLabel(desktop.SSHKeyTarget{Alias: t.Alias, Host: host, Port: port}, req.DefaultPort)
	res := desktop.SSHKeyTargetResult{Alias: t.Alias, Target: label}
	if host == "" {
		res.Error = "目标主机地址为空"
		return res
	}

	switch req.Mode {
	case sshModeLocalDirect, sshModeLocalBastion:
		if user == "" {
			res.Error = "未指定登录用户名"
			return res
		}
		endpoint := net.JoinHostPort(host, strconv.Itoa(port))
		dial := func(dialCtx context.Context, addr string) (net.Conn, error) {
			if req.Mode == sshModeLocalBastion {
				return bastionLink.client.DialContext(dialCtx, "tcp", addr)
			}
			return (&net.Dialer{Timeout: sshProvisionTimeout}).DialContext(dialCtx, "tcp", addr)
		}
		khPath := ""
		if hasExisting && existing.KnownHosts != "" {
			khPath = existing.KnownHosts
		}
		localKH := localKHPool.forPath(khPath)
		buildVerify := func(onPrompt func(waiting bool)) ssh.HostKeyCallback {
			return localKH.callback(ctx, label, onPrompt)
		}
		hostKeyAlgos, algoErr := prioritizeHostKeyAlgos(localKH.knownKeyTypes(endpoint), nil)
		if algoErr != nil {
			res.Error = algoErr.Error()
			return res
		}

		// If no password supplied, try verifying whether local key already works.
		if password == "" {
			if _, err := dialAndRunSSH(ctx, dial, endpoint, user, []ssh.AuthMethod{ssh.PublicKeys(localSigner)}, buildVerify, hostKeyAlgos, "true", "", sshProvisionTimeout); err == nil {
				res.OK = true
				res.Detail = "本机密钥免密已生效"
				return res
			}
			res.Error = "未提供目标登录密码，且当前本机密钥尚未免密"
			return res
		}

		// Connect with password and inject local public key.
		out, err := dialAndRunSSH(ctx, dial, endpoint, user, oneShotPasswordAuth(password), buildVerify, hostKeyAlgos, "sh -s", authorizedKeyScript(localPubLine), sshProvisionTimeout)
		if err != nil {
			res.Error = fmt.Sprintf("密码登录或写入公钥失败: %v", err)
			return res
		}
		fields := strings.Fields(out)
		state := ""
		if len(fields) > 0 {
			state = fields[len(fields)-1]
		}
		if state != "added" && state != "present" {
			res.Error = fmt.Sprintf("写入 authorized_keys 返回异常: %s", strings.TrimSpace(out))
			return res
		}
		// Verify key-only login works.
		verifyAlgos, algoErr := prioritizeHostKeyAlgos(localKH.knownKeyTypes(endpoint), nil)
		if algoErr != nil {
			res.Error = algoErr.Error()
			return res
		}
		if _, err := dialAndRunSSH(ctx, dial, endpoint, user, []ssh.AuthMethod{ssh.PublicKeys(localSigner)}, buildVerify, verifyAlgos, "true", "", sshProvisionTimeout); err != nil {
			res.Error = fmt.Sprintf("公钥已写入(%s)，但本机私钥回连验证失败: %v", state, err)
			return res
		}
		res.OK = true
		if state == "present" {
			res.Detail = "本机公钥已存在，免密验证通过"
		} else {
			res.Detail = "本机公钥已写入，免密验证通过"
		}
		return res

	case sshModeBastionHop:
		resolved := resolveBastionTarget(ctx, bastionLink, host, port, explicitPort, user)
		// First check if bastion already has passwordless access (and handle mismatch if any).
		hostKeyTrusted := false
		stderr, code, err := verifyBastionHopBatch(ctx, bastionLink, resolved)
		if err == nil && code == 0 {
			res.OK = true
			res.Detail = fmt.Sprintf("跳板机 %s 免密已生效", bastionName)
			return res
		}
		if strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
			accepted, replaceErr := handleBastionHostKeyMismatch(ctx, bastionSync, bastionLink, bastionName, label, resolved, confirm)
			if replaceErr != nil {
				res.Error = replaceErr.Error()
				return res
			}
			if !accepted {
				res.Error = "跳板机主机指纹已变更，用户拒绝连接"
				return res
			}
			hostKeyTrusted = true
			// Retry batch verify after replacing host key.
			if _, retryCode, retryErr := verifyBastionHopBatch(ctx, bastionLink, resolved); retryErr == nil && retryCode == 0 {
				res.OK = true
				res.Detail = "已替换跳板机指纹，免密已生效"
				return res
			}
		} else if err == nil && code != 0 && isBastionUnknownHostKeyError(stderr) {
			// Brand-new host not yet in bastion's known_hosts: record via our locked
			// known_hosts writer instead of OpenSSH accept-new, then re-verify passwordless access.
			accepted, ensureErr := ensureBastionKnownHostFromKeyscan(ctx, bastionSync, bastionLink, bastionName, label, resolved, confirm)
			if ensureErr != nil {
				if password == "" {
					res.Error = ensureErr.Error()
					return res
				}
			} else if !accepted {
				res.Error = "跳板机主机指纹已变更，用户拒绝连接"
				return res
			} else {
				hostKeyTrusted = true
				if _, retryCode, retryErr := verifyBastionHopBatch(ctx, bastionLink, resolved); retryErr == nil && retryCode == 0 {
					res.OK = true
					res.Detail = fmt.Sprintf("跳板机 %s 免密已生效", bastionName)
					return res
				}
			}
		} else if err == nil && code != 0 {
			// StrictHostKeyChecking=yes already passed host-key verification and failed later
			// (for example, Permission denied (publickey)).
			hostKeyTrusted = true
		}
		if password == "" {
			res.Error = "跳板机尚未免密，请提供目标节点登录密码"
			return res
		}

		// Primary path: pure-Go SSH via bastion TCP tunnel, injecting bastion's public key.
		endpoint := net.JoinHostPort(resolved.hostname, strconv.Itoa(resolved.port))
		var hostKeyRejectErr error
		buildVerifyBastion := func(onPrompt func(waiting bool)) ssh.HostKeyCallback {
			cb := bastionSync.callback(ctx, bastionLink, bastionName, label, resolved, confirm, onPrompt)
			return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				cbErr := cb(hostname, remote, key)
				if cbErr != nil {
					hostKeyRejectErr = cbErr
				}
				return cbErr
			}
		}

		injectState := ""
		loginUser := resolved.user
		if loginUser == "" {
			loginUser = user
		}
		dialViaBastion := func(dialCtx context.Context, addr string) (net.Conn, error) {
			return bastionLink.client.DialContext(dialCtx, "tcp", addr)
		}
		if resolved.hostKeyAlgosSet && len(resolved.hostKeyAlgos) == 0 {
			res.Error = "跳板机 SSH 配置的 HostKeyAlgorithms 为空，无法安全协商主机密钥"
			return res
		}
		bastionHostKeyAlgos, algoErr := prioritizeHostKeyAlgos(bastionKnownHostKeyTypes(ctx, bastionLink, resolved), resolved.hostKeyAlgos)
		if algoErr != nil {
			res.Error = algoErr.Error()
			return res
		}
		tunnelOut, tunnelErr := dialAndRunSSH(ctx, dialViaBastion, endpoint, loginUser, oneShotPasswordAuth(password), buildVerifyBastion, bastionHostKeyAlgos, "sh -s", authorizedKeyScript(bastionPubKey), sshProvisionTimeout)
		if tunnelErr == nil {
			fields := strings.Fields(tunnelOut)
			if len(fields) > 0 {
				injectState = fields[len(fields)-1]
			}
		} else if hostKeyRejectErr != nil {
			// Host-key / certificate / known_hosts policy rejections must fail closed
			// rather than falling back to PTY password injection.
			res.Error = hostKeyRejectErr.Error()
			return res
		} else if strings.Contains(tunnelErr.Error(), "用户拒绝连接") {
			res.Error = tunnelErr.Error()
			return res
		} else {
			// Fallback: if bastion blocks TCP forwarding (or hostname only resolves inside bastion),
			// ensure the host key is safely recorded/verified through our locked known_hosts writer
			// before running PTY injection with StrictHostKeyChecking=yes.
			if !hostKeyTrusted {
				accepted, ensureErr := ensureBastionKnownHostFromKeyscan(ctx, bastionSync, bastionLink, bastionName, label, resolved, confirm)
				if ensureErr != nil {
					res.Error = fmt.Sprintf("跳板机注入公钥失败（隧道: %v；主机指纹检查: %v）", tunnelErr, ensureErr)
					return res
				}
				if !accepted {
					res.Error = "跳板机主机指纹已变更，用户拒绝连接"
					return res
				}
				hostKeyTrusted = true
			}
			ptyState, ptyErr := injectBastionKeyViaPTY(ctx, bastionLink, resolved, password, bastionPubKey)
			if ptyErr != nil && strings.Contains(ptyErr.Error(), "REMOTE HOST IDENTIFICATION HAS CHANGED") {
				accepted, replaceErr := handleBastionHostKeyMismatch(ctx, bastionSync, bastionLink, bastionName, label, resolved, confirm)
				if replaceErr != nil {
					res.Error = replaceErr.Error()
					return res
				}
				if !accepted {
					res.Error = "跳板机主机指纹已变更，用户拒绝连接"
					return res
				}
				ptyState, ptyErr = injectBastionKeyViaPTY(ctx, bastionLink, resolved, password, bastionPubKey)
			} else if ptyErr != nil && isBastionUnknownHostKeyError(ptyErr.Error()) {
				accepted, ensureErr := ensureBastionKnownHostFromKeyscan(ctx, bastionSync, bastionLink, bastionName, label, resolved, confirm)
				if ensureErr != nil {
					res.Error = fmt.Sprintf("跳板机注入公钥失败（隧道: %v；主机指纹检查: %v）", tunnelErr, ensureErr)
					return res
				}
				if !accepted {
					res.Error = "跳板机主机指纹已变更，用户拒绝连接"
					return res
				}
				ptyState, ptyErr = injectBastionKeyViaPTY(ctx, bastionLink, resolved, password, bastionPubKey)
			}
			if ptyErr != nil {
				res.Error = fmt.Sprintf("跳板机注入公钥失败（隧道: %v；交互回退: %v）", tunnelErr, ptyErr)
				return res
			}
			injectState = ptyState
		}

		// Final BatchMode=yes verification from bastion to target.
		vStderr, vCode, vErr := verifyBastionHopBatch(ctx, bastionLink, resolved)
		if vErr != nil || vCode != 0 {
			res.Error = fmt.Sprintf("跳板机公钥已写入(%s)，但 BatchMode 免密验证失败: %s", injectState, strings.TrimSpace(vStderr))
			return res
		}
		res.OK = true
		if injectState == "present" {
			res.Detail = fmt.Sprintf("跳板机 %s 公钥已存在，hop 免密验证通过", bastionName)
		} else {
			res.Detail = fmt.Sprintf("跳板机 %s 公钥已写入，hop 免密验证通过", bastionName)
		}
		return res
	}

	res.Error = "未知模式"
	return res
}

type bastionKnownHostsSync struct {
	mu          sync.Mutex
	fileMu      sync.Mutex
	confirmSlot chan struct{}
}

func newBastionKnownHostsSync() *bastionKnownHostsSync {
	return &bastionKnownHostsSync{confirmSlot: make(chan struct{}, 1)}
}

func (s *bastionKnownHostsSync) ensureConfirmSlot() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.confirmSlot == nil {
		s.confirmSlot = make(chan struct{}, 1)
	}
	return s.confirmSlot
}

func (s *bastionKnownHostsSync) callback(
	ctx context.Context,
	link *poolLink,
	bastionName, label string,
	resolved resolvedHopTarget,
	confirm desktop.HostKeyConfirmFunc,
	onPrompt func(waiting bool),
) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		slot := s.ensureConfirmSlot()
		s.fileMu.Lock()
		matched, oldFP, checkErr := checkBastionKnownHost(ctx, link, resolved, key)
		if checkErr != nil {
			s.fileMu.Unlock()
			return checkErr
		}
		if matched {
			s.fileMu.Unlock()
			return nil
		}
		if oldFP == "" {
			err := appendBastionKnownHost(ctx, link, resolved, key)
			s.fileMu.Unlock()
			return err
		}
		s.fileMu.Unlock()

		prompting := false
		startPrompt := func() {
			if !prompting && onPrompt != nil {
				prompting = true
				onPrompt(true)
			}
		}
		stopPrompt := func() {
			if prompting && onPrompt != nil {
				prompting = false
				onPrompt(false)
			}
		}
		defer stopPrompt()

		startPrompt()
		if err := take(ctx, slot); err != nil {
			return err
		}

		s.fileMu.Lock()
		matched, freshOldFP, checkErr := checkBastionKnownHost(ctx, link, resolved, key)
		s.fileMu.Unlock()
		if checkErr != nil {
			<-slot
			return checkErr
		}
		if matched {
			<-slot
			stopPrompt()
			return nil
		}
		if freshOldFP != "" {
			oldFP = freshOldFP
		}
		newFP := ssh.FingerprintSHA256(key)
		accepted := confirm != nil && confirm(ctx, desktop.HostKeyMismatch{
			Target:         label,
			Endpoint:       bastionKnownHostSpecs(resolved)[0],
			Location:       bastionKnownHostsLocation(bastionName, resolved),
			OldFingerprint: oldFP,
			NewFingerprint: newFP,
		})
		<-slot
		stopPrompt()

		if !accepted {
			return errors.New("跳板机主机指纹已变更，用户拒绝连接")
		}

		s.fileMu.Lock()
		defer s.fileMu.Unlock()
		matched, _, checkErr = checkBastionKnownHost(ctx, link, resolved, key)
		if checkErr != nil {
			return checkErr
		}
		if matched {
			return nil
		}
		return replaceBastionKnownHost(ctx, link, resolved, key)
	}
}

func ensureBastionKnownHostFromKeyscan(
	ctx context.Context,
	bastionSync *bastionKnownHostsSync,
	link *poolLink,
	bastionName, label string,
	target resolvedHopTarget,
	confirm desktop.HostKeyConfirmFunc,
) (bool, error) {
	scannedKeys, err := parseBastionKeyscanKeys(ctx, link, target.hostname, target.port)
	if err != nil {
		return false, err
	}
	preferredKey, selErr := selectPreferredBastionKey(scannedKeys, target.hostKeyAlgos)
	if selErr != nil {
		return false, selErr
	}
	checkKeys := filterKeysByAllowedAlgos(scannedKeys, target.hostKeyAlgos)
	bastionSync.fileMu.Lock()
	matched, oldFP, checkErr := checkBastionKnownHostKeys(ctx, link, target, checkKeys)
	if checkErr != nil {
		bastionSync.fileMu.Unlock()
		return false, checkErr
	}
	if matched {
		bastionSync.fileMu.Unlock()
		return true, nil
	}
	if oldFP == "" {
		appendErr := appendBastionKnownHost(ctx, link, target, preferredKey)
		bastionSync.fileMu.Unlock()
		if appendErr != nil {
			return false, appendErr
		}
		return true, nil
	}
	bastionSync.fileMu.Unlock()
	return handleBastionHostKeyMismatchWithKey(ctx, bastionSync, link, bastionName, label, target, preferredKey, oldFP, confirm)
}

func handleBastionHostKeyMismatch(
	ctx context.Context,
	bastionSync *bastionKnownHostsSync,
	link *poolLink,
	bastionName, label string,
	target resolvedHopTarget,
	confirm desktop.HostKeyConfirmFunc,
) (bool, error) {
	scannedKeys, err := parseBastionKeyscanKeys(ctx, link, target.hostname, target.port)
	if err != nil {
		return false, err
	}
	newKey, selErr := selectPreferredBastionKey(scannedKeys, target.hostKeyAlgos)
	if selErr != nil {
		return false, selErr
	}
	bastionSync.fileMu.Lock()
	matched, oldFP, checkErr := checkBastionKnownHost(ctx, link, target, newKey)
	if checkErr != nil {
		bastionSync.fileMu.Unlock()
		return false, checkErr
	}
	if matched {
		bastionSync.fileMu.Unlock()
		return true, nil
	}
	if oldFP == "" {
		appendErr := appendBastionKnownHost(ctx, link, target, newKey)
		bastionSync.fileMu.Unlock()
		if appendErr != nil {
			return false, appendErr
		}
		return true, nil
	}
	bastionSync.fileMu.Unlock()
	return handleBastionHostKeyMismatchWithKey(ctx, bastionSync, link, bastionName, label, target, newKey, oldFP, confirm)
}

func handleBastionHostKeyMismatchWithKey(
	ctx context.Context,
	bastionSync *bastionKnownHostsSync,
	link *poolLink,
	bastionName, label string,
	target resolvedHopTarget,
	newKey ssh.PublicKey,
	oldFP string,
	confirm desktop.HostKeyConfirmFunc,
) (bool, error) {
	slot := bastionSync.ensureConfirmSlot()
	if err := take(ctx, slot); err != nil {
		return false, err
	}
	bastionSync.fileMu.Lock()
	matched, freshOldFP, checkErr := checkBastionKnownHost(ctx, link, target, newKey)
	if checkErr != nil {
		bastionSync.fileMu.Unlock()
		<-slot
		return false, checkErr
	}
	if matched {
		bastionSync.fileMu.Unlock()
		<-slot
		return true, nil
	}
	if freshOldFP == "" {
		appendErr := appendBastionKnownHost(ctx, link, target, newKey)
		bastionSync.fileMu.Unlock()
		<-slot
		if appendErr != nil {
			return false, appendErr
		}
		return true, nil
	}
	bastionSync.fileMu.Unlock()
	oldFP = freshOldFP
	newFP := ssh.FingerprintSHA256(newKey)
	accepted := confirm != nil && confirm(ctx, desktop.HostKeyMismatch{
		Target:         label,
		Endpoint:       bastionKnownHostSpecs(target)[0],
		Location:       bastionKnownHostsLocation(bastionName, target),
		OldFingerprint: oldFP,
		NewFingerprint: newFP,
	})
	<-slot
	if !accepted {
		return false, nil
	}
	bastionSync.fileMu.Lock()
	defer bastionSync.fileMu.Unlock()
	matched, _, checkErr = checkBastionKnownHost(ctx, link, target, newKey)
	if checkErr != nil {
		return false, checkErr
	}
	if matched {
		return true, nil
	}
	if err := replaceBastionKnownHost(ctx, link, target, newKey); err != nil {
		return false, err
	}
	return true, nil
}

type resolvedSaveTarget struct {
	target  desktop.SSHKeyTarget
	keyPath string
}

func formatTargetLabel(t desktop.SSHKeyTarget, defaultPort int) string {
	host := t.Host
	if host == "" {
		host = t.Alias
	}
	p := t.Port
	if p <= 0 {
		p = defaultPort
	}
	if p > 0 && p != 22 {
		if t.Alias != "" && t.Alias != host {
			return fmt.Sprintf("%s (%s:%d)", t.Alias, host, p)
		}
		return fmt.Sprintf("%s:%d", host, p)
	}
	if t.Alias != "" && t.Alias != host {
		return fmt.Sprintf("%s (%s)", t.Alias, host)
	}
	return host
}

func resolveTargetPort(reqMode string, defaultPort int, t desktop.SSHKeyTarget, existingVia string, existingPort int, existingExplicitPort bool) (port int, explicit bool) {
	if t.Port > 0 {
		return t.Port, true
	}
	if existingExplicitPort && existingPort > 0 {
		return existingPort, true
	}
	if existingVia != "" && existingVia != "hop" {
		if reqMode == sshModeBastionHop {
			if defaultPort > 0 && defaultPort != 22 {
				return defaultPort, true
			}
			return 0, false
		}
		return 22, false
	}
	if existingVia == "hop" {
		if reqMode == sshModeBastionHop {
			return 0, false
		}
		if defaultPort > 0 && defaultPort != 22 {
			return defaultPort, true
		}
		return 22, false
	}
	if defaultPort > 0 && defaultPort != 22 {
		return defaultPort, true
	}
	if reqMode == sshModeBastionHop {
		return 0, false
	}
	return 22, false
}

func loadExplicitHostPorts(configFile string) map[string]int {
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return nil
	}
	doc := map[string]any{}
	if err := toml.Unmarshal(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), &doc); err != nil {
		return nil
	}
	hostsTable, ok := doc["host"].(map[string]any)
	if !ok || hostsTable == nil {
		return nil
	}
	out := make(map[string]int, len(hostsTable))
	for alias, val := range hostsTable {
		if entry, ok := val.(map[string]any); ok && entry != nil {
			if p, hasPort := existingEntryPort(entry); hasPort {
				out[alias] = p
			}
		}
	}
	return out
}

func (b *desktopBackend) upsertNodesToConfig(ctx context.Context, req desktop.SSHKeySetupRequest, items []resolvedSaveTarget) (string, error) {
	b.saveMu.Lock()
	defer b.saveMu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}

	b.mu.Lock()
	cfgFile := b.configFile
	b.mu.Unlock()
	readPath, writePath, redirected := resolveWritableConfigTarget(cfgFile)

	raw, err := os.ReadFile(readPath)
	if err != nil {
		return "", fmt.Errorf("读取配置失败: %w", err)
	}
	trimmed := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	doc := map[string]any{}
	if err := toml.Unmarshal(trimmed, &doc); err != nil {
		return "", fmt.Errorf("解析配置失败: %w", err)
	}
	hostsTable, ok := doc["host"].(map[string]any)
	if !ok || hostsTable == nil {
		hostsTable = map[string]any{}
		doc["host"] = hostsTable
	}

	via := "direct"
	switch req.Mode {
	case sshModeLocalBastion:
		via = "bastion"
	case sshModeBastionHop:
		via = "hop"
	}

	var savedAliases []string
	var allowAliases []string
	for _, item := range items {
		t := item.target
		alias := strings.TrimSpace(t.Alias)
		if alias == "" {
			continue
		}
		rawEntry, existed := hostsTable[alias]
		entry, ok := rawEntry.(map[string]any)
		if !ok || entry == nil {
			entry = map[string]any{}
			existed = false
		}
		existingVia := ""
		if existed {
			if prevVia, _ := entry["via"].(string); prevVia != "" {
				existingVia = prevVia
			} else {
				existingVia = "bastion"
			}
		}
		prevPort, prevExplicitPort := existingEntryPort(entry)

		entry["via"] = via
		if via == "direct" {
			delete(entry, "bastion")
		} else if strings.TrimSpace(req.Bastion) != "" {
			entry["bastion"] = strings.TrimSpace(req.Bastion)
		}

		hostVal := strings.TrimSpace(t.Host)
		if hostVal == "" {
			if prev, _ := entry["address"].(string); prev != "" {
				hostVal = prev
			} else if prev, _ := entry["node"].(string); prev != "" {
				hostVal = prev
			} else {
				hostVal = alias
			}
		}
		if via == "hop" {
			entry["node"] = hostVal
			delete(entry, "address")
		} else {
			entry["address"] = hostVal
			delete(entry, "node")
		}

		port, explicitPort := resolveTargetPort(req.Mode, req.DefaultPort, t, existingVia, prevPort, prevExplicitPort)
		if via == "hop" {
			if explicitPort && port > 0 {
				entry["port"] = port
			} else {
				delete(entry, "port")
			}
		} else {
			if port > 0 && port != 22 {
				entry["port"] = port
			} else {
				delete(entry, "port")
			}
		}

		user := strings.TrimSpace(req.User)
		if user == "" {
			user = strings.TrimSpace(t.User)
		}
		if user != "" {
			entry["user"] = user
		}

		if req.ConfigAccess != "" && req.ConfigAccess != "keep" && (!existed || req.OverwriteExistingPolicy) {
			entry["access"] = req.ConfigAccess
		}

		if via == "hop" {
			delete(entry, "auth")
			delete(entry, "key")
			delete(entry, "cert")
			delete(entry, "password")
		} else if req.ConfigAuth == "password" {
			entry["auth"] = "password"
			delete(entry, "key")
			delete(entry, "cert")
			if req.Password != "" {
				entry["password"] = req.Password
			}
		} else {
			entry["auth"] = "key"
			delete(entry, "password")
			prevKey, _ := entry["key"].(string)
			kp := strings.TrimSpace(item.keyPath)
			if kp == "" {
				kp = strings.TrimSpace(req.KeyPath)
			}
			if kp != "" {
				entry["key"] = kp
				if !req.ConfigOnly || kp != prevKey {
					delete(entry, "cert")
				}
			} else if !req.ConfigOnly {
				delete(entry, "cert")
			}
		}

		hostsTable[alias] = entry
		savedAliases = append(savedAliases, alias)
		if !existed || req.OverwriteExistingPolicy {
			allowAliases = append(allowAliases, alias)
		}
	}

	if req.AddToAllowlist && len(allowAliases) > 0 {
		allowSection, ok := doc["hosts"].(map[string]any)
		if !ok || allowSection == nil {
			allowSection = map[string]any{}
			doc["hosts"] = allowSection
		}
		var allowed []string
		switch vals := allowSection["allowed"].(type) {
		case []any:
			for _, v := range vals {
				if s, ok := v.(string); ok {
					allowed = append(allowed, s)
				}
			}
		case []string:
			allowed = append(allowed, vals...)
		}
		if !slices.Contains(allowed, "*") {
			for _, alias := range allowAliases {
				if !slices.Contains(allowed, alias) {
					allowed = append(allowed, alias)
				}
			}
			allowSection["allowed"] = allowed
		}
	}

	nextBytes, err := toml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("序列化配置失败: %w", err)
	}
	if _, err := parseConfig(writePath, nextBytes); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if existing, statErr := os.ReadFile(writePath); statErr == nil {
		if err := atomicConfigWrite(writePath+".bak", existing); err != nil {
			return "", fmt.Errorf("备份配置失败: %w", err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("读取目标配置失败: %w", statErr)
	}
	if err := atomicConfigWrite(writePath, nextBytes); err != nil {
		return "", fmt.Errorf("写入配置失败: %w", err)
	}
	if redirected {
		b.adoptWritableConfig(writePath)
	}
	if service := b.current(); service != nil {
		msg, reloadErr := service.tools.reload()
		if reloadErr != nil {
			return fmt.Sprintf("已写入 %d 个节点到 config.toml（热更新提示: %v）", len(savedAliases), reloadErr), nil
		}
		return fmt.Sprintf("已写入 %d 个节点并热更新生效（%s）", len(savedAliases), msg), nil
	}
	return fmt.Sprintf("已写入 %d 个节点到 config.toml", len(savedAliases)), nil
}

func existingEntryPort(entry map[string]any) (int, bool) {
	switch v := entry["port"].(type) {
	case int64:
		if v > 0 && v <= 65535 {
			return int(v), true
		}
	case int:
		if v > 0 && v <= 65535 {
			return v, true
		}
	case uint64:
		if v > 0 && v <= 65535 {
			return int(v), true
		}
	}
	return 0, false
}
