//go:build windows

package desktop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProbeMCPBypassesProxyAndRequiresListHosts(t *testing.T) {
	// Point HTTP(S)_PROXY at a dead loopback port to verify probeMCP ignores proxy env vars.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	includeListHosts := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"extensions":{"io.modelcontextprotocol/skills":{}}}}}`))
		case "tools/list":
			if includeListHosts {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"list_hosts"},{"name":"exec"}]}}`))
			} else {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"exec"}]}}`))
			}
		default:
			http.Error(w, "unknown method", http.StatusNotFound)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	summary, err := probeMCP(ctx, server.URL)
	if err != nil {
		t.Fatalf("probeMCP failed with HTTP_PROXY set: %v", err)
	}
	if !strings.Contains(summary, "2 个工具") || !strings.Contains(summary, "Skills 扩展已启用") {
		t.Fatalf("unexpected probeMCP summary: %q", summary)
	}

	includeListHosts = false
	if _, err := probeMCP(ctx, server.URL); err == nil || !strings.Contains(err.Error(), "list_hosts") {
		t.Fatalf("expected error when list_hosts is missing, got %v", err)
	}
}

func TestStatusAppearanceUptimeAndSupportingFilesHelpers(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  string
	}{
		{"stopped", "● 未启动"},
		{"starting", "● 启动中…"},
		{"running", "● 运行中"},
		{"stopping", "● 停止中…"},
	} {
		label, _ := statusAppearance(tc.state)
		if label != tc.want {
			t.Fatalf("statusAppearance(%q) = %q, want %q", tc.state, label, tc.want)
		}
	}

	now := time.Now()
	if got := formatUptime(now.Add(-20*time.Second), now); got != "<1m" {
		t.Fatalf("uptime 20s = %q", got)
	}
	if got := formatUptime(now.Add(-17*time.Minute), now); got != "17m" {
		t.Fatalf("uptime 17m = %q", got)
	}
	if got := formatUptime(now.Add(-125*time.Minute), now); got != "2h5m" {
		t.Fatalf("uptime 125m = %q", got)
	}

	if got := formatSupportingFiles(nil); !strings.Contains(got, "无") {
		t.Fatalf("empty supporting files = %q", got)
	}
	many := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	if got := formatSupportingFiles(many); !strings.Contains(got, "共 10 个") {
		t.Fatalf("many supporting files = %q", got)
	}
}

func TestEmbeddedAppIconLoadsCleanly(t *testing.T) {
	img32, err := decodeEmbeddedICOImage(appIconICO, 32)
	if err != nil {
		t.Fatalf("decodeEmbeddedICOImage(32) failed: %v", err)
	}
	if b := img32.Bounds(); b.Dx() != 32 || b.Dy() != 32 {
		t.Fatalf("expected 32x32 frame, got %dx%d", b.Dx(), b.Dy())
	}

	img256, err := decodeEmbeddedICOImage(appIconICO, 256)
	if err != nil {
		t.Fatalf("decodeEmbeddedICOImage(256) failed: %v", err)
	}
	if b := img256.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		t.Fatalf("expected 256x256 frame, got %dx%d", b.Dx(), b.Dy())
	}

	icon, err := loadAppIcon()
	if err != nil {
		t.Fatalf("loadAppIcon failed: %v", err)
	}
	defer icon.Dispose()
}
