package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Activity struct {
	ID                   uint64
	Host, Action, Status string
	Time                 time.Time
}

type toolService struct {
	pool       *Pool
	catalog    *skillsCatalog
	jobs       *jobManager
	leases     fleetLeaseProvider
	now        func() time.Time
	configFile string
	timeout    time.Duration
	background context.Context

	mu        sync.Mutex
	auditMu   sync.Mutex
	fileLocks keyedLocker
	activity  []Activity
	nextID    uint64
}

type execArgs struct {
	Host    string `json:"host"`
	Command string `json:"command"`
	CWD     string `json:"cwd,omitempty"`
	Timeout int    `json:"timeout,omitempty" jsonschema:"timeout in seconds (default 60)"`
}

type writeArgs struct {
	Host    string `json:"host"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

type editArgs struct {
	Host       string `json:"host"`
	Path       string `json:"path"`
	Old        string `json:"old_str"`
	New        string `json:"new_str"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

type grepArgs struct {
	Host    string `json:"host"`
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
	Glob    string `json:"glob,omitempty"`
	Context int    `json:"context,omitempty"`
}

type globArgs struct {
	Host    string `json:"host"`
	Pattern string `json:"pattern"`
	Base    string `json:"base,omitempty"`
}

type authenticateBastionArgs struct {
	Bastion string `json:"bastion,omitempty" jsonschema:"configured bastion name (optional when only default or a single bastion is configured)"`
	Code    string `json:"code" jsonschema:"one-time MFA/TOTP verification code supplied live by the user (never a static password)"`
}

func addNodeTool[T any](srv *mcp.Server, svc *toolService, name, description string, write bool, alias func(T) string, invoke func(context.Context, node, T) (string, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description}, func(ctx context.Context, _ *mcp.CallToolRequest, args T) (*mcp.CallToolResult, any, error) {
		host := alias(args)
		id := svc.beginActivity(host, name)
		ctx, n, err := svc.pool.BeginRequest(ctx, host, write)
		var value string
		if err == nil {
			value, err = invoke(ctx, n, args)
		}
		svc.finishActivity(id, activityStatus(value, err, write))
		if err != nil {
			return nil, nil, err
		}
		return textResult(value), nil, nil
	})
}

func (s *toolService) register(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: "list_hosts", Description: "List configured nodes, routes, access and connection status"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return textResult(s.pool.ListHosts()), nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "fleet_status", Description: "Read-only fleet GPU/DCU availability, freshness, process attribution and cooperative lease status normalized per physical host"}, func(ctx context.Context, _ *mcp.CallToolRequest, args fleetStatusArgs) (*mcp.CallToolResult, any, error) {
		label := "fleet"
		if len(args.Hosts) > 0 {
			label = strings.Join(args.Hosts, ",")
		}
		id := s.beginActivity(label, "fleet_status")
		value, err := s.fleetStatus(ctx, args)
		s.finishActivity(id, activityStatus(value, err, false))
		if err != nil {
			return nil, nil, err
		}
		return textResult(value), nil, nil
	})
	s.registerJobTools(srv)
	addNodeTool(srv, s, "exec", "Run a shell command on an authorized remote node", true, func(a execArgs) string { return a.Host }, s.exec)
	addNodeTool(srv, s, "read_file", "Read numbered lines of a remote text file", false, func(a readArgs) string { return a.Host }, s.readFile)
	addNodeTool(srv, s, "write_file", "Overwrite a remote file atomically", true, func(a writeArgs) string { return a.Host }, s.writeFile)
	addNodeTool(srv, s, "edit_file", "Replace matching text in a remote file atomically", true, func(a editArgs) string { return a.Host }, s.editFile)
	addNodeTool(srv, s, "grep", "Search a remote node using rg or grep", false, func(a grepArgs) string { return a.Host }, s.grep)
	addNodeTool(srv, s, "glob_files", "Find files matching a glob under a remote directory", false, func(a globArgs) string { return a.Host }, s.globFiles)
	mcp.AddTool(srv, &mcp.Tool{Name: "reset_connections", Description: "Close cached SSH connections so they reconnect on next use"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		s.pool.Reset()
		return textResult("ok: all connections reset"), nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "reload_config", Description: "Reload nodes, allowlist and Skills from the current TOML file"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		msg, err := s.reload()
		if err != nil {
			return nil, nil, err
		}
		return textResult(msg), nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "authenticate_bastion", Description: "Authenticate a disconnected bastion using a live one-time MFA/TOTP code supplied by the user (only when remote_auth mode is enabled; never pass static passwords)"}, func(ctx context.Context, _ *mcp.CallToolRequest, args authenticateBastionArgs) (*mcp.CallToolResult, any, error) {
		label := "bastion"
		if name := strings.TrimSpace(args.Bastion); name != "" {
			label = "bastion " + name
		}
		id := s.beginActivity(label, "authenticate_bastion")
		msg, err := s.pool.AuthenticateBastion(ctx, args.Bastion, args.Code)
		s.finishActivity(id, activityStatus(msg, err, false))
		if err != nil {
			s.audit(label, "authenticate_bastion", "failed: "+err.Error())
			return nil, nil, err
		}
		s.audit(label, "authenticate_bastion", msg)
		return textResult(msg), nil, nil
	})
}

func (s *toolService) beginActivity(host, action string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	if len(s.activity) == 30 {
		copy(s.activity, s.activity[1:])
		s.activity = s.activity[:29]
	}
	s.activity = append(s.activity, Activity{ID: s.nextID, Host: host, Action: action, Status: "进行中", Time: time.Now()})
	return s.nextID
}

func (s *toolService) finishActivity(id uint64, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.activity {
		if s.activity[i].ID == id {
			s.activity[i].Status = status
			return
		}
	}
}

func (s *toolService) recentActivity() []Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := slices.Clone(s.activity)
	slices.Reverse(rows)
	return rows
}

func activityStatus(value string, err error, write bool) string {
	switch {
	case errors.Is(err, ErrResultUnknown), write && errors.Is(err, context.Canceled):
		return "结果未知"
	case errors.Is(err, ErrAccessDenied):
		return "拒绝"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrRemoteTimeout):
		return "超时"
	case errors.Is(err, context.Canceled):
		return "已取消"
	case err != nil:
		return "失败"
	}
	if code, _, _ := strings.Cut(value, "\n"); strings.HasPrefix(code, "exit_code: ") && code != "exit_code: 0" {
		return "失败（退出码 " + strings.TrimPrefix(code, "exit_code: ") + "）"
	}
	return "成功"
}

func (s *toolService) audit(host, action, detail string) {
	filename := s.pool.Snapshot().Daemon.AuditLog
	if filename == "" {
		return
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	f, err := os.OpenFile(filename, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(map[string]any{"ts": float64(time.Now().UnixNano()) / 1e9, "host": host, "action": action, "detail": detail})
}

func (s *toolService) reload() (string, error) {
	next, err := loadConfig(s.configFile)
	if err != nil {
		return "", fmt.Errorf("%w\n配置未改动，仍在使用旧配置", err)
	}
	r, err := s.pool.Apply(next)
	if err != nil {
		return "", fmt.Errorf("%w\n配置未改动，仍在使用旧配置", err)
	}
	if s.background != nil {
		var hosts []string
		for _, host := range append(slices.Clone(r.Added), r.Changed...) {
			if next.allowed(host) && !slices.Contains(r.NeedPassword, host) {
				hosts = append(hosts, host)
			}
		}
		if len(hosts) > 0 {
			go s.pool.probeNodes(s.background, s.pool.Snapshot(), hosts)
		}
	}
	changed := "unchanged"
	if r.AllowedChanged {
		changed = "changed"
	}
	names := func(values []string) string {
		if len(values) == 0 {
			return "(none)"
		}
		return strings.Join(values, ", ")
	}
	out := []string{"ok: config reloaded", "added: " + names(r.Added), "removed: " + names(r.Removed), "changed: " + names(r.Changed), "allowed: " + changed}
	for _, field := range r.Restart {
		out = append(out, fmt.Sprintf("[%s] 有变化，未应用，需要重启 daemon 才生效", field))
	}
	for _, alias := range r.NeedPassword {
		out = append(out, fmt.Sprintf("[host.%s] 凭据等待输入", alias))
	}
	if s.catalog != nil {
		for _, conflict := range s.catalog.Conflicts() {
			line := formatSkillConflictWarning(conflict)
			out = append(out, line)
			s.pool.logf("%s", line)
		}
	}
	value := strings.Join(out, "\n")
	s.audit("-", "reload_config", strings.Join(out, " | "))
	return value, nil
}

func truncateOutput(s string) string {
	total := utf8.RuneCountInString(s)
	if total <= maxOutputRunes {
		return s
	}
	half := maxOutputRunes / 2
	headEnd := 0
	for range half {
		_, size := utf8.DecodeRuneInString(s[headEnd:])
		headEnd += size
	}
	tailStart := len(s)
	for range half {
		_, size := utf8.DecodeLastRuneInString(s[:tailStart])
		tailStart -= size
	}
	return fmt.Sprintf("%s\n…[truncated %d chars]…\n%s", s[:headEnd], total-maxOutputRunes, s[tailStart:])
}

func formatCommand(r CommandResult) string {
	out := []string{fmt.Sprintf("exit_code: %d", r.Code)}
	if r.Stdout != "" {
		stdout := r.Stdout
		if !r.StdoutTruncated {
			stdout = truncateOutput(stdout)
		}
		out = append(out, "stdout:\n"+stdout)
	}
	if r.Stderr != "" {
		stderr := r.Stderr
		if !r.StderrTruncated {
			stderr = truncateOutput(stderr)
		}
		out = append(out, "stderr:\n"+stderr)
	}
	return strings.Join(out, "\n")
}

var tildePath = regexp.MustCompile("^~[A-Za-z0-9_.-]*(?:/|$)")

func quoteShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
func quotePath(value string) string {
	if prefix := tildePath.FindString(value); prefix != "" {
		if len(prefix) == len(value) {
			return prefix
		}
		return prefix + quoteShell(value[len(prefix):])
	}
	return quoteShell(value)
}
func changeDir(path string) string {
	if path == "" || path == "." {
		return ""
	}
	return "cd -- " + quotePath(path) + " && "
}

func (s *toolService) exec(ctx context.Context, n node, a execArgs) (string, error) {
	if strings.TrimSpace(a.Command) == "" {
		return "", errors.New("command is required")
	}
	timeout := a.Timeout
	if timeout == 0 {
		timeout = 60
	}
	if timeout < 0 || timeout > 86400 {
		return "", errors.New("timeout must be between 1 and 86400 seconds")
	}
	s.audit(a.Host, "exec", a.Command)
	r, err := s.pool.Run(ctx, a.Host, changeDir(n.DefaultCWD)+changeDir(a.CWD)+a.Command, "", time.Duration(timeout)*time.Second, true)
	if err != nil {
		return "", err
	}
	return formatCommand(r), nil
}

func (s *toolService) grep(ctx context.Context, n node, a grepArgs) (string, error) {
	file := a.Path
	if file == "" {
		file = "."
	}
	if a.Context < 0 {
		return "", errors.New("context must not be negative")
	}
	contextOpt := ""
	if a.Context > 0 {
		contextOpt = fmt.Sprintf("-C %d ", a.Context)
	}
	rgGlob, grepGlob := "", ""
	if a.Glob != "" {
		rgGlob = "--glob=" + quoteShell(a.Glob) + " "
		grepGlob = "--include=" + quoteShell(a.Glob) + " "
	}
	suffix := "--regexp=" + quoteShell(a.Pattern) + " -- " + quotePath(file)
	cmd := changeDir(n.DefaultCWD) + "if command -v rg >/dev/null 2>&1; then rg -n " + contextOpt + rgGlob + suffix +
		"; else grep -rnE " + contextOpt + grepGlob + "--exclude-dir=.git " + suffix + "; fi"
	r, err := s.pool.Run(ctx, a.Host, cmd, "", s.timeout, false)
	if err != nil {
		return "", err
	}
	if r.Stdout == "" && (r.Code == 0 || r.Code == 1) {
		return "(no matches)", nil
	}
	return formatCommand(r), nil
}

func globRegex(pattern string) string {
	var b strings.Builder
	b.WriteString("^\\./")
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				for i+1 < len(pattern) && pattern[i+1] == '*' {
					i++
				}
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					b.WriteString("(.*/)?")
					i++
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			if strings.ContainsRune(".^$+(){}|[]\\", rune(pattern[i])) {
				b.WriteByte('\\')
			}
			b.WriteByte(pattern[i])
		}
	}
	return b.String() + "$"
}

func (s *toolService) globFiles(ctx context.Context, n node, a globArgs) (string, error) {
	const maxResults = 200
	// Preserve find's exit status across the pipe to head without relying on
	// bash-only `set -o pipefail`: capture find's status via FD 3 while routing
	// head's output to original stdout (FD 4).
	cmd := changeDir(n.DefaultCWD) + changeDir(a.Base) +
		`{ __rc=$({ { find . -name .git -prune -o -regextype posix-extended -regex ` +
		quoteShell(globRegex(a.Pattern)) +
		` -print; printf '%s\n' "$?" >&3; } | head -n 201 3>&- >&4; } 3>&1); exit "${__rc:-1}"; } 4>&1`
	r, err := s.pool.runWithLimits(ctx, a.Host, cmd, "", s.timeout, false, false, runOutputLimits{
		stdoutBytes:    defaultMaxOutputBytes,
		stdoutKeepTail: false,
		stderrBytes:    defaultMaxOutputBytes,
		stderrKeepTail: true,
	})
	if err != nil {
		return "", err
	}
	rawStdout := r.Stdout
	if r.StdoutTruncated {
		if idx := strings.LastIndexByte(rawStdout, '\n'); idx >= 0 {
			rawStdout = rawStdout[:idx]
		} else {
			rawStdout = ""
		}
	}
	items := []string{}
	for _, line := range strings.Split(rawStdout, "\n") {
		if line != "" {
			items = append(items, strings.TrimPrefix(line, "./"))
		}
	}
	countTruncated := len(items) > maxResults
	if countTruncated {
		items = items[:maxResults]
	}
	byteTruncated := r.StdoutTruncated
	truncated := countTruncated || byteTruncated
	// When find produces more than 200 matches, head -n 201 exits early and find
	// may exit with SIGPIPE (141 or -13). Treat that as normal truncation.
	sigpipeTruncation := truncated && (r.Code == 141 || r.Code == -13)
	if r.Code != 0 && !sigpipeTruncation {
		if r.StdoutTruncated {
			r.Stdout = truncateOutput(r.Stdout)
			r.StdoutTruncated = false
		}
		return formatCommand(r), nil
	}
	truncNotice := ""
	switch {
	case countTruncated:
		truncNotice = "…[truncated to first 200 results]…"
	case byteTruncated && len(items) > 0:
		truncNotice = fmt.Sprintf("…[truncated to first %d results due to output size limit]…", len(items))
	case byteTruncated:
		truncNotice = "…[truncated due to output size limit]…"
	}
	if strings.TrimSpace(r.Stderr) != "" {
		if len(items) == 0 && !truncated {
			return formatCommand(r), nil
		}
		stderr := r.Stderr
		if !r.StderrTruncated {
			stderr = truncateOutput(stderr)
		}
		var parts []string
		if len(items) > 0 {
			parts = append(parts, strings.Join(items, "\n"))
		}
		if truncNotice != "" {
			parts = append(parts, truncNotice)
		}
		parts = append(parts, "stderr:\n"+stderr)
		return strings.Join(parts, "\n"), nil
	}
	switch {
	case len(items) == 0 && !truncated:
		return "(no matches)", nil
	case len(items) == 0:
		return truncNotice, nil
	case truncated:
		return strings.Join(items, "\n") + "\n" + truncNotice, nil
	default:
		return strings.Join(items, "\n"), nil
	}
}
