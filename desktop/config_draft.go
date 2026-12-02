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

var configAlias = regexp.MustCompile("^[A-Za-z0-9_.-]+$")

var configurationFields = map[string][]configField{
	"daemon": {
		{"port", "监听端口", "integer"},
		{"audit_log", "审计日志", "path"},
		{"connect_timeout", "目标机建连超时（秒）", "number"},
		{"heartbeat_interval", "心跳间隔（秒）", "number"},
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
		return errors.New("名称只能包含字母、数字、点、下划线和连字符")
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
			if len(list) > 0 {
				hosts["allowed"] = append(list, entry.name)
			}
		case []string:
			if len(list) > 0 {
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
		return errors.New("名称只能包含字母、数字、点、下划线和连字符")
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
