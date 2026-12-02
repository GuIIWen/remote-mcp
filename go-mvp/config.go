package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

var (
	aliasPattern = regexp.MustCompile("^[a-zA-Z0-9_.-]+$")
	allowedGlob  = regexp.MustCompile("^[a-zA-Z0-9_.?*-]+$")
)

type config struct {
	Hosts struct {
		Allowed []string `toml:"allowed"`
	} `toml:"hosts"`
	Nodes map[string]node `toml:"host"`
}

type node struct {
	Via        string `toml:"via"`
	Address    string `toml:"address"`
	Port       uint16 `toml:"port"`
	User       string `toml:"user"`
	Auth       string `toml:"auth"`
	Key        string `toml:"key"`
	Cert       string `toml:"cert"`
	KnownHosts string `toml:"known_hosts"`
	DefaultCWD string `toml:"default_cwd"`
	Access     string `toml:"access"`
}

func loadConfig(filename string) (*config, error) {
	if filename == "" {
		return nil, errors.New("-config is required")
	}

	filename, err := filepath.Abs(filename)
	if err != nil {
		return nil, errors.New("cannot resolve the configuration path")
	}
	raw, err := os.ReadFile(filename)
	if err != nil {
		return nil, errors.New("cannot read the configuration file")
	}

	cfg := new(config)
	if err := toml.Unmarshal(raw, cfg); err != nil {
		return nil, errors.New("invalid TOML or configuration field type")
	}

	for _, pattern := range cfg.Hosts.Allowed {
		if !allowedGlob.MatchString(pattern) {
			return nil, errors.New("hosts.allowed only supports aliases and * or ? wildcards")
		}
	}
	for alias, target := range cfg.Nodes {
		if !aliasPattern.MatchString(alias) {
			return nil, errors.New("host aliases must contain only letters, digits, dots, dashes, and underscores")
		}
		if target.Via == "" {
			target.Via = "bastion"
		}
		switch target.Via {
		case "direct", "bastion", "hop":
		default:
			return nil, fmt.Errorf("host %q: invalid via value", alias)
		}
		if target.Auth == "" {
			target.Auth = "key"
		}
		if target.Access == "" {
			target.Access = "full"
		}
		if target.Access != "full" && target.Access != "read_only" {
			return nil, fmt.Errorf("host %q: invalid access value", alias)
		}
		if target.Port == 0 {
			target.Port = 22
		}

		if target.Via == "direct" && target.Auth == "key" && target.Cert == "" {
			target.Key, err = credentialPath(filepath.Dir(filename), target.Key)
			if err != nil {
				return nil, fmt.Errorf("host %q: invalid key path", alias)
			}
			target.KnownHosts, err = credentialPath(filepath.Dir(filename), target.KnownHosts)
			if err != nil {
				return nil, fmt.Errorf("host %q: invalid known_hosts path", alias)
			}
		}
		cfg.Nodes[alias] = target
	}
	return cfg, nil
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

func (c *config) allowed(alias string) bool {
	if c.Hosts.Allowed == nil {
		return true
	}
	for _, pattern := range c.Hosts.Allowed {
		candidate := alias
		if runtime.GOOS == "windows" {
			// The Python baseline uses Windows fnmatch's case normalization.
			pattern, candidate = strings.ToLower(pattern), strings.ToLower(candidate)
		}
		if matched, _ := path.Match(pattern, candidate); matched {
			return true
		}
	}
	return false
}

func (n node) readSupport() error {
	switch {
	case n.Via != "direct":
		return errors.New("this prototype supports direct SSH only")
	case n.Auth != "key" || n.Cert != "":
		return errors.New("this prototype requires key authentication without a certificate")
	case n.Key == "" || n.KnownHosts == "":
		return errors.New("explicit key and known_hosts paths are required")
	case strings.TrimSpace(n.User) == "" || n.Address == "" || strings.ContainsAny(n.Address, "/@ \t\r\n\x00"):
		return errors.New("valid SSH user and address are required")
	}
	return nil
}

func (c *config) target(alias string) (node, error) {
	n, ok := c.Nodes[alias]
	if !ok {
		return node{}, errors.New("unknown host alias")
	}
	if !c.allowed(alias) {
		return node{}, errors.New("host is not in the allowed list")
	}
	if err := n.readSupport(); err != nil {
		return node{}, err
	}
	return n, nil
}

func (c *config) listHosts() string {
	heading := "(unrestricted)"
	if c.Hosts.Allowed != nil {
		heading = fmt.Sprintf("%q", c.Hosts.Allowed)
	}
	lines := []string{"allowed: " + heading, "configured hosts:"}
	aliases := make([]string, 0, len(c.Nodes))
	for alias := range c.Nodes {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		n := c.Nodes[alias]
		access, state := "read_only", "on demand"
		if !c.allowed(alias) {
			access, state = "denied", "blocked"
		} else if err := n.readSupport(); err != nil {
			access, state = "unavailable", err.Error()
		}
		lines = append(lines, fmt.Sprintf("  %s: %s, access=%s (configured=%s), %s", alias, n.Via, access, n.Access, state))
	}
	if len(aliases) == 0 {
		lines = append(lines, "  (none)")
	}
	return strings.Join(lines, "\n")
}
