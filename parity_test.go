package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type testExecution struct {
	stdout string
	stderr string
	code   uint32
	known  bool
}

type adminSSHFixture struct {
	listener   net.Listener
	key, trust string
	seen       chan string
	accepted   atomic.Int32
	stallOpen  atomic.Bool
	server     *ssh.ServerConfig
	target     string
	exec       func(string) testExecution
	conns      sync.Map
}

func startAdminSSH(t *testing.T, target string, respond func(string) testExecution) *adminSSHFixture {
	t.Helper()
	listener := loopbackListener(t)
	host := newSigner(t)
	key := writePrivateKey(t)
	raw, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(t.TempDir(), "known_hosts")
	fixtureFile(t, trust, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, host.PublicKey())+"\n"))
	f := &adminSSHFixture{listener: listener, key: key, trust: trust, seen: make(chan string, 32), target: target, exec: respond, server: &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && slices.Equal(key.Marshal(), client.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("fixture authentication declined")
		},
	}}
	f.server.AddHostKey(host)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			f.conns.Store(conn, true)
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		f.conns.Range(func(conn, value any) bool { _ = conn.(net.Conn).Close(); return true })
	})
	return f
}

func (f *adminSSHFixture) serve(raw net.Conn) {
	defer raw.Close()
	defer f.conns.Delete(raw)
	conn, channels, requests, err := ssh.NewServerConn(raw, f.server)
	if err != nil {
		return
	}
	defer conn.Close()
	go func() {
		for r := range requests {
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
		}
	}()
	for ch := range channels {
		switch ch.ChannelType() {
		case "session":
			if !f.stallOpen.Swap(false) {
				go f.session(ch)
			}
		case "direct-tcpip":
			go f.forward(ch)
		default:
			_ = ch.Reject(ssh.UnknownChannelType, "fixture channel unsupported")
		}
	}
}

func (f *adminSSHFixture) session(pending ssh.NewChannel) {
	channel, requests, err := pending.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	for req := range requests {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var request struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &request); err != nil {
			_ = req.Reply(false, nil)
			return
		}
		_ = req.Reply(true, nil)
		f.seen <- request.Command
		response := f.exec(request.Command)
		_, _ = io.WriteString(channel, response.stdout)
		if response.stderr != "" {
			_, _ = io.WriteString(channel.Stderr(), response.stderr)
		}
		if response.known {
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{response.code}))
		}
		return
	}
}

func (f *adminSSHFixture) forward(pending ssh.NewChannel) {
	var request struct {
		Host       string
		Port       uint32
		Origin     string
		OriginPort uint32
	}
	if f.target == "" || ssh.Unmarshal(pending.ExtraData(), &request) != nil ||
		net.JoinHostPort(request.Host, strconv.Itoa(int(request.Port))) != f.target {
		_ = pending.Reject(ssh.Prohibited, "fixture only forwards to its own loopback target")
		return
	}
	dest, err := net.DialTimeout("tcp", f.target, time.Second)
	if err != nil {
		_ = pending.Reject(ssh.ConnectionFailed, "fixture target offline")
		return
	}
	defer dest.Close()
	channel, requests, err := pending.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	go ssh.DiscardRequests(requests)
	done := make(chan struct{})
	go func() { _, _ = io.Copy(dest, channel); _ = dest.(*net.TCPConn).CloseWrite(); close(done) }()
	_, _ = io.Copy(channel, dest)
	_ = channel.Close()
	<-done
}

func requireCommand(t *testing.T, f *adminSSHFixture, fragments ...string) {
	t.Helper()
	select {
	case command := <-f.seen:
		for _, text := range fragments {
			if !strings.Contains(command, text) {
				t.Fatalf("command %q lacks %q", command, text)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fixture did not receive a command")
	}
}

func TestFullToolsUseConfiguredRoutesAndPreserveResults(t *testing.T) {
	target := startAdminSSH(t, "", func(cmd string) testExecution {
		if strings.Contains(cmd, "lost-result") {
			return testExecution{stdout: "started"}
		}
		if strings.Contains(cmd, "exit 137") {
			return testExecution{known: true, code: 137}
		}
		return testExecution{known: true, stdout: "direct-ok\n"}
	})
	jump := startAdminSSH(t, target.listener.Addr().String(), func(cmd string) testExecution {
		switch {
		case strings.Contains(cmd, "awk"):
			return testExecution{known: true, stdout: "     2\tbeta\n"}
		case strings.Contains(cmd, " rg "):
			return testExecution{known: true, stdout: "note.txt:2:beta\n"}
		case strings.Contains(cmd, "find ."):
			return testExecution{known: true, stdout: "./nested/note.txt\n"}
		case strings.Contains(cmd, "stat -c %a") && !strings.Contains(cmd, "mktemp"):
			return testExecution{known: true, stdout: "644\n" + base64.StdEncoding.EncodeToString([]byte("beta\n"))}
		default:
			return testExecution{known: true}
		}
	})
	host, tPort, _ := net.SplitHostPort(target.listener.Addr().String())
	_, jumpPort, _ := net.SplitHostPort(jump.listener.Addr().String())
	cfgFile := filepath.Join(t.TempDir(), "routes.toml")
	cfgText := fmt.Sprintf(""+
		"[hosts]\nallowed = [\"*\"]\n"+
		"[bastion]\nhost=%q\nport=%s\nuser='fixture'\nkey=%q\nknown_hosts=%q\n"+
		"[host.direct]\nvia='direct'\naddress=%q\nport=%s\nuser='fixture'\nkey=%q\nknown_hosts=%q\n"+
		"[host.tunnel]\nvia='bastion'\naddress=%q\nport=%s\nuser='fixture'\nkey=%q\nknown_hosts=%q\n"+
		"[host.hop]\nvia='hop'\nnode='fixture'\ncontainer='fixture-box'\naccess='read_only'\n", host, jumpPort, jump.key, jump.trust, host, tPort, target.key, target.trust, host, tPort, target.key, target.trust)
	fixtureFile(t, cfgFile, []byte(cfgText))
	cfg, err := loadConfig(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := startHTTP(t, cfg, 2*time.Second)

	value, bad := callTool(t, httpServer, "exec", map[string]any{"host": "tunnel", "command": "echo fixture"})
	if bad || !strings.Contains(value, "direct-ok") {
		t.Fatalf("tunnel response %q error=%v", value, bad)
	}
	requireCommand(t, target, "echo fixture")

	value, bad = callTool(t, httpServer, "exec", map[string]any{"host": "direct", "command": "exit 137"})
	if bad || value != "exit_code: 137" {
		t.Fatalf("exit status %q error=%v", value, bad)
	}
	requireCommand(t, target, "exit 137")
	value, bad = callTool(t, httpServer, "exec", map[string]any{"host": "direct", "command": "lost-result"})
	if !bad || !strings.Contains(value, "unknown") {
		t.Fatalf("unknown result %q error=%v", value, bad)
	}
	requireCommand(t, target, "lost-result")
	select {
	case cmd := <-target.seen:
		t.Fatalf("command replayed: %q", cmd)
	default:
	}
	if target.accepted.Load() != 2 {
		t.Fatalf("known direct connection was not reused, accepted=%d", target.accepted.Load())
	}

	value, bad = callTool(t, httpServer, "read_file", map[string]any{"host": "hop", "path": "note.txt", "offset": 2, "limit": 1})
	if bad || value != "     2\tbeta\n" {
		t.Fatalf("hop returned %q error=%v", value, bad)
	}
	requireCommand(t, jump, "ssh", "BatchMode=yes", "docker exec", "fixture-box", "awk")
	value, bad = callTool(t, httpServer, "grep", map[string]any{"host": "hop", "pattern": "beta", "path": "."})
	if bad || !strings.Contains(value, "note.txt:2:beta") {
		t.Fatalf("grep %q error=%v", value, bad)
	}
	requireCommand(t, jump, "--regexp=", "beta")
	value, bad = callTool(t, httpServer, "glob_files", map[string]any{"host": "hop", "pattern": "**/*.txt"})
	if bad || value != "nested/note.txt" {
		t.Fatalf("glob %q error=%v", value, bad)
	}
	requireCommand(t, jump, "find .", "(.*/)?")
	if value, bad = callTool(t, httpServer, "write_file", map[string]any{"host": "hop", "path": "note.txt", "content": "block"}); !bad || !strings.Contains(value, "read-only") {
		t.Fatalf("read-only write %q error=%v", value, bad)
	}
	select {
	case cmd := <-jump.seen:
		t.Fatalf("denied write reached the bastion: %q", cmd)
	default:
	}
	if jump.accepted.Load() != 1 {
		t.Fatalf("jump connection was not shared, accepted=%d", jump.accepted.Load())
	}

	if err := os.WriteFile(cfgFile, []byte(strings.Replace(cfgText, `allowed = ["*"]`, `allowed = []`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if value, bad = callTool(t, httpServer, "reload_config", nil); bad || !strings.Contains(value, "allowed: changed") {
		t.Fatalf("reload %q error=%v", value, bad)
	}
	if value, bad = callTool(t, httpServer, "read_file", map[string]any{"host": "hop", "path": "note.txt"}); !bad || !strings.Contains(value, "allowed list") {
		t.Fatalf("read after reload %q error=%v", value, bad)
	}
	if value, bad = callTool(t, httpServer, "reset_connections", nil); bad || value != "ok: all connections reset" {
		t.Fatalf("reset %q error=%v", value, bad)
	}
}

func TestConfigReloadFencesAnAdmittedRequest(t *testing.T) {
	cfg := &config{Nodes: map[string]node{"fixture": {Via: "direct", Access: "full", Address: "127.0.0.1", User: "fixture", Auth: "key", Port: 22}}}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	ctx, _, err := pool.BeginRequest(context.Background(), "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	next := pool.Snapshot()
	current := next.Nodes["fixture"]
	current.Access = "read_only"
	next.Nodes["fixture"] = current
	if _, err = pool.Apply(next); err != nil {
		t.Fatal(err)
	}
	if err = pool.CheckRequest(ctx, "fixture", true); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("stale write admitted: %v", err)
	}
}

func TestBastionKeepsSavedPasswordOutOfOTPResponse(t *testing.T) {
	fixture := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "fixture ready\n", known: true}
	})
	fixture.server.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
		values, err := challenge("", "", []string{"One-time password: ", "Passwd: ", "Password: "}, []bool{false, false, false})
		if err != nil {
			return nil, err
		}
		if !slices.Equal(values, []string{"fixture-code", "saved-password", "operator-password"}) {
			return nil, errors.New("unexpected authentication responses")
		}
		return nil, nil
	}
	host, port, _ := net.SplitHostPort(fixture.listener.Addr().String())
	n, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{Bastions: map[string]bastionConfig{defaultBastionName: {
		Host: host, Port: uint16(n), User: "fixture", Auth: "password", Password: "saved-password", KnownHosts: fixture.trust,
	}}}
	var prompts []string
	pool := newPool(cfg, func(_ context.Context, question string, echo bool) (string, error) {
		if echo {
			return "", errors.New("expected hidden input")
		}
		prompts = append(prompts, question)
		if strings.Contains(question, "One-time") {
			return "fixture-code", nil
		}
		return "operator-password", nil
	})
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := pool.getBastion(ctx, defaultBastionName); err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 2 || !strings.Contains(prompts[0], "One-time") || !strings.Contains(prompts[1], "Password:") {
		t.Fatalf("unexpected operator prompts: %v", prompts)
	}
}

func TestStalledSSHChannelOpenTimesOutAndRecovers(t *testing.T) {
	f := startAdminSSH(t, "", func(string) testExecution {
		return testExecution{stdout: "ready\n", known: true}
	})
	host, port, _ := net.SplitHostPort(f.listener.Addr().String())
	p, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{
		Daemon: daemonConfig{ConnectTimeout: 0.2},
		Nodes: map[string]node{"fixture": {
			Via: "direct", Access: "full", Address: host, Port: uint16(p), User: "fixture",
			Auth: "key", Key: f.key, KnownHosts: f.trust,
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	defer pool.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pool.Run(ctx, "fixture", "true", "", time.Second, true); err != nil {
		t.Fatal(err)
	}
	f.stallOpen.Store(true)
	if _, err := pool.Run(ctx, "fixture", "true", "", time.Second, true); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("stalled channel did not time out: %v", err)
	}
	if r, err := pool.Run(ctx, "fixture", "true", "", time.Second, true); err != nil || r.Stdout != "ready\n" {
		t.Fatalf("could not recover after channel timeout: %#v, %v", r, err)
	}
	if len(f.seen) != 2 || f.accepted.Load() != 2 {
		t.Fatalf("unexpected executions or transports: %d / %d", len(f.seen), f.accepted.Load())
	}
}

func TestMCPAtomicWriteAndEditThroughSFTP(t *testing.T) {
	address, key, trusted, _, _ := startSSH(t)
	s := startHTTP(t, writeConfig(t, address, key, trusted, `allowed = ["*"]`), 5*time.Second)
	content := "first\nshared\nshared\n"
	args := map[string]any{"host": "lab-1", "path": "note.txt", "content": content}
	if value, bad := callTool(t, s, "write_file", args); bad || value != "ok: wrote 20 bytes to note.txt" {
		t.Fatalf("write response %q error=%v", value, bad)
	}
	edit := map[string]any{"host": "lab-1", "path": "note.txt", "old_str": "shared", "new_str": "changed"}
	if value, bad := callTool(t, s, "edit_file", edit); !bad || !strings.Contains(value, "appears 2 times") {
		t.Fatalf("ambiguous edit response %q error=%v", value, bad)
	}
	edit["replace_all"] = true
	if value, bad := callTool(t, s, "edit_file", edit); bad || value != "ok: replaced 2 occurrence(s) in note.txt" {
		t.Fatalf("edit response %q error=%v", value, bad)
	}
	value, bad := callTool(t, s, "read_file", map[string]any{"host": "lab-1", "path": "note.txt", "offset": 2, "limit": 2})
	if bad || value != "     2\tchanged\n     3\tchanged\n" {
		t.Fatalf("post-edit read %q error=%v", value, bad)
	}
}
