package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"remote-mcp/go-mvp/desktop"
)

const (
	maxRequestBytes = 32 << 20
	maxLineCount    = 2_000
)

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
	flag.Parse()
	if *setPort != 0 {
		if err := updateConfigPort(*configFile, *setPort); err != nil {
			log.Fatal(err)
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
			log.Fatal(err)
		}
		fmt.Println(summary)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var err error
	if *window {
		installDesktopCrashLog(*configFile)
		err = desktop.Run(newDesktopBackend(ctx, *configFile, *listen, *timeout, *lazy, *autostart))
	} else {
		err = run(ctx, *configFile, *listen, *timeout, *lazy)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func installDesktopCrashLog(configFile string) {
	if abs, err := filepath.Abs(configFile); err == nil {
		configFile = abs
	}
	crashPath := filepath.Join(filepath.Dir(configFile), "crash.log")
	f, err := os.OpenFile(crashPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
	_ = f.Close()
}

func run(ctx context.Context, configFile, listen string, timeout time.Duration, lazy bool) error {
	svc, err := startService(ctx, configFile, listen, timeout, lazy, consolePrompt(), func(message string) { log.Print(message) })
	if err != nil {
		return err
	}
	<-svc.done
	return svc.err
}

func skillsFor(configFile string, current func() SkillsConfig) *skillsCatalog {
	return newSkillsCatalog(filepath.Join(filepath.Dir(configFile), "skills"), current)
}

func startService(parent context.Context, configFile, listen string, timeout time.Duration, lazy bool, prompt PromptFunc, logf func(string)) (*runningService, error) {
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
	catalog.logf = logf
	tools.catalog = catalog
	for _, conflict := range catalog.Conflicts() {
		if logf != nil {
			logf(formatSkillConflictWarning(conflict))
		}
	}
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
	if !lazy {
		go pool.MaintainGPU(ctx, warmUpDone, func(pollCtx context.Context) {
			syncDesktopHostLeases(pollCtx, svc, "")
		})
	}
	go func() {
		defer close(svc.done)
		stopShutdown := context.AfterFunc(ctx, func() { _ = server.Close() })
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
		if svc != nil {
			svc.catalog = catalog
		}
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux", Version: "0.3.0"}, options)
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
