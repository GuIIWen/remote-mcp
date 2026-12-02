package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"remote-mcp/go-mvp/desktop"
)

var errHostKey = errors.New("SSH host key is not trusted")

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
	authKey, label, host, user, auth, password, key, cert, knownHosts string
	port                                                              uint16
	timeout                                                           time.Duration
	parent                                                            *poolLink
	bastion                                                           bool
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

func (p *Pool) dial(parent context.Context, ep sshEndpoint) (*poolLink, error) {
	p.mu.RLock()
	if p.cooldown[ep.authKey].After(time.Now()) {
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
	if ep.bastion || ep.auth == "password" {
		passwordSent := false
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
		configuredPassword := func() string {
			if password == "" || passwordSent {
				return ""
			}
			passwordSent = true
			return password
		}
		ask := func(question string, echo bool) (string, error) {
			answer, err := p.ask(ctx, ep.authKey, ep.label, question, echo)
			if err == nil {
				err = checkAuth()
			}
			promptErr = err
			return answer, err
		}
		auth = append(auth, ssh.KeyboardInteractive(func(_, _ string, questions []string, echo []bool) ([]string, error) {
			replies := make([]string, len(questions))
			for i, question := range questions {
				if err := checkAuth(); err != nil {
					promptErr = err
					return nil, err
				}
				if passwordPrompt(question) {
					if saved := configuredPassword(); saved != "" {
						replies[i] = saved
						continue
					}
				}
				answer, err := ask(question, i < len(echo) && echo[i])
				if err != nil {
					return nil, err
				}
				replies[i] = answer
				if (!ep.bastion || ep.auth == "password") && passwordPrompt(question) && password == "" {
					password, passwordSent = answer, true
				}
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
			if saved := configuredPassword(); saved != "" {
				return saved, nil
			}
			if passwordSent || (ep.bastion && ep.auth != "password") {
				return "", errors.New("no unused SSH password available")
			}
			answer, err := ask("password: ", false)
			if err == nil {
				password, passwordSent = answer, true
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
			if ep.auth == "password" && password != "" {
				p.mu.Lock()
				if p.epoch == epoch && p.requestStillCurrentLocked(parent) {
					if ep.password == "" {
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
			return nil, rejected
		}
		return nil, remoteError(ctx, err, "SSH handshake or authentication failed")
	}

	now := time.Now()
	client := ssh.NewClient(transport, channels, requests)
	link := &poolLink{
		label:     ep.label,
		raw:       raw,
		client:    client,
		parent:    ep.parent,
		closed:    make(chan struct{}),
		createdAt: now,
		lastUsed:  now,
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
		if ep.auth == "password" && ep.password == "" && password != "" {
			p.passwords[ep.authKey] = password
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
	q := strings.ToLower(question)
	for _, marker := range []string{"one-time", "one time", "onetime", "otp", "token", "verif", "code", "2fa", "mfa", "验证码", "动态"} {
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
