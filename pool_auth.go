package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"remote-mcp/go-mvp/desktop"
)

var errHostKey = errors.New("SSH host key is not trusted")

type oneTimeOTPKey struct{}
type noPromptContextKey struct{}
type forceLocalAuthKey struct{}

func withNoPrompt(ctx context.Context) context.Context {
	return context.WithValue(ctx, noPromptContextKey{}, true)
}

func isNoPrompt(ctx context.Context) bool {
	v, _ := ctx.Value(noPromptContextKey{}).(bool)
	return v
}

func withForceLocalAuth(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceLocalAuthKey{}, true)
}

func isForceLocalAuth(ctx context.Context) bool {
	v, _ := ctx.Value(forceLocalAuthKey{}).(bool)
	return v
}

type oneTimeOTP struct {
	mu   sync.Mutex
	code string
	used bool
}

func (o *oneTimeOTP) take() (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.used || o.code == "" {
		return "", false
	}
	code := o.code
	o.code = ""
	o.used = true
	return code, true
}

func (o *oneTimeOTP) wasUsed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.used
}

func (o *oneTimeOTP) clear() {
	o.mu.Lock()
	o.code = ""
	o.used = true
	o.mu.Unlock()
}

func remoteError(ctx context.Context, err error, message string) error {
	var network net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return fmt.Errorf("%w: %s", ErrRemoteTimeout, message)
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, errHostKey):
		return err
	default:
		return errors.New(message)
	}
}

type sshEndpoint struct {
	authKey, label, bastionName, host, user, auth, password, key, cert, knownHosts string
	port                                                                           uint16
	timeout                                                                        time.Duration
	parent                                                                         *poolLink
	bastion                                                                        bool
}

func nodeAuthKey(host string) string    { return "node:" + host }
func bastionAuthKey(name string) string { return "bastion:" + name }

func (p *Pool) clearAuth(key string, clearPassword bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.refusals, key)
	delete(p.authFailures, key)
	delete(p.cooldown, key)
	if clearPassword {
		delete(p.passwords, key)
	}
}

func (p *Pool) ask(ctx context.Context, key, label, question string, echo bool) (string, error) {
	if isNoPrompt(ctx) {
		return "", errors.New("background probe skipped interactive authentication")
	}
	if p.prompt == nil {
		return "", errors.New("interactive SSH password or verification code required")
	}
	p.mu.RLock()
	if p.cooldown[key].After(time.Now()) {
		p.mu.RUnlock()
		return "", errPromptDeferred
	}
	p.mu.RUnlock()
	if err := take(ctx, p.promptSlot); err != nil {
		return "", err
	}
	defer func() { <-p.promptSlot }()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p.mu.RLock()
	if p.cooldown[key].After(time.Now()) {
		p.mu.RUnlock()
		return "", errPromptDeferred
	}
	p.mu.RUnlock()
	answer, err := p.prompt(ctx, "["+label+"] "+question, echo)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(err, desktop.ErrPromptCanceled) || errors.Is(err, errPromptDeferred) || (err == nil && answer == "") {
		p.mu.Lock()
		p.cooldown[key] = time.Now().Add(10 * time.Minute)
		p.mu.Unlock()
		p.logf("[%s] 认证输入已取消或为空，10 分钟内暂停弹窗", label)
		return "", errPromptDeferred
	}
	if err != nil {
		return "", err
	}
	return answer, nil
}

func (p *Pool) AuthenticateBastion(ctx context.Context, name, code string) (string, error) {
	if !p.RemoteAuth() {
		return "", errors.New("remote authentication mode is disabled; enable 远程认证模式 in the desktop app or set [daemon] remote_auth = true in config.toml")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return "", errors.New("verification code is required")
	}
	cfg := p.Snapshot()
	if len(cfg.Bastions) == 0 {
		return "", errors.New("no bastion is configured")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		if _, ok := cfg.Bastions[defaultBastionName]; ok {
			name = defaultBastionName
		} else if len(cfg.Bastions) == 1 {
			for only := range cfg.Bastions {
				name = only
			}
		} else {
			return "", fmt.Errorf("bastion name is required when multiple bastions are configured (%s)", strings.Join(slices.Sorted(maps.Keys(cfg.Bastions)), ", "))
		}
	}
	if _, ok := cfg.Bastions[name]; !ok {
		return "", fmt.Errorf("bastion %q is not configured", name)
	}
	p.clearAuth(bastionAuthKey(name), false)

	// If the bastion already looks live, verify transport liveness before consuming the OTP.
	slot := p.slotFor(name, true)
	p.mu.RLock()
	existing := slot.link
	p.mu.RUnlock()
	if linkLive(existing) {
		alive, err := p.probeIfIdle(ctx, existing, time.Unix(1, 0))
		if err != nil {
			return "", err
		}
		if alive {
			return fmt.Sprintf("ok: bastion %s is already connected", name), nil
		}
		p.invalidate(slot, existing)
	}

	otp := &oneTimeOTP{code: code}
	defer otp.clear()
	p.logf("[bastion %s] 收到远程一次性动态码，正在拨号认证", name)
	otpCtx := context.WithValue(ctx, oneTimeOTPKey{}, otp)
	if _, _, err := p.getBastion(otpCtx, name); err != nil {
		return "", err
	}
	return fmt.Sprintf("ok: bastion %s authenticated and connected", name), nil
}

func (p *Pool) dial(parent context.Context, ep sshEndpoint) (*poolLink, error) {
	otp, hasOTP := parent.Value(oneTimeOTPKey{}).(*oneTimeOTP)
	forceLocal := isForceLocalAuth(parent)
	remoteMode := ep.bastion && !forceLocal && (hasOTP || p.RemoteAuth())

	p.mu.RLock()
	if !hasOTP && p.cooldown[ep.authKey].After(time.Now()) {
		p.mu.RUnlock()
		return nil, errPromptDeferred
	}
	if refused := p.refusals[ep.authKey]; refused != nil {
		p.mu.RUnlock()
		return nil, refused
	}
	password := ep.password
	if password == "" {
		password = p.passwords[ep.authKey]
	}
	epoch := p.epoch
	p.mu.RUnlock()

	ctx, cancel := context.WithTimeout(parent, ep.timeout)
	defer cancel()
	var auth []ssh.AuthMethod
	if ep.auth != "password" {
		signers, err := endpointSigners(ep.key, ep.cert)
		if err != nil {
			return nil, err
		}
		if len(signers) > 0 {
			auth = append(auth, ssh.PublicKeys(signers...))
		}
	}

	var promptErr error
	sawNonPassword := false
	typedPassword := ""
	if ep.bastion || ep.auth == "password" {
		passwordSentCount := 0
		checkAuth := func() error {
			p.mu.RLock()
			defer p.mu.RUnlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			if p.epoch != epoch || !p.requestStillCurrentLocked(parent) {
				return fmt.Errorf("%w: SSH login parameters changed", ErrAccessDenied)
			}
			return nil
		}
		configuredPassword := func(inKbdInt bool) string {
			if password == "" {
				return ""
			}
			if passwordSentCount == 0 {
				passwordSentCount++
				return password
			}
			// On a bastion with password + MFA, a failed/expired OTP often makes PAM
			// re-prompt for the static password inside the same SSH handshake. Reuse
			// the configured/cached static password automatically (capped to prevent
			// lockouts), while still refusing to blindly loop a pure-password failure.
			if inKbdInt && ep.bastion && sawNonPassword && passwordSentCount < maxInteractiveAuthFailures {
				passwordSentCount++
				return password
			}
			return ""
		}
		ask := func(question string, echo bool) (string, error) {
			answer, err := p.ask(ctx, ep.authKey, ep.label, question, echo)
			if err == nil {
				err = checkAuth()
			}
			promptErr = err
			return answer, err
		}
		staticPasswordUnavailable := func() error {
			name := ep.bastionName
			if name == "" {
				name = ep.label
			}
			return fmt.Errorf("%w: bastion %q requires a static password (not configured or rejected); static passwords cannot be submitted via MCP — configure [bastion] password in config.toml or authenticate locally", ErrStaticPasswordRequired, name)
		}
		auth = append(auth, ssh.KeyboardInteractive(func(_, _ string, questions []string, echo []bool) ([]string, error) {
			sentThisChallenge := false
			challengeHadNonPassword := false
			replies := make([]string, len(questions))
			for i, question := range questions {
				if err := checkAuth(); err != nil {
					promptErr = err
					return nil, err
				}
				if passwordPrompt(question) {
					if !sentThisChallenge {
						if saved := configuredPassword(true); saved != "" {
							sentThisChallenge = true
							replies[i] = saved
							continue
						}
					}
					if remoteMode {
						promptErr = staticPasswordUnavailable()
						return nil, promptErr
					}
				} else {
					challengeHadNonPassword = true
					if ep.bastion && hasOTP {
						code, ok := otp.take()
						if !ok {
							promptErr = fmt.Errorf("%w: submitted MFA code was rejected for bastion %q; ask the user for a fresh verification code and call authenticate_bastion again", ErrMFARequired, ep.bastionName)
							return nil, promptErr
						}
						replies[i] = code
						continue
					}
					if remoteMode {
						q := strings.TrimSpace(question)
						promptErr = fmt.Errorf("%w: bastion %q requires MFA verification (%s). Ask the user for a fresh one-time verification code and call authenticate_bastion", ErrMFARequired, ep.bastionName, q)
						return nil, promptErr
					}
				}
				answer, err := ask(question, i < len(echo) && echo[i])
				if err != nil {
					return nil, err
				}
				replies[i] = answer
				if passwordPrompt(question) && password == "" {
					password, typedPassword = answer, answer
					passwordSentCount++
					sentThisChallenge = true
				}
			}
			if challengeHadNonPassword {
				sawNonPassword = true
			}
			promptErr = checkAuth()
			return replies, promptErr
		}), ssh.PasswordCallback(func() (string, error) {
			if promptErr != nil {
				return "", promptErr
			}
			if err := checkAuth(); err != nil {
				promptErr = err
				return "", err
			}
			if saved := configuredPassword(false); saved != "" {
				return saved, nil
			}
			if remoteMode {
				if passwordSentCount > 0 {
					return "", errors.New("no unused SSH password available")
				}
				promptErr = staticPasswordUnavailable()
				return "", promptErr
			}
			if passwordSentCount > 0 || (ep.bastion && ep.auth != "password") {
				return "", errors.New("no unused SSH password available")
			}
			answer, err := ask("password: ", false)
			if err == nil {
				password, typedPassword = answer, answer
				passwordSentCount++
			}
			return answer, err
		}))
	} else if len(auth) == 0 {
		return nil, errors.New("no configured or default SSH private key is available")
	}

	// Preserve the Python application's explicit configuration contract. When
	// configured, known_hosts is authoritative and is never silently bypassed.
	verify := ssh.InsecureIgnoreHostKey()
	if ep.knownHosts != "" {
		check, err := knownhosts.New(ep.knownHosts)
		if err != nil {
			return nil, errors.New("cannot load configured known_hosts")
		}
		verify = func(host string, address net.Addr, key ssh.PublicKey) error {
			if err := check(host, address, key); err != nil {
				return errHostKey
			}
			return nil
		}
	}
	var serverKeyFP string
	innerVerify := verify
	verify = func(host string, address net.Addr, key ssh.PublicKey) error {
		if err := innerVerify(host, address, key); err != nil {
			return err
		}
		if key != nil {
			serverKeyFP = ssh.FingerprintSHA256(key)
		}
		return nil
	}
	address := net.JoinHostPort(ep.host, strconv.Itoa(int(ep.port)))
	var raw net.Conn
	var err error
	if ep.parent != nil {
		raw, err = ep.parent.client.DialContext(ctx, "tcp", address)
	} else {
		raw, err = (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return nil, remoteError(ctx, err, "cannot connect to the configured SSH endpoint")
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	transport, channels, requests, err := ssh.NewClientConn(raw, address, &ssh.ClientConfig{
		User: ep.user, Auth: auth, HostKeyCallback: verify,
	})
	if !stop() || err != nil {
		_ = raw.Close()
		if promptErr != nil {
			return nil, promptErr
		}
		if ctx.Err() == nil && err != nil && strings.Contains(err.Error(), "unable to authenticate") {
			rejected := errors.New("SSH authentication was rejected")
			// Bastion OTPs can expire, but a configured password rejected on a
			// password node is immediately blocked, while interactive typed
			// passwords allow up to maxInteractiveAuthFailures attempts.
			if (ep.auth == "password" || ep.bastion) && password != "" {
				p.mu.Lock()
				if p.epoch == epoch && p.requestStillCurrentLocked(parent) {
					if ep.password == "" && (!ep.bastion || !sawNonPassword) {
						delete(p.passwords, ep.authKey)
					}
					if !ep.bastion {
						if ep.password != "" {
							p.refusals[ep.authKey] = rejected
						} else {
							p.authFailures[ep.authKey]++
							if p.authFailures[ep.authKey] >= maxInteractiveAuthFailures {
								p.refusals[ep.authKey] = rejected
							}
						}
					}
				}
				p.mu.Unlock()
			}
			if ep.bastion && hasOTP {
				if otp.wasUsed() {
					return nil, fmt.Errorf("%w: submitted MFA code was rejected for bastion %q; ask the user for a fresh verification code and call authenticate_bastion again", ErrMFARequired, ep.bastionName)
				}
				return nil, fmt.Errorf("SSH authentication was rejected before MFA prompt for bastion %q (check configured key/password)", ep.bastionName)
			}
			return nil, rejected
		}
		return nil, remoteError(ctx, err, "SSH handshake or authentication failed")
	}

	now := time.Now()
	client := ssh.NewClient(transport, channels, requests)
	link := &poolLink{
		label:       ep.label,
		raw:         raw,
		client:      client,
		parent:      ep.parent,
		serverKeyFP: serverKeyFP,
		closed:      make(chan struct{}),
		createdAt:   now,
		lastUsed:    now,
	}
	p.logf("[%s] SSH 连接已建立 (%s@%s:%d)", ep.label, ep.user, ep.host, ep.port)
	go func() {
		waitErr := client.Wait()
		close(link.closed)
		p.logDrop(link, waitErr)
	}()
	p.mu.Lock()
	if p.epoch == epoch && p.requestStillCurrentLocked(parent) {
		delete(p.authFailures, ep.authKey)
		if (ep.auth == "password" || ep.bastion) && ep.password == "" && typedPassword != "" {
			p.passwords[ep.authKey] = typedPassword
		}
	}
	p.mu.Unlock()
	return link, nil
}

func (p *Pool) requestStillCurrentLocked(ctx context.Context) bool {
	req, _ := ctx.Value(requestContextKey{}).(*nodeRequest)
	if req == nil {
		return ctx.Err() == nil
	}
	_, err := p.checkLocked(ctx, req.host, false)
	return err == nil
}

func passwordPrompt(question string) bool {
	q := strings.ToLower(strings.TrimSpace(question))
	if strings.HasSuffix(q, "'s password:") || strings.HasSuffix(q, "'s password") {
		return true
	}
	for _, marker := range []string{"one-time", "one time", "onetime", "otp", "token", "verif", "code", "2fa", "mfa", "验证码", "动态", "passcode", "authenticator", "totp"} {
		if strings.Contains(q, marker) {
			return false
		}
	}
	return strings.Contains(q, "password") || strings.Contains(q, "passwd") || strings.Contains(q, "密码") || strings.Contains(q, "口令")
}

func endpointSigners(filename, certFile string) ([]ssh.Signer, error) {
	if filename != "" {
		signer, err := loadSigner(filename, certFile)
		if err != nil {
			return nil, err
		}
		return []ssh.Signer{signer}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil
	}
	var keys []ssh.Signer
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa", "id_dsa"} {
		filename = filepath.Join(home, ".ssh", name)
		certPath := filename + "-cert.pub"
		if _, err := os.Stat(certPath); err == nil {
			if signer, err := loadSigner(filename, certPath); err == nil {
				keys = append(keys, signer)
			}
		}
		if signer, err := loadSigner(filename, ""); err == nil {
			keys = append(keys, signer)
		}
	}
	return keys, nil
}

func loadSigner(filename, certFile string) (ssh.Signer, error) {
	key, err := os.ReadFile(filename)
	if err != nil {
		return nil, errors.New("cannot read configured SSH private key")
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, errors.New("invalid SSH private key or key requires a passphrase")
	}
	if certFile == "" {
		return signer, nil
	}
	raw, err := os.ReadFile(certFile)
	if err != nil {
		return nil, errors.New("cannot read configured SSH certificate")
	}
	public, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		return nil, errors.New("invalid configured SSH certificate")
	}
	cert, ok := public.(*ssh.Certificate)
	if !ok {
		return nil, errors.New("configured SSH certificate is not a certificate")
	}
	signer, err = ssh.NewCertSigner(cert, signer)
	if err != nil {
		return nil, fmt.Errorf("configured SSH certificate does not match the private key")
	}
	return signer, nil
}
