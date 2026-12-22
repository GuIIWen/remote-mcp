package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"remote-mcp/go-mvp/desktop"
)

type desktopBackend struct {
	parent             context.Context
	configFile, listen string
	timeout            time.Duration
	lazy               bool
	autostart          bool
	remoteAuth         bool
	remoteAuthOverride bool
	mu                 sync.Mutex
	saveMu             sync.Mutex
	logMu              sync.Mutex
	service            *runningService
	offlineCatalog     *skillsCatalog
}

const unknownResultWarning = "上一条操作结果未知。连接测试只确认能否连接，请先核查原操作。"

func relaunchArgs(configFile, listen string, timeout time.Duration, lazy, autoStart bool) []string {
	args := []string{"-desktop"}
	if configFile != "" {
		args = append(args, "-config", configFile)
	}
	if listen != "" {
		args = append(args, "-listen", listen)
	}
	if timeout > 0 && timeout != 60*time.Second {
		args = append(args, "-timeout", timeout.String())
	}
	if lazy {
		args = append(args, "-lazy")
	}
	if autoStart {
		args = append(args, "-autostart")
	} else {
		args = append(args, "-autostart=false")
	}
	return args
}

func (b *desktopBackend) AutoStart() bool { return b.autostart }

func (b *desktopBackend) Relaunch(autoStart bool) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位当前程序: %w", err)
	}
	cmd := exec.Command(exe, relaunchArgs(b.configFile, b.listen, b.timeout, b.lazy, autoStart)...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动新实例失败: %w", err)
	}
	return nil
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

func newDesktopBackend(ctx context.Context, configFile, listen string, timeout time.Duration, lazy, autostart bool) *desktopBackend {
	if abs, err := filepath.Abs(configFile); err == nil {
		configFile = abs
	}
	b := &desktopBackend{parent: ctx, configFile: configFile, listen: listen, timeout: timeout, lazy: lazy, autostart: autostart}
	if cfg, err := loadConfig(configFile); err == nil {
		b.remoteAuth = cfg.Daemon.RemoteAuth
	}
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
	if b.remoteAuthOverride {
		service.tools.pool.SetRemoteAuth(b.remoteAuth)
	} else {
		b.remoteAuth = service.tools.pool.RemoteAuth()
	}
	b.service = service
	return service.url, nil
}

func (b *desktopBackend) SetRemoteAuth(enabled bool) error {
	b.mu.Lock()
	b.remoteAuth = enabled
	b.remoteAuthOverride = true
	service := b.service
	if service != nil {
		select {
		case <-service.done:
			service = nil
		default:
		}
	}
	b.mu.Unlock()
	if service != nil {
		service.tools.pool.SetRemoteAuth(enabled)
	}
	return nil
}

func (b *desktopBackend) CurrentPort() int {
	b.mu.Lock()
	listen := b.listen
	b.mu.Unlock()
	return resolveConfiguredPort(b.configFile, listen)
}

func (b *desktopBackend) SetPort(port int) (string, error) {
	b.saveMu.Lock()
	defer b.saveMu.Unlock()
	if err := updateConfigPort(b.configFile, port); err != nil {
		return "", err
	}
	b.mu.Lock()
	if b.listen != "" {
		b.listen = fmt.Sprintf("127.0.0.1:%d", port)
	}
	b.mu.Unlock()
	return fmt.Sprintf("已将监听端口修改为 %d（重启应用后生效）", port), nil
}

func (b *desktopBackend) CurrentGPUPollInterval() int {
	if service := b.current(); service != nil {
		return int(service.tools.pool.GPUPollInterval() + 0.5)
	}
	return resolveConfiguredGPUPollInterval(b.configFile)
}

func (b *desktopBackend) SetGPUPollInterval(seconds int) (string, error) {
	b.saveMu.Lock()
	defer b.saveMu.Unlock()
	if err := updateConfigGPUPollInterval(b.configFile, seconds); err != nil {
		return "", err
	}
	if service := b.current(); service != nil {
		service.tools.pool.SetGPUPollInterval(float64(seconds))
	}
	if seconds == 0 {
		return "已关闭卡状态自动刷新（立即生效）", nil
	}
	return fmt.Sprintf("已将卡状态自动刷新间隔设为 %s（立即生效）", formatGPUPollInterval(seconds)), nil
}

func formatGPUPollInterval(seconds int) string {
	if seconds <= 0 {
		return "已关闭"
	}
	if seconds%60 == 0 {
		return fmt.Sprintf("%d 分钟", seconds/60)
	}
	if seconds < 60 {
		return fmt.Sprintf("%d 秒", seconds)
	}
	return fmt.Sprintf("%d 分 %d 秒", seconds/60, seconds%60)
}

func formatGPUPollSummary(summary GPUPollSummary) string {
	var parts []string
	if summary.HygonNodes > 0 {
		parts = append(parts, fmt.Sprintf("DCU %d/%d（%d 节点）", summary.HygonAvail, summary.HygonTotal, summary.HygonNodes))
	}
	if summary.NVNodes > 0 {
		parts = append(parts, fmt.Sprintf("NV %d/%d（%d 节点）", summary.NVAvail, summary.NVTotal, summary.NVNodes))
	}
	otherNodes := summary.WithCards - summary.HygonNodes - summary.NVNodes
	if otherNodes > 0 {
		otherAvail := summary.TotalAvail - summary.HygonAvail - summary.NVAvail
		otherTotal := summary.TotalCards - summary.HygonTotal - summary.NVTotal
		parts = append(parts, fmt.Sprintf("其他 %d/%d（%d 节点）", otherAvail, otherTotal, otherNodes))
	}
	if len(parts) == 0 {
		parts = append(parts, "有卡节点 0")
	}
	if summary.NoCards > 0 {
		parts = append(parts, fmt.Sprintf("无卡 %d", summary.NoCards))
	}
	if summary.Failed > 0 {
		parts = append(parts, fmt.Sprintf("失败 %d", summary.Failed))
	}
	if summary.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d", summary.Skipped))
	}
	return strings.Join(parts, " · ")
}

func (b *desktopBackend) RefreshGPU(ctx context.Context) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(service.ctx, cancel)
	defer stop()
	summary, err := service.tools.pool.PollGPU(ctx)
	if err != nil {
		return "", err
	}
	return formatGPUPollSummary(summary), nil
}

func (b *desktopBackend) RefreshNodeGPU(ctx context.Context, alias string) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(service.ctx, cancel)
	defer stop()
	st, target, err := service.tools.pool.PollNodeGPU(ctx, alias)
	if err != nil {
		return "", err
	}
	if st.Total == 0 {
		return fmt.Sprintf("%s 无加速卡", target), nil
	}
	label := "卡"
	switch st.Vendor {
	case gpuVendorHygon:
		label = "DCU"
	case gpuVendorNV:
		label = "NV"
	}
	return fmt.Sprintf("%s %s %d/%d 可用", target, label, st.Available, st.Total), nil
}

func (b *desktopBackend) InstallClient(target string) (string, error) {
	url := ""
	if service := b.current(); service != nil && service.url != "" {
		url = service.url
	} else {
		b.mu.Lock()
		listen := b.listen
		b.mu.Unlock()
		url = resolveMCPURL(b.configFile, listen)
	}
	return installMCPClient("", target, url)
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
	b.mu.Lock()
	remoteAuth := b.remoteAuth
	b.mu.Unlock()
	status := desktop.Status{
		State:          "stopped",
		RemoteAuth:     remoteAuth,
		GPUPollSeconds: resolveConfiguredGPUPollInterval(b.configFile),
	}
	service := b.current()
	if service == nil {
		return status
	}
	status.State = "running"
	status.URL = service.url
	status.RemoteAuth = service.tools.pool.RemoteAuth()
	status.GPUPollSeconds = int(service.tools.pool.GPUPollInterval() + 0.5)
	for _, row := range service.tools.pool.Status() {
		if row.Kind == "bastion" {
			status.Bastions = append(status.Bastions, desktop.Bastion{
				Name: row.Alias, Connected: row.State == "connected", ConnectedAt: row.ConnectedAt, Detail: row.Detail,
			})
		} else {
			cards := make([]desktop.GPUCard, len(row.GPU.Cards))
			for i, c := range row.GPU.Cards {
				cards[i] = desktop.GPUCard{
					Index: c.Index, UsedMiB: c.UsedMiB, TotalMiB: c.TotalMiB, UsedPct: c.UsedPct, Free: c.Free,
				}
			}
			procs := make([]desktop.GPUProcess, len(row.GPU.Processes))
			for i, pr := range row.GPU.Processes {
				procs[i] = desktop.GPUProcess{
					PID: pr.PID, Cards: slices.Clone(pr.Cards), UsedMiB: pr.UsedMiB,
					User: pr.User, OSUser: pr.OSUser, Container: pr.Container,
					ContainerID: pr.ContainerID, Command: pr.Command,
				}
			}
			status.Nodes = append(status.Nodes, desktop.Node{
				Alias: row.Alias, Route: row.Via, Bastion: row.Bastion, Connection: row.State,
				Access: row.Access, Detail: row.Detail, ConnectedAt: row.ConnectedAt, ProbeAt: row.Probe.at, ProbeTook: row.Probe.elapsed,
				GPUKnown: row.GPU.Known, GPUVendor: row.GPU.Vendor, GPUAvailable: row.GPU.Available, GPUTotal: row.GPU.Total,
				GPUUpdatedAt: row.GPU.UpdatedAt, GPUError: row.GPU.Error, GPUFromHost: row.GPU.FromHost,
				GPUCards: cards, GPUProcesses: procs,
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
		detail := ""
		if row.Status == "结果未知" {
			detail = unknownResultWarning
		}
		status.Activity = append(status.Activity, desktop.Activity{
			At: row.Time, Alias: row.Host, Action: row.Action, Result: row.Status, Detail: detail,
		})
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

func sameBastionLogin(a, b bastionConfig) bool {
	return a.Host == b.Host && a.Port == b.Port && a.User == b.User &&
		a.Auth == b.Auth && a.Key == b.Key && a.KnownHosts == b.KnownHosts && a.Password == b.Password
}

func (b *desktopBackend) TestDraftConnection(ctx context.Context, rawTOML, section, name string, prompt desktop.PromptFunc) (string, error) {
	name = strings.TrimSpace(name)
	if (section != "host" && section != "bastion") || name == "" {
		return "", errors.New("请先选择要测试的节点或跳板机")
	}
	cfg, err := parseConfig(b.configFile, []byte(rawTOML))
	if err != nil {
		return "", err
	}
	testCfg := copyConfig(cfg)
	// Always allow interactive local prompt during config-editor tests even if
	// the main service is currently in remote-auth mode.
	testCfg.Daemon.RemoteAuth = false

	switch section {
	case "bastion":
		if _, ok := testCfg.Bastions[name]; !ok {
			return "", fmt.Errorf("草稿中不存在跳板机 %s", name)
		}
		testPool := newPool(testCfg, PromptFunc(prompt))
		defer testPool.Reset()
		start := time.Now()
		if _, _, err := testPool.getBastion(ctx, name); err != nil {
			return "", err
		}
		return fmt.Sprintf("跳板机连接成功（%.1fs）", time.Since(start).Seconds()), nil

	case "host":
		n, ok := testCfg.Nodes[name]
		if !ok {
			return "", fmt.Errorf("草稿中不存在节点 %s", name)
		}
		inAllowlist := cfg.allowed(name)
		// Allow probing newly added nodes before the user adds them to [hosts].allowed.
		testCfg.Hosts.Allowed = []string{"*"}
		testCfg.patterns = compileAllowed(testCfg.Hosts.Allowed)

		testPool := newPool(testCfg, PromptFunc(prompt))
		defer testPool.Reset()

		reusedBastion := ""
		if n.Via != "direct" {
			bName, routeErr := testCfg.routeBastion(n)
			if routeErr != nil {
				return "", routeErr
			}
			if service := b.current(); service != nil {
				livePool := service.tools.pool
				livePool.mu.RLock()
				liveCfg, ok := livePool.cfg.Bastions[bName]
				var liveLink *poolLink
				if ok && sameBastionLogin(liveCfg, testCfg.Bastions[bName]) {
					if slot := livePool.bastions[bName]; slot != nil && linkLive(slot.link) {
						liveLink = slot.link
					}
				}
				livePool.mu.RUnlock()
				if liveLink != nil {
					testPool.borrowBastion(bName, liveLink)
					reusedBastion = bName
				}
			}
		}

		elapsed, err := testPool.Probe(ctx, name)
		if err != nil {
			if n.Via == "hop" && strings.Contains(err.Error(), "Permission denied") {
				return "", fmt.Errorf("%w\n\n提示：hop 模式要求跳板机已对该目标节点配置 SSH 免密（不支持密码认证）。如需用密码连接，请将路由方式改为 bastion，或先到主界面点击「配置免密…」。", err)
			}
			return "", err
		}
		msg := fmt.Sprintf("连接成功（%s）", elapsed)
		if reusedBastion != "" {
			msg = fmt.Sprintf("连接成功（%s，已复用跳板机 %s）", elapsed, reusedBastion)
		}
		if !inAllowlist {
			msg += "\n提示：该节点尚未加入 [hosts].allowed 白名单，如需允许 AI 访问请添加到白名单。"
		}
		return msg, nil
	}
	return "", errors.New("不支持的测试项")
}

func (b *desktopBackend) ReconnectNode(ctx context.Context, alias string) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	return service.tools.pool.Reconnect(ctx, alias)
}

func (b *desktopBackend) DeleteNode(ctx context.Context, alias string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return "", errors.New("未指定要删除的节点")
	}
	b.saveMu.Lock()
	defer b.saveMu.Unlock()

	raw, err := os.ReadFile(b.configFile)
	if err != nil {
		return "", fmt.Errorf("读取配置失败: %w", err)
	}
	doc := map[string]any{}
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("解析配置失败: %w", err)
	}
	hostsTable, _ := doc["host"].(map[string]any)
	if hostsTable == nil {
		return "", fmt.Errorf("配置中不存在节点 %s", alias)
	}
	if _, exists := hostsTable[alias]; !exists {
		return "", fmt.Errorf("配置中不存在节点 %s", alias)
	}
	delete(hostsTable, alias)
	if len(hostsTable) == 0 {
		delete(doc, "host")
	}
	if allowSection, ok := doc["hosts"].(map[string]any); ok {
		switch values := allowSection["allowed"].(type) {
		case []any:
			filtered := make([]any, 0, len(values))
			for _, v := range values {
				if v != alias {
					filtered = append(filtered, v)
				}
			}
			allowSection["allowed"] = filtered
		case []string:
			filtered := make([]string, 0, len(values))
			for _, v := range values {
				if v != alias {
					filtered = append(filtered, v)
				}
			}
			allowSection["allowed"] = filtered
		}
	}
	nextBytes, err := toml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("序列化配置失败: %w", err)
	}
	if _, err := parseConfig(b.configFile, nextBytes); err != nil {
		return "", err
	}
	if err := atomicConfigWrite(b.configFile+".bak", raw); err != nil {
		return "", fmt.Errorf("备份配置失败: %w", err)
	}
	if err := atomicConfigWrite(b.configFile, nextBytes); err != nil {
		return "", fmt.Errorf("写入配置失败: %w", err)
	}
	if service := b.current(); service != nil {
		if _, err := service.tools.reload(); err != nil {
			return "已从配置删除节点 " + alias, err
		}
		return "已删除并热更新生效", nil
	}
	return "已从配置删除", nil
}

func (b *desktopBackend) ReconnectBastion(ctx context.Context, name string) (string, error) {
	service := b.current()
	if service == nil {
		return "", errors.New("请先启动 MCP 服务")
	}
	msg, err := service.tools.pool.ReconnectBastion(ctx, name)
	if err == nil && service.tools.pool.GPUPollInterval() > 0 {
		go func() {
			_, _ = service.tools.pool.PollGPU(service.ctx)
		}()
	}
	return msg, err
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
		clear(pool.authFailures)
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
	parsed, err := parseConfig(b.configFile, []byte(text))
	if err != nil {
		return "", err
	}
	oldPort := 0
	old, err := os.ReadFile(b.configFile)
	if err == nil {
		if prev, parseErr := parseConfig(b.configFile, old); parseErr == nil {
			oldPort = prev.Daemon.Port
		}
		if err = atomicConfigWrite(b.configFile+".bak", old); err != nil {
			return "", fmt.Errorf("备份配置失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err = atomicConfigWrite(b.configFile, []byte(text)); err != nil {
		return "", err
	}
	b.mu.Lock()
	b.remoteAuth = parsed.Daemon.RemoteAuth
	b.remoteAuthOverride = false
	if b.listen != "" && oldPort > 0 && parsed.Daemon.Port != oldPort {
		b.listen = fmt.Sprintf("127.0.0.1:%d", parsed.Daemon.Port)
	}
	b.mu.Unlock()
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
		var supporting []string
		for _, res := range entry.Resources {
			if res.RelativePath != skillManifest {
				supporting = append(supporting, res.RelativePath)
			}
		}
		items = append(items, desktop.Skill{
			ID:              entry.URI,
			Name:            entry.Name,
			Description:     entry.Description,
			Origin:          string(entry.Origin),
			Path:            entry.Dir,
			ReadOnly:        entry.ReadOnly,
			Editable:        string(entry.Origin) == "local" && !entry.ReadOnly,
			SupportingFiles: supporting,
		})
	}
	return items, nil
}

func (b *desktopBackend) ReadSkill(id string) (string, string, error) {
	_, raw, err := b.skillCatalog().Read(id)
	if err != nil {
		return "", "", err
	}
	meta, body, err := splitSkillMarkdown(raw)
	if err != nil {
		return "", "", err
	}
	desc, _ := meta["description"].(string)
	return desc, body, nil
}

func (b *desktopBackend) SaveSkill(id, name, description, body string) error {
	catalog := b.skillCatalog()
	if id == "" {
		_, err := catalog.Create(name, description, body)
		return err
	}
	entry, err := editableSkill(catalog, id)
	if err != nil {
		return err
	}
	_, err = catalog.Update(entry.Name, description, body)
	return err
}

func (b *desktopBackend) ImportSkill(source string, replace bool) error {
	_, err := b.skillCatalog().Import(source, replace)
	return err
}

func editableSkill(catalog *skillsCatalog, id string) (SkillEntry, error) {
	for _, entry := range catalog.List() {
		if entry.URI == id {
			if entry.ReadOnly || string(entry.Origin) != "local" {
				return SkillEntry{}, fmt.Errorf("%w: 只能编辑本地可写 Skill", errSkillReadOnly)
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
