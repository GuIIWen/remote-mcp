package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const mcpServerName = "remote-linux"

// parseTOMLTableHeader extracts the bracketed table (`[...]`) or array-of-tables
// (`[[...]]`) header token from a line, ignoring leading/trailing whitespace and
// any trailing `# ...` comment outside quoted strings.
func parseTOMLTableHeader(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	isArray := strings.HasPrefix(trimmed, "[[")
	start := 1
	if isArray {
		start = 2
	}
	var inQuote byte
	escaped := false
	closeIdx := -1
	for i := start; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inQuote != 0 {
			if inQuote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inQuote = ch
		case '#':
			return "", false
		case ']':
			if isArray {
				if i+1 < len(trimmed) && trimmed[i+1] == ']' {
					closeIdx = i + 2
				} else {
					return "", false
				}
			} else {
				closeIdx = i + 1
			}
		}
		if closeIdx != -1 {
			break
		}
	}
	if closeIdx == -1 {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[closeIdx:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return "", false
	}
	header := trimmed[:closeIdx]
	var check map[string]any
	if err := toml.Unmarshal([]byte(header+"\n"), &check); err != nil {
		return "", false
	}
	return header, true
}

// tomlTablePath returns the key path of a standard TOML table header (`[...]`).
// Array-of-tables headers (`[[...]]`) return ok=false so they never match a
// standard table target, while parseTOMLTableHeader still recognizes them as
// starting a new section.
func tomlTablePath(header string) ([]string, bool) {
	trimmed := strings.TrimSpace(header)
	if strings.HasPrefix(trimmed, "[[") {
		return nil, false
	}
	var doc map[string]any
	if err := toml.Unmarshal([]byte(trimmed+"\n"), &doc); err != nil {
		return nil, false
	}
	var segments []string
	cur := doc
	for len(cur) == 1 {
		var nextKey string
		var nextVal any
		for k, v := range cur {
			nextKey, nextVal = k, v
		}
		segments = append(segments, nextKey)
		sub, ok := nextVal.(map[string]any)
		if !ok {
			return nil, false
		}
		cur = sub
	}
	return segments, len(segments) > 0
}

type tomlMultilineState uint8

const (
	tomlStateNormal tomlMultilineState = iota
	tomlStateBasicMultiline
	tomlStateLiteralMultiline
)

// advanceTOMLMultilineState scans one TOML line and returns the resulting
// multi-line string state (`"""..."""` or `”'...”'`) at end of line.
func advanceTOMLMultilineState(line string, state tomlMultilineState) tomlMultilineState {
	for i := 0; i < len(line); {
		switch state {
		case tomlStateBasicMultiline:
			if line[i] == '\\' {
				if i+1 < len(line) {
					i += 2
				} else {
					return state
				}
				continue
			}
			if strings.HasPrefix(line[i:], `"""`) {
				run := 3
				for i+run < len(line) && line[i+run] == '"' && run < 5 {
					run++
				}
				i += run
				state = tomlStateNormal
				continue
			}
			i++
		case tomlStateLiteralMultiline:
			if strings.HasPrefix(line[i:], "'''") {
				run := 3
				for i+run < len(line) && line[i+run] == '\'' && run < 5 {
					run++
				}
				i += run
				state = tomlStateNormal
				continue
			}
			i++
		default:
			ch := line[i]
			if ch == '#' {
				return tomlStateNormal
			}
			if strings.HasPrefix(line[i:], `"""`) {
				state = tomlStateBasicMultiline
				i += 3
				continue
			}
			if strings.HasPrefix(line[i:], "'''") {
				state = tomlStateLiteralMultiline
				i += 3
				continue
			}
			if ch == '"' {
				i++
				for i < len(line) {
					if line[i] == '\\' {
						i += 2
						continue
					}
					if line[i] == '"' {
						i++
						break
					}
					i++
				}
				continue
			}
			if ch == '\'' {
				i++
				for i < len(line) {
					if line[i] == '\'' {
						i++
						break
					}
					i++
				}
				continue
			}
			i++
		}
	}
	return state
}

func splitTOMLKeyValue(line string) (lhs, rhs string, ok bool) {
	var inQuote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inQuote != 0 {
			if inQuote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inQuote = ch
		case '#':
			return "", "", false
		case '=':
			return line[:i], line[i+1:], true
		}
	}
	return "", "", false
}

func parseTOMLKeyPath(lhs string) ([]string, bool) {
	trimmed := strings.TrimSpace(lhs)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "[") {
		return nil, false
	}
	var doc map[string]any
	if err := toml.Unmarshal([]byte(trimmed+" = 0\n"), &doc); err != nil {
		return nil, false
	}
	var segments []string
	cur := doc
	for len(cur) == 1 {
		var nextKey string
		var nextVal any
		for k, v := range cur {
			nextKey, nextVal = k, v
		}
		segments = append(segments, nextKey)
		sub, ok := nextVal.(map[string]any)
		if !ok {
			return segments, len(segments) > 0
		}
		cur = sub
	}
	return nil, false
}

func formatTOMLKeySegment(seg string) string {
	for i := 0; i < len(seg); i++ {
		ch := seg[i]
		isBare := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
		if !isBare {
			return strconv.Quote(seg)
		}
	}
	if seg == "" {
		return `""`
	}
	return seg
}

func formatTOMLDottedKey(prefix []string, key string) string {
	parts := make([]string, 0, len(prefix)+1)
	for _, seg := range prefix {
		parts = append(parts, formatTOMLKeySegment(seg))
	}
	parts = append(parts, formatTOMLKeySegment(key))
	return strings.Join(parts, ".")
}

func leadingWhitespace(line string) string {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return line[:i]
}

func extractTOMLTrailingComment(rhs string) string {
	var inQuote byte
	escaped := false
	for i := 0; i < len(rhs); i++ {
		ch := rhs[i]
		if inQuote != 0 {
			if inQuote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inQuote = ch
		case '#':
			start := i
			for start > 0 && (rhs[start-1] == ' ' || rhs[start-1] == '\t') {
				start--
			}
			return rhs[start:]
		}
	}
	return ""
}

func splitTOMLInlineTableEntries(inner string) []string {
	var entries []string
	var inQuote byte
	escaped := false
	braceDepth := 0
	bracketDepth := 0
	start := 0
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inQuote != 0 {
			if inQuote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inQuote = ch
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case ',':
			if braceDepth == 0 && bracketDepth == 0 {
				entries = append(entries, inner[start:i])
				start = i + 1
			}
		}
	}
	entries = append(entries, inner[start:])
	return entries
}

func updateTOMLInlineTableLine(line, key, formattedValue string) (string, bool) {
	lhs, rhs, ok := splitTOMLKeyValue(line)
	if !ok {
		return "", false
	}
	openIdx := -1
	for i := 0; i < len(rhs); i++ {
		if rhs[i] == ' ' || rhs[i] == '\t' {
			continue
		}
		if rhs[i] == '{' {
			openIdx = i
		}
		break
	}
	if openIdx < 0 {
		return "", false
	}
	var inQuote byte
	escaped := false
	depth := 0
	closeIdx := -1
	for i := openIdx; i < len(rhs); i++ {
		ch := rhs[i]
		if inQuote != 0 {
			if inQuote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inQuote = ch
		case '#':
			return "", false
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return "", false
	}
	after := strings.TrimSpace(rhs[closeIdx+1:])
	if after != "" && !strings.HasPrefix(after, "#") {
		return "", false
	}

	inner := rhs[openIdx+1 : closeIdx]
	if strings.TrimSpace(inner) == "" {
		return lhs + "=" + rhs[:openIdx+1] + " " + formatTOMLKeySegment(key) + " = " + formattedValue + " " + rhs[closeIdx:], true
	}
	entries := splitTOMLInlineTableEntries(inner)
	replaced := false
	for i, entry := range entries {
		eLHS, _, ok := splitTOMLKeyValue(entry)
		if !ok {
			continue
		}
		ePath, ok := parseTOMLKeyPath(eLHS)
		if !ok || len(ePath) != 1 || ePath[0] != key {
			continue
		}
		lead := leadingWhitespace(entry)
		trail := ""
		if strings.HasSuffix(entry, " ") || strings.HasSuffix(entry, "\t") {
			trail = entry[len(strings.TrimRight(entry, " \t")):]
		}
		entries[i] = lead + strings.TrimSpace(eLHS) + " = " + formattedValue + trail
		replaced = true
		break
	}
	var newInner string
	if replaced {
		newInner = strings.Join(entries, ",")
	} else {
		trimmedRight := strings.TrimRight(inner, " \t")
		trail := inner[len(trimmedRight):]
		newInner = trimmedRight + ", " + formatTOMLKeySegment(key) + " = " + formattedValue + trail
	}
	return lhs + "=" + rhs[:openIdx+1] + newInner + rhs[closeIdx:], true
}

func verifyTOMLSectionKey(before, after, sectionHeader, key string, want any) error {
	beforeTrimmed := strings.TrimPrefix(before, "\ufeff")
	beforeDoc := map[string]any{}
	if strings.TrimSpace(beforeTrimmed) != "" {
		if err := toml.Unmarshal([]byte(beforeTrimmed), &beforeDoc); err != nil {
			return fmt.Errorf("解析原 TOML 失败: %w", err)
		}
	}
	var afterDoc map[string]any
	if err := toml.Unmarshal([]byte(strings.TrimPrefix(after, "\ufeff")), &afterDoc); err != nil {
		return err
	}
	segments, ok := tomlTablePath(sectionHeader)
	if !ok {
		return fmt.Errorf("无效的 TOML 节头 %q", sectionHeader)
	}
	cur := afterDoc
	for _, seg := range segments {
		sub, ok := cur[seg].(map[string]any)
		if !ok {
			return fmt.Errorf("更新后的 TOML 缺少节 %s", sectionHeader)
		}
		cur = sub
	}
	got, exists := cur[key]
	if !exists {
		return fmt.Errorf("更新后的 TOML 在节 %s 中缺少键 %q", sectionHeader, key)
	}
	if got != want {
		return fmt.Errorf("更新后的 TOML 中 %s.%s = %v，期望 %v", sectionHeader, key, got, want)
	}

	expectedDoc := beforeDoc
	expCur := expectedDoc
	for _, seg := range segments {
		next, exists := expCur[seg]
		if !exists {
			sub := map[string]any{}
			expCur[seg] = sub
			expCur = sub
			continue
		}
		sub, ok := next.(map[string]any)
		if !ok {
			return fmt.Errorf("原 TOML 中 %q 不是表结构", seg)
		}
		expCur = sub
	}
	expCur[key] = want
	if !reflect.DeepEqual(expectedDoc, afterDoc) {
		return fmt.Errorf("更新后的 TOML 意外修改了 %s.%s 之外的配置项", sectionHeader, key)
	}
	return nil
}

func insertBeforeTrailingBlanks(lines []string, entry string) []string {
	idx := len(lines)
	for idx > 0 && strings.TrimSpace(lines[idx-1]) == "" {
		idx--
	}
	lines = append(lines, "")
	copy(lines[idx+1:], lines[idx:])
	lines[idx] = entry
	return lines
}

func updateTOMLSectionKey(raw, sectionHeader, key, formattedValue string, matchHeaders ...string) string {
	raw = strings.TrimPrefix(raw, "\ufeff")
	headers := append([]string{sectionHeader}, matchHeaders...)
	var targetPaths [][]string
	for _, h := range headers {
		if segs, ok := tomlTablePath(h); ok {
			targetPaths = append(targetPaths, segs)
		}
	}
	var primaryTarget []string
	if len(targetPaths) > 0 {
		primaryTarget = targetPaths[0]
	}
	matchesTargetPath := func(segs []string) bool {
		for _, target := range targetPaths {
			if slices.Equal(segs, target) {
				return true
			}
		}
		return false
	}
	matchesHeader := func(header string) bool {
		if segs, ok := tomlTablePath(header); ok && matchesTargetPath(segs) {
			return true
		}
		for _, h := range headers {
			if header == h {
				return true
			}
		}
		return false
	}
	matchesFullKeyPath := func(absPath []string) bool {
		for _, target := range targetPaths {
			if len(absPath) == len(target)+1 && slices.Equal(absPath[:len(target)], target) && absPath[len(target)] == key {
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
	inArrayTable := false
	sawSection := false
	wroteKey := false
	var currentSection []string
	state := tomlStateNormal
	skipMultilineValue := false
	lastDottedIdx := -1
	var dottedRelPrefix []string
	dottedIndent := ""

	for _, line := range lines {
		nextState := advanceTOMLMultilineState(line, state)
		if state != tomlStateNormal {
			if !skipMultilineValue {
				out = append(out, line)
			}
			state = nextState
			if state == tomlStateNormal {
				skipMultilineValue = false
			}
			continue
		}

		trimmed := strings.TrimSpace(line)
		if header, isTable := parseTOMLTableHeader(trimmed); isTable {
			if inSection && !wroteKey {
				out = insertBeforeTrailingBlanks(out, key+" = "+formattedValue)
				wroteKey = true
			}
			inSection = matchesHeader(header)
			if inSection {
				sawSection = true
			}
			if segs, ok := tomlTablePath(header); ok {
				currentSection = segs
				inArrayTable = false
			} else {
				currentSection = nil
				inArrayTable = true
			}
			out = append(out, line)
			state = nextState
			continue
		}

		if !inArrayTable && !wroteKey {
			if lhs, rhs, ok := splitTOMLKeyValue(line); ok {
				if relPath, ok := parseTOMLKeyPath(lhs); ok {
					absPath := make([]string, 0, len(currentSection)+len(relPath))
					absPath = append(absPath, currentSection...)
					absPath = append(absPath, relPath...)

					switch {
					case inSection && len(relPath) == 1 && relPath[0] == key:
						out = append(out, key+" = "+formattedValue)
						wroteKey = true
						if nextState != tomlStateNormal {
							skipMultilineValue = true
						}
						state = nextState
						continue
					case matchesFullKeyPath(absPath):
						comment := ""
						if nextState == tomlStateNormal {
							comment = extractTOMLTrailingComment(rhs)
						}
						out = append(out, strings.TrimRight(lhs, " \t")+" = "+formattedValue+comment)
						wroteKey = true
						sawSection = true
						if nextState != tomlStateNormal {
							skipMultilineValue = true
						}
						state = nextState
						continue
					case matchesTargetPath(absPath):
						if updatedLine, updatedOK := updateTOMLInlineTableLine(line, key, formattedValue); updatedOK {
							out = append(out, updatedLine)
							wroteKey = true
							sawSection = true
							state = nextState
							continue
						}
					case !inSection && len(primaryTarget) > 0 && len(absPath) > len(primaryTarget) &&
						slices.Equal(absPath[:len(primaryTarget)], primaryTarget) &&
						len(currentSection) < len(primaryTarget):
						lastDottedIdx = len(out)
						dottedRelPrefix = slices.Clone(relPath[:len(primaryTarget)-len(currentSection)])
						dottedIndent = leadingWhitespace(line)
					}
				}
			}
		}

		out = append(out, line)
		state = nextState
	}
	if inSection && !wroteKey {
		out = insertBeforeTrailingBlanks(out, key+" = "+formattedValue)
		wroteKey = true
	}
	if !wroteKey && !sawSection {
		if lastDottedIdx >= 0 {
			entry := dottedIndent + formatTOMLDottedKey(dottedRelPrefix, key) + " = " + formattedValue
			insertAt := lastDottedIdx + 1
			out = append(out, "")
			copy(out[insertAt+1:], out[insertAt:])
			out[insertAt] = entry
		} else {
			if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
				out = append(out, "")
			}
			out = append(out, sectionHeader, key+" = "+formattedValue)
		}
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
	if err := verifyTOMLSectionKey(string(raw), updated, "[daemon]", "port", int64(port)); err != nil {
		return fmt.Errorf("更新后的配置校验失败: %w", err)
	}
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
	if err := verifyTOMLSectionKey(string(raw), updated, "[daemon]", "gpu_poll_interval", int64(seconds)); err != nil {
		return fmt.Errorf("更新后的配置校验失败: %w", err)
	}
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
	if err := verifyTOMLSectionKey(existing, updated, "[mcp_servers."+mcpServerName+"]", "url", mcpURL); err != nil {
		return "", fmt.Errorf("更新后的 Codex TOML 校验失败: %w", err)
	}
	if err := atomicConfigWrite(path, []byte(updated)); err != nil {
		return "", err
	}
	return path, nil
}
