package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxRequestBytes = 64 << 10
	maxLineCount    = 2_000
	maxLineOffset   = 100_000
)

type readArgs struct {
	Host   string `json:"host" jsonschema:"configured host alias"`
	Path   string `json:"path" jsonschema:"UTF-8 file path on the SSH server"`
	Offset *int   `json:"offset,omitempty" jsonschema:"first line (one-based; default 1)"`
	Limit  *int   `json:"limit,omitempty" jsonschema:"maximum lines to return (default and maximum 2000)"`
}

func main() {
	configFile := flag.String("config", "", "path to the prototype's TOML configuration")
	listen := flag.String("listen", "127.0.0.1:8766", "IPv4 loopback address and port")
	timeout := flag.Duration("timeout", 20*time.Second, "maximum SSH/SFTP request duration")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *configFile, *listen, *timeout); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, configFile, listen string, timeout time.Duration) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || host != "127.0.0.1" {
		return errors.New("listen address must be 127.0.0.1:PORT")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("listen port must be between 0 and 65535")
	}
	if timeout <= 0 || timeout > 2*time.Minute {
		return errors.New("timeout must be positive and at most 2m")
	}
	cfg, err := loadConfig(configFile)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", listen)
	if err != nil {
		return fmt.Errorf("cannot open the loopback listener: %w", err)
	}
	defer listener.Close()

	server := &http.Server{
		Handler:           newHandler(cfg, listener.Addr().String(), timeout),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       6 * time.Second,
		WriteTimeout:      timeout + 8*time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stopShutdown := context.AfterFunc(ctx, func() {
		_ = server.Close()
	})
	defer stopShutdown()

	log.Printf("Remote MCP Go prototype listening on http://%s/mcp", listener.Addr())
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newHandler(cfg *config, authority string, timeout time.Duration) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-linux-go", Version: "0.1.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_hosts", Description: "List configured host aliases and their effective access",
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return textResult(cfg.listHosts()), nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "read_file", Description: "Read numbered lines of a text file via SFTP",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args readArgs) (*mcp.CallToolResult, any, error) {
		target, err := cfg.target(args.Host)
		if err != nil {
			return nil, nil, err
		}
		offset, limit := 1, maxLineCount
		if args.Offset != nil {
			offset = *args.Offset
		}
		if args.Limit != nil {
			limit = *args.Limit
		}
		if offset < 1 || offset > maxLineOffset || limit < 1 || limit > maxLineCount {
			return nil, nil, fmt.Errorf("offset must be 1–%d and limit must be 1–%d", maxLineOffset, maxLineCount)
		}
		result, err := readRemoteFile(ctx, target, args.Path, offset, limit, timeout)
		if err != nil {
			return nil, nil, err
		}
		return textResult(result), nil, nil
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
	protected := http.NewCrossOriginProtection().Handler(mcpHandler)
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

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
