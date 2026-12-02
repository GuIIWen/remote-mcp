package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type trustStore struct {
	mu   sync.Mutex
	path string
}

type trustError struct{ detail string }

func (e *trustError) Error() string { return e.detail }

func (store *trustStore) verify(endpoint string, remote net.Addr, key ssh.PublicKey, fingerprint string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if fingerprint != "" && subtle.ConstantTimeCompare([]byte(fingerprint), []byte(ssh.FingerprintSHA256(key))) != 1 {
		return false, &trustError{"server host key does not match the configured fingerprint"}
	}

	trusted, err := knownhosts.New(store.path)
	if err == nil {
		if err = trusted(endpoint, remote, key); err == nil {
			return false, nil
		}
		var mismatch *knownhosts.KeyError
		if !errors.As(err, &mismatch) || len(mismatch.Want) != 0 {
			return false, &trustError{"server host key is revoked or differs from known_hosts"}
		}
	} else if !os.IsNotExist(err) {
		return false, &trustError{"cannot load known_hosts"}
	}
	if fingerprint == "" {
		return false, &trustError{"host is absent from known_hosts and has no independently verified fingerprint"}
	}
	if err := store.appendKey(endpoint, key); err != nil {
		return false, &trustError{"cannot save the verified host key"}
	}
	return true, nil
}

func (store *trustStore) appendKey(endpoint string, key ssh.PublicKey) error {
	if err := os.MkdirAll(filepath.Dir(store.path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(store.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	prefix := ""
	if info.Size() > 0 {
		var prev [1]byte
		if _, err := file.ReadAt(prev[:], info.Size()-1); err != nil {
			return err
		}
		if prev[0] != '\n' {
			prefix = "\n"
		}
	}
	line := prefix + knownhosts.Line([]string{endpoint}, key) + "\n"
	if _, err := io.WriteString(file, line); err != nil {
		return err
	}
	return file.Sync()
}

type provisionError struct {
	detail    string
	retryable bool
}

func (e *provisionError) Error() string { return e.detail }

type connectedSSH struct {
	client *ssh.Client
	tcp    net.Conn
	stop   func() bool
}

type commandReply struct{ buffer bytes.Buffer }

func (reply *commandReply) Write(p []byte) (int, error) {
	count := len(p)
	_, _ = reply.buffer.Write(p[:min(count, 4096-reply.buffer.Len())])
	return count, nil
}

func (conn *connectedSSH) close() {
	conn.stop()
	_ = conn.tcp.Close()
	_ = conn.client.Close()
}

func connectNode(ctx context.Context, n node, opts settings, auth []ssh.AuthMethod, verify ssh.HostKeyCallback) (*connectedSSH, error) {
	dialer := net.Dialer{Timeout: opts.timeout}
	tcp, err := dialer.DialContext(ctx, "tcp", n.address)
	if err != nil {
		return nil, &provisionError{"SSH endpoint could not be reached", ctx.Err() == nil}
	}
	stop := context.AfterFunc(ctx, func() { _ = tcp.Close() })
	ok := false
	defer func() {
		if !ok {
			stop()
			tcp.Close()
		}
	}()
	if err := tcp.SetDeadline(time.Now().Add(opts.timeout)); err != nil {
		return nil, &provisionError{"cannot set the SSH connection deadline", false}
	}
	config := &ssh.ClientConfig{User: n.user, Auth: auth, HostKeyCallback: verify}
	transport, channels, requests, err := ssh.NewClientConn(tcp, n.address, config)
	if err != nil {
		return nil, err
	}
	ok = true
	return &connectedSSH{ssh.NewClient(transport, channels, requests), tcp, stop}, nil
}

func (conn *connectedSSH) run(command, stdin string, timeout time.Duration) (string, error) {
	if err := conn.tcp.SetDeadline(time.Now().Add(timeout)); err != nil {
		return "", err
	}
	session, err := conn.client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	var output commandReply
	session.Stdin = strings.NewReader(stdin)
	session.Stdout = &output
	if err := session.Run(command); err != nil {
		return "", err
	}
	return output.buffer.String(), nil
}

func passwordAuth(password string, used *bool) []ssh.AuthMethod {
	onePassword := func() (string, error) {
		if *used {
			return "", errors.New("password already submitted")
		}
		*used = true
		return password, nil
	}
	return []ssh.AuthMethod{
		ssh.PasswordCallback(onePassword),
		ssh.KeyboardInteractive(func(_, _ string, prompts []string, echoes []bool) ([]string, error) {
			if len(prompts) != 1 || len(echoes) != 1 || echoes[0] ||
				!strings.Contains(strings.ToLower(prompts[0]), "password") {
				return nil, errors.New("keyboard-interactive challenge is not a single password prompt")
			}
			answer, err := onePassword()
			if err != nil {
				return nil, err
			}
			return []string{answer}, nil
		}),
	}
}

func authorizedKeyInput(line string) string {
	quoted := "'" + strings.ReplaceAll(line, "'", "'\"'\"'") + "'"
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

func provisionNode(ctx context.Context, n node, signer ssh.Signer, line string, opts settings, trust *trustStore) nodeResult {
	result := nodeResult{node: n}
	for attempt := 1; attempt <= opts.retries; attempt++ {
		if ctx.Err() != nil {
			result.failures = append(result.failures, ctx.Err())
			break
		}
		result.attempts++
		notes, err := provisionAttempt(ctx, n, signer, line, opts, trust)
		if err == nil {
			result.notes = notes
			break
		}
		result.failures = append(result.failures, err)
		var retry *provisionError
		if !errors.As(err, &retry) || !retry.retryable || attempt == opts.retries {
			break
		}
		timer := time.NewTimer(time.Duration(attempt) * 2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return result
}

func provisionAttempt(ctx context.Context, n node, signer ssh.Signer, line string, opts settings, trust *trustStore) (string, error) {
	recorded := false
	verify := func(endpoint string, remote net.Addr, key ssh.PublicKey) error {
		var err error
		recorded, err = trust.verify(endpoint, remote, key, n.fingerprint)
		return err
	}
	used := false
	conn, err := connectNode(ctx, n, opts, passwordAuth(n.password, &used), verify)
	if err != nil {
		var trustErr *trustError
		var staged *provisionError
		if errors.As(err, &trustErr) || errors.As(err, &staged) {
			return "", err
		}
		var network net.Error
		if !used && ctx.Err() == nil && (errors.As(err, &network) || errors.Is(err, io.EOF)) {
			return "", &provisionError{"SSH transport failed before submitting credentials", true}
		}
		return "", &provisionError{"SSH authentication failed or was interrupted", false}
	}
	output, err := conn.run("sh -s", authorizedKeyInput(line), opts.timeout)
	conn.close()
	if err != nil {
		return "", &provisionError{"authorized_keys update failed or its result is unknown", false}
	}
	lines := strings.Fields(output)
	if len(lines) == 0 || lines[len(lines)-1] != "added" && lines[len(lines)-1] != "present" {
		return "", &provisionError{"authorized_keys update did not return a recognized result", false}
	}
	verifyOnly := func(endpoint string, remote net.Addr, key ssh.PublicKey) error {
		_, err := trust.verify(endpoint, remote, key, "")
		return err
	}
	conn, err = connectNode(ctx, n, opts, []ssh.AuthMethod{ssh.PublicKeys(signer)}, verifyOnly)
	if err != nil {
		return "", &provisionError{"key installation completed, but key-only verification could not connect", false}
	}
	defer conn.close()
	if _, err := conn.run("true", "", opts.timeout); err != nil {
		return "", &provisionError{"key installation completed, but the key-only verification command failed", false}
	}
	hostState := "host key already trusted"
	if recorded {
		hostState = "verified host key recorded"
	}
	return fmt.Sprintf("%s, authorized key %s, key-only login verified", hostState, lines[len(lines)-1]), nil
}
