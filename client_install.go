package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const mcpServerName = "remote-linux"

func updateTOMLSectionKey(raw, sectionHeader, key, formattedValue string, matchHeaders ...string) string {
	raw = strings.TrimPrefix(raw, "\ufeff")
	headers := append([]string{sectionHeader}, matchHeaders...)
	matchesHeader := func(trimmed string) bool {
		for _, h := range headers {
			if trimmed == h {
				return true
			}
		}
		return false
	}

	lineEnding := "\n"
	if strings.Contains(raw, "\r\n") {
		lineEnding = "\r\n"
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	// Avoid duplicating a trailing empty line during manipulation; restore at the end.
	hadTrailingNewline := len(lines) > 0 && lines[len(lines)-1] == ""
	if hadTrailingNewline {
		lines = lines[:len(lines)-1]
	}

	out := make([]string, 0, len(lines)+3)
	inSection := false
	sawSection := false
	wroteKey := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if inSection && !wroteKey {
				out = append(out, key+" = "+formattedValue)
				wroteKey = true
			}
			inSection = matchesHeader(trimmed)
			if inSection {
				sawSection = true
			}
			out = append(out, line)
			continue
		}
		if inSection && !wroteKey {
			if k, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == key {
				out = append(out, key+" = "+formattedValue)
				wroteKey = true
				continue
			}
		}
		out = append(out, line)
	}
	if inSection && !wroteKey {
		out = append(out, key+" = "+formattedValue)
		wroteKey = true
	}
	if !sawSection {
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, sectionHeader, key+" = "+formattedValue)
	}

	result := strings.Join(out, lineEnding)
	if hadTrailingNewline || result != "" {
		result += lineEnding
	}
	return result
}

func updateConfigPort(configFile string, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("端口必须在 1 到 65535 之间，当前为 %d", port)
	}
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("读取配置文件失败: %w", err)
	}
	updated := updateTOMLSectionKey(string(raw), "[daemon]", "port", strconv.Itoa(port))
	if _, err := parseConfig(configFile, []byte(updated)); err != nil {
		return fmt.Errorf("更新后的配置校验失败: %w", err)
	}
	if err := atomicConfigWrite(configFile+".bak", raw); err != nil {
		return fmt.Errorf("备份配置文件失败: %w", err)
	}
	if err := atomicConfigWrite(configFile, []byte(updated)); err != nil {
		return fmt.Errorf("写入配置文件失败: %w", err)
	}
	return nil
}

func updateConfigGPUPollInterval(configFile string, seconds int) error {
	if seconds < 0 || seconds > 86400 {
		return fmt.Errorf("卡状态刷新间隔必须在 0 到 86400 秒之间，当前为 %d", seconds)
	}
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("读取配置文件失败: %w", err)
	}
	updated := updateTOMLSectionKey(string(raw), "[daemon]", "gpu_poll_interval", strconv.Itoa(seconds))
	if _, err := parseConfig(configFile, []byte(updated)); err != nil {
		return fmt.Errorf("更新后的配置校验失败: %w", err)
	}
	if err := atomicConfigWrite(configFile+".bak", raw); err != nil {
		return fmt.Errorf("备份配置文件失败: %w", err)
	}
	if err := atomicConfigWrite(configFile, []byte(updated)); err != nil {
		return fmt.Errorf("写入配置文件失败: %w", err)
	}
	return nil
}

func resolveConfiguredGPUPollInterval(configFile string) int {
	if cfg, err := loadConfig(configFile); err == nil && cfg.Daemon.GPUPollInterval >= 0 {
		return int(cfg.Daemon.GPUPollInterval + 0.5)
	}
	return int(defaultGPUPollInterval)
}

func resolveConfiguredPort(configFile, listen string) int {
	if listen != "" {
		if _, p, err := net.SplitHostPort(listen); err == nil {
			if n, err := strconv.Atoi(p); err == nil && n >= 1 && n <= 65535 {
				return n
			}
		}
	}
	if cfg, err := loadConfig(configFile); err == nil && cfg.Daemon.Port >= 1 && cfg.Daemon.Port <= 65535 {
		return cfg.Daemon.Port
	}
	return 8765
}

func resolveMCPURL(configFile, listen string) string {
	port := resolveConfiguredPort(configFile, listen)
	return fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
}

func installMCPClient(homeDir, target, mcpURL string) (string, error) {
	if strings.TrimSpace(mcpURL) == "" {
		return "", errors.New("MCP 地址为空，请先检查端口配置")
	}
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("无法获取用户主目录: %w", err)
		}
	}
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "claude", "cc", "claude-code":
		path, err := installJSONMCPClient(filepath.Join(homeDir, ".claude.json"), mcpURL, true)
		if err != nil {
			return "", fmt.Errorf("安装到 Claude Code 失败: %w", err)
		}
		return fmt.Sprintf("已安装到 Claude Code\n配置路径：%s\nMCP 地址：%s", path, mcpURL), nil
	case "codex":
		path, err := installCodexMCPClient(filepath.Join(homeDir, ".codex", "config.toml"), mcpURL)
		if err != nil {
			return "", fmt.Errorf("安装到 Codex 失败: %w", err)
		}
		return fmt.Sprintf("已安装到 Codex\n配置路径：%s\nMCP 地址：%s", path, mcpURL), nil
	case "antigravity", "agy":
		path, err := installJSONMCPClient(filepath.Join(homeDir, ".gemini", "config", "mcp_config.json"), mcpURL, false)
		if err != nil {
			return "", fmt.Errorf("安装到 Antigravity 失败: %w", err)
		}
		return fmt.Sprintf("已安装到 Antigravity\n配置路径：%s\nMCP 地址：%s", path, mcpURL), nil
	case "all":
		var lines []string
		var errs []string
		for _, item := range []struct {
			key, name string
		}{
			{"claude", "Claude Code"},
			{"codex", "Codex"},
			{"antigravity", "Antigravity"},
		} {
			var (
				path string
				err  error
			)
			switch item.key {
			case "claude":
				path, err = installJSONMCPClient(filepath.Join(homeDir, ".claude.json"), mcpURL, true)
			case "codex":
				path, err = installCodexMCPClient(filepath.Join(homeDir, ".codex", "config.toml"), mcpURL)
			case "antigravity":
				path, err = installJSONMCPClient(filepath.Join(homeDir, ".gemini", "config", "mcp_config.json"), mcpURL, false)
			}
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", item.name, err))
			} else {
				lines = append(lines, fmt.Sprintf("✓ %s → %s", item.name, path))
			}
		}
		if len(errs) > 0 {
			summary := strings.Join(lines, "\n")
			if summary != "" {
				summary += "\n"
			}
			return summary, errors.New(strings.Join(errs, "; "))
		}
		return fmt.Sprintf("已全部安装（MCP 地址：%s）\n%s", mcpURL, strings.Join(lines, "\n")), nil
	default:
		return "", fmt.Errorf("不支持的目标客户端 %q（可选：claude、codex、antigravity、all）", target)
	}
}

func installJSONMCPClient(path, mcpURL string, includeHTTPType bool) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	doc := map[string]any{}
	raw, err := os.ReadFile(path)
	if err == nil {
		trimmed := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		if strings.TrimSpace(string(trimmed)) != "" {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return "", fmt.Errorf("解析现有 JSON 配置失败 (%s): %w", path, err)
			}
		}
		if err := atomicConfigWrite(path+".bak", raw); err != nil {
			return "", fmt.Errorf("备份现有配置失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	servers, _ := doc["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
		doc["mcpServers"] = servers
	}
	entry, _ := servers[mcpServerName].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}
	entry["url"] = mcpURL
	delete(entry, "serverUrl")
	if includeHTTPType {
		entry["type"] = "http"
	} else {
		delete(entry, "type")
	}
	servers[mcpServerName] = entry

	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')
	if err := atomicConfigWrite(path, encoded); err != nil {
		return "", err
	}
	return path, nil
}

func installCodexMCPClient(path, mcpURL string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	var existing string
	raw, err := os.ReadFile(path)
	if err == nil {
		existing = string(raw)
		if err := atomicConfigWrite(path+".bak", raw); err != nil {
			return "", fmt.Errorf("备份现有配置失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	updated := updateTOMLSectionKey(
		existing,
		"[mcp_servers."+mcpServerName+"]",
		"url",
		strconv.Quote(mcpURL),
		`[mcp_servers."`+mcpServerName+`"]`,
		`[mcp_servers.'`+mcpServerName+`']`,
	)
	var check map[string]any
	if err := toml.Unmarshal([]byte(updated), &check); err != nil {
		return "", fmt.Errorf("更新后的 Codex TOML 校验失败: %w", err)
	}
	if err := atomicConfigWrite(path, []byte(updated)); err != nil {
		return "", err
	}
	return path, nil
}
