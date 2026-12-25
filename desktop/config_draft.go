package desktop

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type configEntry struct {
	section string
	name    string
}

type configField struct {
	key, label, kind string
}

var configAlias = regexp.MustCompile("^[A-Za-z0-9_.][A-Za-z0-9_.-]*$")

var configurationFields = map[string][]configField{
	"daemon": {
		{"port", "监听端口", "integer"},
		{"audit_log", "审计日志", "path"},
		{"connect_timeout", "目标机建连超时（秒）", "number"},
		{"heartbeat_interval", "心跳间隔（秒）", "number"},
		{"gpu_poll_interval", "卡状态刷新间隔（秒，0关闭）", "number"},
		{"remote_auth", "远程认证模式（允许通过 MCP 提交动态码）", "boolean"},
	},
	"hosts": {
		{"allowed", "节点白名单（TOML 数组）", "array"},
	},
	"bastion": {
		{"host", "地址", "text"},
		{"port", "端口", "integer"},
		{"user", "用户名", "text"},
		{"auth", "认证方式（key/password）", "text"},
		{"key", "私钥路径", "path"},
		{"password", "密码", "secret"},
		{"known_hosts", "主机密钥记录", "path"},
		{"keepalive_interval", "保活间隔（秒）", "number"},
		{"keepalive_count_max", "保活失败次数", "integer"},
	},
	"host": {
		{"via", "路由方式（bastion/hop/direct）", "text"},
		{"bastion", "所属跳板机", "text"},
		{"access", "AI 权限（read_only/full）", "text"},
		{"user", "用户名", "text"},
		{"address", "地址", "text"},
		{"port", "端口", "integer"},
		{"auth", "认证方式（key/password）", "text"},
		{"key", "私钥路径", "path"},
		{"cert", "用户证书", "path"},
		{"password", "密码", "secret"},
		{"known_hosts", "主机密钥记录", "path"},
		{"node", "跳板机 SSH 目标", "text"},
		{"container", "容器名", "text"},
		{"container_user", "容器内用户", "text"},
		{"default_cwd", "默认工作目录", "text"},
	},
	"skills": {
		{"enabled", "启用 Skills（true/false）", "boolean"},
		{"include_bundled", "显示内置 Skills（true/false）", "boolean"},
		{"dirs", "外部 Skills 目录（TOML 数组）", "array"},
		{"core", "核心 Skills（TOML 数组）", "array"},
		{"core_layers", "核心职责层（infra/methodology/benchmark）", "array"},
		{"core_categories", "核心类目（deploy/inference/eval）", "array"},
		{"list_mode", "展示模式（auto/core/all）", "text"},
		{"ttl_ms", "缓存有效期（毫秒）", "integer"},
		{"cache_scope", "缓存范围", "text"},
		{"page_size", "分页大小", "integer"},
	},
}

type configDraft map[string]any

func parseDraft(raw string) (configDraft, error) {
	root := configDraft{}
	if err := toml.Unmarshal([]byte(raw), &root); err != nil {
		return nil, err
	}
	return root, nil
}

func (d configDraft) table(section string) map[string]any {
	table, _ := d[section].(map[string]any)
	if table == nil {
		table = map[string]any{}
		d[section] = table
	}
	return table
}

func (d configDraft) flatBastion() bool {
	for _, value := range d.table("bastion") {
		if _, nested := value.(map[string]any); !nested {
			return true
		}
	}
	return false
}

func (d configDraft) namedBastions() map[string]any {
	table := d.table("bastion")
	if d.flatBastion() {
		table = map[string]any{"default": table}
		d["bastion"] = table
	}
	return table
}

func (d configDraft) fields(entry configEntry) map[string]any {
	if entry.name == "" || (entry.section == "bastion" && entry.name == "default" && d.flatBastion()) {
		return d.table(entry.section)
	}
	fields, _ := d.table(entry.section)[entry.name].(map[string]any)
	return fields
}

func (d configDraft) entries() []configEntry {
	entries := []configEntry{{section: "daemon"}, {section: "hosts"}, {section: "skills"}}
	for _, section := range []string{"bastion", "host"} {
		table, _ := d[section].(map[string]any)
		if section == "bastion" && len(table) > 0 && d.flatBastion() {
			entries = append(entries, configEntry{section: section, name: "default"})
			continue
		}
		var names []string
		for name, value := range table {
			if _, ok := value.(map[string]any); ok {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			entries = append(entries, configEntry{section: section, name: name})
		}
	}
	return entries
}

func (d configDraft) add(entry configEntry, from configEntry) error {
	if !configAlias.MatchString(entry.name) {
		return errors.New("名称只能包含字母、数字、点、下划线和连字符，且不能以连字符开头")
	}
	table := d.table(entry.section)
	if entry.section == "bastion" {
		table = d.namedBastions()
	}
	if _, exists := table[entry.name]; exists {
		return errors.New("该名称已存在")
	}
	fields := map[string]any{}
	if from.name != "" {
		for k, v := range d.fields(from) {
			fields[k] = v
		}
	}
	if entry.section == "host" && from.name == "" {
		fields["access"] = "read_only"
		hosts := d.table("hosts")
		switch list := hosts["allowed"].(type) {
		case []any:
			if len(list) > 0 && !slices.Contains(list, any("*")) {
				hosts["allowed"] = append(list, entry.name)
			}
		case []string:
			if len(list) > 0 && !slices.Contains(list, "*") {
				hosts["allowed"] = append(list, entry.name)
			}
		}
	}
	table[entry.name] = fields
	return nil
}

func (d configDraft) rename(entry configEntry, name string) error {
	if name == entry.name {
		return nil
	}
	if !configAlias.MatchString(name) {
		return errors.New("名称只能包含字母、数字、点、下划线和连字符，且不能以连字符开头")
	}
	table := d.table(entry.section)
	if entry.section == "bastion" {
		table = d.namedBastions()
	}
	if _, exists := table[name]; exists {
		return errors.New("该名称已存在")
	}
	table[name] = table[entry.name]
	delete(table, entry.name)
	d.updateReferences(entry, name)
	return nil
}

func (d configDraft) remove(entry configEntry) {
	table := d.table(entry.section)
	if entry.section == "bastion" {
		table = d.namedBastions()
	}
	delete(table, entry.name)
	d.updateReferences(entry, "")
}

func (d configDraft) updateReferences(entry configEntry, name string) {
	switch entry.section {
	case "bastion":
		for _, value := range d.table("host") {
			if fields, ok := value.(map[string]any); ok && fields["bastion"] == entry.name {
				if name == "" {
					delete(fields, "bastion")
				} else {
					fields["bastion"] = name
				}
			}
		}
	case "host":
		hosts := d.table("hosts")
		var allowed []any
		switch values := hosts["allowed"].(type) {
		case []any:
			allowed = values
		case []string:
			for _, value := range values {
				allowed = append(allowed, value)
			}
		default:
			return
		}
		next := make([]any, 0, len(allowed))
		for _, value := range allowed {
			if value != entry.name {
				next = append(next, value)
			} else if name != "" {
				next = append(next, name)
			}
		}
		hosts["allowed"] = next
	}
}

func (d configDraft) serialize() (string, error) {
	for _, section := range []string{"daemon", "hosts", "skills", "host", "bastion"} {
		if table, ok := d[section].(map[string]any); ok && len(table) == 0 {
			delete(d, section)
		}
	}
	data, err := toml.Marshal(d)
	return string(data), err
}

func configFieldValue(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	case []any, []string:
		data, err := toml.Marshal(map[string]any{"x": value})
		if err == nil {
			return strings.TrimSpace(strings.TrimPrefix(string(data), "x ="))
		}
	}
	return fmt.Sprint(value)
}

func parseConfigValue(field configField, raw string) (any, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, nil
	}
	switch field.kind {
	case "integer":
		return strconv.ParseInt(value, 10, 64)
	case "number":
		if number, err := strconv.ParseInt(value, 10, 64); err == nil {
			return number, nil
		}
		return strconv.ParseFloat(value, 64)
	case "boolean":
		if value == "true" || value == "false" {
			return value == "true", nil
		}
		return nil, errors.New("请填写 true 或 false")
	case "array":
		var parsed struct{ X []string }
		if err := toml.Unmarshal([]byte("x = "+value), &parsed); err != nil {
			return nil, err
		}
		return parsed.X, nil
	case "secret":
		return raw, nil
	default:
		return value, nil
	}
}

const (
	accessLabelReadOnly = "仅查看"
	accessLabelFull     = "允许执行和写入"
)

func accessValueToLabel(value string) string {
	switch value {
	case "read_only":
		return accessLabelReadOnly
	case "", "full":
		return accessLabelFull
	default:
		return ""
	}
}

func accessLabelToValue(label string) (string, error) {
	switch strings.TrimSpace(label) {
	case accessLabelReadOnly:
		return "read_only", nil
	case accessLabelFull:
		return "full", nil
	default:
		return "", errors.New("请选择有效的 AI 权限")
	}
}

func linesFromStringSlice(value any) string {
	var lines []string
	switch items := value.(type) {
	case []string:
		lines = items
	case []any:
		lines = make([]string, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok {
				lines = append(lines, s)
			} else if item != nil {
				lines = append(lines, fmt.Sprint(item))
			}
		}
	}
	return strings.Join(lines, "\n")
}

func parseLinesList(text string) []string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	raw := strings.Split(normalized, "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (d configDraft) bastionNames() []string {
	table, _ := d["bastion"].(map[string]any)
	if len(table) == 0 {
		return nil
	}
	if d.flatBastion() {
		return []string{"default"}
	}
	names := make([]string, 0, len(table))
	for name, value := range table {
		if _, ok := value.(map[string]any); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (d configDraft) boolField(entry configEntry, key string, defaultVal bool) bool {
	fields := d.fields(entry)
	if v, ok := fields[key].(bool); ok {
		return v
	}
	return defaultVal
}

func (d configDraft) allowedLines() string {
	hosts, _ := d["hosts"].(map[string]any)
	if hosts == nil {
		return ""
	}
	val, exists := hosts["allowed"]
	if !exists || val == nil {
		return ""
	}
	return linesFromStringSlice(val)
}

func (d configDraft) setAllowedLines(text string) {
	hosts := d.table("hosts")
	hosts["allowed"] = parseLinesList(text)
}

func (d configDraft) setStringListField(entry configEntry, key, text string) {
	fields := d.fields(entry)
	items := parseLinesList(text)
	if len(items) == 0 {
		delete(fields, key)
		return
	}
	fields[key] = items
}

func (d configDraft) entryLabel(entry configEntry) string {
	switch entry.section {
	case "daemon":
		return "服务 [daemon]"
	case "hosts":
		return "白名单 [hosts]"
	case "skills":
		return "Skills [skills]"
	case "bastion":
		return "跳板机  " + entry.name
	case "host":
		via := "bastion"
		if fields := d.fields(entry); fields != nil {
			if v, ok := fields["via"].(string); ok && v != "" {
				via = v
			}
		}
		return fmt.Sprintf("节点  %s  (%s)", entry.name, via)
	default:
		return entry.name
	}
}

func viaHintText(via, selectedBastion string, bastionCount int) string {
	var text string
	switch via {
	case "hop":
		text = "提示：hop 由跳板机上的 ssh 免密连接（不支持密码认证）。如需用密码登录请改选 bastion，或先到主界面点「配置免密…」。"
	case "direct":
		text = "提示：直连节点不经过跳板机；认证方式选 password 时若留空密码，将在连接时弹窗输入。"
	default:
		text = "提示：经跳板机隧道直连目标机（支持密钥或密码认证）；若跳板机无法解析节点名，请在「地址」中填写 IP 或域名。"
	}
	if via != "direct" && bastionCount > 1 && strings.TrimSpace(selectedBastion) == "" {
		text += "\r\n⚠ 当前有多台跳板机，必须在「所属跳板机」中选择走哪一台，否则保存会报错。"
	}
	return text
}

// syncHostEndpointForVia carries the non-empty endpoint value across the
// address <-> node boundary when switching between hop and direct/bastion
// modes, only populating the target field when it is currently blank.
func syncHostEndpointForVia(via, address, node string) (nextAddress, nextNode string) {
	addr := strings.TrimSpace(address)
	hopNode := strings.TrimSpace(node)
	if via == "hop" {
		if hopNode == "" && addr != "" {
			return address, addr
		}
		return address, node
	}
	if addr == "" && hopNode != "" {
		return hopNode, node
	}
	return address, node
}
