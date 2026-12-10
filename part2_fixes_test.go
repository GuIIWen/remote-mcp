package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// slowReadSFTPHandler wraps an sftp.FileReader to introduce a delay on reads,
// making unsynchronized concurrent read-modify-write races deterministic.
type slowReadSFTPHandler struct {
	base  sftp.FileReader
	delay time.Duration
}

func (h slowReadSFTPHandler) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	if h.delay > 0 {
		time.Sleep(h.delay)
	}
	return h.base.Fileread(r)
}

func startConcurrentSFTPServer(t *testing.T, initialFiles map[string]string, readDelay time.Duration) (address, key, trusted string) {
	t.Helper()
	listener := loopbackListener(t)
	key = writePrivateKey(t)
	keyBytes, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := newSigner(t)
	server := &ssh.ServerConfig{PublicKeyCallback: func(user ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if user.User() != "fixture" || string(k.Marshal()) != string(clientKey.PublicKey().Marshal()) {
			return nil, errors.New("unexpected fixture user or key")
		}
		return nil, nil
	}}
	server.AddHostKey(hostKey)

	handlers := sftp.InMemHandler()
	// Seed initial workspace files.
	peer, seed := net.Pipe()
	go func() {
		defer peer.Close()
		serveSFTP(peer, handlers)
	}()
	c, err := sftp.NewClientPipe(seed, seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Mkdir("/workspace"); err != nil {
		t.Fatal(err)
	}
	for name, content := range initialFiles {
		f, err := c.Create("/workspace/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, content); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.Close()
	_ = seed.Close()

	if readDelay > 0 {
		handlers.FileGet = slowReadSFTPHandler{base: handlers.FileGet, delay: readDelay}
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
				sConn, channels, requests, err := ssh.NewServerConn(raw, server)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(requests)
				for ch := range channels {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "only session supported")
						continue
					}
					go func(pending ssh.NewChannel) {
						stream, reqs, err := pending.Accept()
						if err != nil {
							return
						}
						defer stream.Close()
						for req := range reqs {
							var payload struct{ Subsystem string }
							if req.Type != "subsystem" || ssh.Unmarshal(req.Payload, &payload) != nil || payload.Subsystem != "sftp" {
								_ = req.Reply(false, nil)
								continue
							}
							if err := req.Reply(true, nil); err == nil {
								serveSFTP(stream, handlers)
							}
							return
						}
					}(ch)
				}
			}(conn)
		}
	}()

	address = listener.Addr().String()
	trusted = filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(address)}, hostKey.PublicKey())
	fixtureFile(t, trusted, []byte(line+"\n"))
	return address, key, trusted
}

func TestConcurrentEditFileDirectSFTPPreservesBothEdits(t *testing.T) {
	address, key, trusted := startConcurrentSFTPServer(t, map[string]string{
		"note.txt": "line1=old1\nline2=old2\nline3=keep\n",
	}, 60*time.Millisecond)
	cfg := writeConfig(t, address, key, trusted, `allowed = ["*"]`)
	srv := startHTTP(t, cfg, 5*time.Second)

	var wg sync.WaitGroup
	errs := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		val, bad := callTool(t, srv, "edit_file", map[string]any{
			"host": "lab-1", "path": "note.txt", "old_str": "line1=old1", "new_str": "line1=new1",
		})
		if bad {
			errs[0] = val
		}
	}()
	go func() {
		defer wg.Done()
		val, bad := callTool(t, srv, "edit_file", map[string]any{
			"host": "lab-1", "path": "./note.txt", "old_str": "line2=old2", "new_str": "line2=new2",
		})
		if bad {
			errs[1] = val
		}
	}()
	wg.Wait()
	if errs[0] != "" || errs[1] != "" {
		t.Fatalf("concurrent SFTP edits failed: %q / %q", errs[0], errs[1])
	}

	got, bad := callTool(t, srv, "read_file", map[string]any{"host": "lab-1", "path": "note.txt"})
	if bad {
		t.Fatalf("read_file failed: %s", got)
	}
	want := "     1\tline1=new1\n     2\tline2=new2\n     3\tline3=keep\n"
	if got != want {
		t.Fatalf("lost concurrent SFTP edit:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestConcurrentEditFileHopPreservesBothEdits(t *testing.T) {
	// Start a custom SSH bastion fixture that captures stdin on hop writes
	// and simulates a real file store with a small delay on reads.
	listener := loopbackListener(t)
	hostKey := newSigner(t)
	clientKeyPath := writePrivateKey(t)
	rawKey, err := os.ReadFile(clientKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ssh.ParsePrivateKey(rawKey)
	if err != nil {
		t.Fatal(err)
	}
	trust := filepath.Join(t.TempDir(), "known_hosts")
	fixtureFile(t, trust, []byte(knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, hostKey.PublicKey())+"\n"))

	var storeMu sync.Mutex
	fileContent := "alpha=oldA\nbeta=oldB\n"

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && bytes.Equal(k.Marshal(), clientKey.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostKey)

	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sConn, channels, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range channels {
					if ch.ChannelType() != "session" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(pending ssh.NewChannel) {
						channel, creqs, err := pending.Accept()
						if err != nil {
							return
						}
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var payload struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
								_ = req.Reply(false, nil)
								return
							}
							_ = req.Reply(true, nil)
							switch {
							case strings.Contains(payload.Command, "stat -c %a") && !strings.Contains(payload.Command, "mktemp"):
								time.Sleep(60 * time.Millisecond)
								storeMu.Lock()
								encoded := base64.StdEncoding.EncodeToString([]byte(fileContent))
								storeMu.Unlock()
								_, _ = io.WriteString(channel, "644\n"+encoded)
							case strings.Contains(payload.Command, "mktemp"):
								stdinData, _ := io.ReadAll(channel)
								decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(stdinData)))
								if err != nil {
									_, _ = io.WriteString(channel.Stderr(), "bad base64")
									_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								storeMu.Lock()
								fileContent = string(decoded)
								storeMu.Unlock()
							}
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}(ch)
				}
			}(raw)
		}
	}()

	host, port, _ := net.SplitHostPort(listener.Addr().String())
	cfgPath := filepath.Join(t.TempDir(), "hop.toml")
	cfgText := fmt.Sprintf(`[hosts]
allowed = ["*"]
[bastion]
host = %q
port = %s
user = "fixture"
key = %q
known_hosts = %q
[host.hop1]
via = "hop"
node = "worker1"
default_cwd = "/srv/app"
access = "full"
`, host, port, filepath.ToSlash(clientKeyPath), filepath.ToSlash(trust))
	fixtureFile(t, cfgPath, []byte(cfgText))
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := startHTTP(t, cfg, 5*time.Second)

	var wg sync.WaitGroup
	errs := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop1", "path": "note.txt", "old_str": "alpha=oldA", "new_str": "alpha=newA",
		})
		if bad {
			errs[0] = val
		}
	}()
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop1", "path": "/srv/app/./note.txt", "old_str": "beta=oldB", "new_str": "beta=newB",
		})
		if bad {
			errs[1] = val
		}
	}()
	wg.Wait()
	if errs[0] != "" || errs[1] != "" {
		t.Fatalf("concurrent hop edits failed: %q / %q", errs[0], errs[1])
	}

	storeMu.Lock()
	got := fileContent
	storeMu.Unlock()
	if got != "alpha=newA\nbeta=newB\n" {
		t.Fatalf("lost concurrent hop edit: got %q, want %q", got, "alpha=newA\nbeta=newB\n")
	}
}

func TestKeyedLockerConcurrencyCleanupAndCancel(t *testing.T) {
	var locker keyedLocker

	// Different keys must not block each other.
	unlockA, err := locker.lock(context.Background(), "host1\x00/a")
	if err != nil {
		t.Fatal(err)
	}
	unlockB, err := locker.lock(context.Background(), "host1\x00/b")
	if err != nil {
		t.Fatal(err)
	}

	// Waiting on a held key respects ctx cancellation and cleans up its refcount.
	waitCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := locker.lock(waitCtx, "host1\x00/a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded while waiting on held lock, got %v", err)
	}

	unlockB()
	unlockA()

	locker.mu.Lock()
	remaining := len(locker.locks)
	locker.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected all keyed lock entries to be cleaned up, %d remaining", remaining)
	}
}

func TestGlobFilesSurfacesFindErrorsAndHandlesSigpipeTruncation(t *testing.T) {
	var mode string
	var mu sync.Mutex

	fixture := startAdminSSH(t, "", func(cmd string) testExecution {
		mu.Lock()
		m := mode
		mu.Unlock()
		switch m {
		case "permission_denied":
			return testExecution{
				known:  true,
				code:   1,
				stderr: "find: './secret': Permission denied\n",
			}
		case "sigpipe_truncated":
			var b strings.Builder
			for i := 1; i <= 201; i++ {
				fmt.Fprintf(&b, "./dir/file-%03d.txt\n", i)
			}
			return testExecution{
				known:  true,
				code:   141,
				stdout: b.String(),
			}
		case "stderr_zero_exit":
			return testExecution{
				known:  true,
				code:   0,
				stderr: "find: warning: unreadable entry\n",
			}
		default:
			return testExecution{known: true, code: 0}
		}
	})

	host, port, _ := net.SplitHostPort(fixture.listener.Addr().String())
	p, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{
		Nodes: map[string]node{"lab": {
			Via: "direct", Access: "read_only", Address: host, Port: uint16(p),
			User: "fixture", Auth: "key", Key: fixture.key, KnownHosts: fixture.trust,
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	srv := startHTTP(t, cfg, 5*time.Second)

	// 1. Permission denied / find failure must NOT return "(no matches)".
	mu.Lock()
	mode = "permission_denied"
	mu.Unlock()
	got, bad := callTool(t, srv, "glob_files", map[string]any{"host": "lab", "pattern": "*.txt"})
	if bad {
		t.Fatalf("unexpected tool error: %s", got)
	}
	if strings.Contains(got, "(no matches)") || !strings.Contains(got, "exit_code: 1") || !strings.Contains(got, "Permission denied") {
		t.Fatalf("glob_files swallowed find failure: %q", got)
	}
	// Verify command uses POSIX FD redirection, not bash-only pipefail.
	cmd := <-fixture.seen
	if strings.Contains(cmd, "pipefail") || !strings.Contains(cmd, "head -n 201") {
		t.Fatalf("unexpected glob_files command: %q", cmd)
	}

	// 2. >200 matches where find exits with SIGPIPE (141) must truncate cleanly without error.
	mu.Lock()
	mode = "sigpipe_truncated"
	mu.Unlock()
	got, bad = callTool(t, srv, "glob_files", map[string]any{"host": "lab", "pattern": "*.txt"})
	if bad {
		t.Fatalf("unexpected tool error on sigpipe truncation: %s", got)
	}
	<-fixture.seen
	if strings.Contains(got, "exit_code:") {
		t.Fatalf("SIGPIPE truncation should not be reported as an error: %q", got)
	}
	if !strings.Contains(got, "dir/file-001.txt") || !strings.Contains(got, "dir/file-200.txt") ||
		strings.Contains(got, "dir/file-201.txt") || !strings.Contains(got, "…[truncated to first 200 results]…") {
		t.Fatalf("unexpected truncated glob output: %q", got)
	}

	// 3. Non-empty stderr with zero matches and exit 0 must surface stderr instead of "(no matches)".
	mu.Lock()
	mode = "stderr_zero_exit"
	mu.Unlock()
	got, bad = callTool(t, srv, "glob_files", map[string]any{"host": "lab", "pattern": "*.txt"})
	if bad {
		t.Fatalf("unexpected tool error: %s", got)
	}
	<-fixture.seen
	if strings.Contains(got, "(no matches)") || !strings.Contains(got, "unreadable entry") {
		t.Fatalf("glob_files swallowed stderr diagnostics: %q", got)
	}
}

func TestBoundedOutputBufferBoundsMemoryAndPreservesHeadTail(t *testing.T) {
	// Write 10 MiB in 64 KiB chunks into a 256 KiB boundedOutputBuffer.
	buf := newBoundedOutputBuffer(defaultMaxOutputBytes, true)
	const totalBytes = 10 << 20
	headMarker := "HEAD-START-MARKER:"
	tailMarker := ":TAIL-END-MARKER"
	_, _ = buf.Write([]byte(headMarker))
	chunk := bytes.Repeat([]byte("x"), 64*1024)
	remaining := totalBytes - len(headMarker) - len(tailMarker)
	for remaining > 0 {
		n := min(remaining, len(chunk))
		if written, err := buf.Write(chunk[:n]); err != nil || written != n {
			t.Fatalf("Write returned (%d, %v), want (%d, nil)", written, err, n)
		}
		remaining -= n
	}
	_, _ = buf.Write([]byte(tailMarker))

	if !buf.Truncated() {
		t.Fatal("expected buffer to report Truncated() == true")
	}
	if got := buf.BufferedBytes(); got > defaultMaxOutputBytes {
		t.Fatalf("BufferedBytes() = %d, exceeds cap %d", got, defaultMaxOutputBytes)
	}
	formatted, truncated := buf.Format(maxOutputRunes)
	if !truncated {
		t.Fatal("expected Format to report truncated=true")
	}
	if !strings.HasPrefix(formatted, headMarker) {
		t.Fatalf("formatted output lost head marker: %q", formatted[:min(40, len(formatted))])
	}
	if !strings.HasSuffix(formatted, tailMarker) {
		t.Fatalf("formatted output lost tail marker: %q", formatted[max(0, len(formatted)-40):])
	}
	wantMarker := fmt.Sprintf("\n…[truncated %d chars]…\n", totalBytes-maxOutputRunes)
	if !strings.Contains(formatted, wantMarker) {
		t.Fatalf("missing expected truncation marker %q", wantMarker)
	}
	if !utf8.ValidString(formatted) {
		t.Fatal("formatted output is not valid UTF-8")
	}

	// Multibyte UTF-8 split across boundary must stay valid UTF-8 without replacement runes.
	mbBuf := newBoundedOutputBuffer(100, true)
	mbData := strings.Repeat("中", 200) // 600 bytes, 200 runes
	for i := 0; i < len(mbData); i += 7 {
		end := min(i+7, len(mbData))
		_, _ = mbBuf.Write([]byte(mbData[i:end]))
	}
	mbOut, mbTrunc := mbBuf.Format(20)
	if !mbTrunc || !utf8.ValidString(mbOut) || strings.ContainsRune(mbOut, '\uFFFD') {
		t.Fatalf("multibyte bounded output corrupted UTF-8: trunc=%v out=%q", mbTrunc, mbOut)
	}
}

func TestReadShellAndPoolRunBoundHugeSingleLineOutput(t *testing.T) {
	// Stream a 2 MiB single line from the SSH fixture (which has no SFTP subsystem,
	// so read_file falls back to readShell).
	headTag := "     1\tBEGIN-HUGE-LINE-"
	tailTag := "-END-HUGE-LINE\n"
	hugeLine := headTag + strings.Repeat("A", 2<<20) + tailTag

	fixture := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{known: true, stdout: hugeLine}
	})
	host, port, _ := net.SplitHostPort(fixture.listener.Addr().String())
	p, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{
		Nodes: map[string]node{"lab": {
			Via: "direct", Access: "full", Address: host, Port: uint16(p),
			User: "fixture", Auth: "key", Key: fixture.key, KnownHosts: fixture.trust,
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	srv := startHTTP(t, cfg, 5*time.Second)

	got, bad := callTool(t, srv, "read_file", map[string]any{"host": "lab", "path": "huge.log"})
	if bad {
		t.Fatalf("read_file failed on huge single line: %s", got)
	}
	<-fixture.seen
	if !strings.HasPrefix(got, headTag) || !strings.HasSuffix(got, tailTag) {
		t.Fatalf("read_file did not preserve head/tail markers")
	}
	if strings.Count(got, "…[truncated ") != 1 {
		t.Fatalf("expected exactly one truncation marker (no double truncation), got %d", strings.Count(got, "…[truncated "))
	}
	wantOmitted := utf8.RuneCountInString(hugeLine) - maxOutputRunes
	if !strings.Contains(got, fmt.Sprintf("…[truncated %d chars]…", wantOmitted)) {
		t.Fatalf("unexpected truncation count in output")
	}

	// Also verify exec formatCommand does not double-truncate huge stdout.
	gotExec, bad := callTool(t, srv, "exec", map[string]any{"host": "lab", "command": "cat huge.log"})
	if bad {
		t.Fatalf("exec failed: %s", gotExec)
	}
	<-fixture.seen
	if strings.Count(gotExec, "…[truncated ") != 1 {
		t.Fatalf("exec double-truncated output: count=%d", strings.Count(gotExec, "…[truncated "))
	}
}

func TestReadHopRawSupportsLargeFilesAndEnforcesMaxEditBytes(t *testing.T) {
	// 1) A file larger than defaultMaxOutputBytes (256 KiB) but within maxEditFileBytes
	// must still be read completely by readHopRaw without hitting the default shell cap.
	largeContent := strings.Repeat("abcdefgh", 40*1024) // 320 KiB -> ~427 KiB base64
	oversized := false
	var mu sync.Mutex

	jump := startAdminSSH(t, "", func(cmd string) testExecution {
		mu.Lock()
		tooBig := oversized
		mu.Unlock()
		if tooBig {
			// Simulate remote ignoring size check and streaming too much base64.
			return testExecution{
				known:  true,
				stdout: "644\n" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("Z"), 64*1024)),
			}
		}
		return testExecution{
			known:  true,
			stdout: "644\n" + base64.StdEncoding.EncodeToString([]byte(largeContent)),
		}
	})
	host, port, _ := net.SplitHostPort(jump.listener.Addr().String())
	p, _ := strconv.ParseUint(port, 10, 16)
	cfg := &config{
		Bastions: map[string]bastionConfig{defaultBastionName: {
			Host: host, Port: uint16(p), User: "fixture", Key: jump.key, KnownHosts: jump.trust,
		}},
		Nodes: map[string]node{"hop1": {
			Via: "hop", Node: "worker1", Access: "full",
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	svc := &toolService{pool: newPool(cfg, nil), timeout: 5 * time.Second}
	defer svc.pool.Reset()

	got, mode, err := svc.readHopRaw(context.Background(), cfg.Nodes["hop1"], "hop1", "big.txt")
	if err != nil {
		t.Fatalf("readHopRaw failed for 320 KiB file: %v", err)
	}
	if mode != 0644 || got != largeContent {
		t.Fatalf("readHopRaw mismatch: mode=%o len=%d want=%d", mode, len(got), len(largeContent))
	}

	// 2) Lower maxEditFileBytes and verify bounded stdout capture rejects oversized payload.
	oldLimit := maxEditFileBytes
	maxEditFileBytes = 1024
	defer func() { maxEditFileBytes = oldLimit }()

	mu.Lock()
	oversized = true
	mu.Unlock()
	if _, _, err := svc.readHopRaw(context.Background(), cfg.Nodes["hop1"], "hop1", "huge.txt"); err == nil || !strings.Contains(err.Error(), "edit size limit") {
		t.Fatalf("expected edit size limit error, got %v", err)
	}
}
