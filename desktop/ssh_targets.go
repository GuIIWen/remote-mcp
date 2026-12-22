package desktop

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

var (
	sshAliasSanitize = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
	sshHostValid     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// ParseSSHTargetsText parses a multi-line target list (e.g. imported from an IP .txt file).
// Supported per-line formats (blank lines and # comments ignored):
//
//	10.0.0.1
//	10.0.0.1:2222
//	user@10.0.0.1
//	user@10.0.0.1:2222
//	alias 10.0.0.1[:port]   (or alias,host / alias=host / alias user@host[:port])
func ParseSSHTargetsText(raw string) ([]SSHKeyTarget, []string) {
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	seen := map[string]bool{}
	var targets []SSHKeyTarget
	var errs []string

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for idx, line := range lines {
		if hash := strings.IndexByte(line, '#'); hash >= 0 {
			line = line[:hash]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lineNo := idx + 1
		alias, spec := splitTargetLine(line)
		user, host, port, err := parseHostSpec(spec)
		if err != nil {
			errs = append(errs, fmt.Sprintf("第 %d 行 (%q): %v", lineNo, line, err))
			continue
		}
		if alias == "" {
			alias = sanitizeAlias(host)
		} else {
			alias = sanitizeAlias(alias)
		}
		if alias == "" {
			errs = append(errs, fmt.Sprintf("第 %d 行 (%q): 无法生成有效节点别名", lineNo, line))
			continue
		}
		if seen[alias] {
			continue
		}
		seen[alias] = true
		targets = append(targets, SSHKeyTarget{
			Alias: alias,
			Host:  host,
			Port:  port,
			User:  user,
		})
	}
	return targets, errs
}

func splitTargetLine(line string) (alias, spec string) {
	// Support "alias=spec" or "alias,spec" or whitespace-separated "alias spec".
	if strings.ContainsAny(line, " \t") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			return strings.TrimRight(fields[0], ",=:"), fields[1]
		}
		return "", fields[0]
	}
	if i := strings.IndexAny(line, ",="); i > 0 && i < len(line)-1 {
		return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:])
	}
	return "", line
}

func parseHostSpec(spec string) (user, host string, port int, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", 0, fmt.Errorf("主机地址为空")
	}
	if at := strings.LastIndexByte(spec, '@'); at >= 0 {
		user = strings.TrimSpace(spec[:at])
		spec = strings.TrimSpace(spec[at+1:])
		if user == "" || strings.ContainsAny(user, " \t\r\n") {
			return "", "", 0, fmt.Errorf("用户名格式无效")
		}
	}
	if h, pStr, splitErr := net.SplitHostPort(spec); splitErr == nil {
		p, convErr := strconv.Atoi(pStr)
		if convErr != nil || p < 1 || p > 65535 {
			return "", "", 0, fmt.Errorf("端口 %q 无效", pStr)
		}
		host, port = h, p
	} else {
		host = strings.Trim(spec, "[]")
	}
	if host == "" {
		return "", "", 0, fmt.Errorf("主机地址为空")
	}
	if net.ParseIP(host) == nil && !sshHostValid.MatchString(host) {
		return "", "", 0, fmt.Errorf("主机地址 %q 无效", host)
	}
	return user, host, port, nil
}

func sanitizeAlias(raw string) string {
	s := sshAliasSanitize.ReplaceAllString(strings.TrimSpace(raw), "-")
	s = strings.Trim(s, "-.")
	return s
}

// MergeSSHTargets merges selected existing nodes and imported/pasted targets,
// deduplicating by alias while preserving order (existing nodes first).
func MergeSSHTargets(existing, extra []SSHKeyTarget) []SSHKeyTarget {
	seen := make(map[string]bool, len(existing)+len(extra))
	out := make([]SSHKeyTarget, 0, len(existing)+len(extra))
	for _, t := range existing {
		if t.Alias == "" || seen[t.Alias] {
			continue
		}
		seen[t.Alias] = true
		out = append(out, t)
	}
	for _, t := range extra {
		if t.Alias == "" || seen[t.Alias] {
			continue
		}
		seen[t.Alias] = true
		out = append(out, t)
	}
	return out
}

// ExistingNodeRoute describes an existing host entry's current routing in config.toml.
type ExistingNodeRoute struct {
	Alias   string
	Via     string
	Bastion string
}

// RouteMismatch describes an existing target whose current routing differs from
// the selected batch SSH setup mode or bastion.
type RouteMismatch struct {
	Alias          string
	CurrentVia     string
	CurrentBastion string
	TargetVia      string
	TargetBastion  string
}

// ModeToVia maps a batch SSH setup mode to its config.toml host via value.
func ModeToVia(mode string) string {
	switch mode {
	case "local-direct":
		return "direct"
	case "local-bastion":
		return "bastion"
	case "bastion-hop":
		return "hop"
	default:
		return ""
	}
}

// FindRouteMismatches returns existing targets whose current route (or bastion
// when using a bastion-routed mode) differs from mode/targetBastion.
func FindRouteMismatches(targets []SSHKeyTarget, existing []ExistingNodeRoute, mode, targetBastion string) []RouteMismatch {
	targetVia := ModeToVia(mode)
	if targetVia == "" || len(targets) == 0 || len(existing) == 0 {
		return nil
	}
	byAlias := make(map[string]ExistingNodeRoute, len(existing))
	for _, item := range existing {
		alias := strings.TrimSpace(item.Alias)
		if alias == "" {
			continue
		}
		via := strings.TrimSpace(item.Via)
		if via == "" {
			via = "bastion"
		}
		byAlias[alias] = ExistingNodeRoute{
			Alias:   alias,
			Via:     via,
			Bastion: strings.TrimSpace(item.Bastion),
		}
	}

	dstBastion := ""
	if targetVia != "direct" {
		dstBastion = strings.TrimSpace(targetBastion)
	}

	seen := make(map[string]bool, len(targets))
	var out []RouteMismatch
	for _, t := range targets {
		alias := strings.TrimSpace(t.Alias)
		if alias == "" || seen[alias] {
			continue
		}
		seen[alias] = true
		cur, ok := byAlias[alias]
		if !ok {
			continue
		}
		viaDiffers := cur.Via != targetVia
		bastionDiffers := !viaDiffers && targetVia != "direct" && cur.Bastion != "" && dstBastion != "" && cur.Bastion != dstBastion
		if viaDiffers || bastionDiffers {
			out = append(out, RouteMismatch{
				Alias:          alias,
				CurrentVia:     cur.Via,
				CurrentBastion: cur.Bastion,
				TargetVia:      targetVia,
				TargetBastion:  dstBastion,
			})
		}
	}
	return out
}

func formatRouteLabel(via, bastion string) string {
	if via != "direct" && bastion != "" {
		return fmt.Sprintf("%s (%s)", via, bastion)
	}
	return via
}

// FormatRouteMismatchWarning builds the confirmation dialog text shown before
// running a batch SSH operation on existing nodes whose route differs from the
// selected mode.
func FormatRouteMismatchWarning(mismatches []RouteMismatch, modeLabel string, saveToConfig, configOnly bool) string {
	if len(mismatches) == 0 {
		return ""
	}
	const maxListed = 10
	var b strings.Builder
	if saveToConfig {
		if configOnly {
			fmt.Fprintf(&b, "以下 %d 个已有节点的当前路由与所选模式「%s」不一致，继续执行将覆盖它们在 config.toml 中的路由配置：\n\n", len(mismatches), modeLabel)
		} else {
			fmt.Fprintf(&b, "以下 %d 个已有节点的当前路由与所选模式「%s」不一致，免密成功后将覆盖它们在 config.toml 中的路由配置：\n\n", len(mismatches), modeLabel)
		}
	} else {
		fmt.Fprintf(&b, "以下 %d 个已有节点的当前路由与所选免密方向「%s」不一致：\n\n", len(mismatches), modeLabel)
	}

	limit := min(len(mismatches), maxListed)
	for i := 0; i < limit; i++ {
		m := mismatches[i]
		cur := formatRouteLabel(m.CurrentVia, m.CurrentBastion)
		dst := formatRouteLabel(m.TargetVia, m.TargetBastion)
		if saveToConfig {
			fmt.Fprintf(&b, "• %s：当前 %s → 将改为 %s\n", m.Alias, cur, dst)
		} else {
			fmt.Fprintf(&b, "• %s：当前 %s（所选模式：%s）\n", m.Alias, cur, dst)
		}
	}
	if len(mismatches) > maxListed {
		fmt.Fprintf(&b, "… 等共 %d 个节点\n", len(mismatches))
	}

	b.WriteString("\n")
	changingToHop := false
	for _, m := range mismatches {
		if m.TargetVia == "hop" && m.CurrentVia != "hop" {
			changingToHop = true
			break
		}
	}
	if saveToConfig {
		if changingToHop {
			b.WriteString("注意：改为 hop 模式会把地址挪到 node 字段，并清除原有的 address / auth / key / password 配置。\n")
			b.WriteString("如果这些节点应从本机直连免密，请点「否」并改选「本机 → 目标（直连 direct）」，或取消勾选「同步写入/更新 config.toml」。\n")
		} else {
			b.WriteString("注意：同步写入 config.toml 会修改这些节点的路由方式或所属跳板机。如不希望改动原有配置，请点「否」并核对所选节点和连接方式。\n")
		}
	} else {
		if changingToHop {
			b.WriteString("注意：当前未勾选写入 config.toml，但「跳板机 → 目标（hop）」会把跳板机公钥（而非本机公钥）写入目标机。\n")
		} else {
			b.WriteString("注意：当前未勾选写入 config.toml，但免密方向或所属跳板机与这些节点现有配置不一致，请确认是否继续。\n")
		}
	}
	b.WriteString("\n确定仍要继续吗？")
	return b.String()
}
