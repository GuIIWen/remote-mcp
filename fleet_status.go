package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	fleetDefaultStaleAfter = 600 * time.Second
	fleetRefreshWorkers    = 4
	fleetLeaseSyncTimeout  = 5 * time.Second
	fleetVRAMAdvisory      = "vram_low_heuristic (MiB: <1024 MiB and <5% VRAM; percent_only fallback: <5% only) is observational only. Use candidate_gpu_ids only when state=known, process_probe_complete=true, and lease_state=none (after refresh=true); job_start performs final lease and live occupancy verification before launch."
)

type fleetStatusArgs struct {
	Hosts            []string `json:"hosts,omitempty" jsonschema:"optional host aliases or physical host names to filter"`
	Refresh          bool     `json:"refresh,omitempty" jsonschema:"when true, actively probe GPU status via SSH (without interactive auth prompts) before returning"`
	IncludeProcesses bool     `json:"include_processes,omitempty" jsonschema:"when true, include per-process GPU occupancy details on each physical host"`
}

type fleetStatusResponse struct {
	GeneratedAt   string            `json:"generated_at"`
	StaleAfterSec int               `json:"stale_after_seconds"`
	Advisory      string            `json:"advisory"`
	PhysicalHosts []fleetHostStatus `json:"physical_hosts"`
	Warnings      []string          `json:"warnings,omitempty"`
}

type fleetHostStatus struct {
	PhysicalHost         string              `json:"physical_host"`
	Aliases              []string            `json:"aliases"`
	Route                string              `json:"route"`
	Bastion              string              `json:"bastion,omitempty"`
	State                string              `json:"state"` // "known" | "stale" | "error" | "never_polled"
	ObservedAt           string              `json:"observed_at,omitempty"`
	AgeSeconds           *int                `json:"age_seconds,omitempty"`
	LeaseObservedAt      string              `json:"lease_observed_at,omitempty"`
	Vendor               string              `json:"vendor,omitempty"`
	Available            int                 `json:"available"`
	LowVRAMCount         int                 `json:"low_vram_count"`
	Total                int                 `json:"total"`
	ProcessProbeComplete bool                `json:"process_probe_complete"`
	JobStartSupported    bool                `json:"job_start_supported"`
	CandidateGPUIDs      []int               `json:"candidate_gpu_ids,omitempty"`
	BlockedGPUIDs        []int               `json:"blocked_gpu_ids,omitempty"`
	UnknownGPUIDs        []int               `json:"unknown_gpu_ids,omitempty"`
	AuthRequired         bool                `json:"auth_required,omitempty"`
	AuthMode             string              `json:"auth_mode,omitempty"`
	NextAction           string              `json:"next_action,omitempty"`
	Error                string              `json:"error,omitempty"`
	Cards                []fleetCardStatus   `json:"cards,omitempty"`
	Processes            *[]fleetProcessInfo `json:"processes,omitempty"`
}

type fleetCardStatus struct {
	GPUIndex         int    `json:"gpu_index"`
	Vendor           string `json:"vendor,omitempty"`
	MemoryUsedMiB    int    `json:"memory_used_mib"`
	MemoryTotalMiB   int    `json:"memory_total_mib"`
	MemoryUsedPct    *int   `json:"memory_used_pct,omitempty"`
	VRAMMeasurement  string `json:"vram_measurement,omitempty"` // "mib" | "percent_only"
	VRAMLowHeuristic bool   `json:"vram_low_heuristic"`
	Candidate        bool   `json:"candidate"`
	ProcessOwner     string `json:"process_owner,omitempty"`
	Container        string `json:"container,omitempty"`
	ManagedJobID     string `json:"managed_job_id,omitempty"`
	LeaseState       string `json:"lease_state"` // "none" | "unchecked" | "stale" | "active" | "cleanup_pending" | "unknown"
}

type fleetProcessInfo struct {
	PID         int    `json:"pid"`
	Cards       []int  `json:"cards,omitempty"`
	UsedMiB     int    `json:"used_mib"`
	User        string `json:"user,omitempty"`
	OSUser      string `json:"os_user,omitempty"`
	Container   string `json:"container,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
	Command     string `json:"command,omitempty"`
}

type cardLeaseInfo struct {
	JobID      string
	Owner      string
	LeaseState string // "active" | "cleanup_pending"
}

type fleetLeaseProvider interface {
	cardLeasesForHost(physicalKey string) map[int]cardLeaseInfo
	syncHostLeases(ctx context.Context, hostAlias string) error
	leaseSyncedAt(physicalKey string) (time.Time, bool)
	leaseSyncFailed(physicalKey string) (string, bool)
}

type evaluatedCard struct {
	GPUIndex         int
	UsedMiB          int
	TotalMiB         int
	UsedPct          int
	VRAMMeasurement  string
	VRAMLowHeuristic bool
	HasProcess       bool
	ProcessOwner     string
	Container        string
	ManagedJobID     string
	LeaseOwner       string
	LeaseState       string // "none" | "unchecked" | "stale" | "active" | "cleanup_pending" | "unknown"
	State            string // "candidate" | "blocked" | "unknown"
	BlockReason      string // "lease_cleanup_pending" | "lease_active" | "process" | "high_vram" | ""
	UnknownReason    string // "process_probe_incomplete" | "stale_gpu" | "unmapped_process" | "lease_unknown" | "lease_stale" | "lease_unchecked" | ""
}

type evaluatedHostGPU struct {
	FreshnessState       string // "known" | "stale" | "error" | "never_polled"
	ObservedAt           string
	AgeSeconds           *int
	Error                string
	ProcessProbeComplete bool
	HasUnmappedProcess   bool
	LeaseObservedAt      string
	LeaseStateSummary    string // "none" | "unchecked" | "stale" | "active" | "cleanup_pending" | "unknown"
	Cards                []evaluatedCard
	CandidateGPUIDs      []int
	BlockedGPUIDs        []int
	UnknownGPUIDs        []int
}

// evaluateHostGPU is the single source of truth shared by MCP fleet_status and the desktop UI
// for classifying every GPU card into candidate, blocked, or unknown.
func evaluateHostGPU(
	st GPUStatus,
	now time.Time,
	staleAfter time.Duration,
	leaseMap map[int]cardLeaseInfo,
	leaseSyncedAt time.Time,
	hasLeaseSync bool,
	leaseSyncFailed bool,
) evaluatedHostGPU {
	freshnessState, observedAt, ageSec, errText := classifyGPUFreshness(st, now, staleAfter)
	processProbeComplete := st.Known && !st.ProcessProbeIncomplete

	baseLeaseState := "unchecked"
	leaseObservedAt := ""
	switch {
	case leaseSyncFailed:
		baseLeaseState = "unknown"
	case hasLeaseSync && !leaseSyncedAt.IsZero():
		leaseObservedAt = leaseSyncedAt.UTC().Format(time.RFC3339)
		if now.Sub(leaseSyncedAt) > staleAfter {
			baseLeaseState = "stale"
		} else {
			baseLeaseState = "none"
		}
	}

	cardHasProc := map[int]bool{}
	cardOwners := map[int][]string{}
	cardContainers := map[int][]string{}
	hasUnmappedProc := false
	for _, proc := range st.Processes {
		if len(proc.Cards) == 0 {
			hasUnmappedProc = true
			continue
		}
		owner := strings.TrimSpace(proc.User)
		if owner == "" {
			owner = strings.TrimSpace(proc.OSUser)
		}
		ctr := strings.TrimSpace(proc.Container)
		if ctr == "" {
			ctr = strings.TrimSpace(proc.ContainerID)
		}
		for _, cardIdx := range proc.Cards {
			cardHasProc[cardIdx] = true
			cardOwners[cardIdx] = appendUniqueSorted(cardOwners[cardIdx], owner)
			cardContainers[cardIdx] = appendUniqueSorted(cardContainers[cardIdx], ctr)
		}
	}

	out := evaluatedHostGPU{
		FreshnessState:       freshnessState,
		ObservedAt:           observedAt,
		AgeSeconds:           ageSec,
		Error:                errText,
		ProcessProbeComplete: processProbeComplete,
		HasUnmappedProcess:   hasUnmappedProc,
		LeaseObservedAt:      leaseObservedAt,
		LeaseStateSummary:    baseLeaseState,
	}

	hasCleanupPending := false
	hasActiveLease := false
	if st.Known && len(st.Cards) > 0 {
		out.Cards = make([]evaluatedCard, 0, len(st.Cards))
		for _, c := range st.Cards {
			vramMeasurement := "mib"
			if c.UsedMiB < 0 && c.UsedPct >= 0 {
				vramMeasurement = "percent_only"
			}
			leaseState := baseLeaseState
			managedJobID := ""
			leaseOwner := ""
			if info, ok := leaseMap[c.Index]; ok && info.LeaseState != "" {
				leaseState = info.LeaseState
				managedJobID = info.JobID
				leaseOwner = info.Owner
			}
			if leaseState == "cleanup_pending" {
				hasCleanupPending = true
			} else if leaseState == "active" {
				hasActiveLease = true
			}

			ownerStr := strings.Join(cardOwners[c.Index], ", ")
			ctrStr := strings.Join(cardContainers[c.Index], ", ")
			hasProc := cardHasProc[c.Index]
			if hasProc && ownerStr == "" && ctrStr == "" {
				ownerStr = "unknown_pid"
			}

			hasActiveOccupancy := hasProc || ownerStr != "" || ctrStr != "" || !c.Free
			hasBlockingLease := leaseState == "active" || leaseState == "cleanup_pending"
			isCandidate := freshnessState == "known" && processProbeComplete && !hasUnmappedProc && leaseState == "none" && !hasActiveOccupancy

			cardState := "unknown"
			blockReason := ""
			unknownReason := ""
			switch {
			case hasBlockingLease || hasActiveOccupancy:
				cardState = "blocked"
				switch {
				case leaseState == "cleanup_pending":
					blockReason = "lease_cleanup_pending"
				case leaseState == "active":
					blockReason = "lease_active"
				case hasProc || ownerStr != "" || ctrStr != "":
					blockReason = "process"
				default:
					blockReason = "high_vram"
				}
				out.BlockedGPUIDs = append(out.BlockedGPUIDs, c.Index)
			case isCandidate:
				cardState = "candidate"
				out.CandidateGPUIDs = append(out.CandidateGPUIDs, c.Index)
			default:
				cardState = "unknown"
				switch {
				case !processProbeComplete:
					unknownReason = "process_probe_incomplete"
				case freshnessState != "known":
					unknownReason = "stale_gpu"
				case hasUnmappedProc:
					unknownReason = "unmapped_process"
				case leaseState == "unknown":
					unknownReason = "lease_unknown"
				case leaseState == "stale":
					unknownReason = "lease_stale"
				default:
					unknownReason = "lease_unchecked"
				}
				out.UnknownGPUIDs = append(out.UnknownGPUIDs, c.Index)
			}

			out.Cards = append(out.Cards, evaluatedCard{
				GPUIndex:         c.Index,
				UsedMiB:          c.UsedMiB,
				TotalMiB:         c.TotalMiB,
				UsedPct:          c.UsedPct,
				VRAMMeasurement:  vramMeasurement,
				VRAMLowHeuristic: c.Free,
				HasProcess:       hasProc,
				ProcessOwner:     ownerStr,
				Container:        ctrStr,
				ManagedJobID:     managedJobID,
				LeaseOwner:       leaseOwner,
				LeaseState:       leaseState,
				State:            cardState,
				BlockReason:      blockReason,
				UnknownReason:    unknownReason,
			})
		}
	}

	switch {
	case hasCleanupPending:
		out.LeaseStateSummary = "cleanup_pending"
	case baseLeaseState == "unknown" || baseLeaseState == "stale" || baseLeaseState == "unchecked":
		out.LeaseStateSummary = baseLeaseState
	case hasActiveLease:
		out.LeaseStateSummary = "active"
	default:
		out.LeaseStateSummary = "none"
	}
	return out
}

// fleetPhysicalKey uniquely identifies a physical host within a route family.
// It covers all three routes:
//   - direct:  (direct, "", normalized(address|alias), port||22)
//   - bastion: (bastion, bastionName, normalized(address|alias), port||22)
//   - hop:     (hop, bastionName, normalized(node|alias), port)
type fleetPhysicalKey struct {
	via     string
	bastion string
	target  string
	port    uint16
}

func (k fleetPhysicalKey) stringKey() string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", k.via, k.bastion, k.target, k.port)
}

type physicalHostGroup struct {
	Key          fleetPhysicalKey
	PhysicalHost string
	Aliases      []string
	Route        string
	Bastion      string
	RawTarget    string
	HasHostAlias bool
}

func normalizeFleetTarget(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return strings.ToLower(s)
}

func fleetPhysicalKeyFor(cfg *config, alias string, n node) (fleetPhysicalKey, string) {
	switch n.Via {
	case "direct":
		rawTarget := strings.TrimSpace(n.Address)
		if rawTarget == "" {
			rawTarget = alias
		}
		port := n.Port
		if port == 0 {
			port = 22
		}
		return fleetPhysicalKey{
			via:    "direct",
			target: normalizeFleetTarget(rawTarget),
			port:   port,
		}, rawTarget
	case "bastion":
		bName, err := cfg.routeBastion(n)
		if err != nil {
			bName = n.Bastion
		}
		rawTarget := strings.TrimSpace(n.Address)
		if rawTarget == "" {
			rawTarget = alias
		}
		port := n.Port
		if port == 0 {
			port = 22
		}
		return fleetPhysicalKey{
			via:     "bastion",
			bastion: bName,
			target:  normalizeFleetTarget(rawTarget),
			port:    port,
		}, rawTarget
	case "hop":
		bName, err := cfg.routeBastion(n)
		if err != nil {
			bName = n.Bastion
		}
		rawTarget := strings.TrimSpace(n.Node)
		if rawTarget == "" {
			rawTarget = alias
		}
		return fleetPhysicalKey{
			via:     "hop",
			bastion: bName,
			target:  normalizeFleetTarget(rawTarget),
			port:    n.Port,
		}, rawTarget
	default:
		return fleetPhysicalKey{
			via:    n.Via,
			target: normalizeFleetTarget(alias),
			port:   n.Port,
		}, alias
	}
}

func normalizePhysicalHosts(cfg *config) []physicalHostGroup {
	if cfg == nil || len(cfg.Nodes) == 0 {
		return nil
	}
	type acc struct {
		key             fleetPhysicalKey
		rawTarget       string
		aliases         []string
		nonCtrAliases   []string
		exactTargetHost string
		foldTargetHost  string
	}
	byKey := map[fleetPhysicalKey]*acc{}
	for _, alias := range slices.Sorted(maps.Keys(cfg.Nodes)) {
		if !cfg.allowed(alias) {
			continue
		}
		n := cfg.Nodes[alias]
		key, rawTarget := fleetPhysicalKeyFor(cfg, alias, n)
		g := byKey[key]
		if g == nil {
			g = &acc{key: key, rawTarget: rawTarget}
			byKey[key] = g
		}
		g.aliases = append(g.aliases, alias)
		if n.Container == "" {
			g.nonCtrAliases = append(g.nonCtrAliases, alias)
			if alias == rawTarget && g.exactTargetHost == "" {
				g.exactTargetHost = alias
			} else if strings.EqualFold(alias, rawTarget) && g.foldTargetHost == "" {
				g.foldTargetHost = alias
			}
		}
	}

	groups := make([]physicalHostGroup, 0, len(byKey))
	for _, g := range byKey {
		slices.Sort(g.aliases)
		slices.Sort(g.nonCtrAliases)
		canonical := g.aliases[0]
		hasHost := len(g.nonCtrAliases) > 0
		switch {
		case g.exactTargetHost != "":
			canonical = g.exactTargetHost
		case g.foldTargetHost != "":
			canonical = g.foldTargetHost
		case len(g.nonCtrAliases) > 0:
			canonical = g.nonCtrAliases[0]
		}
		groups = append(groups, physicalHostGroup{
			Key:          g.key,
			PhysicalHost: canonical,
			Aliases:      g.aliases,
			Route:        g.key.via,
			Bastion:      g.key.bastion,
			RawTarget:    g.rawTarget,
			HasHostAlias: hasHost,
		})
	}
	slices.SortFunc(groups, func(a, b physicalHostGroup) int {
		if c := strings.Compare(a.PhysicalHost, b.PhysicalHost); c != 0 {
			return c
		}
		return strings.Compare(a.Key.stringKey(), b.Key.stringKey())
	})
	return groups
}

func resolvePhysicalHostGroup(cfg *config, alias string) (physicalHostGroup, bool) {
	for _, g := range normalizePhysicalHosts(cfg) {
		if g.PhysicalHost == alias || slices.Contains(g.Aliases, alias) {
			return g, true
		}
	}
	return physicalHostGroup{}, false
}

func fleetStaleThreshold(pollIntervalSec float64) time.Duration {
	d := fleetDefaultStaleAfter
	if pollIntervalSec > 0 {
		if twoX := time.Duration(pollIntervalSec * 2.0 * float64(time.Second)); twoX > d {
			d = twoX
		}
	}
	return d
}

func (p *Pool) gpuStatusSnapshot() (*config, map[string]GPUStatus) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return copyConfig(p.cfg), maps.Clone(p.gpuStatus)
}

func selectGroupGPUStatus(cfg *config, group physicalHostGroup, gpuMap map[string]GPUStatus) GPUStatus {
	type candidate struct {
		alias        string
		st           GPUStatus
		isCanonical  bool
		nonContainer bool
	}
	var bestKnown, bestErr *candidate
	better := func(cur, inc *candidate) bool {
		if cur == nil {
			return true
		}
		if !inc.st.UpdatedAt.Equal(cur.st.UpdatedAt) {
			return inc.st.UpdatedAt.After(cur.st.UpdatedAt)
		}
		if inc.isCanonical != cur.isCanonical {
			return inc.isCanonical
		}
		if inc.nonContainer != cur.nonContainer {
			return inc.nonContainer
		}
		return inc.alias < cur.alias
	}

	for _, alias := range group.Aliases {
		st, ok := gpuMap[alias]
		if !ok {
			continue
		}
		n := cfg.Nodes[alias]
		cand := &candidate{
			alias:        alias,
			st:           st,
			isCanonical:  alias == group.PhysicalHost,
			nonContainer: n.Container == "",
		}
		if st.Known {
			if better(bestKnown, cand) {
				bestKnown = cand
			}
		} else if st.Error != "" || !st.UpdatedAt.IsZero() {
			if better(bestErr, cand) {
				bestErr = cand
			}
		}
	}

	switch {
	case bestKnown != nil && bestErr != nil:
		if bestErr.st.UpdatedAt.After(bestKnown.st.UpdatedAt) && (bestErr.isCanonical || bestErr.nonContainer) {
			return bestErr.st
		}
		return bestKnown.st
	case bestKnown != nil:
		return bestKnown.st
	case bestErr != nil:
		return bestErr.st
	default:
		return GPUStatus{}
	}
}

func classifyGPUFreshness(st GPUStatus, now time.Time, staleAfter time.Duration) (state, observedAt string, ageSeconds *int, errText string) {
	if st.UpdatedAt.IsZero() && st.Error == "" {
		return "never_polled", "", nil, ""
	}
	if !st.UpdatedAt.IsZero() {
		observedAt = st.UpdatedAt.UTC().Format(time.RFC3339)
		age := now.Sub(st.UpdatedAt)
		if age < 0 {
			age = 0
		}
		sec := int(age.Seconds())
		ageSeconds = &sec
	}
	if !st.Known {
		errText = st.Error
		if errText == "" {
			errText = "GPU probe failed"
		}
		return "error", observedAt, ageSeconds, errText
	}
	if !st.UpdatedAt.IsZero() && now.Sub(st.UpdatedAt) > staleAfter {
		return "stale", observedAt, ageSeconds, ""
	}
	return "known", observedAt, ageSeconds, ""
}

func appendUniqueSorted(dst []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" || slices.Contains(dst, val) {
		return dst
	}
	dst = append(dst, val)
	slices.Sort(dst)
	return dst
}

func (s *toolService) fleetStatus(ctx context.Context, args fleetStatusArgs) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cfg := s.pool.Snapshot()
	allGroups := normalizePhysicalHosts(cfg)

	var warnings []string
	selected := allGroups

	var requested []string
	for _, raw := range args.Hosts {
		if h := strings.TrimSpace(raw); h != "" {
			requested = append(requested, h)
		}
	}

	if len(requested) > 0 {
		aliasToIdx := make(map[string]int, len(allGroups)*2)
		for idx, g := range allGroups {
			aliasToIdx[g.PhysicalHost] = idx
			for _, a := range g.Aliases {
				aliasToIdx[a] = idx
			}
		}
		matchedIdx := map[int]bool{}
		selected = nil
		for _, req := range requested {
			idx, ok := aliasToIdx[req]
			if !ok {
				if _, configured := cfg.Nodes[req]; configured && !cfg.allowed(req) {
					warnings = append(warnings, fmt.Sprintf("host %q is not in [hosts].allowed and was omitted", req))
				} else {
					warnings = append(warnings, fmt.Sprintf("unknown host alias %q", req))
				}
				continue
			}
			if !matchedIdx[idx] {
				matchedIdx[idx] = true
				selected = append(selected, allGroups[idx])
			}
		}
		if len(selected) == 0 {
			return "", fmt.Errorf("%w: none of the requested hosts (%s) are valid and allowed", ErrAccessDenied, strings.Join(requested, ", "))
		}
	}

	syncFailedHosts := map[string]bool{}
	if args.Refresh {
		if len(requested) == 0 {
			if _, err := s.pool.PollGPU(ctx); err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				warnings = append(warnings, fmt.Sprintf("refresh did not complete (%v); returning cached snapshot", err))
			}
		} else {
			sem := make(chan struct{}, fleetRefreshWorkers)
			var wg sync.WaitGroup
			var warnMu sync.Mutex
			for _, g := range selected {
				target := g.PhysicalHost
				wg.Add(1)
				go func(target string) {
					defer wg.Done()
					if err := take(ctx, sem); err != nil {
						return
					}
					defer func() { <-sem }()
					if _, _, err := s.pool.PollNodeGPU(ctx, target); err != nil && ctx.Err() == nil {
						warnMu.Lock()
						warnings = append(warnings, fmt.Sprintf("refresh %s: %v", target, err))
						warnMu.Unlock()
					}
				}(target)
			}
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}

		// Opportunistically sync active remote job leases on refreshed physical hosts;
		// fail closed to lease_state="unknown" + warning when sync fails or truncates (Item 14).
		if s.leases != nil {
			sem := make(chan struct{}, fleetRefreshWorkers)
			var wg sync.WaitGroup
			var warnMu sync.Mutex
			for _, g := range selected {
				if !g.HasHostAlias {
					continue
				}
				target := g.PhysicalHost
				physKey := g.Key.stringKey()
				wg.Add(1)
				go func(target, physKey string) {
					defer wg.Done()
					if err := take(ctx, sem); err != nil {
						return
					}
					defer func() { <-sem }()
					syncCtx, cancel := context.WithTimeout(withNoPrompt(ctx), fleetLeaseSyncTimeout)
					defer cancel()
					if err := s.leases.syncHostLeases(syncCtx, target); err != nil && ctx.Err() == nil {
						warnMu.Lock()
						syncFailedHosts[physKey] = true
						warnings = append(warnings, fmt.Sprintf("lease sync %s: %v", target, err))
						warnMu.Unlock()
					}
				}(target, physKey)
			}
			wg.Wait()
		}
	}

	// Re-snapshot after optional refresh.
	snapCfg, gpuMap := s.pool.gpuStatusSnapshot()
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	staleAfter := fleetStaleThreshold(snapCfg.Daemon.GPUPollInterval)

	// Re-resolve selected groups against fresh snapshot if needed.
	freshGroups := normalizePhysicalHosts(snapCfg)
	freshByKey := make(map[fleetPhysicalKey]physicalHostGroup, len(freshGroups))
	for _, g := range freshGroups {
		freshByKey[g.Key] = g
	}

	hostStatuses := make([]fleetHostStatus, 0, len(selected))
	for _, orig := range selected {
		g := orig
		if updated, ok := freshByKey[orig.Key]; ok {
			g = updated
		}
		st := selectGroupGPUStatus(snapCfg, g, gpuMap)

		var leaseMap map[int]cardLeaseInfo
		var leaseSyncedAt time.Time
		var hasLeaseSync bool
		var leaseFailed bool
		var leaseFailMsg string
		physKey := g.Key.stringKey()
		if s.leases != nil {
			leaseMap = s.leases.cardLeasesForHost(physKey)
			leaseSyncedAt, hasLeaseSync = s.leases.leaseSyncedAt(physKey)
			leaseFailMsg, leaseFailed = s.leases.leaseSyncFailed(physKey)
		}
		if syncFailedHosts[physKey] {
			leaseFailed = true
		}

		eval := evaluateHostGPU(st, now, staleAfter, leaseMap, leaseSyncedAt, hasLeaseSync, leaseFailed)

		// Determine if job_start is supported on this physical host group (allowed full-access non-container alias).
		jobStartSupported := false
		if g.HasHostAlias {
			if n, ok := snapCfg.Nodes[g.PhysicalHost]; ok && n.Container == "" && n.Access != "read_only" {
				jobStartSupported = true
			}
		}

		// Detect auth requirement (disconnected bastion or uncached password) so Agents get actionable next steps.
		authRequired := false
		authMode := ""
		nextAction := ""
		if n, ok := snapCfg.Nodes[g.PhysicalHost]; ok {
			if n.Via != "direct" {
				if bName, bErr := snapCfg.routeBastion(n); bErr == nil && !s.pool.bastionLive(bName) {
					authRequired = true
					if s.pool.RemoteAuth() {
						authMode = "remote_mfa"
						nextAction = fmt.Sprintf("ask user for a live one-time OTP code for bastion %q, call authenticate_bastion(bastion=%q, code=...), then re-run fleet_status(refresh=true)", bName, bName)
					} else {
						authMode = "local_interactive"
						nextAction = fmt.Sprintf("bastion %q is disconnected and remote_auth is disabled; authenticate locally in the desktop app or enable remote_auth", bName)
					}
				} else if n.Via == "bastion" && n.Auth == "password" && n.Password == "" && !s.pool.hasCachedPassword(nodeAuthKey(g.PhysicalHost)) {
					authRequired = true
					authMode = "local_password"
					nextAction = fmt.Sprintf("node %q requires a local SSH password prompt in the desktop app", g.PhysicalHost)
				}
			} else if n.Auth == "password" && n.Password == "" && !s.pool.hasCachedPassword(nodeAuthKey(g.PhysicalHost)) {
				authRequired = true
				authMode = "local_password"
				nextAction = fmt.Sprintf("node %q requires a local SSH password prompt in the desktop app", g.PhysicalHost)
			}
		}

		if st.Known && st.ProcessProbeIncomplete {
			warnings = append(warnings, fmt.Sprintf("host %s: GPU process query failed; cards cannot be confirmed idle", g.PhysicalHost))
		}
		if eval.HasUnmappedProcess {
			warnings = append(warnings, fmt.Sprintf("host %s: detected GPU process without card index mapping; cards cannot be confirmed idle", g.PhysicalHost))
		}
		if leaseFailed && !syncFailedHosts[physKey] && leaseFailMsg != "" {
			warnings = append(warnings, fmt.Sprintf("host %s: last lease sync failed (%s); lease state is unknown", g.PhysicalHost, leaseFailMsg))
		} else if eval.LeaseStateSummary == "stale" {
			warnings = append(warnings, fmt.Sprintf("host %s: cached lease sync is stale; re-run fleet_status(refresh=true) before launching", g.PhysicalHost))
		}

		var cards []fleetCardStatus
		if len(eval.Cards) > 0 {
			cards = make([]fleetCardStatus, 0, len(eval.Cards))
			for _, c := range eval.Cards {
				var pctPtr *int
				if c.UsedPct >= 0 {
					v := c.UsedPct
					pctPtr = &v
				} else if c.TotalMiB > 0 && c.UsedMiB >= 0 {
					v := int(math.Round(float64(c.UsedMiB) * 100.0 / float64(c.TotalMiB)))
					pctPtr = &v
				}
				cards = append(cards, fleetCardStatus{
					GPUIndex:         c.GPUIndex,
					Vendor:           st.Vendor,
					MemoryUsedMiB:    c.UsedMiB,
					MemoryTotalMiB:   c.TotalMiB,
					MemoryUsedPct:    pctPtr,
					VRAMMeasurement:  c.VRAMMeasurement,
					VRAMLowHeuristic: c.VRAMLowHeuristic,
					Candidate:        c.State == "candidate",
					ProcessOwner:     c.ProcessOwner,
					Container:        c.Container,
					ManagedJobID:     c.ManagedJobID,
					LeaseState:       c.LeaseState,
				})
			}
		}

		var procsPtr *[]fleetProcessInfo
		if args.IncludeProcesses {
			procs := make([]fleetProcessInfo, 0, len(st.Processes))
			for _, pr := range st.Processes {
				procs = append(procs, fleetProcessInfo{
					PID:         pr.PID,
					Cards:       slices.Clone(pr.Cards),
					UsedMiB:     pr.UsedMiB,
					User:        pr.User,
					OSUser:      pr.OSUser,
					Container:   pr.Container,
					ContainerID: pr.ContainerID,
					Command:     pr.Command,
				})
			}
			procsPtr = &procs
		}

		hs := fleetHostStatus{
			PhysicalHost:         g.PhysicalHost,
			Aliases:              g.Aliases,
			Route:                g.Route,
			Bastion:              g.Bastion,
			State:                eval.FreshnessState,
			ObservedAt:           eval.ObservedAt,
			AgeSeconds:           eval.AgeSeconds,
			LeaseObservedAt:      eval.LeaseObservedAt,
			Vendor:               st.Vendor,
			Available:            st.Available,
			LowVRAMCount:         st.Available,
			Total:                st.Total,
			ProcessProbeComplete: eval.ProcessProbeComplete,
			JobStartSupported:    jobStartSupported,
			CandidateGPUIDs:      eval.CandidateGPUIDs,
			BlockedGPUIDs:        eval.BlockedGPUIDs,
			UnknownGPUIDs:        eval.UnknownGPUIDs,
			AuthRequired:         authRequired,
			AuthMode:             authMode,
			NextAction:           nextAction,
			Error:                eval.Error,
			Cards:                cards,
			Processes:            procsPtr,
		}
		hostStatuses = append(hostStatuses, hs)
	}

	slices.Sort(warnings)
	resp := fleetStatusResponse{
		GeneratedAt:   now.UTC().Format(time.RFC3339),
		StaleAfterSec: int(staleAfter.Seconds()),
		Advisory:      fleetVRAMAdvisory,
		PhysicalHosts: hostStatuses,
		Warnings:      warnings,
	}
	raw, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
