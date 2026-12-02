package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func setupSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestParseLegacyOptionsAndYAML(t *testing.T) {
	home := t.TempDir()
	opts, err := parseArgs([]string{"nodes.yaml", "--only", "alpha", "--timeout", "1.25"}, home, io.Discard)
	if err != nil || opts.only != "alpha" || opts.timeout != 1250*time.Millisecond ||
		opts.keyPath != filepath.Join(home, ".ssh", "id_ed25519") {
		t.Fatalf("positional-first options: %#v %v", opts, err)
	}
	file := filepath.Join(home, "nodes.yaml")
	yaml := "defaults:\n  user: admin\n  password: 'demo'\nnodes:\n  alpha:\n    ip: 127.0.0.1\n  beta:\n    ip: '::1'\n    port: 2222\n"
	if err := os.WriteFile(file, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	nodes, err := loadNodes(file)
	if err != nil || len(nodes) != 2 || nodes[0].address != "127.0.0.1:22" || nodes[1].address != "[::1]:2222" {
		t.Fatalf("loading defaults: %v", err)
	}
	selected, err := selectNodes(nodes, opts.only)
	if err != nil || len(selected) != 1 || selected[0].name != "alpha" {
		t.Fatal("selector did not pick alpha")
	}
	if _, err := selectNodes(nodes, "not-listed"); err == nil {
		t.Fatal("accepted a node absent from the configuration")
	}
}

func TestKnownHostsRejectsNewAndChangedUnverifiedKeys(t *testing.T) {
	store := &trustStore{path: filepath.Join(t.TempDir(), "known_hosts")}
	original := setupSigner(t).PublicKey()
	changed := setupSigner(t).PublicKey()
	addr := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2201}
	if _, err := store.verify(addr.String(), addr, original, ""); err == nil {
		t.Fatal("unconfirmed key was accepted")
	}
	if recorded, err := store.verify(addr.String(), addr, original, ssh.FingerprintSHA256(original)); err != nil || !recorded {
		t.Fatalf("confirmed first key: %v", err)
	}
	if recorded, err := store.verify(addr.String(), addr, original, ""); err != nil || recorded {
		t.Fatalf("stored key: %v", err)
	}
	old, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.verify(addr.String(), addr, changed, ssh.FingerprintSHA256(changed)); err == nil {
		t.Fatal("a supplied fingerprint bypassed a changed known_hosts entry")
	}
	now, err := os.ReadFile(store.path)
	if err != nil || !bytes.Equal(old, now) {
		t.Fatalf("known_hosts changed on mismatch: %v", err)
	}
}

func TestProvisionThroughLocalSSH(t *testing.T) {
	hostKey, clientKey := setupSigner(t), setupSigner(t)
	var installed atomic.Bool
	var passwordAttempts atomic.Int32
	server := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, supplied []byte) (*ssh.Permissions, error) {
			passwordAttempts.Add(1)
			if c.User() == "synthetic" && string(supplied) == "fixture-password" {
				return nil, nil
			}
			return nil, errors.New("rejected")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == "synthetic" && installed.Load() && bytes.Equal(key.Marshal(), clientKey.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("rejected")
		},
	}
	server.AddHostKey(hostKey)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(clientKey.PublicKey())))
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Go(func() { serveProvisionFixture(conn, server, public, &installed) })
		}
	})
	t.Cleanup(func() {
		listener.Close()
		workers.Wait()
	})
	opts := settings{timeout: time.Second, retries: 3}
	trust := &trustStore{path: filepath.Join(t.TempDir(), "known_hosts")}
	target := node{name: "local", address: listener.Addr().String(), user: "synthetic", password: "fixture-password"}
	ctx := context.Background()
	if result := provisionNode(ctx, target, clientKey, public, opts, trust); len(result.failures) != 1 ||
		result.attempts != 1 || passwordAttempts.Load() != 0 {
		t.Fatalf("the unknown host did not fail before credentials")
	}
	target.fingerprint = ssh.FingerprintSHA256(hostKey.PublicKey())
	bad := target
	bad.password = "incorrect-fixture-password"
	if result := provisionNode(ctx, bad, clientKey, public, opts, trust); len(result.failures) != 1 ||
		result.attempts != 1 || passwordAttempts.Load() != 1 {
		t.Fatalf("wrong password was replayed or did not fail")
	}
	if result := provisionNode(ctx, target, clientKey, public, opts, trust); !strings.Contains(result.notes, "key-only login verified") ||
		result.attempts != 1 || !installed.Load() {
		t.Fatalf("confirmed fixture provisioning failed: %v", result.failures)
	}
}

func serveProvisionFixture(conn net.Conn, config *ssh.ServerConfig, line string, installed *atomic.Bool) {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return
	}
	server, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	for next := range channels {
		if next.ChannelType() != "session" {
			_ = next.Reject(ssh.Prohibited, "session required")
			continue
		}
		channel, requests, err := next.Accept()
		if err != nil {
			continue
		}
		for request := range requests {
			var command struct{ Value string }
			recognized := request.Type == "exec" && ssh.Unmarshal(request.Payload, &command) == nil
			if !recognized {
				_ = request.Reply(false, nil)
				continue
			}
			_ = request.Reply(true, nil)
			status := uint32(1)
			switch command.Value {
			case "sh -s":
				input, err := io.ReadAll(channel)
				if err == nil && bytes.Contains(input, []byte(line)) {
					status = 0
					installed.Store(true)
					_, _ = io.WriteString(channel, "added\n")
				}
			case "true":
				status = 0
			}
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{status}))
			channel.Close()
			break
		}
	}
}
