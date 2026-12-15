package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	defaultKeepaliveInterval   = 15 * time.Second
	defaultKeepaliveCountMax   = 8
	idleProbeThreshold         = 120 * time.Second
	idleProbeTimeout           = 5 * time.Second
	defaultHeartbeatTimeout    = 5 * time.Second
	maxInteractiveAuthFailures = 3
)

type PromptFunc func(context.Context, string, bool) (string, error)

var (
	ErrAccessDenied           = errors.New("node access denied")
	ErrResultUnknown          = errors.New("remote result unknown")
	ErrRemoteTimeout          = errors.New("remote command timed out")
	ErrMFARequired            = errors.New("bastion MFA verification code required")
	ErrStaticPasswordRequired = errors.New("static SSH password required")
	errPromptDeferred         = errors.New("password or verification prompt was canceled")
)

type ReloadResult struct {
	Added, Removed, Changed, Restart, NeedPassword []string
	AllowedChanged                                 bool
}

type NodeStatus struct {
	Alias, Kind, Via, Bastion, Access, State, LastError, Detail string
	Probe                                                       probeSuccess
	ConnectedAt                                                 time.Time
	GPU                                                         GPUStatus
}

type probeSuccess struct {
	at      time.Time
	elapsed time.Duration
}

type requestContextKey struct{}

type nodeRequest struct {
	pool           *Pool
	host           string
	write          bool
	version, epoch uint64
}

type poolLink struct {
	label         string
	client        *ssh.Client
	parent        *poolLink
	raw           net.Conn
	serverKeyFP   string
	closed        chan struct{}
	createdAt     time.Time
	lastUsed      time.Time // guarded by the Pool mutex
	localClose    atomic.Bool
	keepaliveFail atomic.Bool
	heartbeatBusy atomic.Bool
}

func (l *poolLink) hostLockIdentity(container, fallback string) string {
	if l != nil && l.serverKeyFP != "" {
		return fmt.Sprintf("sshkey\x00%s\x00%s", l.serverKeyFP, container)
	}
	if l != nil && l.client != nil && l.client.RemoteAddr() != nil {
		return fmt.Sprintf("raddr\x00%s\x00%s", l.client.RemoteAddr().String(), container)
	}
	return fallback
}

type poolSlot struct {
	handshake chan struct{}
	channels  chan struct{}
	link      *poolLink // guarded by the Pool mutex
}

type Pool struct {
	mu               sync.RWMutex
	cfg              *config
	nodes, bastions  map[string]*poolSlot
	borrowed         map[*poolLink]bool
	revisions        map[string]uint64
	epoch            uint64
	errors           map[string]string
	probes           map[string]probeSuccess
	gpuStatus        map[string]GPUStatus
	gpuIntervalWake  chan struct{}
	gpuPolling       atomic.Bool
	bastionErrors    map[string]string
	passwords        map[string]string
	refusals         map[string]error
	authFailures     map[string]int
	cooldown         map[string]time.Time
	prompt           PromptFunc
	promptSlot       chan struct{}
	log              func(string)
	remoteAuth       atomic.Bool
	forceRemoteAuth  atomic.Bool
	idleProbeAfter   time.Duration
	idleProbeWait    time.Duration
	heartbeatTimeout time.Duration
}

func newPool(cfg *config, prompt PromptFunc, logf ...func(string)) *Pool {
	var sink func(string)
	if len(logf) > 0 {
		sink = logf[0]
	}
	p := &Pool{
		cfg: copyConfig(cfg), prompt: prompt, log: sink,
		nodes: make(map[string]*poolSlot), bastions: make(map[string]*poolSlot),
		borrowed:  make(map[*poolLink]bool),
		revisions: make(map[string]uint64), errors: make(map[string]string), probes: make(map[string]probeSuccess),
		gpuStatus: make(map[string]GPUStatus), gpuIntervalWake: make(chan struct{}, 1),
		bastionErrors: make(map[string]string), passwords: make(map[string]string),
		refusals: make(map[string]error), authFailures: make(map[string]int), cooldown: make(map[string]time.Time),
		promptSlot:       make(chan struct{}, 1),
		idleProbeAfter:   idleProbeThreshold,
		idleProbeWait:    idleProbeTimeout,
		heartbeatTimeout: defaultHeartbeatTimeout,
	}
	p.remoteAuth.Store(cfg.Daemon.RemoteAuth)
	return p
}

func (p *Pool) RemoteAuth() bool {
	return p.remoteAuth.Load()
}

func (p *Pool) ForceRemoteAuth() bool {
	return p.forceRemoteAuth.Load()
}

func (p *Pool) SetForceRemoteAuth(forced bool) {
	p.mu.Lock()
	p.forceRemoteAuth.Store(forced)
	if forced {
		p.remoteAuth.Store(true)
		p.cfg.Daemon.RemoteAuth = true
	}
	p.mu.Unlock()
}

func (p *Pool) SetRemoteAuth(enabled bool) {
	p.mu.Lock()
	if !enabled && p.forceRemoteAuth.Load() {
		enabled = true
	}
	p.remoteAuth.Store(enabled)
	p.cfg.Daemon.RemoteAuth = enabled
	p.mu.Unlock()
}

func headlessAuthWarnings(cfg *config) []string {
	if cfg == nil {
		return nil
	}
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Bastions)) {
		b := cfg.Bastions[name]
		if b.Auth == "password" && b.Password == "" {
			label := "[bastion]"
			if name != defaultBastionName {
				label = fmt.Sprintf("[bastion.%s]", name)
			}
			warnings = append(warnings, fmt.Sprintf(
				"警告: 跳板机 %s 配置了 auth=\"password\" 但未配置明文 password；无头/远程认证模式不支持本地交互输入静态密码，请改用 SSH 密钥/证书/ssh-agent 或在 config.toml 中配置 password（MFA 动态码通过 authenticate_bastion 提交）",
				label,
			))
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(cfg.Nodes)) {
		if !cfg.allowed(alias) {
			continue
		}
		n := cfg.Nodes[alias]
		if n.Via != "hop" && n.Auth == "password" && n.Password == "" {
			warnings = append(warnings, fmt.Sprintf(
				"警告: 白名单节点 [host.%s] 配置了 auth=\"password\" 但未配置明文 password；无头/远程认证模式不支持本地交互输入密码，连接时将快速失败，请在 config.toml 中改用密钥/证书/ssh-agent (auth=\"key\") 或配置明文 password",
				alias,
			))
		}
	}
	return warnings
}

func (p *Pool) logHeadlessAuthWarnings() {
	for _, warning := range headlessAuthWarnings(p.Snapshot()) {
		p.logf("%s", warning)
	}
}

func (p *Pool) logf(format string, args ...any) {
	if p.log != nil {
		p.log(fmt.Sprintf(format, args...))
	}
}

func copyConfig(cfg *config) *config {
	copied := *cfg
	copied.Nodes = maps.Clone(cfg.Nodes)
	copied.Bastions = maps.Clone(cfg.Bastions)
	copied.Hosts.Allowed = slices.Clone(cfg.Hosts.Allowed)
	copied.Skills.Dirs = slices.Clone(cfg.Skills.Dirs)
	copied.patterns = compileAllowed(copied.Hosts.Allowed)
	return &copied
}

func (p *Pool) Snapshot() *config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return copyConfig(p.cfg)
}

func (p *Pool) BeginRequest(ctx context.Context, host string, write bool) (context.Context, node, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n, err := p.checkLocked(ctx, host, write)
	if err != nil {
		return nil, node{}, err
	}
	if req, _ := ctx.Value(requestContextKey{}).(*nodeRequest); req != nil {
		return ctx, n, nil
	}
	req := &nodeRequest{pool: p, host: host, write: write, version: p.revisions[host], epoch: p.epoch}
	return context.WithValue(ctx, requestContextKey{}, req), n, nil
}

func (p *Pool) checkLocked(ctx context.Context, host string, write bool) (node, error) {
	if err := ctx.Err(); err != nil {
		return node{}, err
	}
	n, err := p.cfg.target(host)
	if err != nil {
		return node{}, err
	}
	req, _ := ctx.Value(requestContextKey{}).(*nodeRequest)
	if req != nil {
		if p != req.pool || req.host != host || (write && !req.write) {
			return node{}, fmt.Errorf("%w: request differs from the admitted operation", ErrAccessDenied)
		}
		if p.revisions[host] != req.version || p.epoch != req.epoch {
			return node{}, fmt.Errorf("%w: host configuration changed; submit the request again", ErrAccessDenied)
		}
		write = write || req.write
	}
	if write && n.Access != "full" {
		return node{}, fmt.Errorf("%w: host is read-only; shell execution and writes require full access", ErrAccessDenied)
	}
	return n, nil
}

func (p *Pool) CheckRequest(ctx context.Context, host string, write bool) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, err := p.checkLocked(ctx, host, write)
	return err
}

func (p *Pool) Apply(next *config) (ReloadResult, error) {
	p.mu.Lock()
	old := p.cfg
	merged := copyConfig(next)
	if p.forceRemoteAuth.Load() {
		merged.Daemon.RemoteAuth = true
	}
	var result ReloadResult
	oldDaemon, nextDaemon := old.Daemon, merged.Daemon
	oldDaemon.RemoteAuth, nextDaemon.RemoteAuth = false, false
	oldDaemon.GPUPollInterval, nextDaemon.GPUPollInterval = 0, 0
	gpuIntervalChanged := old.Daemon.GPUPollInterval != merged.Daemon.GPUPollInterval
	if oldDaemon != nextDaemon {
		result.Restart = append(result.Restart, "daemon")
		remoteAuth := merged.Daemon.RemoteAuth
		gpuPollInterval := merged.Daemon.GPUPollInterval
		merged.Daemon = old.Daemon
		merged.Daemon.RemoteAuth = remoteAuth
		merged.Daemon.GPUPollInterval = gpuPollInterval
	}
	if !maps.Equal(old.Bastions, merged.Bastions) {
		result.Restart = append(result.Restart, "bastion")
		merged.Bastions = maps.Clone(old.Bastions)
	}
	if err := merged.validateRoutes(); err != nil {
		p.mu.Unlock()
		return ReloadResult{}, err
	}
	result.AllowedChanged = !reflect.DeepEqual(old.Hosts.Allowed, merged.Hosts.Allowed)
	var retire []*poolLink
	for host, oldNode := range old.Nodes {
		nextNode, exists := merged.Nodes[host]
		if !exists || nextNode != oldNode || old.allowed(host) != merged.allowed(host) {
			p.revisions[host]++
			delete(p.errors, host)
			delete(p.probes, host)
			delete(p.gpuStatus, host)
			delete(p.refusals, nodeAuthKey(host))
			delete(p.authFailures, nodeAuthKey(host))
		}
		// Access-only changes invalidate queued requests without interrupting
		// the transport of commands already submitted to SSH.
		oldRoute, newRoute := oldNode, nextNode
		oldRoute.Access, newRoute.Access = "", ""
		if !exists || oldRoute != newRoute {
			if slot := p.nodes[host]; slot != nil && slot.link != nil {
				retire = append(retire, slot.link)
				slot.link = nil
			}
		}
		if !exists || !sameLogin(oldNode, nextNode) {
			delete(p.passwords, nodeAuthKey(host))
			delete(p.cooldown, nodeAuthKey(host))
			delete(p.authFailures, nodeAuthKey(host))
		}
		switch {
		case !exists:
			result.Removed = append(result.Removed, host)
		case nextNode != oldNode:
			result.Changed = append(result.Changed, host)
		}
	}
	for host := range merged.Nodes {
		if _, exists := old.Nodes[host]; !exists {
			result.Added = append(result.Added, host)
			p.revisions[host]++
		}
	}
	for _, host := range append(slices.Clone(result.Added), result.Changed...) {
		n := merged.Nodes[host]
		if n.Via != "hop" && n.Auth == "password" && n.Password == "" && p.passwords[nodeAuthKey(host)] == "" {
			result.NeedPassword = append(result.NeedPassword, host)
		}
	}
	p.cfg = merged
	p.remoteAuth.Store(merged.Daemon.RemoteAuth)
	p.mu.Unlock()
	if gpuIntervalChanged {
		p.notifyGPUPollInterval()
	}
	for _, link := range retire {
		link.close()
	}
	for _, list := range [][]string{result.Added, result.Removed, result.Changed, result.Restart, result.NeedPassword} {
		slices.Sort(list)
	}
	return result, nil
}

func sameLogin(a, b node) bool {
	return a.Via == b.Via && a.Bastion == b.Bastion && a.Address == b.Address && a.Port == b.Port &&
		a.User == b.User && a.Auth == b.Auth && a.Password == b.Password
}

func take(ctx context.Context, slot chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case slot <- struct{}{}:
		return nil
	}
}

func (p *Pool) slotFor(name string, isBastion bool) *poolSlot {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := p.nodes
	if isBastion {
		all = p.bastions
	}
	slot := all[name]
	if slot == nil {
		slot = &poolSlot{handshake: make(chan struct{}, 1), channels: make(chan struct{}, 8)}
		all[name] = slot
	}
	return slot
}

func (link *poolLink) close() {
	link.localClose.Store(true)
	_ = link.raw.Close()
}

func linkLive(link *poolLink) bool {
	for link != nil {
		select {
		case <-link.closed:
			return false
		default:
			if link.parent == nil {
				return true
			}
			link = link.parent
		}
	}
	return false
}

func (p *Pool) borrowBastion(name string, src *poolLink) {
	if src == nil {
		return
	}
	clone := &poolLink{
		label:       src.label,
		client:      src.client,
		parent:      src.parent,
		raw:         src.raw,
		serverKeyFP: src.serverKeyFP,
		closed:      src.closed,
		createdAt:   src.createdAt,
		lastUsed:    time.Now(),
	}
	slot := p.slotFor(name, true)
	p.mu.Lock()
	p.borrowed[clone] = true
	slot.link = clone
	p.mu.Unlock()
}

func (p *Pool) invalidate(slot *poolSlot, old *poolLink) {
	p.mu.Lock()
	if slot.link == old {
		slot.link = nil
	}
	isBorrowed := p.borrowed[old]
	p.mu.Unlock()
	if old != nil && !isBorrowed {
		old.close()
	}
}

func (p *Pool) transport(ctx context.Context, host string, n node) (*poolLink, *poolSlot, error) {
	p.mu.RLock()
	cfg := p.cfg
	_, authErr := p.checkLocked(ctx, host, false)
	p.mu.RUnlock()
	if authErr != nil {
		return nil, nil, authErr
	}
	if n.Via == "hop" {
		name, err := cfg.routeBastion(n)
		if err != nil {
			return nil, nil, err
		}
		return p.getBastion(ctx, name)
	}

	slot := p.slotFor(host, false)
	if err := take(ctx, slot.handshake); err != nil {
		return nil, slot, err
	}
	defer func() { <-slot.handshake }()

	p.mu.RLock()
	_, authErr = p.checkLocked(ctx, host, false)
	link := slot.link
	var lastUsed time.Time
	if link != nil {
		lastUsed = link.lastUsed
	}
	p.mu.RUnlock()
	if authErr != nil {
		return nil, slot, authErr
	}
	if linkLive(link) {
		alive, err := p.probeIfIdle(ctx, link, lastUsed)
		if err != nil {
			return nil, slot, err
		}
		if alive {
			return link, slot, nil
		}
		p.invalidate(slot, link)
	} else if link != nil {
		p.invalidate(slot, link)
	}

	if n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(host)) && (p.prompt == nil || p.forceRemoteAuth.Load()) {
		err := staticNodePasswordError(host)
		p.noteNode(ctx, host, err, probeSuccess{})
		return nil, slot, err
	}

	var via *poolLink
	var fallbackKey string
	if n.Via == "bastion" {
		name, err := cfg.routeBastion(n)
		if err != nil {
			return nil, slot, err
		}
		via, _, err = p.getBastion(ctx, name)
		if err != nil {
			return nil, slot, err
		}
		fallbackKey = cfg.Bastions[name].Key
		if n.User == "" {
			n.User = cfg.Bastions[name].User
		}
	} else if len(cfg.Bastions) == 1 {
		for _, b := range cfg.Bastions {
			fallbackKey = b.Key
		}
	}
	if n.Key == "" {
		n.Key, n.Cert = fallbackKey, ""
	}
	if n.Address == "" {
		n.Address = host
	}

	wait := time.Duration(cfg.Daemon.ConnectTimeout * float64(time.Second))
	if wait <= 0 {
		wait = 20 * time.Second
	}
	if n.Auth == "password" {
		wait = max(wait, 60*time.Second)
	}
	if err := p.CheckRequest(ctx, host, false); err != nil {
		return nil, slot, err
	}

	link, err := p.dial(ctx, sshEndpoint{
		authKey: nodeAuthKey(host), label: host, host: n.Address, port: n.Port,
		user: n.User, auth: n.Auth, password: n.Password, key: n.Key, cert: n.Cert,
		knownHosts: n.KnownHosts, timeout: wait, parent: via,
	})
	if err != nil {
		p.noteNode(ctx, host, err, probeSuccess{})
		return nil, slot, err
	}
	p.mu.Lock()
	_, authErr = p.checkLocked(ctx, host, false)
	if authErr == nil && p.nodes[host] == slot {
		slot.link = link
		delete(p.errors, host)
	} else if authErr == nil {
		authErr = fmt.Errorf("%w: connection pool was reset; retry", ErrAccessDenied)
	}
	p.mu.Unlock()
	if authErr != nil {
		link.close()
		return nil, slot, authErr
	}
	if interval, count := cfg.keepaliveFor(n); interval > 0 && count > 0 {
		go p.keepAlive(link, interval, count)
	}
	return link, slot, nil
}

func (c *config) keepaliveFor(n node) (time.Duration, int) {
	if n.Via == "bastion" {
		if name, err := c.routeBastion(n); err == nil {
			b := c.Bastions[name]
			return time.Duration(b.KeepaliveInterval * float64(time.Second)), b.KeepaliveCountMax
		}
	} else if len(c.Bastions) == 1 {
		for _, b := range c.Bastions {
			return time.Duration(b.KeepaliveInterval * float64(time.Second)), b.KeepaliveCountMax
		}
	}
	return defaultKeepaliveInterval, defaultKeepaliveCountMax
}

func (p *Pool) probeIfIdle(ctx context.Context, link *poolLink, lastUsed time.Time) (bool, error) {
	threshold := p.idleProbeAfter
	if threshold <= 0 {
		threshold = idleProbeThreshold
	}
	if lastUsed.IsZero() || time.Since(lastUsed) < threshold {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	wait := p.idleProbeWait
	if wait <= 0 {
		wait = idleProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := link.client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			p.logf("[%s] 空闲连接探测失败 (%v)，将重新建立连接", link.label, err)
			return false, nil
		}
		now := time.Now()
		p.mu.Lock()
		link.lastUsed = now
		if link.parent != nil {
			link.parent.lastUsed = now
		}
		p.mu.Unlock()
		return true, nil
	case <-link.closed:
		return false, nil
	case <-probeCtx.Done():
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		p.logf("[%s] 空闲连接探测超时 (%s)，将重新建立连接", link.label, wait)
		return false, nil
	}
}

func (p *Pool) getBastion(ctx context.Context, name string) (*poolLink, *poolSlot, error) {
	slot := p.slotFor(name, true)
	if err := take(ctx, slot.handshake); err != nil {
		return nil, slot, err
	}
	defer func() { <-slot.handshake }()
	p.mu.RLock()
	b, configured := p.cfg.Bastions[name]
	link := slot.link
	var lastUsed time.Time
	if link != nil {
		lastUsed = link.lastUsed
	}
	epoch := p.epoch
	current := p.requestStillCurrentLocked(ctx)
	p.mu.RUnlock()
	if !current {
		return nil, slot, fmt.Errorf("%w: request changed before bastion login", ErrAccessDenied)
	}
	if !configured {
		return nil, slot, errors.New("bastion is not configured")
	}
	if linkLive(link) {
		alive, err := p.probeIfIdle(ctx, link, lastUsed)
		if err != nil {
			return nil, slot, err
		}
		if alive {
			return link, slot, nil
		}
		p.invalidate(slot, link)
	} else if link != nil {
		p.invalidate(slot, link)
	}
	link, err := p.dial(ctx, sshEndpoint{
		authKey: bastionAuthKey(name), label: "bastion " + name, bastionName: name, host: b.Host, port: b.Port,
		user: b.User, auth: b.Auth, password: b.Password, key: b.Key, knownHosts: b.KnownHosts,
		timeout: 120 * time.Second, bastion: true,
	})
	p.mu.Lock()
	if p.epoch != epoch || p.bastions[name] != slot {
		p.mu.Unlock()
		if link != nil {
			link.close()
		}
		return nil, slot, fmt.Errorf("%w: connection pool was reset; retry", ErrAccessDenied)
	}
	if err != nil {
		p.bastionErrors[name] = err.Error()
	} else {
		slot.link = link
		delete(p.bastionErrors, name)
		for host, n := range p.cfg.Nodes {
			if n.Via != "direct" {
				if route, _ := p.cfg.routeBastion(n); route == name {
					delete(p.probes, host)
					delete(p.errors, host)
				}
			}
		}
	}
	p.mu.Unlock()
	if link != nil && b.KeepaliveInterval > 0 && b.KeepaliveCountMax > 0 {
		go p.keepAlive(link, time.Duration(b.KeepaliveInterval*float64(time.Second)), b.KeepaliveCountMax)
	}
	return link, slot, err
}

func (p *Pool) keepAlive(link *poolLink, interval time.Duration, count int) {
	if interval <= 0 || count <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-link.closed:
			return
		case <-ticker.C:
			done := make(chan error, 1)
			go func() {
				// An SSH_MSG_REQUEST_FAILURE returns ok=false, err=nil, which is
				// still a valid liveness reply; a non-nil err means the transport died.
				_, _, err := link.client.SendRequest("keepalive@openssh.com", true, nil)
				done <- err
			}()
			timer := time.NewTimer(time.Duration(count) * interval)
			select {
			case err := <-done:
				timer.Stop()
				if err != nil {
					link.keepaliveFail.Store(true)
					link.close()
					return
				}
			case <-link.closed:
				timer.Stop()
				return
			case <-timer.C:
				link.keepaliveFail.Store(true)
				link.close()
				return
			}
		}
	}
}

func (p *Pool) logDrop(link *poolLink, err error) {
	if p.log == nil {
		return
	}
	now := time.Now()
	alive := now.Sub(link.createdAt).Truncate(time.Second)
	p.mu.RLock()
	idle := now.Sub(link.lastUsed).Truncate(time.Second)
	p.mu.RUnlock()
	hint := classifyDrop(alive, idle, link.localClose.Load(), link.keepaliveFail.Load(), err)
	p.logf("[%s] SSH 连接已断开 (存活 %s, 空闲 %s): %s", link.label, alive, idle, hint)
}

func classifyDrop(alive, idle time.Duration, localClose, keepaliveFail bool, err error) string {
	switch {
	case keepaliveFail:
		return "keepalive 超时或探测失败（网络中断或对端无响应）"
	case localClose:
		return "本地主动关闭（重置/重载/超时回收）"
	case errors.Is(err, io.EOF):
		if idle >= 60*time.Second {
			return "对端关闭连接（可能空闲超时或 NAT/防火墙回收）"
		}
		return "对端关闭连接（服务端主动断开或重启）"
	case err != nil:
		lower := strings.ToLower(err.Error())
		switch {
		case strings.Contains(lower, "reset by peer"), strings.Contains(lower, "forcibly closed"),
			strings.Contains(lower, "wsarecv"), strings.Contains(lower, "broken pipe"):
			return "连接被对端或中间网络重置（RST/防火墙断开）"
		case strings.Contains(lower, "timeout"):
			return "网络读写超时"
		case strings.Contains(lower, "closed network connection"):
			return "底层连接已关闭"
		default:
			return err.Error()
		}
	default:
		return "SSH 传输已关闭"
	}
}

func (p *Pool) noteNode(ctx context.Context, host string, operationErr error, probe probeSuccess) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.checkLocked(ctx, host, false); err != nil {
		return
	}
	if operationErr != nil {
		p.errors[host] = operationErr.Error()
		delete(p.probes, host)
	} else {
		delete(p.errors, host)
		if !probe.at.IsZero() {
			p.probes[host] = probe
		}
	}
}

func (p *Pool) Reset() {
	p.mu.Lock()
	links := make([]*poolLink, 0, len(p.nodes)+len(p.bastions))
	for _, group := range []map[string]*poolSlot{p.nodes, p.bastions} {
		for _, slot := range group {
			if slot.link != nil && !p.borrowed[slot.link] {
				links = append(links, slot.link)
			}
		}
	}
	clear(p.nodes)
	clear(p.bastions)
	clear(p.borrowed)
	clear(p.errors)
	clear(p.probes)
	clear(p.gpuStatus)
	clear(p.bastionErrors)
	clear(p.refusals)
	clear(p.authFailures)
	clear(p.cooldown)
	p.epoch++
	p.mu.Unlock()
	for _, link := range links {
		link.close()
	}
}

func (p *Pool) Status() []NodeStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rows := make([]NodeStatus, 0, len(p.cfg.Bastions)+len(p.cfg.Nodes))
	for _, name := range slices.Sorted(maps.Keys(p.cfg.Bastions)) {
		state := "offline"
		var connectedAt time.Time
		if slot := p.bastions[name]; slot != nil && linkLive(slot.link) {
			state = "connected"
			connectedAt = slot.link.createdAt
		}
		detail := state
		if err := p.bastionErrors[name]; err != "" {
			detail = err
		}
		rows = append(rows, NodeStatus{
			Alias: name, Kind: "bastion", Via: "bastion", Bastion: name,
			State: state, LastError: p.bastionErrors[name], Detail: detail, ConnectedAt: connectedAt,
		})
	}
	for _, host := range slices.Sorted(maps.Keys(p.cfg.Nodes)) {
		n := p.cfg.Nodes[host]
		row := NodeStatus{Alias: host, Kind: "node", Via: n.Via, Access: n.Access, State: "idle", LastError: p.errors[host]}
		row.Probe = p.probes[host]
		row.GPU = p.gpuStatus[host]
		if n.Via != "direct" {
			row.Bastion, _ = p.cfg.routeBastion(n)
		}
		switch {
		case !p.cfg.allowed(host):
			row.State, row.Access, row.Detail = "offline", "denied", "host is not in the allowed list"
		case n.Via != "hop" && n.Auth == "password" && n.Password == "" && p.passwords[nodeAuthKey(host)] == "":
			row.State, row.Detail = "offline", "waiting for password"
		case row.LastError != "":
			row.State, row.Detail = "offline", row.LastError
		case n.Via == "hop":
			row.State, row.Detail = "offline", "bastion disconnected"
			if slot := p.bastions[row.Bastion]; slot != nil && linkLive(slot.link) {
				row.State, row.Detail = "via-bastion", "bastion connected"
				row.ConnectedAt = slot.link.createdAt
			}
		default:
			if slot := p.nodes[host]; slot != nil && linkLive(slot.link) {
				row.State = "connected"
				row.ConnectedAt = slot.link.createdAt
			} else if n.Via == "bastion" {
				if slot := p.bastions[row.Bastion]; slot == nil || !linkLive(slot.link) {
					row.State, row.Detail = "offline", "bastion disconnected"
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func (p *Pool) ListHosts() string {
	cfg := p.Snapshot()
	rows := p.Status()
	lines := make([]string, 0, len(rows)+3)
	for _, row := range rows {
		if row.Kind != "bastion" {
			continue
		}
		b := cfg.Bastions[row.Alias]
		label := "bastion"
		if row.Alias != defaultBastionName {
			label += " " + row.Alias
		}
		lines = append(lines, fmt.Sprintf("%s: %s@%s:%d (%s)", label, b.User, b.Host, b.Port, row.State))
	}
	if len(lines) == 0 {
		lines = append(lines, "bastion: (not configured)")
	}
	heading := "[]"
	if len(cfg.Hosts.Allowed) > 0 {
		patterns := make([]string, 0, len(cfg.Hosts.Allowed))
		for _, pattern := range cfg.Hosts.Allowed {
			patterns = append(patterns, "'"+strings.ReplaceAll(pattern, "'", "\\'")+"'")
		}
		heading = "[" + strings.Join(patterns, ", ") + "]"
	}
	lines = append(lines, "allowed: "+heading, "configured hosts:")
	if len(cfg.Nodes) == 0 {
		lines = append(lines, "  (none)")
	}
	for _, row := range rows {
		if row.Kind != "node" {
			continue
		}
		n, ok := cfg.Nodes[row.Alias]
		if !ok {
			continue // A reload occurred after the configuration snapshot.
		}
		description, auth := n.Via, n.Auth
		switch n.Via {
		case "direct":
			description += fmt.Sprintf(" %s:%d", n.Address, n.Port)
		case "hop":
			description += " via bastion"
			auth = "key"
		}
		if row.Bastion != "" && len(cfg.Bastions) > 1 {
			description += " " + row.Bastion
		}
		if n.Via == "hop" && n.Container != "" {
			description += " → docker:" + n.Container
			if n.ContainerUser != "" {
				description += " (-u " + n.ContainerUser + ")"
			}
		}
		state := "disconnected"
		if row.State == "connected" || row.State == "via-bastion" {
			state = "connected"
		}
		lines = append(lines, fmt.Sprintf("  %s: %s, auth=%s, %s, access=%s", row.Alias, description, auth, state, row.Access))
	}
	return strings.Join(lines, "\n")
}

func brokenConnection(err error) bool {
	var netErr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || (errors.As(err, &netErr) && !netErr.Timeout())
}
