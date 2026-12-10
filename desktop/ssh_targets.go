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
