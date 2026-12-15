package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"remote-mcp/go-mvp/desktop"
)

const (
	appVersion      = "0.3.0"
	maxRequestBytes = 32 << 20
	maxLineCount    = 2_000
)

var isStdinTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

func versionString() string {
	return fmt.Sprintf("remote-mcp-go %s (%s/%s)", appVersion, runtime.GOOS, runtime.GOARCH)
}

type serviceOptions struct {
	forceRemoteAuth bool
	gpuPoll         bool
}

type cliOptions struct {
	configFile string
	listen     string
	timeout    time.Duration
	lazy       bool
	remoteAuth bool
	gpuPoll    bool
	logf       func(string)
}

type readArgs struct {
	Host   string `json:"host" jsonschema:"configured host alias"`
	Path   string `json:"path" jsonschema:"UTF-8 file path on the SSH server"`
	Offset *int   `json:"offset,omitempty" jsonschema:"first line (one-based; default 1)"`
	Limit  *int   `json:"limit,omitempty" jsonschema:"maximum lines to return (default 2000)"`
}

type runningService struct {
	tools   *toolService
	catalog *skillsCatalog
	url     string
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

func main() {
	configFile := flag.String("config", "config.toml", "TOML configuration file")
	listen := flag.String("listen", "", "IPv4 loopback address and port (default from configuration)")
	timeout := flag.Duration("timeout", 60*time.Second, "default remote operation timeout")
	window := flag.Bool("desktop", false, "open the Windows desktop application")
	autostart := flag.Bool("autostart", true, "automatically start the MCP service when opening the desktop window")
	lazy := flag.Bool("lazy", false, "connect to configured hosts only on demand")
	setPort := flag.Int("set-port", 0, "update [daemon].port in config.toml and exit")
	installClient := flag.String("install-client", "", "auto-install MCP server into claude, codex, antigravity, or all and exit")
	showVersion := flag.Bool("version", false, "print version information and exit")
	logFile := flag.String("log-file", "", "append daemon logs to this file in addition to stderr")
	remoteAuth := flag.Bool("remote-auth", false, "force remote authentication mode even in an interactive terminal")
	gpuPoll := flag.Bool("gpu-poll", false, "enable background GPU status polling in CLI mode")
	flag.Parse()
	if *showVersion {
		fmt.Println(versionString())
		return
	}
	closeLog := func() error { return nil }
	if strings.TrimSpace(*logFile) != "" {
		w, closer, err := openLogWriter(*logFile, os.Stderr)
		if err != nil {
			log.Fatal(err)
		}
		closeLog = closer
		log.SetOutput(w)
	}
	defer func() { _ = closeLog() }()
	if *setPort != 0 {
		if err := updateConfigPort(*configFile, *setPort); err != nil {
			log.Print(err)
			_ = closeLog()
			os.Exit(1)
		}
		fmt.Printf("ok: updated [daemon].port to %d in %s\n", *setPort, *configFile)
		if *installClient == "" {
			return
		}
	}
	if strings.TrimSpace(*installClient) != "" {
		url := resolveMCPURL(*configFile, *listen)
		summary, err := installMCPClient("", *installClient, url)
		if err != nil {
			log.Print(err)
			_ = closeLog()
			os.Exit(1)
		}
		fmt.Println(summary)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()
	var err error
	if *window {
		err = desktop.Run(newDesktopBackend(ctx, *configFile, *listen, *timeout, *lazy, *autostart))
	} else {
		err = run(ctx, cliOptions{
			configFile: *configFile,
			listen:     *listen,
			timeout:    *timeout,
			lazy:       *lazy,
			remoteAuth: *remoteAuth,
			gpuPoll:    *gpuPoll,
		})
	}
	if err != nil {
		log.Print(err)
		_ = closeLog()
		os.Exit(1)
	}
}

func openLogWriter(logFile string, stderr io.Writer) (io.Writer, func() error, error) {
	logFile = strings.TrimSpace(logFile)
	if logFile == "" {
		return stderr, func() error { return nil }, nil
	}
	if logFile == "~" || strings.HasPrefix(logFile, "~/") || strings.HasPrefix(logFile, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, fmt.Errorf("cannot resolve home directory for log file %q: %w", logFile, err)
		}
		logFile = filepath.Join(home, strings.TrimLeft(logFile[1:], "/\\"))
	}
	logFile = filepath.Clean(logFile)
	if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return nil, nil, fmt.Errorf("cannot create log directory for %q: %w", logFile, err)
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot open log file %q: %w", logFile, err)
	}
	return io.MultiWriter(stderr, f), f.Close, nil
}

func startCLIService(ctx context.Context, opts cliOptions) (*runningService, error) {
	logf := opts.logf
	if logf == nil {
		logf = func(message string) { log.Print(message) }
	}
	headless := !isStdinTerminal()
	forceRemote := headless || opts.remoteAuth
	var prompt PromptFunc
	if !forceRemote {
		prompt = consolePrompt()
	}
	if headless {
		logf("无头模式（非 TTY）：已自动开启 remote_auth，跳过本地终端交互输入（跳板机 MFA 请通过 authenticate_bastion 提交）")
	} else if opts.remoteAuth {
		logf("已通过 -remote-auth 开启远程认证模式，跳过本地终端交互输入（跳板机 MFA 请通过 authenticate_bastion 提交）")
	}
	return startServiceWithOptions(ctx, opts.configFile, opts.listen, opts.timeout, opts.lazy, prompt, logf, serviceOptions{
		forceRemoteAuth: forceRemote,
		gpuPoll:         opts.gpuPoll,
	})
}

func run(ctx context.Context, opts cliOptions) error {
	logf := opts.logf
	if logf == nil {
		logf = func(message string) { log.Print(message) }
	}
	opts.logf = logf
	svc, err := startCLIService(ctx, opts)
	if err != nil {
		return err
	}
	stopReload := watchReloadSignal(svc.ctx, func() {
		logf("收到 SIGHUP 信号，正在热重载配置")
		msg, reloadErr := svc.tools.reload()
		if reloadErr != nil {
			logf("SIGHUP 热重载失败: " + reloadErr.Error())
			return
		}
		logf("SIGHUP 热重载完成: " + strings.ReplaceAll(msg, "\n", " | "))
	})
	defer stopReload()
	if len(reloadSignals()) > 0 {
		logf("已启用 SIGHUP 配置热重载监听")
	}
	<-svc.done
	return svc.err
}

func skillsFor(configFile string, current func() SkillsConfig) *skillsCatalog {
	return newSkillsCatalog(filepath.Join(filepath.Dir(configFile), "skills"), current)
}

func startService(parent context.Context, configFile, listen string, timeout time.Duration, lazy bool, prompt PromptFunc, logf func(string)) (*runningService, error) {
	return startServiceWithOptions(parent, configFile, listen, timeout, lazy, prompt, logf, serviceOptions{
		gpuPoll: true,
	})
}

func startServiceWithOptions(parent context.Context, configFile, listen string, timeout time.Duration, lazy bool, prompt PromptFunc, logf func(string), opts serviceOptions) (*runningService, error) {
	cfg, err := loadConfig(configFile)
	if err != nil {
		return nil, err
	}
	if listen == "" {
		listen = net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Daemon.Port))
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil || host != "127.0.0.1" {
		return nil, errors.New("listen address must be 127.0.0.1:PORT")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return nil, errors.New("listen port must be between 0 and 65535")
	}
	if timeout <= 0 || timeout > 10*time.Minute {
		return nil, errors.New("default timeout must be positive and at most 10m")
	}
	listener, err := net.Listen("tcp4", listen)
	if err != nil {
		return nil, fmt.Errorf("cannot open the loopback listener: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	pool := newPool(cfg, prompt, logf)
	if opts.forceRemoteAuth {
		pool.SetForceRemoteAuth(true)
		pool.logHeadlessAuthWarnings()
	}
	tools := &toolService{pool: pool, configFile: cfg.ConfigPath, timeout: timeout}
	var warmUpDone chan struct{}
	if !lazy {
		tools.background = ctx
		warmUpDone = make(chan struct{})
		go func() {
			defer close(warmUpDone)
			pool.WarmUp(ctx)
		}()
	}
	catalog := skillsFor(cfg.ConfigPath, func() SkillsConfig { return pool.Snapshot().Skills })
	svc := &runningService{tools: tools, catalog: catalog, url: "http://" + listener.Addr().String() + "/mcp", ctx: ctx, cancel: cancel, done: make(chan struct{})}
	server := &http.Server{
		Handler:           serviceHandler(tools, catalog, listener.Addr().String()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go pool.Maintain(ctx)
	if !lazy && opts.gpuPoll {
		go pool.MaintainGPU(ctx, warmUpDone)
	}
	go func() {
		defer close(svc.done)
		stopShutdown := context.AfterFunc(ctx, func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer shutdownCancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				_ = server.Close()
			}
		})
		defer stopShutdown()
		defer pool.Reset()
		defer cancel()
		defer listener.Close()
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			svc.err = err
			if logf != nil {
				logf(err.Error())
			}
		}
	}()
	if logf != nil {
		logf("Remote MCP Go listening on " + svc.url)
	}
	return svc, nil
}

func newHandler(cfg *config, authority string, timeout time.Duration) http.Handler {
	pool := newPool(cfg, nil)
	svc := &toolService{pool: pool, configFile: cfg.ConfigPath, timeout: timeout}
	return serviceHandler(svc, nil, authority)
}

func serviceHandler(svc *toolService, catalog *skillsCatalog, authority string) http.Handler {
	var options *mcp.ServerOptions
	if catalog != nil {
		options = &mcp.ServerOptions{Capabilities: skillsCapabilities()}
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: appVersion}, options)
	svc.register(srv)
	if catalog != nil {
		catalog.Register(srv)
	}

	var handler http.Handler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
	if catalog != nil {
		handler = catalog.Wrap(handler)
	}
	protected := http.NewCrossOriginProtection().Handler(handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != authority {
			http.Error(w, "unexpected Host", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+authority {
			http.Error(w, "unexpected Origin", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/healthz" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = fmt.Fprintf(w, "{\"status\":\"ok\",\"version\":%q}\n", appVersion)
			}
			return
		}
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		protected.ServeHTTP(w, r)
	})
}

func consolePrompt() PromptFunc {
	var mu sync.Mutex
	input := bufio.NewReader(os.Stdin)
	return func(ctx context.Context, text string, echo bool) (string, error) {
		type answer struct {
			value string
			err   error
		}
		result := make(chan answer, 1)
		go func() {
			mu.Lock()
			defer mu.Unlock()
			if err := ctx.Err(); err != nil {
				result <- answer{err: err}
				return
			}
			fmt.Fprint(os.Stderr, text)
			if echo {
				value, err := input.ReadString('\n')
				result <- answer{value: strings.TrimRight(value, "\r\n"), err: err}
				return
			}
			if !term.IsTerminal(int(os.Stdin.Fd())) {
				result <- answer{err: errors.New("authentication requires an interactive terminal or the desktop window")}
				return
			}
			value, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			result <- answer{value: string(value), err: err}
		}()
		select {
		case a := <-result:
			return a.value, a.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
