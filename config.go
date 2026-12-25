package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const defaultBastionName = "default"

var (
	aliasPattern      = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	remoteNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
)

type config struct {
	ConfigPath string       `toml:"-"`
	Daemon     daemonConfig `toml:"daemon"`
	Hosts      struct {
		Allowed []string `toml:"allowed"`
	} `toml:"hosts"`
	Nodes    map[string]node          `toml:"host"`
	Bastions map[string]bastionConfig `toml:"-"`
	Skills   SkillsConfig             `toml:"skills"`
	patterns []*regexp.Regexp
}

type daemonConfig struct {
	Port              int     `toml:"port"`
	AuditLog          string  `toml:"audit_log"`
	ConnectTimeout    float64 `toml:"connect_timeout"`
	HeartbeatInterval float64 `toml:"heartbeat_interval"`
	GPUPollInterval   float64 `toml:"gpu_poll_interval"`
	RemoteAuth        bool    `toml:"remote_auth"`
}

type bastionConfig struct {
	Host              string  `toml:"host"`
	Port              uint16  `toml:"port"`
	User              string  `toml:"user"`
	Key               string  `toml:"key"`
	Auth              string  `toml:"auth"`
	Password          string  `toml:"password"`
	KnownHosts        string  `toml:"known_hosts"`
	KeepaliveInterval float64 `toml:"keepalive_interval"`
	KeepaliveCountMax int     `toml:"keepalive_count_max"`
}

type node struct {
	Via           string `toml:"via"`
	Bastion       string `toml:"bastion"`
	Address       string `toml:"address"`
	Node          string `toml:"node"`
	Port          uint16 `toml:"port"`
	User          string `toml:"user"`
	Auth          string `toml:"auth"`
	Password      string `toml:"password"`
	Key           string `toml:"key"`
	Cert          string `toml:"cert"`
	KnownHosts    string `toml:"known_hosts"`
	DefaultCWD    string `toml:"default_cwd"`
	Access        string `toml:"access"`
	Container     string `toml:"container"`
	ContainerUser string `toml:"container_user"`
}

func formatTOMLError(err error) string {
	var dec *toml.DecodeError
	if errors.As(err, &dec) {
		row, col := dec.Position()
		key := strings.Join(dec.Key(), ".")
		msg := strings.TrimPrefix(dec.Error(), "toml: ")
		if slices.ContainsFunc(dec.Key(), func(k string) bool { return strings.EqualFold(k, "password") }) {
			msg = "invalid password field value (expected string)"
		}
		switch {
		case row > 0 && key != "":
			return fmt.Sprintf("line %d, col %d (%s): %s", row, col, key, msg)
		case row > 0:
			return fmt.Sprintf("line %d, col %d: %s", row, col, msg)
		case key != "":
			return fmt.Sprintf("%s: %s", key, msg)
		default:
			return msg
		}
	}
	return err.Error()
}

func loadConfig(filename string) (*config, error) {
	if filename == "" {
		return nil, errors.New("-config is required")
	}
	filename, err := filepath.Abs(filename)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve configuration path %q: %w", filename, err)
	}
	raw, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("cannot read configuration file %q: %w", filename, err)
	}
	return parseConfig(filename, raw)
}

func parseConfig(filename string, raw []byte) (*config, error) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	cfg := &config{ConfigPath: filename}
	cfg.Daemon = daemonConfig{Port: 8765, ConnectTimeout: 20, HeartbeatInterval: 60, GPUPollInterval: defaultGPUPollInterval}
	cfg.Skills.TTLMS = 300000
	if err := toml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("invalid TOML configuration: %s", formatTOMLError(err))
	}
	dir := filepath.Dir(filename)
	cfg.Skills.BaseDir = dir
	cfg.Skills.ttlConfigured = true
	var routing struct {
		Bastion map[string]any `toml:"bastion"`
	}
	if err := toml.Unmarshal(raw, &routing); err != nil {
		return nil, fmt.Errorf("invalid [bastion] configuration: %s", formatTOMLError(err))
	}
	cfg.Bastions = make(map[string]bastionConfig)
	if len(routing.Bastion) > 0 {
		legacy := false
		for _, value := range routing.Bastion {
			if _, ok := value.(map[string]any); !ok {
				legacy = true
				break
			}
		}
		if legacy {
			b, err := parseBastion(dir, routing.Bastion)
			if err != nil {
				return nil, fmt.Errorf("invalid [bastion]: %w", err)
			}
			cfg.Bastions[defaultBastionName] = b
		} else {
			for name, value := range routing.Bastion {
				if !aliasPattern.MatchString(name) || strings.HasPrefix(name, "-") {
					return nil, fmt.Errorf("invalid bastion name %q: must match [a-zA-Z0-9_.-]+ and not start with '-'", name)
				}
				b, err := parseBastion(dir, value.(map[string]any))
				if err != nil {
					return nil, fmt.Errorf("bastion %q: %w", name, err)
				}
				cfg.Bastions[name] = b
			}
		}
	}
	cfg.patterns = compileAllowed(cfg.Hosts.Allowed)
	if cfg.Daemon.Port < 1 || cfg.Daemon.Port > 65535 {
		return nil, fmt.Errorf("invalid daemon.port %d: must be between 1 and 65535", cfg.Daemon.Port)
	}
	if cfg.Daemon.ConnectTimeout <= 0 {
		return nil, fmt.Errorf("invalid daemon.connect_timeout %v: must be greater than 0", cfg.Daemon.ConnectTimeout)
	}
	if cfg.Daemon.HeartbeatInterval < 0 {
		return nil, fmt.Errorf("invalid daemon.heartbeat_interval %v: must not be negative", cfg.Daemon.HeartbeatInterval)
	}
	if cfg.Daemon.GPUPollInterval < 0 {
		return nil, fmt.Errorf("invalid daemon.gpu_poll_interval %v: must not be negative", cfg.Daemon.GPUPollInterval)
	}
	var pathErr error
	cfg.Daemon.AuditLog, pathErr = credentialPath(dir, cfg.Daemon.AuditLog)
	if pathErr != nil {
		return nil, fmt.Errorf("invalid daemon.audit_log path: %w", pathErr)
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Skills.ListMode)) {
	case "", "auto", "core", "all":
	default:
		return nil, fmt.Errorf("invalid skills.list_mode %q (must be auto, core, or all)", cfg.Skills.ListMode)
	}
	for i, src := range cfg.Skills.Sources {
		if strings.TrimSpace(src.Dir) == "" || strings.ContainsRune(src.Dir, '\x00') {
			return nil, fmt.Errorf("invalid skills.sources[%d].dir: must be a non-empty directory path", i)
		}
		for _, v := range append(append([]string{src.Category, src.Layer}, src.Layers...), src.Categories...) {
			if strings.ContainsAny(v, "\r\n\x00") {
				return nil, fmt.Errorf("invalid skills.sources[%d] metadata filter: must not contain control characters", i)
			}
		}
	}
	for _, v := range append(append([]string{}, cfg.Skills.CoreLayers...), cfg.Skills.CoreCategories...) {
		if strings.ContainsAny(v, "\r\n\x00") {
			return nil, errors.New("invalid skills.core_layers/core_categories: must not contain control characters")
		}
	}
	for alias, target := range cfg.Nodes {
		if !aliasPattern.MatchString(alias) || strings.HasPrefix(alias, "-") {
			return nil, fmt.Errorf("invalid host alias %q: must match [a-zA-Z0-9_.-]+ and not start with '-'", alias)
		}
		if target.Via == "" {
			target.Via = "bastion"
		}
		if target.Auth == "" {
			target.Auth = "key"
		}
		if target.Access == "" {
			target.Access = "full"
		}
		if target.Port == 0 && target.Via != "hop" {
			target.Port = 22
		}
		if target.Via != "hop" && target.Auth == "key" {
			target.Key, pathErr = credentialPath(dir, target.Key)
			if pathErr == nil {
				target.Cert, pathErr = credentialPath(dir, target.Cert)
			}
			if pathErr != nil {
				return nil, fmt.Errorf("host %q: invalid key or certificate path: %w", alias, pathErr)
			}
		}
		if target.Via != "hop" {
			target.KnownHosts, pathErr = credentialPath(dir, target.KnownHosts)
			if pathErr != nil {
				return nil, fmt.Errorf("host %q: invalid known_hosts path: %w", alias, pathErr)
			}
		}
		cfg.Nodes[alias] = target
	}
	if err := cfg.validateRoutes(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func parseBastion(dir string, values map[string]any) (bastionConfig, error) {
	b := bastionConfig{Port: 22, Auth: "key", KeepaliveInterval: 15, KeepaliveCountMax: 8}
	raw, err := toml.Marshal(values)
	if err != nil {
		return b, fmt.Errorf("invalid bastion configuration: %w", err)
	}
	if err := toml.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("invalid bastion field: %s", formatTOMLError(err))
	}
	if !safeEndpoint(b.Host) {
		return b, fmt.Errorf("invalid or missing bastion host %q", b.Host)
	}
	if strings.TrimSpace(b.User) == "" {
		return b, errors.New("bastion user is required")
	}
	if b.Port == 0 {
		return b, errors.New("bastion port must be between 1 and 65535")
	}
	if b.Auth != "key" && b.Auth != "password" {
		return b, fmt.Errorf("invalid bastion auth %q (must be key or password)", b.Auth)
	}
	if b.KeepaliveInterval < 0 {
		return b, fmt.Errorf("invalid bastion keepalive_interval %v: must not be negative", b.KeepaliveInterval)
	}
	if b.KeepaliveCountMax < 1 {
		return b, fmt.Errorf("invalid bastion keepalive_count_max %d: must be at least 1", b.KeepaliveCountMax)
	}
	b.Key, err = credentialPath(dir, b.Key)
	if err == nil {
		b.KnownHosts, err = credentialPath(dir, b.KnownHosts)
	}
	if err != nil {
		return b, fmt.Errorf("invalid bastion credential path: %w", err)
	}
	return b, nil
}

func (c *config) validateRoutes() error {
	for _, alias := range slices.Sorted(maps.Keys(c.Nodes)) {
		n := c.Nodes[alias]
		if n.Access != "full" && n.Access != "read_only" {
			return fmt.Errorf("host %q: invalid access %q (must be full or read_only)", alias, n.Access)
		}
		if err := n.readSupport(); err != nil {
			return fmt.Errorf("host %q: %w", alias, err)
		}
		if n.Via != "direct" {
			if _, err := c.routeBastion(n); err != nil {
				return fmt.Errorf("host %q: %w", alias, err)
			}
		}
	}
	return nil
}

func (c *config) routeBastion(n node) (string, error) {
	if n.Bastion != "" {
		if _, ok := c.Bastions[n.Bastion]; ok {
			return n.Bastion, nil
		}
		return "", fmt.Errorf("selected bastion %q is not configured", n.Bastion)
	}
	if len(c.Bastions) != 1 {
		return "", errors.New("route requires one configured bastion or an explicit bastion name")
	}
	for name := range c.Bastions {
		return name, nil
	}
	return "", errors.New("route requires a configured bastion")
}

func credentialPath(configDir, filename string) (string, error) {
	if filename == "" {
		return "", nil
	}
	if filename == "~" || strings.HasPrefix(filename, "~/") || strings.HasPrefix(filename, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		filename = filepath.Join(home, strings.TrimLeft(filename[1:], "/\\"))
	}
	if !filepath.IsAbs(filename) {
		filename = filepath.Join(configDir, filename)
	}
	return filepath.Clean(filename), nil
}

// fnmatch's slash handling is irrelevant to node aliases, but bracket negation
// and backslashes have different meanings from filepath.Match on Windows.
func compileAllowed(patterns []string) []*regexp.Regexp {
	if patterns == nil {
		return nil
	}
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		if runtime.GOOS == "windows" {
			pattern = strings.ToLower(pattern)
		}
		expr := "^"
		for i := 0; i < len(pattern); i++ {
			switch pattern[i] {
			case '*':
				expr += ".*"
			case '?':
				expr += "."
			case '[':
				start := i + 1
				end := start
				if end < len(pattern) && pattern[end] == '!' {
					end++
				}
				if end < len(pattern) && pattern[end] == ']' {
					end++
				}
				for end < len(pattern) && pattern[end] != ']' {
					end++
				}
				if end == len(pattern) {
					expr += "\\["
					continue
				}
				body := pattern[start:end]
				expr += "["
				if strings.HasPrefix(body, "!") {
					expr += "^"
					body = body[1:]
				}
				for _, ch := range body {
					if strings.ContainsRune(`\[]^`, ch) {
						expr += "\\"
					}
					expr += string(ch)
				}
				expr += "]"
				i = end
			default:
				expr += regexp.QuoteMeta(string(pattern[i]))
			}
		}
		// Invalid ranges do not grant access.
		if re, err := regexp.Compile(expr + "$"); err == nil {
			compiled = append(compiled, re)
		}
	}
	return compiled
}

func (c *config) allowed(alias string) bool {
	if len(c.Hosts.Allowed) == 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		alias = strings.ToLower(alias)
	}
	patterns := c.patterns
	if patterns == nil {
		patterns = compileAllowed(c.Hosts.Allowed)
	}
	return slices.ContainsFunc(patterns, func(re *regexp.Regexp) bool { return re.MatchString(alias) })
}

func safeEndpoint(address string) bool {
	return address != "" && !strings.HasPrefix(address, "-") && !strings.ContainsAny(address, "/@ \t\r\n\x00")
}

func (n node) readSupport() error {
	switch n.Via {
	case "direct":
		if !safeEndpoint(n.Address) || strings.TrimSpace(n.User) == "" {
			return errors.New("valid SSH user and address are required")
		}
	case "bastion":
		if n.Address != "" && !safeEndpoint(n.Address) {
			return errors.New("invalid SSH target address")
		}
	case "hop":
		if n.Node != "" && !safeEndpoint(n.Node) {
			return errors.New("invalid hop target")
		}
		if n.User != "" && !remoteNamePattern.MatchString(n.User) {
			return errors.New("invalid hop user")
		}
		if (n.Container != "" && !remoteNamePattern.MatchString(n.Container)) ||
			(n.ContainerUser != "" && !remoteNamePattern.MatchString(n.ContainerUser)) {
			return errors.New("invalid container name or user")
		}
		return nil
	default:
		return errors.New("invalid via value")
	}
	if n.Auth != "key" && n.Auth != "password" {
		return errors.New("authentication must be key or password")
	}
	return nil
}

func (c *config) target(alias string) (node, error) {
	n, ok := c.Nodes[alias]
	if !ok {
		return node{}, fmt.Errorf("%w: unknown host alias", ErrAccessDenied)
	}
	if !c.allowed(alias) {
		return node{}, fmt.Errorf("%w: host is not in the allowed list", ErrAccessDenied)
	}
	return n, nil
}

func (c *config) listHosts() string {
	return newPool(c, nil).ListHosts()
}
