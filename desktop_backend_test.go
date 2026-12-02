package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestDesktopFullProbeReportsAll22Nodes(t *testing.T) {
	var recoverHop atomic.Bool
	direct := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	jump := startAdminSSH(t, "", func(command string) testExecution {
		if strings.Contains(command, "'hop-04'") && !recoverHop.Load() {
			return testExecution{known: true, code: 255}
		}
		return testExecution{known: true}
	})
	address := func(listener net.Listener) (string, uint16) {
		host, port, err := net.SplitHostPort(listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			t.Fatal(err)
		}
		return host, uint16(n)
	}
	directHost, directPort := address(direct.listener)
	jumpHost, jumpPort := address(jump.listener)
	cfg := &config{
		Nodes: make(map[string]node),
		Bastions: map[string]bastionConfig{defaultBastionName: {
			Host: jumpHost, Port: jumpPort, User: "fixture", Auth: "key", Key: jump.key, KnownHosts: jump.trust,
		}},
	}
	for i := range 5 {
		cfg.Nodes[fmt.Sprintf("direct-%02d", i)] = node{
			Via: "direct", Access: "full", Auth: "key", User: "fixture",
			Address: directHost, Port: directPort, Key: direct.key, KnownHosts: direct.trust,
		}
	}
	for i := range 17 {
		alias := fmt.Sprintf("hop-%02d", i)
		cfg.Nodes[alias] = node{Via: "hop", Access: "read_only", Node: alias}
	}
	cfg.Hosts.Allowed = []string{"direct-*", "hop-0?", "hop-1[0-5]"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	backend := &desktopBackend{service: &runningService{
		ctx: ctx, tools: &toolService{pool: pool}, done: make(chan struct{}),
	}}

	first, err := backend.TestAll(ctx)
	if err != nil || !strings.Contains(first, "共 22 个节点 · 通过 20 · 失败 1 · 白名单外 1") ||
		!strings.Contains(first, "hop-04:") {
		t.Fatalf("first batch = %q, %v", first, err)
	}
	status := backend.Status()
	if len(status.Nodes) != 22 || len(status.Bastions) != 1 || !status.Bastions[0].Connected {
		t.Fatalf("unexpected desktop rows: %#v", status)
	}
	for _, row := range status.Nodes {
		switch row.Alias {
		case "hop-04":
			if row.Connection != "offline" || !row.ProbeAt.IsZero() || row.Detail == "" {
				t.Fatalf("failed hop: %#v", row)
			}
		case "hop-16":
			if row.Access != "denied" || !row.ProbeAt.IsZero() {
				t.Fatalf("excluded hop: %#v", row)
			}
		default:
			if row.ProbeAt.IsZero() {
				t.Fatalf("missing successful probe: %#v", row)
			}
		}
	}
	if got := len(jump.seen); got != 16 {
		t.Fatalf("batch submitted %d hop probes, expected 16", got)
	}
	recoverHop.Store(true)
	second, err := backend.ReconnectAll(ctx)
	if err != nil || !strings.Contains(second, "共 22 个节点 · 通过 21 · 失败 0 · 白名单外 1") {
		t.Fatalf("second batch = %q, %v", second, err)
	}
	if jump.accepted.Load() != 1 || direct.accepted.Load() != 5 {
		t.Fatalf("batch closed healthy transports: jump=%d, direct=%d", jump.accepted.Load(), direct.accepted.Load())
	}
}

func TestDesktopBatchSharesFailedBastionAuthentication(t *testing.T) {
	jump := startAdminSSH(t, "", func(string) testExecution { return testExecution{known: true} })
	var passwords atomic.Int32
	jump.server.PasswordCallback = func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
		passwords.Add(1)
		return nil, fmt.Errorf("fixture rejection")
	}
	host, port, _ := net.SplitHostPort(jump.listener.Addr().String())
	n, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{
		Nodes: map[string]node{"hop-a": {Via: "hop"}, "hop-b": {Via: "hop"}, "hop-c": {Via: "hop"}},
		Bastions: map[string]bastionConfig{defaultBastionName: {
			Host: host, Port: uint16(n), User: "fixture", Auth: "password", Password: "fixture-secret", KnownHosts: jump.trust,
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	backend := &desktopBackend{service: &runningService{
		ctx: ctx, tools: &toolService{pool: pool}, done: make(chan struct{}),
	}}
	msg, err := backend.TestAll(ctx)
	if err != nil || !strings.Contains(msg, "通过 0 · 失败 3") || passwords.Load() != 1 || len(jump.seen) != 0 {
		t.Fatalf("batch = %q, %v, passwords = %d, execs = %d", msg, err, passwords.Load(), len(jump.seen))
	}
}
