package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestConcurrentEditFileMultipleAliasesSameSFTPServer(t *testing.T) {
	address, key, trusted := startConcurrentSFTPServer(t, map[string]string{
		"note.txt": "line1=old1\nline2=old2\nline3=keep\n",
	}, 80*time.Millisecond)
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config{
		Nodes: map[string]node{
			"lab-a": {
				Via: "direct", Access: "full", Address: host, Port: uint16(port),
				User: "fixture", Auth: "key", Key: key, KnownHosts: trusted, DefaultCWD: "/workspace",
			},
			"lab-b": {
				Via: "direct", Access: "full", Address: host, Port: uint16(port),
				User: "fixture", Auth: "key", Key: key, KnownHosts: trusted, DefaultCWD: "/workspace",
			},
		},
	}
	cfg.Hosts.Allowed = []string{"*"}
	srv := startHTTP(t, cfg, 5*time.Second)

	var wg sync.WaitGroup
	errs := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		val, bad := callTool(t, srv, "edit_file", map[string]any{
			"host": "lab-a", "path": "note.txt", "old_str": "line1=old1", "new_str": "line1=new1",
		})
		if bad {
			errs[0] = val
		}
	}()
	go func() {
		defer wg.Done()
		val, bad := callTool(t, srv, "edit_file", map[string]any{
			"host": "lab-b", "path": "/workspace/note.txt", "old_str": "line2=old2", "new_str": "line2=new2",
		})
		if bad {
			errs[1] = val
		}
	}()
	wg.Wait()
	if errs[0] != "" || errs[1] != "" {
		t.Fatalf("concurrent multi-alias SFTP edits failed: %q / %q", errs[0], errs[1])
	}

	got, bad := callTool(t, srv, "read_file", map[string]any{"host": "lab-a", "path": "note.txt"})
	if bad {
		t.Fatalf("read_file failed: %s", got)
	}
	want := "     1\tline1=new1\n     2\tline2=new2\n     3\tline3=keep\n"
	if got != want {
		t.Fatalf("lost concurrent multi-alias SFTP edit:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestConcurrentEditFileHopMultipleAliasesSymlinkAndCAS(t *testing.T) {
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
	fileContent := "line1=old1\nline2=old2\nline3=old3\nline4=old4\n"
	var casConflicts atomic.Int32
	var casChecks atomic.Int32
	var casBarrierEnabled atomic.Bool
	var casBarrierCount atomic.Int32
	casBarrierDone := make(chan struct{})
	expectedHashRe := regexp.MustCompile(`"\$__cur" != "([0-9a-f]{64})"`)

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
							case strings.Contains(payload.Command, "readlink -f") && !strings.Contains(payload.Command, "stat -c %a") && !strings.Contains(payload.Command, "mktemp"):
								// Both link.txt and real.txt resolve to /srv/app/real.txt.
								_, _ = io.WriteString(channel, "/srv/app/real.txt\n")
							case strings.Contains(payload.Command, "stat -c %a") && !strings.Contains(payload.Command, "mktemp"):
								if casBarrierEnabled.Load() {
									storeMu.Lock()
									encoded := base64.StdEncoding.EncodeToString([]byte(fileContent))
									storeMu.Unlock()
									if n := casBarrierCount.Add(1); n == 2 {
										close(casBarrierDone)
									} else if n == 1 {
										select {
										case <-casBarrierDone:
										case <-time.After(5 * time.Second):
										}
									}
									_, _ = io.WriteString(channel, "644\n"+encoded)
								} else {
									time.Sleep(80 * time.Millisecond)
									storeMu.Lock()
									encoded := base64.StdEncoding.EncodeToString([]byte(fileContent))
									storeMu.Unlock()
									_, _ = io.WriteString(channel, "644\n"+encoded)
								}
							case strings.Contains(payload.Command, "mktemp"):
								stdinData, _ := io.ReadAll(channel)
								decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(stdinData)))
								if err != nil {
									_, _ = io.WriteString(channel.Stderr(), "bad base64")
									_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								storeMu.Lock()
								if m := expectedHashRe.FindStringSubmatch(payload.Command); len(m) == 2 {
									casChecks.Add(1)
									curSum := sha256.Sum256([]byte(fileContent))
									if hex.EncodeToString(curSum[:]) != m[1] {
										storeMu.Unlock()
										casConflicts.Add(1)
										_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{42}))
										return
									}
								}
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
	cfgPath := filepath.Join(t.TempDir(), "hop-multi.toml")
	cfgText := fmt.Sprintf(`[hosts]
allowed = ["*"]
[bastion]
host = %q
port = %s
user = "fixture"
key = %q
known_hosts = %q
[host.hop-a]
via = "hop"
node = "worker1"
default_cwd = "/srv/app"
access = "full"
[host.hop-b]
via = "hop"
node = "worker1"
default_cwd = "/srv/app"
access = "full"
[host.hop-ip]
via = "hop"
node = "10.0.0.1"
default_cwd = "/srv/app"
access = "full"
`, host, port, filepath.ToSlash(clientKeyPath), filepath.ToSlash(trust))
	fixtureFile(t, cfgPath, []byte(cfgText))
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := startHTTP(t, cfg, 5*time.Second)

	// Sub-scenario 1: two different aliases editing the same file via symlink vs real path.
	var wg sync.WaitGroup
	errs := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop-a", "path": "link.txt", "old_str": "line1=old1", "new_str": "line1=new1",
		})
		if bad {
			errs[0] = val
		}
	}()
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop-b", "path": "/srv/app/real.txt", "old_str": "line2=old2", "new_str": "line2=new2",
		})
		if bad {
			errs[1] = val
		}
	}()
	wg.Wait()
	if errs[0] != "" || errs[1] != "" {
		t.Fatalf("concurrent hop alias+symlink edits failed: %q / %q", errs[0], errs[1])
	}
	if conflicts := casConflicts.Load(); conflicts != 0 {
		t.Fatalf("expected physical+realpath lock to serialize hop-a/hop-b with 0 CAS conflicts, got %d", conflicts)
	}

	// Sub-scenario 2: different host spellings (worker1 vs 10.0.0.1) pointing to the
	// same underlying file still preserve both edits via SHA-256 CAS + retry.
	// Synchronize the initial reads so both goroutines observe the same pre-write
	// content deterministically and exercise CAS conflict + retry without load flakes.
	casBarrierEnabled.Store(true)
	defer casBarrierEnabled.Store(false)
	errs = make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop-a", "path": "real.txt", "old_str": "line3=old3", "new_str": "line3=new3",
		})
		if bad {
			errs[0] = val
		}
	}()
	go func() {
		defer wg.Done()
		val, bad := callTool(t, httpSrv, "edit_file", map[string]any{
			"host": "hop-ip", "path": "real.txt", "old_str": "line4=old4", "new_str": "line4=new4",
		})
		if bad {
			errs[1] = val
		}
	}()
	wg.Wait()
	if errs[0] != "" || errs[1] != "" {
		t.Fatalf("concurrent hop CAS edits failed: %q / %q", errs[0], errs[1])
	}
	if casChecks.Load() < 4 {
		t.Fatalf("expected CAS hash verification on every hop edit write, got %d checks", casChecks.Load())
	}
	if casConflicts.Load() < 1 {
		t.Fatalf("expected at least 1 CAS conflict and retry across differing host spellings, got %d", casConflicts.Load())
	}

	storeMu.Lock()
	got := fileContent
	storeMu.Unlock()
	want := "line1=new1\nline2=new2\nline3=new3\nline4=new4\n"
	if got != want {
		t.Fatalf("lost concurrent hop edit:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

func TestGlobFilesByteTruncationDiscardsPartialLineAndOmitsGenericMarker(t *testing.T) {
	longSeg := strings.Repeat("a", 1500)
	var b strings.Builder
	for i := 1; i <= 201; i++ {
		fmt.Fprintf(&b, "./dir/%s/file-%03d.txt\n", longSeg, i)
	}
	payload := b.String()
	if len(payload) <= defaultMaxOutputBytes {
		t.Fatalf("test fixture payload too small: %d <= %d", len(payload), defaultMaxOutputBytes)
	}

	fixture := startAdminSSH(t, "", func(cmd string) testExecution {
		return testExecution{
			known:  true,
			code:   141, // SIGPIPE from head -n 201
			stdout: payload,
		}
	})
	host, portStr, _ := net.SplitHostPort(fixture.listener.Addr().String())
	port, _ := strconv.ParseUint(portStr, 10, 16)
	cfg := &config{
		Nodes: map[string]node{"lab": {
			Via: "direct", Access: "read_only", Address: host, Port: uint16(port),
			User: "fixture", Auth: "key", Key: fixture.key, KnownHosts: fixture.trust,
		}},
	}
	cfg.Hosts.Allowed = []string{"*"}
	srv := startHTTP(t, cfg, 5*time.Second)

	got, bad := callTool(t, srv, "glob_files", map[string]any{"host": "lab", "pattern": "*.txt"})
	if bad {
		t.Fatalf("unexpected tool error: %s", got)
	}
	<-fixture.seen

	if strings.Contains(got, "exit_code:") {
		t.Fatalf("byte-truncated glob_files with SIGPIPE should not return command error: %q", got[:min(200, len(got))])
	}
	if strings.Contains(got, "chars]…") {
		t.Fatalf("glob_files must not embed generic head+tail truncation marker in results")
	}
	lines := strings.Split(got, "\n")
	if len(lines) < 2 {
		t.Fatalf("expected matched paths plus truncation footer, got %d lines", len(lines))
	}
	footer := lines[len(lines)-1]
	matched := lines[:len(lines)-1]
	wantFooter := fmt.Sprintf("…[truncated to first %d results due to output size limit]…", len(matched))
	if footer != wantFooter {
		t.Fatalf("unexpected footer: got %q, want %q", footer, wantFooter)
	}
	if len(matched) == 0 || len(matched) >= 200 {
		t.Fatalf("expected partial count < 200 due to 256 KiB cap, got %d", len(matched))
	}
	for i, line := range matched {
		wantLine := fmt.Sprintf("dir/%s/file-%03d.txt", longSeg, i+1)
		if line != wantLine {
			t.Fatalf("corrupted or truncated match at index %d: len=%d suffix=%q wantSuffix=%q",
				i, len(line), line[max(0, len(line)-30):], wantLine[max(0, len(wantLine)-30):])
		}
	}
}
