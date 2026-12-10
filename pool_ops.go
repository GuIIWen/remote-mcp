package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const defaultMaxOutputBytes = 256 << 10

type CommandResult struct {
	Stdout, Stderr  string
	Code            int
	StdoutTruncated bool
	StderrTruncated bool
}

type runOutputLimits struct {
	stdoutBytes    int
	stdoutKeepTail bool
	stderrBytes    int
	stderrKeepTail bool
}

func defaultRunOutputLimits() runOutputLimits {
	return runOutputLimits{
		stdoutBytes:    defaultMaxOutputBytes,
		stdoutKeepTail: true,
		stderrBytes:    defaultMaxOutputBytes,
		stderrKeepTail: true,
	}
}

// boundedOutputBuffer is an io.Writer that retains at most maxBytes of streamed
// command output (head + circular tail when keepTail is true, or head-only when
// keepTail is false) while discarding excess bytes without unbounded allocation.
type boundedOutputBuffer struct {
	headCap    int
	tailCap    int
	keepTail   bool
	head       []byte
	tail       []byte
	tailPos    int
	tailFull   bool
	totalBytes int64
	dropped    int64
	totalRunes int64
}

func newBoundedOutputBuffer(maxBytes int, keepTail bool) *boundedOutputBuffer {
	if maxBytes <= 0 {
		maxBytes = defaultMaxOutputBytes
	}
	if !keepTail {
		return &boundedOutputBuffer{headCap: maxBytes}
	}
	headCap := maxBytes / 2
	tailCap := maxBytes - headCap
	if headCap == 0 {
		headCap = maxBytes
		tailCap = 0
	}
	return &boundedOutputBuffer{
		headCap:  headCap,
		tailCap:  tailCap,
		keepTail: tailCap > 0,
	}
}

func countUTF8RuneStarts(p []byte) int64 {
	var n int64
	for _, b := range p {
		if (b & 0xc0) != 0x80 {
			n++
		}
	}
	return n
}

func (b *boundedOutputBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if origLen == 0 {
		return 0, nil
	}
	b.totalBytes += int64(origLen)
	b.totalRunes += countUTF8RuneStarts(p)

	if len(b.head) < b.headCap {
		take := min(len(p), b.headCap-len(b.head))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
		if len(p) == 0 {
			return origLen, nil
		}
	}
	if !b.keepTail || b.tailCap == 0 {
		b.dropped += int64(len(p))
		return origLen, nil
	}
	if b.tail == nil {
		initCap := min(max(len(p), 4096), b.tailCap)
		b.tail = make([]byte, 0, initCap)
	}
	if !b.tailFull {
		space := b.tailCap - len(b.tail)
		if len(p) <= space {
			b.tail = append(b.tail, p...)
			return origLen, nil
		}
		b.tail = append(b.tail, p[:space]...)
		p = p[space:]
		b.tailFull = true
		b.tailPos = 0
	}
	b.dropped += int64(len(p))
	if len(p) >= b.tailCap {
		copy(b.tail, p[len(p)-b.tailCap:])
		b.tailPos = 0
		return origLen, nil
	}
	first := min(len(p), b.tailCap-b.tailPos)
	copy(b.tail[b.tailPos:], p[:first])
	b.tailPos = (b.tailPos + first) % b.tailCap
	if rem := p[first:]; len(rem) > 0 {
		copy(b.tail[b.tailPos:], rem)
		b.tailPos = (b.tailPos + len(rem)) % b.tailCap
	}
	return origLen, nil
}

func (b *boundedOutputBuffer) Truncated() bool {
	return b.dropped > 0
}

func (b *boundedOutputBuffer) BufferedBytes() int {
	return len(b.head) + len(b.tail)
}

func (b *boundedOutputBuffer) orderedTail() []byte {
	if len(b.tail) == 0 {
		return nil
	}
	if !b.tailFull || b.tailPos == 0 {
		return b.tail
	}
	out := make([]byte, len(b.tail))
	n := copy(out, b.tail[b.tailPos:])
	copy(out[n:], b.tail[:b.tailPos])
	return out
}

func trimTrailingIncompleteUTF8(p []byte) []byte {
	for cut := 1; cut <= 3 && cut <= len(p); cut++ {
		tail := p[len(p)-cut:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				return p[:len(p)-cut]
			}
			break
		}
	}
	return p
}

func trimLeadingUTF8Continuation(p []byte) []byte {
	i := 0
	for i < len(p) && i < 3 && !utf8.RuneStart(p[i]) {
		i++
	}
	return p[i:]
}

func (b *boundedOutputBuffer) Format(maxRunes int) (string, bool) {
	if !b.Truncated() {
		if len(b.tail) == 0 {
			return strings.ToValidUTF8(string(b.head), "\uFFFD"), false
		}
		combined := make([]byte, len(b.head)+len(b.tail))
		copy(combined, b.head)
		copy(combined[len(b.head):], b.tail)
		return strings.ToValidUTF8(string(combined), "\uFFFD"), false
	}
	if !b.keepTail {
		return strings.ToValidUTF8(string(trimTrailingIncompleteUTF8(b.head)), "\uFFFD"), true
	}
	headStr := strings.ToValidUTF8(string(trimTrailingIncompleteUTF8(b.head)), "\uFFFD")
	tailStr := strings.ToValidUTF8(string(trimLeadingUTF8Continuation(b.orderedTail())), "\uFFFD")
	half := maxRunes / 2
	headRunes := utf8.RuneCountInString(headStr)
	if headRunes > half {
		headEnd := 0
		for range half {
			_, size := utf8.DecodeRuneInString(headStr[headEnd:])
			headEnd += size
		}
		headStr = headStr[:headEnd]
		headRunes = half
	}
	tailRunes := utf8.RuneCountInString(tailStr)
	if tailRunes > half {
		tailStart := len(tailStr)
		for range half {
			_, size := utf8.DecodeLastRuneInString(tailStr[:tailStart])
			tailStart -= size
		}
		tailStr = tailStr[tailStart:]
		tailRunes = half
	}
	omitted := b.totalRunes - int64(headRunes) - int64(tailRunes)
	if omitted < 1 {
		omitted = 1
	}
	return fmt.Sprintf("%s\n…[truncated %d chars]…\n%s", headStr, omitted, tailStr), true
}

var errSFTPUnavailable = errors.New("SSH server rejected the SFTP subsystem")

func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", "'\"'\"'") + "'"
}

func commandTimeout(command string, timeout time.Duration) string {
	seconds := strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64)
	inner := shellQuote(command)
	return "__mcp_cmd=" + inner + "; if command -v timeout >/dev/null 2>&1; then timeout -k 5 " + seconds + ` bash -c "$__mcp_cmd"; else bash -c "$__mcp_cmd"; fi`
}

func hopCommand(alias string, n node, command string, timeout time.Duration, fresh bool) string {
	if n.Container != "" {
		args := []string{"docker", "exec", "-i"}
		if n.ContainerUser != "" {
			args = append(args, "-u", shellQuote(n.ContainerUser))
		}
		args = append(args, "--", shellQuote(n.Container), "bash", "-c", shellQuote(command))
		command = strings.Join(args, " ")
	}
	args := []string{"ssh", "-o", "BatchMode=yes"}
	if fresh {
		args = append(args, "-S", "none", "-o", "ControlMaster=no")
	} else {
		args = append(args, "-o", "ControlMaster=auto", "-o", "ControlPath=~/.ssh/remote-mcp-%C", "-o", "ControlPersist=10m")
	}
	if n.Port != 0 {
		args = append(args, "-p", strconv.Itoa(int(n.Port)))
	}
	if n.User != "" {
		args = append(args, "-l", shellQuote(n.User))
	}
	host := n.Node
	if host == "" {
		host = alias
	}
	args = append(args, "--", shellQuote(host), shellQuote(commandTimeout(command, timeout)))
	return strings.Join(args, " ")
}

func (p *Pool) openSession(ctx context.Context, host string, n node, write bool) (*ssh.Session, *poolLink, func(), error) {
	for attempt := 0; attempt < 2; attempt++ {
		link, slot, err := p.transport(ctx, host, n)
		if err != nil {
			// No command or subsystem can have started before handshake.
			if attempt == 0 && ctx.Err() == nil && brokenConnection(err) {
				continue
			}
			return nil, nil, nil, err
		}
		p.mu.RLock()
		timeout := time.Duration(p.cfg.Daemon.ConnectTimeout * float64(time.Second))
		p.mu.RUnlock()
		if timeout <= 0 {
			timeout = 20 * time.Second
		}
		openCtx, cancel := context.WithTimeout(ctx, timeout)
		if err = take(openCtx, slot.channels); err != nil {
			cancel()
			return nil, nil, nil, operationFailure(openCtx, timeout)
		}
		release := func() { <-slot.channels }
		if err = p.CheckRequest(openCtx, host, write); err != nil {
			cancel()
			release()
			return nil, nil, nil, err
		}
		stopClose := context.AfterFunc(openCtx, link.close)
		session, err := link.client.NewSession()
		stopClose()
		openErr := openCtx.Err()
		cancel()
		if openErr != nil {
			release()
			return nil, nil, nil, operationFailure(openCtx, timeout)
		}
		if err == nil {
			return session, link, release, nil
		}
		release()
		// SSH confirmed that the channel did not open, so no command can
		// have been submitted. Refresh a broken transport at most once.
		if attempt == 0 && ctx.Err() == nil && (!linkLive(link) || brokenConnection(err)) {
			p.invalidate(slot, link)
			continue
		}
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		return nil, nil, nil, fmt.Errorf("cannot open SSH session: %w", err)
	}
	return nil, nil, nil, errors.New("cannot open SSH session")
}

func watchOperation(ctx context.Context, link *poolLink, session *ssh.Session, signal bool) func() bool {
	return context.AfterFunc(ctx, func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if signal {
				_ = session.Signal(ssh.SIGTERM)
			}
			_ = session.Close()
		}()
		timer := time.NewTimer(500 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			// x/crypto has no context-aware channel request primitive.
			// Close the transport once if a channel cannot be canceled.
			link.close()
		}
	})
}

func (p *Pool) Run(ctx context.Context, host, command, stdin string, timeout time.Duration, write bool) (CommandResult, error) {
	return p.run(ctx, host, command, stdin, timeout, write, false)
}

func (p *Pool) run(ctx context.Context, host, command, stdin string, timeout time.Duration, write, fresh bool) (CommandResult, error) {
	return p.runWithLimits(ctx, host, command, stdin, timeout, write, fresh, defaultRunOutputLimits())
}

func (p *Pool) runWithLimits(ctx context.Context, host, command, stdin string, timeout time.Duration, write, fresh bool, limits runOutputLimits) (CommandResult, error) {
	ctx, n, err := p.BeginRequest(ctx, host, write)
	if err != nil {
		return CommandResult{}, err
	}
	if timeout <= 0 {
		return CommandResult{}, errors.New("command timeout must be positive")
	}
	session, link, release, err := p.openSession(ctx, host, n, write)
	if err != nil {
		return CommandResult{}, err
	}
	defer release()
	defer session.Close()

	operation, cancel := context.WithTimeout(ctx, timeout+15*time.Second)
	defer cancel()
	stop := watchOperation(operation, link, session, true)
	defer stop()
	output := newBoundedOutputBuffer(limits.stdoutBytes, limits.stdoutKeepTail)
	diagnostics := newBoundedOutputBuffer(limits.stderrBytes, limits.stderrKeepTail)
	session.Stdout = output
	session.Stderr = diagnostics
	if stdin != "" {
		session.Stdin = strings.NewReader(stdin)
	}

	wrapped := commandTimeout(command, timeout)
	if n.Via == "hop" {
		wrapped = hopCommand(host, n, command, timeout, fresh)
	}

	// Admit under the current revision immediately before handing work to SSH.
	// Start waits for a peer reply, so holding the config lock across it would
	// make an unresponsive peer block all reloads and node state updates.
	if err = p.CheckRequest(operation, host, write); err != nil {
		return CommandResult{}, err
	}
	err = session.Start(wrapped)
	if err != nil {
		if operation.Err() != nil {
			return CommandResult{}, operationFailure(operation, timeout)
		}
		return CommandResult{}, fmt.Errorf("%w: SSH did not confirm command submission", ErrResultUnknown)
	}
	err = session.Wait()
	if operation.Err() != nil {
		return CommandResult{}, operationFailure(operation, timeout)
	}
	stdoutText, stdoutTruncated := output.Format(maxOutputRunes)
	stderrText, stderrTruncated := diagnostics.Format(maxOutputRunes)
	result := CommandResult{
		Stdout:          stdoutText,
		Stderr:          stderrText,
		StdoutTruncated: stdoutTruncated,
		StderrTruncated: stderrTruncated,
	}
	if err != nil {
		var exit *ssh.ExitError
		if !errors.As(err, &exit) {
			return CommandResult{}, fmt.Errorf("%w: SSH channel ended without exit status or signal", ErrResultUnknown)
		}
		result.Code = exit.ExitStatus()
		if code := signalCode(exit.Signal()); code != 0 && result.Code == 128+code {
			result.Code = -code
		}
	}
	if n.Via == "hop" && result.Code == 255 {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" {
			detail = "(no stderr)"
		}
		return result, fmt.Errorf("%w: ssh to %s on the bastion failed: %s", ErrResultUnknown, host, detail)
	}
	now := time.Now()
	p.mu.Lock()
	link.lastUsed = now
	if link.parent != nil {
		link.parent.lastUsed = now
	}
	p.mu.Unlock()
	return result, nil
}

func signalCode(signal string) int {
	switch signal {
	case "HUP":
		return 1
	case "INT":
		return 2
	case "QUIT":
		return 3
	case "ILL":
		return 4
	case "TRAP":
		return 5
	case "ABRT":
		return 6
	case "BUS":
		return 7
	case "FPE":
		return 8
	case "KILL":
		return 9
	case "USR1":
		return 10
	case "SEGV":
		return 11
	case "USR2":
		return 12
	case "PIPE":
		return 13
	case "ALRM":
		return 14
	case "TERM":
		return 15
	}
	return 0
}

func operationFailure(ctx context.Context, timeout time.Duration) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w after %s", ErrRemoteTimeout, timeout)
	}
	return fmt.Errorf("%w: SSH operation was canceled", ErrResultUnknown)
}

type sftpHostLockIDKey struct{}

func sftpHostLockID(ctx context.Context, fallback string) string {
	if id, ok := ctx.Value(sftpHostLockIDKey{}).(string); ok && id != "" {
		return id
	}
	return fallback
}

func (p *Pool) WithSFTP(ctx context.Context, host string, write bool, fn func(context.Context, *sftp.Client, node) error) error {
	ctx, n, err := p.BeginRequest(ctx, host, write)
	if err != nil {
		return err
	}
	if n.Via == "hop" {
		return errors.New("hop operations use the bastion SSH channel, not SFTP")
	}
	for attempt := 0; attempt < 2; attempt++ {
		invoked, err := p.sftpOnce(ctx, host, n, write, fn)
		if invoked || err == nil || !brokenConnection(err) || ctx.Err() != nil {
			return err
		}
	}
	return errors.New("cannot open SFTP session")
}

func (p *Pool) sftpOnce(ctx context.Context, host string, n node, write bool, fn func(context.Context, *sftp.Client, node) error) (bool, error) {
	session, link, release, err := p.openSession(ctx, host, n, write)
	if err != nil {
		return false, err
	}
	defer release()
	defer session.Close()
	operation, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	stop := watchOperation(operation, link, session, false)
	defer stop()

	read, err := session.StdoutPipe()
	if err != nil {
		return false, err
	}
	input, err := session.StdinPipe()
	if err != nil {
		return false, err
	}
	if err = session.RequestSubsystem("sftp"); err != nil {
		if operation.Err() == nil && linkLive(link) && !brokenConnection(err) {
			return false, fmt.Errorf("%w: %v", errSFTPUnavailable, err)
		}
		return false, err
	}
	transfer, err := sftp.NewClientPipe(read, input)
	if err != nil {
		return false, err
	}
	defer transfer.Close()
	if err = p.CheckRequest(operation, host, write); err != nil {
		return false, err
	}
	sftpCtx := operation
	if hostID := link.hostLockIdentity(n.Container, ""); hostID != "" {
		sftpCtx = context.WithValue(operation, sftpHostLockIDKey{}, hostID)
	}
	err = fn(sftpCtx, transfer, n)
	if err != nil && (errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) || errors.Is(err, io.EOF) || !linkLive(link)) {
		return true, fmt.Errorf("%w: SFTP session was lost", ErrResultUnknown)
	}
	if operation.Err() != nil {
		return true, operationFailure(operation, 60*time.Second)
	}
	if err == nil {
		now := time.Now()
		p.mu.Lock()
		link.lastUsed = now
		if link.parent != nil {
			link.parent.lastUsed = now
		}
		p.mu.Unlock()
	}
	return true, err
}

func (p *Pool) Probe(ctx context.Context, host string) (string, error) {
	return p.probe(ctx, host, false)
}

func (p *Pool) probe(ctx context.Context, host string, fresh bool) (string, error) {
	ctx, _, err := p.BeginRequest(ctx, host, false)
	if err != nil {
		return "", err
	}
	start := time.Now()
	result, err := p.run(ctx, host, "true", "", 15*time.Second, false, fresh)
	if err == nil && result.Code != 0 {
		err = fmt.Errorf("probe exited with status %d", result.Code)
	}
	finished := time.Now()
	elapsed := finished.Sub(start)
	p.noteNode(ctx, host, err, probeSuccess{at: finished, elapsed: elapsed})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%.1fs", elapsed.Seconds()), nil
}

func (p *Pool) Reconnect(ctx context.Context, host string) (string, error) {
	ctx, n, err := p.BeginRequest(ctx, host, false)
	if err != nil {
		return "", err
	}
	p.clearAuth(nodeAuthKey(host), n.Auth == "password" && n.Password == "")
	if n.Via != "direct" {
		cfg := p.Snapshot()
		if name, err := cfg.routeBastion(n); err == nil {
			p.clearAuth(bastionAuthKey(name), false)
		}
	}
	if n.Via != "hop" {
		slot := p.slotFor(host, false)
		if err := take(ctx, slot.handshake); err != nil {
			return "", err
		}
		p.mu.RLock()
		old := slot.link
		p.mu.RUnlock()
		p.invalidate(slot, old)
		<-slot.handshake
	}
	return p.probe(ctx, host, true)
}

func (p *Pool) ReconnectBastion(ctx context.Context, name string) (string, error) {
	p.clearAuth(bastionAuthKey(name), false)
	if _, _, err := p.getBastion(ctx, name); err != nil {
		return "", err
	}
	cfg := p.Snapshot()
	affected := []string{}
	for _, host := range slices.Sorted(maps.Keys(cfg.Nodes)) {
		n := cfg.Nodes[host]
		if n.Via == "direct" || !cfg.allowed(host) {
			continue
		}
		if routed, _ := cfg.routeBastion(n); routed == name {
			affected = append(affected, host)
		}
	}
	p.probeNodes(ctx, cfg, affected)
	ready := []string{}
	for _, row := range p.Status() {
		if row.Kind == "bastion" && row.Alias == name && row.State != "connected" {
			return "", errors.New("bastion disconnected after authentication")
		}
		if row.Kind == "node" && slices.Contains(affected, row.Alias) && (row.State == "connected" || row.State == "via-bastion") {
			ready = append(ready, row.Alias)
		}
	}
	return fmt.Sprintf("connected; %d of %d nodes ready", len(ready), len(affected)), nil
}

type nodeProbe struct {
	host string
	err  error
}

func (p *Pool) probeNodes(ctx context.Context, cfg *config, hosts []string) []nodeProbe {
	// One login attempt per shared bastion for this batch. A failed login is
	// reported on all dependent nodes instead of repeating the authentication.
	logins := make(map[string]func() error, len(cfg.Bastions))
	for name := range cfg.Bastions {
		logins[name] = sync.OnceValue(func() error {
			_, _, err := p.getBastion(ctx, name)
			return err
		})
	}
	results := make([]nodeProbe, len(hosts))
	probe := func(i int, host string) {
		req, n, err := p.BeginRequest(ctx, host, false)
		if err == nil && n.Via != "direct" {
			name, routeErr := cfg.routeBastion(n)
			err = routeErr
			if login := logins[name]; err == nil && login != nil {
				if loginErr := login(); loginErr != nil {
					err = fmt.Errorf("跳板机 %s 连接失败: %w", name, loginErr)
					p.noteNode(req, host, err, probeSuccess{})
				}
			}
		}
		if err == nil {
			_, err = p.Probe(req, host)
		}
		results[i] = nodeProbe{host: host, err: err}
	}
	limit := make(chan struct{}, 8)
	var group sync.WaitGroup
	for i, host := range hosts {
		if cfg.Nodes[host].Auth == "password" && cfg.Nodes[host].Via != "hop" {
			continue
		}
		group.Go(func() {
			if err := take(ctx, limit); err != nil {
				results[i] = nodeProbe{host: host, err: err}
				return
			}
			defer func() { <-limit }()
			probe(i, host)
		})
	}
	for i, host := range hosts {
		if cfg.Nodes[host].Auth == "password" && cfg.Nodes[host].Via != "hop" {
			probe(i, host)
		}
	}
	group.Wait()
	return results
}

func (p *Pool) WarmUp(ctx context.Context) {
	cfg := p.Snapshot()
	failed := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Bastions)) {
		if _, _, err := p.getBastion(ctx, name); err != nil {
			failed[name] = true
		}
	}
	nodes := []string{}
	for _, host := range slices.Sorted(maps.Keys(cfg.Nodes)) {
		n := cfg.Nodes[host]
		if cfg.allowed(host) {
			name, _ := cfg.routeBastion(n)
			if n.Via == "direct" || !failed[name] {
				nodes = append(nodes, host)
			}
		}
	}
	p.probeNodes(ctx, cfg, nodes)
}

func (p *Pool) Maintain(ctx context.Context) {
	p.mu.RLock()
	interval := time.Duration(p.cfg.Daemon.HeartbeatInterval * float64(time.Second))
	p.mu.RUnlock()
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.heartbeat(ctx)
		}
	}
}

func (p *Pool) heartbeat(ctx context.Context) {
	p.mu.RLock()
	var links []*poolLink
	for _, slot := range p.bastions {
		if linkLive(slot.link) {
			links = append(links, slot.link)
		}
	}
	wait := p.heartbeatTimeout
	p.mu.RUnlock()
	if wait <= 0 {
		wait = defaultHeartbeatTimeout
	}
	var wg sync.WaitGroup
	for _, link := range links {
		if !link.heartbeatBusy.CompareAndSwap(false, true) {
			p.logf("[%s] 上一次心跳仍在等待，跳过本轮心跳", link.label)
			continue
		}
		wg.Add(1)
		go func(link *poolLink) {
			defer wg.Done()
			probe, cancel := context.WithTimeout(ctx, wait)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer link.heartbeatBusy.Store(false)
				session, err := link.client.NewSession()
				if err != nil {
					done <- err
					return
				}
				defer session.Close()
				if probe.Err() != nil {
					done <- probe.Err()
					return
				}
				stop := context.AfterFunc(probe, func() { _ = session.Close() })
				defer stop()
				done <- session.Run("true")
			}()
			select {
			case err := <-done:
				if err != nil && ctx.Err() == nil {
					p.logf("[%s] 心跳失败: %v", link.label, err)
				}
			case <-probe.Done():
				// A failed heartbeat never opens another SSH connection. The
				// next real call can reestablish a confirmed dead transport.
				if ctx.Err() == nil {
					p.logf("[%s] 心跳超时 (%s)", link.label, wait)
				}
			}
		}(link)
	}
	wg.Wait()
}
