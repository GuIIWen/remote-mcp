package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultGPUPollInterval = 300.0
	gpuProbeTimeout        = 10 * time.Second
	gpuVRAMFreePercent     = 5.0
	gpuVRAMFreeMaxMiB      = 1024.0
	gpuBastionConcurrency  = 3
	gpuDirectConcurrency   = 4
	gpuVendorNV            = "nv"
	gpuVendorHygon         = "hygon"
)

// GPUStatus holds the latest accelerator availability summary for one host alias.
type GPUStatus struct {
	Known     bool
	Vendor    string
	Available int
	Total     int
	UpdatedAt time.Time
	Error     string
	FromHost  string
}

// GPUPollSummary summarizes one full GPU polling pass.
type GPUPollSummary struct {
	WithCards  int
	NoCards    int
	Skipped    int
	Failed     int
	TotalAvail int
	TotalCards int
	HygonNodes int
	HygonAvail int
	HygonTotal int
	NVNodes    int
	NVAvail    int
	NVTotal    int
}

const gpuProbeScript = `PATH="$PATH:/usr/local/bin:/usr/bin:/opt/hyhal/bin:/opt/dtk/bin:/opt/rocm/bin"
if command -v nvidia-smi >/dev/null 2>&1; then
  echo "__NV__"
  nvidia-smi --query-gpu=memory.used,memory.total --format=csv,noheader,nounits
elif command -v hy-smi >/dev/null 2>&1; then
  echo "__HY_CSV__"
  hy-smi --showmeminfo vram --csv 2>/dev/null || { echo "__HY_TXT__"; hy-smi --showmeminfo vram 2>/dev/null; } || { echo "__HY_PCT__"; hy-smi --showmemuse; }
elif command -v rocm-smi >/dev/null 2>&1; then
  echo "__HY_CSV__"
  rocm-smi --showmeminfo vram --csv 2>/dev/null || { echo "__HY_TXT__"; rocm-smi --showmeminfo vram 2>/dev/null; } || { echo "__HY_PCT__"; rocm-smi --showmemuse; }
else
  echo "__NONE__"
fi`

var (
	hyTxtMemLine = regexp.MustCompile(`(?i)(?:HCU|GPU|DCU|card)\s*\[\s*(\d+)\s*\]\s*:\s*vram\s+Total\s+(Used\s+)?Memory\s*\(([^)]+)\)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
	hyPctLine    = regexp.MustCompile(`(?i)(?:HCU|GPU|DCU|card)\s*\[\s*(\d+)\s*\]\s*:\s*.*memory\s+use\s*\(%\)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
)

func isCardVRAMFree(usedMiB, totalMiB float64) bool {
	if totalMiB <= 0 || usedMiB < 0 {
		return false
	}
	return usedMiB < gpuVRAMFreeMaxMiB && usedMiB*100.0 < totalMiB*gpuVRAMFreePercent
}

func scaleToMiB(value float64, unit string) float64 {
	u := strings.ToLower(strings.TrimSpace(unit))
	switch {
	case u == "b" || strings.Contains(u, "byte"):
		return value / (1024.0 * 1024.0)
	case strings.Contains(u, "kib") || strings.Contains(u, "kb"):
		return value / 1024.0
	case strings.Contains(u, "gib") || strings.Contains(u, "gb"):
		return value * 1024.0
	default:
		return value
	}
}

func parseGPUOutput(stdout string, exitCode int, stderr string) (available, total int, vendor string, err error) {
	markers := []string{"__NONE__", "__NV__", "__HY_CSV__", "__HY_TXT__", "__HY_PCT__"}
	chosen := ""
	chosenIdx := -1
	for _, m := range markers {
		if idx := strings.LastIndex(stdout, m); idx > chosenIdx {
			chosenIdx = idx
			chosen = m
		}
	}
	if chosen == "" {
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(stdout)
			}
			if msg == "" {
				msg = fmt.Sprintf("probe exited with code %d", exitCode)
			}
			return 0, 0, "", errors.New(msg)
		}
		return 0, 0, "", errors.New("unexpected GPU probe output")
	}

	body := strings.TrimSpace(stdout[chosenIdx+len(chosen):])
	switch chosen {
	case "__NONE__":
		return 0, 0, "", nil
	case "__NV__":
		combined := strings.ToLower(body + "\n" + stderr)
		if strings.Contains(combined, "no devices were found") {
			return 0, 0, "", nil
		}
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("nvidia-smi exited with code %d", exitCode)
			}
			return 0, 0, "", errors.New(msg)
		}
		avail, tot, parseErr := parseNvidiaCSV(body)
		if parseErr != nil {
			return 0, 0, "", parseErr
		}
		return avail, tot, gpuVendorNV, nil
	case "__HY_CSV__":
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("smi exited with code %d", exitCode)
			}
			return 0, 0, "", errors.New(msg)
		}
		avail, tot, csvErr := parseHYCSV(body)
		if csvErr == nil {
			return avail, tot, gpuVendorHygon, nil
		}
		// Some hy-smi/rocm-smi builds ignore --csv and emit text format.
		if a, t, txtErr := parseHYText(body); txtErr == nil {
			return a, t, gpuVendorHygon, nil
		}
		return 0, 0, "", csvErr
	case "__HY_TXT__":
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("smi exited with code %d", exitCode)
			}
			return 0, 0, "", errors.New(msg)
		}
		avail, tot, parseErr := parseHYText(body)
		if parseErr != nil {
			return 0, 0, "", parseErr
		}
		return avail, tot, gpuVendorHygon, nil
	case "__HY_PCT__":
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("smi exited with code %d", exitCode)
			}
			return 0, 0, "", errors.New(msg)
		}
		avail, tot, parseErr := parseHYPercent(body)
		if parseErr != nil {
			return 0, 0, "", parseErr
		}
		return avail, tot, gpuVendorHygon, nil
	default:
		return 0, 0, "", errors.New("unsupported GPU probe marker")
	}
}

func parseNvidiaCSV(body string) (available, total int, err error) {
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 2 {
			continue
		}
		usedStr := strings.TrimSpace(parts[0])
		totalStr := strings.TrimSpace(parts[1])
		used, err1 := strconv.ParseFloat(usedStr, 64)
		tot, err2 := strconv.ParseFloat(totalStr, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		total++
		if isCardVRAMFree(used, tot) {
			available++
		}
	}
	if total == 0 {
		return 0, 0, errors.New("no GPU memory rows parsed from nvidia-smi")
	}
	return available, total, nil
}

func parseHYCSV(body string) (available, total int, err error) {
	r := csv.NewReader(strings.NewReader(body))
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil || len(records) < 2 {
		return 0, 0, errors.New("invalid SMI CSV output")
	}
	totalCol, usedCol := -1, -1
	totalUnit, usedUnit := "MiB", "MiB"
	headerRow := -1
	for rowIdx, rec := range records {
		tCol, uCol := -1, -1
		tUnit, uUnit := "MiB", "MiB"
		for i, col := range rec {
			lower := strings.ToLower(strings.TrimSpace(col))
			if strings.Contains(lower, "vram") && strings.Contains(lower, "used") {
				uCol = i
				uUnit = extractParenUnit(col)
			} else if strings.Contains(lower, "vram") && strings.Contains(lower, "total") {
				tCol = i
				tUnit = extractParenUnit(col)
			}
		}
		if tCol >= 0 && uCol >= 0 {
			headerRow = rowIdx
			totalCol, usedCol = tCol, uCol
			totalUnit, usedUnit = tUnit, uUnit
			break
		}
	}
	if headerRow < 0 {
		return 0, 0, errors.New("missing VRAM columns in SMI CSV header")
	}
	for _, rec := range records[headerRow+1:] {
		if totalCol >= len(rec) || usedCol >= len(rec) {
			continue
		}
		totVal, err1 := strconv.ParseFloat(strings.TrimSpace(rec[totalCol]), 64)
		usedVal, err2 := strconv.ParseFloat(strings.TrimSpace(rec[usedCol]), 64)
		if err1 != nil || err2 != nil {
			continue
		}
		total++
		if isCardVRAMFree(scaleToMiB(usedVal, usedUnit), scaleToMiB(totVal, totalUnit)) {
			available++
		}
	}
	if total == 0 {
		return 0, 0, errors.New("no card rows parsed from SMI CSV")
	}
	return available, total, nil
}

func extractParenUnit(header string) string {
	start := strings.LastIndex(header, "(")
	end := strings.LastIndex(header, ")")
	if start >= 0 && end > start+1 {
		return strings.TrimSpace(header[start+1 : end])
	}
	return "MiB"
}

func parseHYText(body string) (available, total int, err error) {
	type cardMem struct {
		hasTotal bool
		hasUsed  bool
		totalMiB float64
		usedMiB  float64
	}
	cards := map[string]*cardMem{}
	for _, rawLine := range strings.Split(body, "\n") {
		m := hyTxtMemLine.FindStringSubmatch(rawLine)
		if m == nil {
			continue
		}
		id := m[1]
		isUsed := strings.TrimSpace(m[2]) != ""
		unit := m[3]
		val, parseErr := strconv.ParseFloat(m[4], 64)
		if parseErr != nil {
			continue
		}
		c := cards[id]
		if c == nil {
			c = &cardMem{}
			cards[id] = c
		}
		mib := scaleToMiB(val, unit)
		if isUsed {
			c.hasUsed = true
			c.usedMiB = mib
		} else {
			c.hasTotal = true
			c.totalMiB = mib
		}
	}
	for _, c := range cards {
		if !c.hasTotal || !c.hasUsed {
			continue
		}
		total++
		if isCardVRAMFree(c.usedMiB, c.totalMiB) {
			available++
		}
	}
	if total == 0 {
		return 0, 0, errors.New("no card rows parsed from SMI text output")
	}
	return available, total, nil
}

func parseHYPercent(body string) (available, total int, err error) {
	seen := map[string]bool{}
	for _, rawLine := range strings.Split(body, "\n") {
		m := hyPctLine.FindStringSubmatch(rawLine)
		if m == nil {
			continue
		}
		id := m[1]
		if seen[id] {
			continue
		}
		pct, parseErr := strconv.ParseFloat(m[2], 64)
		if parseErr != nil {
			continue
		}
		seen[id] = true
		total++
		if pct >= 0 && pct < gpuVRAMFreePercent {
			available++
		}
	}
	if total == 0 {
		return 0, 0, errors.New("no card rows parsed from SMI percent output")
	}
	return available, total, nil
}

type physicalHostKey struct {
	via     string
	bastion string
	target  string
	port    uint16
}

func physicalHostKeyFor(cfg *config, alias string, n node) (physicalHostKey, bool) {
	if n.Via == "direct" {
		return physicalHostKey{}, false
	}
	bName, err := cfg.routeBastion(n)
	if err != nil {
		return physicalHostKey{}, false
	}
	target := n.Node
	if n.Via == "bastion" {
		target = n.Address
	}
	if target == "" {
		target = alias
	}
	port := n.Port
	if port == 0 && n.Via != "hop" {
		port = 22
	}
	return physicalHostKey{
		via:     n.Via,
		bastion: bName,
		target:  target,
		port:    port,
	}, true
}

// containerHostMap maps each allowed container alias to an allowed non-container
// host alias on the same physical machine (same route, bastion, target, and SSH port), when one exists.
func containerHostMap(cfg *config) map[string]string {
	hosts := map[physicalHostKey]string{}
	aliases := slices.Sorted(maps.Keys(cfg.Nodes))
	for _, alias := range aliases {
		if !cfg.allowed(alias) {
			continue
		}
		n := cfg.Nodes[alias]
		if n.Container != "" {
			continue
		}
		key, ok := physicalHostKeyFor(cfg, alias, n)
		if !ok {
			continue
		}
		prev, exists := hosts[key]
		if !exists || (prev != key.target && alias == key.target) {
			hosts[key] = alias
		}
	}

	result := map[string]string{}
	for _, alias := range aliases {
		if !cfg.allowed(alias) {
			continue
		}
		n := cfg.Nodes[alias]
		if n.Container == "" {
			continue
		}
		key, ok := physicalHostKeyFor(cfg, alias, n)
		if !ok {
			continue
		}
		if hostAlias, ok := hosts[key]; ok {
			result[alias] = hostAlias
		}
	}
	return result
}

func (p *Pool) GPUPollInterval() float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg.Daemon.GPUPollInterval
}

func (p *Pool) SetGPUPollInterval(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	p.mu.Lock()
	p.cfg.Daemon.GPUPollInterval = seconds
	p.mu.Unlock()
	p.notifyGPUPollInterval()
}

func (p *Pool) notifyGPUPollInterval() {
	if p.gpuIntervalWake == nil {
		return
	}
	select {
	case p.gpuIntervalWake <- struct{}{}:
	default:
	}
}

func (p *Pool) bastionLive(name string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	slot := p.bastions[name]
	return slot != nil && linkLive(slot.link)
}

func (p *Pool) hasCachedPassword(authKey string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.passwords[authKey] != ""
}

func (p *Pool) snapshotWithRevisions() (*config, map[string]uint64, uint64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return copyConfig(p.cfg), maps.Clone(p.revisions), p.epoch
}

func (p *Pool) setGPUStatus(alias string, snapRev, snapEpoch uint64, status GPUStatus, childRevs map[string]uint64, probeElapsed time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != snapEpoch {
		return false
	}
	aliasValid := false
	if _, ok := p.cfg.Nodes[alias]; ok && p.revisions[alias] == snapRev {
		aliasValid = true
		p.gpuStatus[alias] = status
		if status.Known {
			p.probes[alias] = probeSuccess{at: status.UpdatedAt, elapsed: probeElapsed}
			delete(p.errors, alias)
		}
	}
	if aliasValid {
		for child, childRev := range childRevs {
			if _, ok := p.cfg.Nodes[child]; ok && p.revisions[child] == childRev {
				inherited := status
				inherited.FromHost = alias
				p.gpuStatus[child] = inherited
			}
		}
	}
	return aliasValid
}

func (p *Pool) clearGPUStatus(alias string, snapRev, snapEpoch uint64, childRevs map[string]uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != snapEpoch {
		return
	}
	if p.revisions[alias] == snapRev {
		delete(p.gpuStatus, alias)
	}
	for child, childRev := range childRevs {
		if p.revisions[child] == childRev {
			delete(p.gpuStatus, child)
		}
	}
}

// PollGPU probes all eligible allowed nodes for VRAM-based card availability.
// It never triggers interactive TOTP/password prompts: offline bastions and
// password-less password nodes are skipped, while direct key nodes auto-connect.
// Container aliases reuse their corresponding host's card status when configured;
// containers without a matching configured host are probed inside the container.
func (p *Pool) PollGPU(ctx context.Context) (GPUPollSummary, error) {
	var summary GPUPollSummary
	if !p.gpuPolling.CompareAndSwap(false, true) {
		return summary, errors.New("卡状态正在刷新中，请稍候")
	}
	defer p.gpuPolling.Store(false)

	cfg, snapRevs, snapEpoch := p.snapshotWithRevisions()
	ctrToHost := containerHostMap(cfg)
	hostChildren := map[string][]string{}
	for ctr, host := range ctrToHost {
		hostChildren[host] = append(hostChildren[host], ctr)
	}
	for host := range hostChildren {
		slices.Sort(hostChildren[host])
	}
	childRevsFor := func(host string) map[string]uint64 {
		children := hostChildren[host]
		if len(children) == 0 {
			return nil
		}
		revs := make(map[string]uint64, len(children))
		for _, child := range children {
			revs[child] = snapRevs[child]
		}
		return revs
	}

	var targets []string
	var mu sync.Mutex
	bastionSems := map[string]chan struct{}{}
	directSem := make(chan struct{}, gpuDirectConcurrency)

	for _, alias := range slices.Sorted(maps.Keys(cfg.Nodes)) {
		if !cfg.allowed(alias) {
			continue
		}
		if _, inherited := ctrToHost[alias]; inherited {
			continue
		}
		n := cfg.Nodes[alias]
		if n.Via != "direct" {
			bName, err := cfg.routeBastion(n)
			if err != nil || !p.bastionLive(bName) {
				p.clearGPUStatus(alias, snapRevs[alias], snapEpoch, childRevsFor(alias))
				summary.Skipped++
				continue
			}
			if n.Via == "bastion" && n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(alias)) {
				p.clearGPUStatus(alias, snapRevs[alias], snapEpoch, childRevsFor(alias))
				summary.Skipped++
				continue
			}
			if _, ok := bastionSems[bName]; !ok {
				bastionSems[bName] = make(chan struct{}, gpuBastionConcurrency)
			}
		} else {
			if n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(alias)) {
				p.clearGPUStatus(alias, snapRevs[alias], snapEpoch, childRevsFor(alias))
				summary.Skipped++
				continue
			}
		}
		targets = append(targets, alias)
	}

	var wg sync.WaitGroup
	for _, alias := range targets {
		n := cfg.Nodes[alias]
		sem := directSem
		if n.Via != "direct" {
			bName, _ := cfg.routeBastion(n)
			sem = bastionSems[bName]
		}
		aliasRev := snapRevs[alias]
		childRevs := childRevsFor(alias)
		wg.Add(1)
		go func(alias string, aliasRev uint64, childRevs map[string]uint64, sem chan struct{}) {
			defer wg.Done()
			if err := take(ctx, sem); err != nil {
				return
			}
			defer func() { <-sem }()

			probeCtx, cancel := context.WithTimeout(withNoPrompt(ctx), gpuProbeTimeout)
			defer cancel()
			started := time.Now()
			res, err := p.Run(probeCtx, alias, gpuProbeScript, "", gpuProbeTimeout, false)
			now := time.Now()
			elapsed := now.Sub(started)
			if err != nil {
				if p.setGPUStatus(alias, aliasRev, snapEpoch, GPUStatus{Known: false, UpdatedAt: now, Error: err.Error()}, childRevs, 0) {
					mu.Lock()
					summary.Failed++
					mu.Unlock()
				}
				return
			}
			avail, tot, vendor, parseErr := parseGPUOutput(res.Stdout, res.Code, res.Stderr)
			if parseErr != nil {
				if p.setGPUStatus(alias, aliasRev, snapEpoch, GPUStatus{Known: false, UpdatedAt: now, Error: parseErr.Error()}, childRevs, 0) {
					mu.Lock()
					summary.Failed++
					mu.Unlock()
				}
				return
			}
			if !p.setGPUStatus(alias, aliasRev, snapEpoch, GPUStatus{
				Known:     true,
				Vendor:    vendor,
				Available: avail,
				Total:     tot,
				UpdatedAt: now,
			}, childRevs, elapsed) {
				return
			}
			mu.Lock()
			if tot > 0 {
				summary.WithCards++
				summary.TotalAvail += avail
				summary.TotalCards += tot
				switch vendor {
				case gpuVendorHygon:
					summary.HygonNodes++
					summary.HygonAvail += avail
					summary.HygonTotal += tot
				case gpuVendorNV:
					summary.NVNodes++
					summary.NVAvail += avail
					summary.NVTotal += tot
				}
			} else {
				summary.NoCards++
			}
			mu.Unlock()
		}(alias, aliasRev, childRevs, sem)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return summary, ctx.Err()
	}
	return summary, nil
}

// MaintainGPU runs periodic background GPU status polling. Interval updates
// via SetGPUPollInterval or config reload take effect immediately.
func (p *Pool) MaintainGPU(ctx context.Context, afterWarmUp <-chan struct{}) {
	if afterWarmUp != nil {
		select {
		case <-ctx.Done():
			return
		case <-afterWarmUp:
		}
	}
	if p.GPUPollInterval() > 0 {
		_, _ = p.PollGPU(ctx)
	}
	wasDisabled := p.GPUPollInterval() <= 0
	for {
		intervalSec := p.GPUPollInterval()
		if intervalSec <= 0 {
			wasDisabled = true
			select {
			case <-ctx.Done():
				return
			case <-p.gpuIntervalWake:
				continue
			}
		}
		if wasDisabled {
			wasDisabled = false
			_, _ = p.PollGPU(ctx)
		}
		d := time.Duration(intervalSec * float64(time.Second))
		if d < time.Second {
			d = time.Second
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			_, _ = p.PollGPU(ctx)
		case <-p.gpuIntervalWake:
			timer.Stop()
		}
	}
}
