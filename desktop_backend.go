package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"remote-mcp/go-mvp/desktop"
)

type desktopBackend struct {
	parent             context.Context
	configFile, listen string
	timeout            time.Duration
	lazy               bool
	mu                 sync.Mutex
	saveMu             sync.Mutex
	logMu              sync.Mutex
	service            *runningService
	offlineCatalog     *skillsCatalog
}

func (b *desktopBackend) AppendLog(text string) {
	b.logMu.Lock()
	defer b.logMu.Unlock()
	filename := filepath.Join(filepath.Dir(b.configFile), "app.log")
	f, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, text)
}

func newDesktopBackend(ctx context.Context, configFile, listen string, timeout time.Duration, lazy bool) *desktopBackend {
	if abs, err := filepath.Abs(configFile); err == nil {
		configFile = abs
	}
	b := &desktopBackend{parent: ctx, configFile: configFile, listen: listen, timeout: timeout, lazy: lazy}
	b.offlineCatalog = skillsFor(configFile, func() SkillsConfig {
		cfg, err := loadConfig(configFile)
		if err != nil {
			return SkillsConfig{}
		}
		return cfg.Skills
	})
	return b
}

func (b *desktopBackend) Start(prompt desktop.PromptFunc, logf func(string)) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.service != nil {
		select {
		case <-b.service.done:
			b.service = nil
		default:
			return "", errors.New("MCP 服务已在运行")
		}
	}
	service, err := startService(b.parent, b.configFile, b.listen, b.timeout, b.lazy, PromptFunc(prompt), logf)
	if err != nil {
		return "", err
	}
	b.service = service
	return service.url, nil
}

func (b *desktopBackend) Stop() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.service == nil {
		return nil
	}
	b.service.cancel()
	select {
	case <-b.service.done:
		err := b.service.err
		b.service = nil
		return err
	case <-time.After(5 * time.Second):
		return errors.New("等待 MCP 服务关闭超时")
	}
}

func (b *desktopBackend) current() *runningService {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.service == nil {
		return nil
	}
	select {
	case <-b.service.done:
		return nil
	default:
		return b.service
	}
}

func (b *desktopBackend) Status() desktop.Status {
	status := desktop.Status{State: "stopped"}
	service := b.current()
	if service == nil {
		return status
	}
	status.State = "running"
	status.URL = service.url
	for _, row := range service.tools.pool.Status() {
		if row.Kind == "bastion" {
			status.Bastions = append(status.Bastions, desktop.Bastion{Name: row.Alias, Connected: row.State == "connected", Detail: row.Detail})
		} else {
			status.Nodes = append(status.Nodes, desktop.Node{
				Alias: row.Alias, Route: row.Via, Bastion: row.Bastion, Connection: row.State,
				Access: row.Access, Detail: row.Detail, ProbeAt: row.Probe.at, ProbeTook: row.Probe.elapsed,
			})
		}
	}
	for i := range status.Bastions {
		for _, n := range status.Nodes {
			if n.Bastion == status.Bastions[i].Name && n.Access != "denied" {
				status.Bastions[i].Affected = append(status.Bastions[i].Affected, n.Alias)
			}
		}
	}
	for _, row := range service.tools.recentActivity() {
		status.Activity = append(status.Activity, desktop.Activity{At: row.Time, Alias: row.Host, Action: row.Action, Result: row.Status})
	}
	return status
}

func (b *desktopBackend) TestNode(ctx context.Context, alias string) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	return service.tools.pool.Probe(ctx, alias)
}

func (b *desktopBackend) ReconnectNode(ctx context.Context, alias string) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	return service.tools.pool.Reconnect(ctx, alias)
}

func (b *desktopBackend) ReconnectBastion(ctx context.Context, name string) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	return service.tools.pool.ReconnectBastion(ctx, name)
}

func (b *desktopBackend) ReconnectAll(ctx context.Context) (string, error) {
	return b.testAll(ctx, true)
}

func (b *desktopBackend) TestAll(ctx context.Context) (string, error) {
	return b.testAll(ctx, false)
}

func (b *desktopBackend) testAll(ctx context.Context, reconnect bool) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(service.ctx, cancel)
	defer stop()
	pool := service.tools.pool
	if reconnect {
		// Retry failed logins while keeping working SSH sessions available.
		pool.mu.Lock()
		for key := range pool.refusals {
			delete(pool.passwords, key)
		}
		clear(pool.refusals)
		clear(pool.cooldown)
		pool.mu.Unlock()
	}
	cfg := pool.Snapshot()
	aliases := make([]string, 0, len(cfg.Nodes))
	for alias := range cfg.Nodes {
		if cfg.allowed(alias) {
			aliases = append(aliases, alias)
		}
	}
	slices.Sort(aliases)
	results := pool.probeNodes(ctx, cfg, aliases)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var failures []string
	for _, result := range results {
		if result.err != nil {
			failures = append(failures, result.host+": "+result.err.Error())
		}
	}
	summary := fmt.Sprintf("共 %d 个节点 · 通过 %d · 失败 %d · 白名单外 %d",
		len(cfg.Nodes), len(results)-len(failures), len(failures), len(cfg.Nodes)-len(results))
	return strings.Join(append([]string{summary}, failures...), "\n"), nil
}

func (b *desktopBackend) LoadConfig() (string, error) {
	raw, err := os.ReadFile(b.configFile)
	if errors.Is(err, os.ErrNotExist) {
		raw, err = os.ReadFile(filepath.Join(filepath.Dir(b.configFile), "config.example.toml"))
	}
	return string(raw), err
}

func atomicConfigWrite(path string, data []byte) error {
	stage, err := os.CreateTemp(filepath.Dir(path), ".mcp-config-")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	if _, err = stage.Write(data); err != nil {
		_ = stage.Close()
		return err
	}
	if err = stage.Close(); err != nil {
		return err
	}
	return os.Rename(stage.Name(), path)
}

func (b *desktopBackend) SaveConfig(text string) (string, error) {
	b.saveMu.Lock()
	defer b.saveMu.Unlock()
	if _, err := parseConfig(b.configFile, []byte(text)); err != nil {
		return "", err
	}
	old, err := os.ReadFile(b.configFile)
	if err == nil {
		if err = atomicConfigWrite(b.configFile+".bak", old); err != nil {
			return "", fmt.Errorf("备份配置失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err = atomicConfigWrite(b.configFile, []byte(text)); err != nil {
		return "", err
	}
	if service := b.current(); service != nil {
		message, err := service.tools.reload()
		if err != nil {
			return "配置文件已保存", err
		}
		return message, nil
	}
	return "配置已保存", nil
}

func (b *desktopBackend) skillCatalog() *skillsCatalog {
	if service := b.current(); service != nil {
		return service.catalog
	}
	return b.offlineCatalog
}

func (b *desktopBackend) SkillsDir() (string, error) {
	dir := b.skillCatalog().LocalDir()
	return dir, os.MkdirAll(dir, 0700)
}

func (b *desktopBackend) ListSkills() ([]desktop.Skill, error) {
	catalog := b.skillCatalog()
	var items []desktop.Skill
	for _, entry := range catalog.List() {
		items = append(items, desktop.Skill{ID: entry.URI, Name: entry.Name, Origin: string(entry.Origin), Path: entry.Dir, Editable: string(entry.Origin) == "local"})
	}
	return items, nil
}

func (b *desktopBackend) ReadSkill(id string) (string, error) {
	_, raw, err := b.skillCatalog().Read(id)
	return string(raw), err
}

func (b *desktopBackend) SaveSkill(id, name, text string) error {
	catalog := b.skillCatalog()
	if id != "" {
		entry, err := editableSkill(catalog, id)
		if err != nil {
			return err
		}
		name = entry.Name
	}
	_, err := catalog.SaveMarkdown(name, []byte(text), id != "")
	return err
}

func (b *desktopBackend) ImportSkill(source string, replace bool) error {
	_, err := b.skillCatalog().Import(source, replace)
	return err
}

func editableSkill(catalog *skillsCatalog, id string) (SkillEntry, error) {
	for _, entry := range catalog.List() {
		if entry.URI == id {
			if string(entry.Origin) != "local" {
				return SkillEntry{}, errors.New("只能编辑本地 Skill")
			}
			return entry, nil
		}
	}
	return SkillEntry{}, errors.New("找不到 Skill")
}

func (b *desktopBackend) DeleteSkill(id string) error {
	catalog := b.skillCatalog()
	entry, err := editableSkill(catalog, id)
	if err != nil {
		return err
	}
	return catalog.Delete(entry.Name)
}
