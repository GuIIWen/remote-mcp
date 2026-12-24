package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultJobTTLSeconds  = 3600
	maxJobTTLSeconds      = 86400
	defaultJobTailLines   = 100
	maxJobTailLines       = 1000
	jobCommandTimeout     = 30 * time.Second
	jobLaunchTimeout      = 120 * time.Second
	jobStopTimeout        = 60 * time.Second
	vramMinToleranceMiB   = 256
	vramToleranceFraction = 0.05
	vramPctTolerance      = 5
)

var jobNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,39}$`)
var jobIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,80}$`)

type jobStartArgs struct {
	Host              string   `json:"host" jsonschema:"configured physical host alias (non-container, full access)"`
	Image             string   `json:"image" jsonschema:"Docker image to run in a dedicated container"`
	Command           string   `json:"command" jsonschema:"shell command to execute inside the container"`
	GPUIDs            []int    `json:"gpu_ids" jsonschema:"non-empty list of unique non-negative GPU/DCU indices to lease"`
	TTLSeconds        int      `json:"ttl_seconds,omitempty" jsonschema:"lease and safeguard TTL in seconds (default 3600, range 1..86400)"`
	Name              string   `json:"name,omitempty" jsonschema:"optional short job name prefix"`
	Owner             string   `json:"owner,omitempty" jsonschema:"job owner identifier (default mcp)"`
	Workdir           string   `json:"workdir,omitempty" jsonschema:"optional working directory inside the container (-w)"`
	DockerArgs        []string `json:"docker_args,omitempty" jsonschema:"optional extra docker run arguments (cannot override --name, -d/--detach, --cidfile, or --label remote_mcp.job_id=*)"`
	Ports             []int    `json:"ports,omitempty" jsonschema:"optional host TCP ports expected to be used by this job (verified released on cleanup)"`
	GPUMode            string   `json:"gpu_mode,omitempty" jsonschema:"GPU passthrough mode: auto (default), hygon, nvidia, or none"`
	AutoCleanupOnExit  *bool    `json:"auto_cleanup_on_exit,omitempty" jsonschema:"automatically remove container and verify GPU release after normal exit (default true)"`
	AllowSharedGPU     bool     `json:"allow_shared_gpu,omitempty" jsonschema:"allow launching on a GPU that already has active processes or high VRAM (default false; blocks unleased occupancy by default)"`
	RequireAutoReclaim *bool    `json:"require_auto_reclaim,omitempty" jsonschema:"require a verified remote TTL auto-reclaim safeguard before launching (default true; pass false only when manually taking cleanup responsibility)"`
	Question           string   `json:"question,omitempty" jsonschema:"experiment question this run answers (recorded in run-summary)"`
	Baseline           string   `json:"baseline,omitempty" jsonschema:"baseline reference or evidence path (recorded in run-summary)"`
	StopCondition      string   `json:"stop_condition,omitempty" jsonschema:"explicit stop/completion condition (recorded in run-summary)"`
	ResultPath         string   `json:"result_path,omitempty" jsonschema:"expected or latest result path (recorded in run-summary)"`
}

type jobStatusArgs struct {
	Host        string `json:"host" jsonschema:"configured physical host alias"`
	JobID       string `json:"job_id" jsonschema:"managed job ID"`
	InspectOnly bool   `json:"inspect_only,omitempty" jsonschema:"when true, strictly inspect live state without mutating remote JSON or running cleanup/stop"`
}

type jobTailArgs struct {
	Host  string `json:"host" jsonschema:"configured physical host alias"`
	JobID string `json:"job_id" jsonschema:"managed job ID"`
	Lines *int   `json:"lines,omitempty" jsonschema:"number of log lines from the end (default 100, clamped 1..1000)"`
}

type jobStopArgs struct {
	Host   string `json:"host" jsonschema:"configured physical host alias"`
	JobID  string `json:"job_id" jsonschema:"managed job ID"`
	Reason string `json:"reason,omitempty" jsonschema:"optional reason for stopping the job"`
}

type jobListArgs struct {
	Host            string `json:"host,omitempty" jsonschema:"optional configured physical host alias (omit to list across all allowed physical hosts)"`
	IncludeFinished bool   `json:"include_finished,omitempty" jsonschema:"include completed/stopped/failed jobs (default false)"`
}

type JobRecord struct {
	JobID                string      `json:"job_id"`
	PhysicalHost         string      `json:"physical_host"`
	PhysicalKey          string      `json:"physical_key,omitempty"`
	Aliases              []string    `json:"aliases"`
	GPUIDs               []int       `json:"gpu_ids"`
	GPUMode              string      `json:"gpu_mode,omitempty"`
	Image                string      `json:"image,omitempty"`
	Command              string      `json:"command,omitempty"`
	ContainerName        string      `json:"container_name"`
	ContainerID          string      `json:"container_id"`
	ContainerStartedAt   string      `json:"container_started_at"`
	ContainerPID         int         `json:"container_pid"`
	ContainerPIDs        []int       `json:"container_pids,omitempty"`
	Owner                string      `json:"owner"`
	CreatedAt            string      `json:"created_at"`
	UpdatedAt            string      `json:"updated_at,omitempty"`
	ExpiresAt            string      `json:"expires_at"`
	TTLSeconds           int         `json:"ttl_seconds,omitempty"`
	AutoCleanupOnExit    bool        `json:"auto_cleanup_on_exit"`
	State                string      `json:"state"`       // starting | running | stopping | completed | stopped | failed | cleanup_pending
	LeaseState           string      `json:"lease_state"` // active | cleanup_pending | released
	PreStartVRAMMiB      map[int]int `json:"pre_start_vram_mib,omitempty"`
	PreStartVRAMPct      map[int]int `json:"pre_start_vram_pct,omitempty"`
	TotalVRAMMiB         map[int]int `json:"total_vram_mib,omitempty"`
	Ports                []int       `json:"ports,omitempty"`
	PreStartOpenPorts    []int       `json:"pre_start_open_ports,omitempty"`
	AutoReclaimSupported bool        `json:"auto_reclaim_supported"`
	ReclaimBackend       string      `json:"reclaim_backend"` // systemd-user | systemd-system | sentinel | none
	ReclaimUnit          string      `json:"reclaim_unit,omitempty"`
	SentinelPID          int         `json:"sentinel_pid,omitempty"`
	ExitCode             *int        `json:"exit_code,omitempty"`
	StopReason           string      `json:"stop_reason,omitempty"`
	CleanupStatus        string      `json:"cleanup_status,omitempty"`
	CleanupError         string      `json:"cleanup_error,omitempty"`
	OwnershipMismatch    bool        `json:"ownership_mismatch"`
	Question             string      `json:"question,omitempty"`
	Baseline             string      `json:"baseline,omitempty"`
	StopCondition        string      `json:"stop_condition,omitempty"`
	ResultPath           string      `json:"result_path,omitempty"`
	StateDir             string      `json:"state_dir,omitempty"`
	Warnings             []string    `json:"warnings,omitempty"`
}

type jobLeaseConflictItem struct {
	JobID        string `json:"job_id"`
	PhysicalHost string `json:"physical_host"`
	Owner        string `json:"owner"`
	GPUIDs       []int  `json:"gpu_ids"`
	State        string `json:"state"`
	LeaseState   string `json:"lease_state"`
	ExpiresAt    string `json:"expires_at"`
}

type jobConflictResponse struct {
	Error           string                 `json:"error"`
	Conflict        bool                   `json:"conflict"`
	PhysicalHost    string                 `json:"physical_host"`
	RequestedGPUIDs []int                  `json:"requested_gpu_ids"`
	ConflictingJobs []jobLeaseConflictItem `json:"conflicting_jobs"`
	RunSummaryPath  string                 `json:"run_summary_path,omitempty"`
	SummaryWritten  *bool                  `json:"summary_written,omitempty"`
	SummaryError    string                 `json:"summary_error,omitempty"`
}

type jobToolResponse struct {
	Job            JobRecord `json:"job"`
	RunSummaryPath string    `json:"run_summary_path,omitempty"`
	SummaryWritten *bool     `json:"summary_written,omitempty"`
	SummaryError   string    `json:"summary_error,omitempty"`
	Error          string    `json:"error,omitempty"`
}

type jobTailResponse struct {
	JobID          string `json:"job_id"`
	PhysicalHost   string `json:"physical_host"`
	LinesRequested int    `json:"lines_requested"`
	Output         string `json:"output"`
	RunSummaryPath string `json:"run_summary_path,omitempty"`
	SummaryWritten *bool  `json:"summary_written,omitempty"`
	SummaryError   string `json:"summary_error,omitempty"`
}

type jobListResponse struct {
	Jobs           []JobRecord `json:"jobs"`
	Warnings       []string    `json:"warnings,omitempty"`
	RunSummaryPath string      `json:"run_summary_path,omitempty"`
	SummaryWritten *bool       `json:"summary_written,omitempty"`
	SummaryError   string      `json:"summary_error,omitempty"`
}

type jobManager struct {
	pool         *Pool
	now          func() time.Time
	mu           sync.RWMutex
	jobs         map[string]JobRecord // job_id -> JobRecord
	leaseSyncAt  map[string]time.Time // physicalKey -> last confirmed remote lease sync time
	leaseSyncErr map[string]string    // physicalKey -> last lease sync failure (invalidates leaseSyncAt)
	hostLocks    keyedLocker          // physicalKey -> brief Phase1/Phase3 lock
	jobLocks     keyedLocker          // job_id -> status/stop serialization
	summaryMu    sync.Mutex
}

func newJobManager(pool *Pool) *jobManager {
	return &jobManager{
		pool:         pool,
		jobs:         make(map[string]JobRecord),
		leaseSyncAt:  make(map[string]time.Time),
		leaseSyncErr: make(map[string]string),
	}
}

func (m *jobManager) leaseSyncedAt(physicalKey string) (time.Time, bool) {
	m.mu.RLock()
	t, ok := m.leaseSyncAt[physicalKey]
	m.mu.RUnlock()
	return t, ok
}

func (m *jobManager) leaseSyncFailed(physicalKey string) (string, bool) {
	m.mu.RLock()
	msg, ok := m.leaseSyncErr[physicalKey]
	m.mu.RUnlock()
	return msg, ok
}

func (m *jobManager) markLeaseSynced(physicalKey string, at time.Time) {
	if physicalKey == "" {
		return
	}
	m.mu.Lock()
	delete(m.leaseSyncErr, physicalKey)
	m.leaseSyncAt[physicalKey] = at
	m.mu.Unlock()
}

func (m *jobManager) markLeaseSyncFailed(physicalKey, reason string) {
	if physicalKey == "" {
		return
	}
	m.mu.Lock()
	delete(m.leaseSyncAt, physicalKey)
	m.leaseSyncErr[physicalKey] = nonEmptyString(reason, "lease sync failed")
	m.mu.Unlock()
}

func (m *jobManager) snapshotJobs() []JobRecord {
	m.mu.RLock()
	out := make([]JobRecord, 0, len(m.jobs))
	for _, r := range m.jobs {
		out = append(out, r)
	}
	m.mu.RUnlock()
	slices.SortFunc(out, func(a, b JobRecord) int {
		aRank := jobSortRank(a)
		bRank := jobSortRank(b)
		if aRank != bRank {
			return aRank - bRank
		}
		if a.UpdatedAt != b.UpdatedAt {
			return strings.Compare(b.UpdatedAt, a.UpdatedAt)
		}
		return strings.Compare(b.JobID, a.JobID)
	})
	return out
}

func jobSortRank(r JobRecord) int {
	switch {
	case r.State == "cleanup_pending" || r.LeaseState == "cleanup_pending" || r.OwnershipMismatch:
		return 0
	case r.LeaseState != "released":
		return 1
	default:
		return 2
	}
}

func (m *jobManager) writeSummaryOutcome(cfg *config, now time.Time) (string, *bool, string) {
	path, err := m.writeRunSummary(cfg, now)
	ok := err == nil
	if err != nil {
		return path, &ok, err.Error()
	}
	return path, &ok, ""
}

func (m *jobManager) currentTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *jobManager) recordJob(rec JobRecord) {
	m.mu.Lock()
	m.jobs[rec.JobID] = rec
	m.mu.Unlock()
}

func (m *jobManager) getCachedJob(jobID string) (JobRecord, bool) {
	m.mu.RLock()
	rec, ok := m.jobs[jobID]
	m.mu.RUnlock()
	return rec, ok
}

func (m *jobManager) cardLeasesForHost(physicalKey string) map[int]cardLeaseInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[int]cardLeaseInfo{}
	for _, rec := range m.jobs {
		if rec.LeaseState == "" || rec.LeaseState == "released" {
			continue
		}
		if rec.PhysicalKey != physicalKey {
			continue
		}
		ls := rec.LeaseState
		if rec.State == "cleanup_pending" {
			ls = "cleanup_pending"
		}
		for _, gpuID := range rec.GPUIDs {
			if existing, exists := out[gpuID]; !exists || (existing.LeaseState != "cleanup_pending" && ls == "cleanup_pending") {
				out[gpuID] = cardLeaseInfo{JobID: rec.JobID, Owner: rec.Owner, LeaseState: ls}
			}
		}
	}
	return out
}

// syncHostLeases fetches ONLY active/blocking remote leases (bounded output) and
// fails explicitly on offline auth/bastion, SSH error, output truncation, corrupt JSON, or parse error.
// Any failure invalidates the prior leaseSyncAt timestamp so stale cached queries fail closed to unknown.
func (m *jobManager) syncHostLeases(ctx context.Context, hostAlias string) error {
	cfg := m.pool.Snapshot()
	n, err := cfg.target(hostAlias)
	if err != nil {
		return err
	}
	if n.Container != "" {
		return fmt.Errorf("container alias %q cannot host physical leases", hostAlias)
	}
	group, ok := resolvePhysicalHostGroup(cfg, hostAlias)
	if !ok {
		return fmt.Errorf("cannot resolve physical host for %s", hostAlias)
	}
	physKey := group.Key.stringKey()
	fail := func(cause error) error {
		m.markLeaseSyncFailed(physKey, cause.Error())
		return cause
	}
	if n.Via != "direct" {
		bName, bErr := cfg.routeBastion(n)
		if bErr != nil || !m.pool.bastionLive(bName) {
			return fail(fmt.Errorf("bastion %s not connected", bName))
		}
		if n.Via == "bastion" && n.Auth == "password" && n.Password == "" && !m.pool.hasCachedPassword(nodeAuthKey(hostAlias)) {
			return fail(fmt.Errorf("password not cached for %s", hostAlias))
		}
	} else if n.Auth == "password" && n.Password == "" && !m.pool.hasCachedPassword(nodeAuthKey(hostAlias)) {
		return fail(fmt.Errorf("password not cached for %s", hostAlias))
	}
	stateDir := resolveConfiguredStateDir(cfg)
	res, err := m.pool.Run(ctx, hostAlias, buildListActiveLeasesScript(stateDir), "", fleetLeaseSyncTimeout, false)
	if err != nil {
		return fail(err)
	}
	if res.Code != 0 {
		return fail(fmt.Errorf("active lease scan exited with code %d: %s", res.Code, strings.TrimSpace(res.Stderr)))
	}
	if res.StdoutTruncated {
		return fail(errors.New("active lease scan output truncated; lease state incomplete"))
	}
	if corrupt := parseCorruptFiles(res.Stdout); len(corrupt) > 0 {
		return fail(fmt.Errorf("corrupt lease record(s): %s", strings.Join(corrupt, ", ")))
	}
	records, err := parseStrictRemoteJobList(res.Stdout)
	if err != nil {
		return fail(fmt.Errorf("active lease parse failed: %w", err))
	}

	activeIDs := make(map[string]bool, len(records))
	m.mu.Lock()
	for _, r := range records {
		activeIDs[r.JobID] = true
		if existing, exists := m.jobs[r.JobID]; exists {
			existing.State = r.State
			existing.LeaseState = r.LeaseState
			existing.GPUIDs = slices.Clone(r.GPUIDs)
			existing.Owner = nonEmptyString(r.Owner, existing.Owner)
			existing.ExpiresAt = nonEmptyString(r.ExpiresAt, existing.ExpiresAt)
			existing.Question = nonEmptyString(r.Question, existing.Question)
			existing.PhysicalKey = physKey
			existing.PhysicalHost = group.PhysicalHost
			m.jobs[r.JobID] = existing
		} else {
			r.PhysicalKey = physKey
			r.PhysicalHost = group.PhysicalHost
			m.jobs[r.JobID] = r
		}
	}
	// Mark any previously cached active job for this host that is no longer active on remote as released.
	for id, existing := range m.jobs {
		if existing.PhysicalKey == physKey && existing.LeaseState != "released" && !activeIDs[id] {
			existing.LeaseState = "released"
			m.jobs[id] = existing
		}
	}
	delete(m.leaseSyncErr, physKey)
	m.leaseSyncAt[physKey] = m.currentTime()
	m.mu.Unlock()
	return nil
}

func (s *toolService) jobMgr() *jobManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs == nil {
		s.jobs = newJobManager(s.pool)
		if s.now != nil {
			s.jobs.now = s.now
		}
	}
	if s.leases == nil {
		s.leases = s.jobs
	}
	return s.jobs
}

func (s *toolService) registerJobTools(srv *mcp.Server) {
	_ = s.jobMgr()

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "job_start",
		Description: "Start a managed single-host Docker job after acquiring a cooperative GPU lease, verifying live GPU occupancy, and arming a remote TTL safeguard (requires auto-reclaim by default; pass require_auto_reclaim=false only when manually taking cleanup responsibility)",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args jobStartArgs) (*mcp.CallToolResult, any, error) {
		id := s.beginActivity(args.Host, "job_start")
		res, err := s.jobStart(ctx, args)
		s.finishActivity(id, jobActivityStatus(res, err, true))
		if err != nil {
			return nil, nil, err
		}
		return res, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "job_status",
		Description: "Inspect a managed job's live container/lease state (by default, automatically runs verified cleanup if the container exited or TTL expired; set inspect_only=true for strict read-only inspection without mutating remote state)",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args jobStatusArgs) (*mcp.CallToolResult, any, error) {
		id := s.beginActivity(args.Host, "job_status")
		res, err := s.jobStatus(ctx, args)
		s.finishActivity(id, jobActivityStatus(res, err, false))
		if err != nil {
			return nil, nil, err
		}
		return res, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "job_tail",
		Description: "Tail recent stdout/stderr logs from a managed job container or persisted log file",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args jobTailArgs) (*mcp.CallToolResult, any, error) {
		id := s.beginActivity(args.Host, "job_tail")
		res, err := s.jobTail(ctx, args)
		s.finishActivity(id, jobActivityStatus(res, err, false))
		if err != nil {
			return nil, nil, err
		}
		return res, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "job_stop",
		Description: "Stop a managed job's verified dedicated container, assert targeted GPU/PID/port release, and release its lease only when verified",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args jobStopArgs) (*mcp.CallToolResult, any, error) {
		id := s.beginActivity(args.Host, "job_stop")
		res, err := s.jobStop(ctx, args)
		s.finishActivity(id, jobActivityStatus(res, err, true))
		if err != nil {
			return nil, nil, err
		}
		return res, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "job_list",
		Description: "List managed jobs and cooperative GPU leases across a specific physical host or all allowed physical hosts",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args jobListArgs) (*mcp.CallToolResult, any, error) {
		label := strings.TrimSpace(args.Host)
		if label == "" {
			label = "fleet"
		}
		id := s.beginActivity(label, "job_list")
		res, err := s.jobList(ctx, args)
		s.finishActivity(id, jobActivityStatus(res, err, false))
		if err != nil {
			return nil, nil, err
		}
		return res, nil, nil
	})
}

func jobActivityStatus(res *mcp.CallToolResult, err error, write bool) string {
	if err != nil {
		return activityStatus("", err, write)
	}
	if res != nil && res.IsError {
		return "失败"
	}
	return "成功"
}

func jsonToolResult(v any, isError bool) (*mcp.CallToolResult, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{
		IsError: isError,
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, nil
}

func (s *toolService) validateJobHost(ctx context.Context, host string, write bool) (context.Context, node, physicalHostGroup, *config, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, node{}, physicalHostGroup{}, nil, errors.New("host is required")
	}
	reqCtx, n, err := s.pool.BeginRequest(ctx, host, write)
	if err != nil {
		return nil, node{}, physicalHostGroup{}, nil, err
	}
	cfg := s.pool.Snapshot()
	if n.Container != "" {
		ctrMap := containerHostMap(cfg)
		hint := ctrMap[host]
		if hint == "" {
			if g, ok := resolvePhysicalHostGroup(cfg, host); ok && g.HasHostAlias {
				hint = g.PhysicalHost
			}
		}
		if hint != "" {
			return nil, node{}, physicalHostGroup{}, nil, fmt.Errorf("%w: host %q targets container %q; job_* only supports physical Docker hosts (use physical host alias %q instead)", ErrAccessDenied, host, n.Container, hint)
		}
		return nil, node{}, physicalHostGroup{}, nil, fmt.Errorf("%w: host %q targets container %q; job_* only supports physical Docker hosts", ErrAccessDenied, host, n.Container)
	}
	group, ok := resolvePhysicalHostGroup(cfg, host)
	if !ok {
		return nil, node{}, physicalHostGroup{}, nil, fmt.Errorf("%w: unable to resolve physical host for %q", ErrAccessDenied, host)
	}
	return reqCtx, n, group, cfg, nil
}

func validateJobStartArgs(args *jobStartArgs) (gpuIDs, ports []int, ttl int, owner, gpuMode string, autoCleanup bool, err error) {
	if strings.TrimSpace(args.Image) == "" || strings.HasPrefix(strings.TrimSpace(args.Image), "-") || strings.ContainsAny(args.Image, " \t\r\n\x00") {
		return nil, nil, 0, "", "", false, errors.New("image must be a non-empty valid Docker image reference")
	}
	args.Image = strings.TrimSpace(args.Image)
	if strings.TrimSpace(args.Command) == "" || strings.ContainsRune(args.Command, '\x00') {
		return nil, nil, 0, "", "", false, errors.New("command is required")
	}
	if len(args.GPUIDs) == 0 {
		return nil, nil, 0, "", "", false, errors.New("gpu_ids must be a non-empty list of unique non-negative integers")
	}
	seenGPU := map[int]bool{}
	gpuIDs = make([]int, 0, len(args.GPUIDs))
	for _, g := range args.GPUIDs {
		if g < 0 {
			return nil, nil, 0, "", "", false, fmt.Errorf("gpu_ids must be non-negative (got %d)", g)
		}
		if seenGPU[g] {
			return nil, nil, 0, "", "", false, fmt.Errorf("gpu_ids contains duplicate index %d", g)
		}
		seenGPU[g] = true
		gpuIDs = append(gpuIDs, g)
	}
	slices.Sort(gpuIDs)

	ttl = args.TTLSeconds
	if ttl == 0 {
		ttl = defaultJobTTLSeconds
	}
	if ttl < 1 || ttl > maxJobTTLSeconds {
		return nil, nil, 0, "", "", false, fmt.Errorf("ttl_seconds must be between 1 and %d", maxJobTTLSeconds)
	}

	if name := strings.TrimSpace(args.Name); name != "" {
		if !jobNamePattern.MatchString(name) {
			return nil, nil, 0, "", "", false, fmt.Errorf("invalid name %q: must match [a-zA-Z0-9][a-zA-Z0-9_.-]{0,39}", name)
		}
		args.Name = name
	}

	owner = strings.TrimSpace(args.Owner)
	if owner == "" {
		owner = "mcp"
	}
	if strings.ContainsAny(owner, "\r\n\x00") {
		return nil, nil, 0, "", "", false, errors.New("owner must not contain control characters")
	}

	gpuMode = strings.ToLower(strings.TrimSpace(args.GPUMode))
	if gpuMode == "" {
		gpuMode = "auto"
	}
	switch gpuMode {
	case "auto", "hygon", "nvidia", "none":
	default:
		return nil, nil, 0, "", "", false, fmt.Errorf("invalid gpu_mode %q (must be auto, hygon, nvidia, or none)", args.GPUMode)
	}

	seenPort := map[int]bool{}
	for _, p := range args.Ports {
		if p < 1 || p > 65535 {
			return nil, nil, 0, "", "", false, fmt.Errorf("invalid port %d (must be 1..65535)", p)
		}
		if !seenPort[p] {
			seenPort[p] = true
			ports = append(ports, p)
		}
	}
	slices.Sort(ports)

	if err := validateDockerArgs(args.DockerArgs); err != nil {
		return nil, nil, 0, "", "", false, err
	}
	if strings.ContainsAny(args.Workdir, "\r\n\x00") {
		return nil, nil, 0, "", "", false, errors.New("workdir must not contain newlines or NUL")
	}

	autoCleanup = true
	if args.AutoCleanupOnExit != nil {
		autoCleanup = *args.AutoCleanupOnExit
	}
	return gpuIDs, ports, ttl, owner, gpuMode, autoCleanup, nil
}

func validateDockerArgs(dockerArgs []string) error {
	for i := 0; i < len(dockerArgs); i++ {
		arg := dockerArgs[i]
		if strings.ContainsRune(arg, '\x00') {
			return errors.New("docker_args must not contain NUL bytes")
		}
		switch {
		case arg == "--name" || strings.HasPrefix(arg, "--name="):
			return errors.New("docker_args cannot override --name (managed by job_start)")
		case arg == "-d" || arg == "--detach" || strings.HasPrefix(arg, "--detach="):
			return errors.New("docker_args cannot override -d/--detach (managed by job_start)")
		case arg == "--cidfile" || strings.HasPrefix(arg, "--cidfile="):
			return errors.New("docker_args cannot override --cidfile")
		case arg == "--label" || arg == "-l":
			if i+1 < len(dockerArgs) && isReservedRemoteMCPLabel(dockerArgs[i+1]) {
				return fmt.Errorf("docker_args cannot override reserved label %q", dockerArgs[i+1])
			}
		case strings.HasPrefix(arg, "--label="):
			if val := strings.TrimPrefix(arg, "--label="); isReservedRemoteMCPLabel(val) {
				return fmt.Errorf("docker_args cannot override reserved label %q", val)
			}
		case strings.HasPrefix(arg, "-l=") || (strings.HasPrefix(arg, "-l") && len(arg) > 2):
			val := strings.TrimPrefix(strings.TrimPrefix(arg, "-l"), "=")
			if isReservedRemoteMCPLabel(val) {
				return fmt.Errorf("docker_args cannot override reserved label %q", val)
			}
		case strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 2:
			first := arg[1]
			if first == 'i' || first == 't' || first == 'd' || first == 'P' {
				if strings.ContainsRune(arg[1:], 'd') {
					return fmt.Errorf("docker_args %q cannot override -d/--detach", arg)
				}
			}
		}
	}
	return nil
}

func isReservedRemoteMCPLabel(label string) bool {
	key, _, _ := strings.Cut(strings.TrimSpace(label), "=")
	return strings.HasPrefix(strings.ToLower(key), "remote_mcp.")
}

func generateJobID(name string, now time.Time) string {
	var raw [4]byte
	_, _ = rand.Read(raw[:])
	suffix := hex.EncodeToString(raw[:])
	ts := now.UTC().Format("20060102-150405")
	if name != "" {
		return fmt.Sprintf("%s-%s-%s", name, ts, suffix)
	}
	return fmt.Sprintf("job-%s-%s", ts, suffix)
}

// resolveConfiguredStateDir returns the authoritative remote state directory
// configured on the server ([jobs] remote_state_dir). Per-request overrides are
// intentionally disallowed so concurrent agents on the same physical host cannot
// split lockfiles or bypass GPU mutual exclusion.
func resolveConfiguredStateDir(cfg *config) string {
	if cfg != nil && strings.TrimSpace(cfg.Jobs.RemoteStateDir) != "" {
		return strings.TrimSpace(cfg.Jobs.RemoteStateDir)
	}
	return ""
}

func validateJobID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || !jobIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid job_id %q", id)
	}
	return id, nil
}

func parseCorruptFiles(stdout string) []string {
	var out []string
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, jobMarkerCorrupt) {
			f := strings.TrimSpace(strings.TrimPrefix(line, jobMarkerCorrupt))
			if f == "" {
				f = "(unknown file)"
			}
			out = append(out, f)
		}
	}
	return out
}

func parseConflictingJobs(stdout string) []JobRecord {
	idx := strings.Index(stdout, jobMarkerConflict)
	if idx < 0 {
		return nil
	}
	body := strings.TrimSpace(stdout[idx+len(jobMarkerConflict):])
	if body == "" {
		return nil
	}
	chunks := strings.Split(body, jobMarkerFileSep)
	var out []JobRecord
	for _, chunk := range chunks {
		trimmed := strings.TrimSpace(chunk)
		if trimmed == "" {
			continue
		}
		var rec JobRecord
		if err := json.Unmarshal([]byte(trimmed), &rec); err == nil && rec.JobID != "" {
			out = append(out, rec)
		}
	}
	return out
}

func stripJobCorruptLines(stdout string) (string, bool) {
	var kept []string
	sawCorrupt := false
	for _, line := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), jobMarkerCorrupt) {
			sawCorrupt = true
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), sawCorrupt
}

func parseRemoteJobListChecked(stdout string) ([]JobRecord, int) {
	cleaned, sawCorrupt := stripJobCorruptLines(stdout)
	if strings.Contains(cleaned, jobMarkerEmpty) {
		return nil, 0
	}
	if strings.TrimSpace(cleaned) == "" {
		if sawCorrupt {
			return nil, 0
		}
		// Blank output without __RMCP_EMPTY__ indicates a 0-byte or unreadable record.
		return nil, 1
	}
	chunks := strings.Split(cleaned, jobMarkerFileSep)
	var out []JobRecord
	invalidCount := 0
	for _, chunk := range chunks {
		trimmed := strings.TrimSpace(chunk)
		if trimmed == "" {
			invalidCount++
			continue
		}
		var rec JobRecord
		if err := json.Unmarshal([]byte(trimmed), &rec); err != nil || rec.JobID == "" || rec.LeaseState == "" {
			invalidCount++
			continue
		}
		out = append(out, rec)
	}
	return out, invalidCount
}

func parseRemoteJobList(stdout string) []JobRecord {
	recs, _ := parseRemoteJobListChecked(stdout)
	return recs
}

func parseStrictRemoteJobList(stdout string) ([]JobRecord, error) {
	if strings.Contains(stdout, jobMarkerEmpty) {
		return nil, nil
	}
	if strings.TrimSpace(stdout) == "" {
		return nil, errors.New("empty remote lease output without empty marker")
	}
	chunks := strings.Split(stdout, jobMarkerFileSep)
	var out []JobRecord
	for _, chunk := range chunks {
		trimmed := strings.TrimSpace(chunk)
		if trimmed == "" {
			return nil, errors.New("empty lease JSON record")
		}
		var rec JobRecord
		if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
			return nil, fmt.Errorf("invalid lease JSON: %w", err)
		}
		if rec.JobID == "" || rec.LeaseState == "" {
			return nil, errors.New("lease JSON missing required job_id or lease_state")
		}
		out = append(out, rec)
	}
	return out, nil
}

func parseSingleRemoteJob(stdout string) (JobRecord, bool, error) {
	if strings.Contains(stdout, jobMarkerNotFound) {
		return JobRecord{}, false, nil
	}
	idx := strings.Index(stdout, jobMarkerJobJSON)
	if idx < 0 {
		return JobRecord{}, false, errors.New("unexpected remote job state response")
	}
	body := strings.TrimSpace(stdout[idx+len(jobMarkerJobJSON):])
	var rec JobRecord
	if err := json.Unmarshal([]byte(body), &rec); err != nil {
		return JobRecord{}, false, fmt.Errorf("corrupt remote job JSON: %w", err)
	}
	return rec, true, nil
}

func parsePreStartOpenPorts(stdout string) ([]int, error) {
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, jobMarkerPortsErr) {
			return nil, errors.New(strings.TrimSpace(strings.TrimPrefix(line, jobMarkerPortsErr)))
		}
		if strings.HasPrefix(line, jobMarkerPortsOpen) {
			var out []int
			for _, f := range strings.Fields(strings.TrimPrefix(line, jobMarkerPortsOpen)) {
				if p, err := strconv.Atoi(f); err == nil && p > 0 {
					out = append(out, p)
				}
			}
			slices.Sort(out)
			return slices.Compact(out), nil
		}
	}
	return nil, nil
}

var errRemoteStateConflict = errors.New("remote job state changed concurrently")

func (m *jobManager) writeRemoteJob(ctx context.Context, host string, rec JobRecord) error {
	return m.writeRemoteJobIfState(ctx, host, rec)
}

func (m *jobManager) writeRemoteJobIfState(ctx context.Context, host string, rec JobRecord, allowedStateLeases ...string) error {
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	res, err := m.pool.Run(ctx, host, buildWriteJobScript(rec.StateDir, rec.JobID, allowedStateLeases...), string(raw)+"\n", jobCommandTimeout, true)
	if err != nil {
		return err
	}
	if strings.Contains(res.Stdout, jobMarkerStateConflict) {
		return fmt.Errorf("%w: %s", errRemoteStateConflict, strings.TrimSpace(res.Stdout))
	}
	if strings.Contains(res.Stdout, jobMarkerInvalidJSON) {
		return errors.New("remote rejected invalid job JSON payload")
	}
	if res.Code != 0 || !strings.Contains(res.Stdout, jobMarkerWritten) {
		return fmt.Errorf("failed writing remote job JSON (exit %d): %s", res.Code, strings.TrimSpace(res.Stderr+res.Stdout))
	}
	return nil
}

func (m *jobManager) readRemoteJob(ctx context.Context, host, stateDir, jobID string) (JobRecord, bool, error) {
	res, err := m.pool.Run(ctx, host, buildReadJobScript(stateDir, jobID), "", jobCommandTimeout, false)
	if err != nil {
		return JobRecord{}, false, err
	}
	if res.Code != 0 {
		return JobRecord{}, false, fmt.Errorf("failed reading remote job %s (exit %d): %s", jobID, res.Code, strings.TrimSpace(res.Stderr))
	}
	return parseSingleRemoteJob(res.Stdout)
}

func (m *jobManager) fetchRemoteJobs(ctx context.Context, host, stateDir string) ([]JobRecord, bool, []string, error) {
	res, err := m.pool.Run(ctx, host, buildListJobsScript(stateDir), "", jobCommandTimeout, false)
	if err != nil {
		return nil, false, nil, err
	}
	if res.Code != 0 {
		return nil, false, nil, fmt.Errorf("failed listing remote jobs on %s (exit %d): %s", host, res.Code, strings.TrimSpace(res.Stderr))
	}
	recs, invalidCount := parseRemoteJobListChecked(res.Stdout)
	var warns []string
	complete := true
	if res.StdoutTruncated {
		complete = false
		warns = append(warns, "remote job list output truncated; lease state incomplete")
	}
	if corrupt := parseCorruptFiles(res.Stdout); len(corrupt) > 0 {
		complete = false
		warns = append(warns, fmt.Sprintf("corrupt lease record(s): %s", strings.Join(corrupt, ", ")))
	}
	if invalidCount > 0 {
		complete = false
		warns = append(warns, fmt.Sprintf("%d remote job record(s) failed JSON validation; lease state incomplete", invalidCount))
	}
	return recs, complete, warns, nil
}

func (s *toolService) jobStart(ctx context.Context, args jobStartArgs) (*mcp.CallToolResult, error) {
	reqCtx, _, group, cfg, err := s.validateJobHost(ctx, args.Host, true)
	if err != nil {
		return nil, err
	}
	gpuIDs, ports, ttl, owner, gpuMode, autoCleanup, err := validateJobStartArgs(&args)
	if err != nil {
		return nil, err
	}

	mgr := s.jobMgr()
	now := mgr.currentTime()
	jobID := generateJobID(args.Name, now)
	stateDir := resolveConfiguredStateDir(cfg)
	containerName := "rmcp-" + jobID
	unitName := "rmcp-reclaim-" + jobID

	rec := JobRecord{
		JobID:             jobID,
		PhysicalHost:      group.PhysicalHost,
		PhysicalKey:       group.Key.stringKey(),
		Aliases:           slices.Clone(group.Aliases),
		GPUIDs:            gpuIDs,
		GPUMode:           gpuMode,
		Image:             args.Image,
		Command:           args.Command,
		ContainerName:     containerName,
		Owner:             owner,
		CreatedAt:         now.UTC().Format(time.RFC3339),
		UpdatedAt:         now.UTC().Format(time.RFC3339),
		ExpiresAt:         now.Add(time.Duration(ttl) * time.Second).UTC().Format(time.RFC3339),
		TTLSeconds:        ttl,
		AutoCleanupOnExit: autoCleanup,
		State:             "starting",
		LeaseState:        "active",
		Ports:             ports,
		ReclaimBackend:    "none",
		Question:          strings.TrimSpace(args.Question),
		Baseline:          strings.TrimSpace(args.Baseline),
		StopCondition:     strings.TrimSpace(args.StopCondition),
		ResultPath:        strings.TrimSpace(args.ResultPath),
		StateDir:          stateDir,
	}

	// Phase 1: Acquire local per-physical-host lock + remote leases.lock ONLY for conflict check + starting lease reservation.
	unlockHost, err := mgr.hostLocks.lock(reqCtx, group.Key.stringKey())
	if err != nil {
		return nil, err
	}
	initJSON, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		unlockHost()
		return nil, err
	}
	reserveRes, reserveErr := s.pool.Run(reqCtx, args.Host, buildReserveLeaseScript(stateDir, jobID, gpuIDs), string(initJSON)+"\n", jobCommandTimeout, true)
	if reserveErr != nil {
		unlockHost()
		return nil, fmt.Errorf("failed reserving GPU lease on %s: %w", group.PhysicalHost, reserveErr)
	}
	if strings.Contains(reserveRes.Stdout, jobMarkerLockTimeout) {
		unlockHost()
		return nil, fmt.Errorf("timed out acquiring remote lease lock on %s", group.PhysicalHost)
	}
	// Fail closed on ANY corrupt/unreadable lease JSON under flock.
	if corrupt := parseCorruptFiles(reserveRes.Stdout); len(corrupt) > 0 {
		unlockHost()
		return nil, fmt.Errorf("refusing GPU lease reservation on %s: corrupt or unreadable lease file(s) %s; inspect and repair state dir before launching", group.PhysicalHost, strings.Join(corrupt, ", "))
	}
	if strings.Contains(reserveRes.Stdout, jobMarkerInvalidJSON) {
		unlockHost()
		return nil, fmt.Errorf("remote rejected reservation JSON on %s", group.PhysicalHost)
	}
	if strings.Contains(reserveRes.Stdout, jobMarkerConflict) {
		conflicts := parseConflictingJobs(reserveRes.Stdout)
		for _, c := range conflicts {
			if c.PhysicalKey == "" {
				c.PhysicalKey = group.Key.stringKey()
			}
			mgr.recordJob(c)
		}
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		unlockHost()

		items := make([]jobLeaseConflictItem, 0, len(conflicts))
		for _, c := range conflicts {
			items = append(items, jobLeaseConflictItem{
				JobID:        c.JobID,
				PhysicalHost: nonEmptyString(c.PhysicalHost, group.PhysicalHost),
				Owner:        c.Owner,
				GPUIDs:       c.GPUIDs,
				State:        c.State,
				LeaseState:   c.LeaseState,
				ExpiresAt:    c.ExpiresAt,
			})
		}
		return jsonToolResult(jobConflictResponse{
			Error:           fmt.Sprintf("GPU lease conflict on physical host %s for gpu_ids %v", group.PhysicalHost, gpuIDs),
			Conflict:        true,
			PhysicalHost:    group.PhysicalHost,
			RequestedGPUIDs: gpuIDs,
			ConflictingJobs: items,
			RunSummaryPath:  summaryPath,
			SummaryWritten:  sumOK,
			SummaryError:    sumErr,
		}, true)
	}
	if reserveRes.Code != 0 || !strings.Contains(reserveRes.Stdout, jobMarkerReserved) {
		unlockHost()
		return nil, fmt.Errorf("failed reserving GPU lease on %s (exit %d): %s", group.PhysicalHost, reserveRes.Code, strings.TrimSpace(reserveRes.Stderr+reserveRes.Stdout))
	}

	mgr.recordJob(rec)
	summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
	unlockHost()

	s.audit(args.Host, "job_start", fmt.Sprintf("job_id=%s physical_host=%s gpu_ids=%v image=%s ttl=%ds", jobID, group.PhysicalHost, gpuIDs, args.Image, ttl))

	// Helper to abort Phase 2 ONLY when we have confirmed no container was created.
	abortConfirmedNotStarted := func(cause error) (*mcp.CallToolResult, error) {
		rec.State = "failed"
		rec.LeaseState = "released"
		rec.CleanupStatus = "not_started"
		rec.CleanupError = cause.Error()
		rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)

		persisted := false
		if unlock, lockErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lockErr == nil {
			if writeErr := mgr.writeRemoteJob(reqCtx, args.Host, rec); writeErr == nil {
				persisted = true
			} else {
				rec.State = "cleanup_pending"
				rec.LeaseState = "cleanup_pending"
				rec.CleanupStatus = "pending"
				rec.CleanupError = fmt.Sprintf("%v; failed clearing remote lease: %v", cause, writeErr)
			}
			unlock()
		} else {
			rec.State = "cleanup_pending"
			rec.LeaseState = "cleanup_pending"
			rec.CleanupStatus = "pending"
		}
		// Cancel safeguard ONLY after terminal released state was confirmed persisted.
		if persisted && rec.ReclaimBackend != "none" {
			_, _ = s.pool.Run(reqCtx, args.Host, buildCancelSafeguardScript(rec), "", jobCommandTimeout, true)
		}
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          cause.Error(),
		}, true)
	}

	// Phase 2a: Capture pre_start_vram_mib / pre_start_vram_pct, auto-detect vendor, AND
	// perform final live occupancy check on requested GPU IDs (fail-closed on incomplete process probe).
	probeRes, probeErr := s.pool.Run(reqCtx, args.Host, jobStrictGPUProbeScript(), "", gpuProbeTimeout, false)
	resolvedGPUMode := gpuMode
	if probeErr != nil {
		if gpuMode != "none" {
			return abortConfirmedNotStarted(fmt.Errorf("pre-start GPU probe failed: %w", probeErr))
		}
	} else if strings.Contains(probeRes.Stdout, jobMarkerGPUPidErr) {
		if gpuMode != "none" {
			return abortConfirmedNotStarted(errors.New("pre-start GPU process ownership query failed; refusing launch because card occupancy cannot be confirmed"))
		}
	} else if parsed, parseErr := parseGPUProbeOutput(probeRes.Stdout, probeRes.Code, probeRes.Stderr); parseErr == nil && parsed.Known {
		if parsed.ProcessProbeIncomplete && gpuMode != "none" {
			return abortConfirmedNotStarted(errors.New("pre-start GPU process probe incomplete; refusing launch because card occupancy cannot be confirmed"))
		}
		if len(parsed.Cards) == 0 && gpuMode != "none" {
			return abortConfirmedNotStarted(fmt.Errorf("pre-start GPU probe returned 0 cards on host %s (use gpu_mode=\"none\" for CPU-only jobs)", group.PhysicalHost))
		}
		if len(parsed.Cards) > 0 {
			rec.PreStartVRAMMiB = map[int]int{}
			rec.PreStartVRAMPct = map[int]int{}
			rec.TotalVRAMMiB = map[int]int{}
			cardByIdx := map[int]GPUCard{}
			for _, c := range parsed.Cards {
				cardByIdx[c.Index] = c
			}
			allocSet := make(map[int]bool, len(gpuIDs))
			for _, gid := range gpuIDs {
				allocSet[gid] = true
			}
			// Final pre-launch occupancy gate: refuse to launch on cards with active unleased processes
			// (or unexplained high VRAM) unless caller explicitly opted into allow_shared_gpu=true.
			if gpuMode != "none" && !args.AllowSharedGPU {
				for _, proc := range parsed.Processes {
					if len(proc.Cards) == 0 {
						who := nonEmptyString(proc.User, nonEmptyString(proc.OSUser, "unknown"))
						return abortConfirmedNotStarted(fmt.Errorf("pre-start occupancy check blocked launch: detected GPU process PID %d [%s] %q without card index mapping (pass allow_shared_gpu=true only if intentional)",
							proc.PID, who, proc.Command))
					}
					for _, pc := range proc.Cards {
						if allocSet[pc] {
							who := nonEmptyString(proc.User, nonEmptyString(proc.OSUser, "unknown"))
							ctr := nonEmptyString(proc.Container, proc.ContainerID)
							if ctr != "" {
								who += " (" + ctr + ")"
							}
							return abortConfirmedNotStarted(fmt.Errorf("pre-start occupancy check blocked launch: gpu_id %d is actively used by PID %d [%s] %q (pass allow_shared_gpu=true only if intentional)",
								pc, proc.PID, who, proc.Command))
						}
					}
				}
			}
			for _, gid := range gpuIDs {
				c, ok := cardByIdx[gid]
				if !ok {
					if gpuMode != "none" {
						return abortConfirmedNotStarted(fmt.Errorf("requested gpu_id %d not found on host %s (found %d cards)", gid, group.PhysicalHost, len(parsed.Cards)))
					}
					continue
				}
				if gpuMode != "none" && !args.AllowSharedGPU && !c.Free {
					if c.UsedMiB >= 0 {
						return abortConfirmedNotStarted(fmt.Errorf("pre-start occupancy check blocked launch: gpu_id %d already uses %d/%d MiB VRAM without a matching lease (pass allow_shared_gpu=true only if intentional)",
							gid, c.UsedMiB, c.TotalMiB))
					}
					return abortConfirmedNotStarted(fmt.Errorf("pre-start occupancy check blocked launch: gpu_id %d already uses %d%% VRAM without a matching lease (pass allow_shared_gpu=true only if intentional)",
						gid, c.UsedPct))
				}
				if c.UsedMiB >= 0 {
					rec.PreStartVRAMMiB[gid] = c.UsedMiB
					if c.TotalMiB > 0 {
						rec.TotalVRAMMiB[gid] = c.TotalMiB
					}
				} else if c.UsedPct >= 0 {
					rec.PreStartVRAMPct[gid] = c.UsedPct
				} else if gpuMode != "none" {
					return abortConfirmedNotStarted(fmt.Errorf("pre-start GPU probe returned no usable VRAM MiB or percent for gpu_id %d", gid))
				}
			}
			if len(rec.PreStartVRAMMiB) == 0 {
				rec.PreStartVRAMMiB = nil
			}
			if len(rec.PreStartVRAMPct) == 0 {
				rec.PreStartVRAMPct = nil
			}
			if len(rec.TotalVRAMMiB) == 0 {
				rec.TotalVRAMMiB = nil
			}
		}
		if resolvedGPUMode == "auto" {
			switch parsed.Vendor {
			case gpuVendorHygon:
				resolvedGPUMode = "hygon"
			case gpuVendorNV:
				resolvedGPUMode = "nvidia"
			default:
				resolvedGPUMode = "none"
			}
		}
	} else if gpuMode != "none" {
		return abortConfirmedNotStarted(fmt.Errorf("pre-start GPU probe parse failed: %v", parseErr))
	}
	rec.GPUMode = resolvedGPUMode

	// Phase 2a-ports: Capture any declared ports already listening before launch (Item 13).
	if len(ports) > 0 {
		portRes, portErr := s.pool.Run(reqCtx, args.Host, buildProbePortsScript(ports), "", jobCommandTimeout, false)
		if portErr != nil {
			return abortConfirmedNotStarted(fmt.Errorf("pre-start port probe failed: %w", portErr))
		}
		preOpen, parsePortErr := parsePreStartOpenPorts(portRes.Stdout)
		if parsePortErr != nil {
			return abortConfirmedNotStarted(fmt.Errorf("pre-start port probe failed: %w", parsePortErr))
		}
		rec.PreStartOpenPorts = preOpen
	}

	// Phase 2b: Arm remote safeguard BEFORE starting container.
	reclaimBody := buildReclaimScriptContent(stateDir, jobID)
	armRes, armErr := s.pool.Run(reqCtx, args.Host, buildArmSafeguardScript(stateDir, jobID, unitName, ttl), reclaimBody, jobCommandTimeout, true)
	if armErr != nil {
		return abortConfirmedNotStarted(fmt.Errorf("failed arming remote TTL safeguard before container start: %w", armErr))
	}
	parseSafeguardOutput(armRes.Stdout, &rec)
	requireAutoReclaim := args.RequireAutoReclaim == nil || *args.RequireAutoReclaim
	if !rec.AutoReclaimSupported {
		if requireAutoReclaim {
			return abortConfirmedNotStarted(fmt.Errorf("host %s does not support lingered systemd-run or detached sentinel (auto_reclaim_supported=false); refusing unattended launch before starting container—pass require_auto_reclaim=false only if you take explicit manual cleanup responsibility", group.PhysicalHost))
		}
		rec.Warnings = append(rec.Warnings, "host does not support lingered systemd-run or detached sentinel; auto_reclaim_supported=false (TTL auto-reclaim is NOT active; caller opted out via require_auto_reclaim=false)")
	}

	// Persist pre-start VRAM, open ports, and armed safeguard metadata BEFORE docker run,
	// conditionally requiring state=starting|active so an early TTL reclaim is NEVER clobbered.
	rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
	if unlock, lockErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lockErr == nil {
		writeErr := mgr.writeRemoteJobIfState(reqCtx, args.Host, rec, "starting|active")
		unlock()
		if errors.Is(writeErr, errRemoteStateConflict) {
			if latest, found, rErr := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID); rErr == nil && found {
				latest.PhysicalKey = group.Key.stringKey()
				latest.PhysicalHost = group.PhysicalHost
				mgr.recordJob(latest)
				summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
				return jsonToolResult(jobToolResponse{
					Job:            latest,
					RunSummaryPath: summaryPath,
					SummaryWritten: sumOK,
					SummaryError:   sumErr,
					Error:          fmt.Sprintf("container launch aborted because job %s transitioned to %s/%s before docker run", jobID, latest.State, latest.LeaseState),
				}, true)
			}
			return jsonToolResult(jobToolResponse{
				Job:            rec,
				RunSummaryPath: summaryPath,
				SummaryWritten: sumOK,
				SummaryError:   sumErr,
				Error:          fmt.Sprintf("container launch aborted: %v", writeErr),
			}, true)
		}
		if writeErr != nil {
			return abortConfirmedNotStarted(fmt.Errorf("failed persisting pre-launch job metadata: %w", writeErr))
		}
	}
	mgr.recordJob(rec)

	// Phase 2c: Launch dedicated container serialized under per-job lock (Item 1 & Item 9).
	launchScript := buildDockerLaunchScript(rec, args, resolvedGPUMode)
	launchRes, launchErr := s.pool.Run(reqCtx, args.Host, launchScript, "", jobLaunchTimeout, true)

	// If reclaim already closed the starting lease before launch acquired the per-job lock, honor remote state.
	if launchErr == nil && strings.Contains(launchRes.Stdout, jobMarkerLaunchAborted) {
		if latest, found, rErr := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID); rErr == nil && found {
			latest.PhysicalKey = group.Key.stringKey()
			latest.PhysicalHost = group.PhysicalHost
			mgr.recordJob(latest)
			summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
			return jsonToolResult(jobToolResponse{
				Job:            latest,
				RunSummaryPath: summaryPath,
				SummaryWritten: sumOK,
				SummaryError:   sumErr,
				Error:          fmt.Sprintf("container launch aborted because job %s transitioned to %s/%s before docker run", jobID, latest.State, latest.LeaseState),
			}, true)
		}
	}

	cid, startedAt, cpid, running, exitCode, topPIDs := "", "", 0, false, 0, []int(nil)
	if launchErr == nil && launchRes.Code == 0 {
		cid, startedAt, cpid, running, exitCode, topPIDs = parseLaunchOutput(launchRes.Stdout)
	}

	// Launch-time docker inspect failure (container created, ownership unverified -> cleanup_pending persisted on remote).
	if launchErr == nil && strings.Contains(launchRes.Stdout, jobMarkerDockerErr) {
		if latest, found, rErr := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID); rErr == nil && found {
			latest.PhysicalKey = group.Key.stringKey()
			latest.PhysicalHost = group.PhysicalHost
			rec = latest
		} else {
			rec.ContainerID = cid
			rec.State = "cleanup_pending"
			rec.LeaseState = "cleanup_pending"
			rec.CleanupStatus = "pending"
			rec.CleanupError = "launch-time docker inspect failed; ownership unverified"
		}
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          nonEmptyString(rec.CleanupError, "launch-time docker inspect failed; lease retained in cleanup_pending"),
		}, true)
	}

	// Reconcile ANY ambiguous or failing launch (SSH drop, timeout 124, docker run failure, missing cid)
	// by inspecting container_name BEFORE deciding whether to release lease (Item 5).
	if launchErr != nil || launchRes.Code != 0 || cid == "" || startedAt == "" {
		causeMsg := ""
		switch {
		case launchErr != nil:
			causeMsg = fmt.Sprintf("container launch interrupted (%v)", launchErr)
		case launchRes.Code != 0:
			detail := strings.TrimSpace(launchRes.Stderr)
			if detail == "" {
				detail = strings.TrimSpace(launchRes.Stdout)
			}
			causeMsg = fmt.Sprintf("docker run exited with code %d: %s", launchRes.Code, detail)
		default:
			causeMsg = "docker launch returned without a container ID"
		}

		// Try inspecting container_name on host (only when SSH wasn't canceled/dead or on best-effort).
		if launchErr == nil {
			ins, insErr := s.inspectJobContainer(reqCtx, args.Host, rec)
			if insErr != nil {
				// Docker inspect failed -> NEVER falsely mark free; fall into cleanup_pending keeping lease & safeguard!
				rec.State = "cleanup_pending"
				rec.LeaseState = "cleanup_pending"
				rec.CleanupStatus = "pending"
				rec.CleanupError = fmt.Sprintf("%s; cannot verify container absence: %v", causeMsg, insErr)
				rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
				if unlock, lErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lErr == nil {
					_ = mgr.writeRemoteJob(reqCtx, args.Host, rec)
					unlock()
				}
				mgr.recordJob(rec)
				summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
				return jsonToolResult(jobToolResponse{
					Job:            rec,
					RunSummaryPath: summaryPath,
					SummaryWritten: sumOK,
					SummaryError:   sumErr,
					Error:          rec.CleanupError,
				}, true)
			}
			if ins.ByName.Exists {
				if ins.ByName.LabelJobID != rec.JobID {
					rec.State = "cleanup_pending"
					rec.LeaseState = "cleanup_pending"
					rec.CleanupStatus = "mismatch"
					rec.OwnershipMismatch = true
					rec.CleanupError = fmt.Sprintf("%s; foreign container %s occupies %s", causeMsg, ins.ByName.ID, rec.ContainerName)
					rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
					if unlock, lErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lErr == nil {
						_ = mgr.writeRemoteJob(reqCtx, args.Host, rec)
						unlock()
					}
					mgr.recordJob(rec)
					summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
					return jsonToolResult(jobToolResponse{
						Job:            rec,
						RunSummaryPath: summaryPath,
						SummaryWritten: sumOK,
						SummaryError:   sumErr,
						Error:          rec.CleanupError,
					}, true)
				}
				// Our container WAS created despite timeout/error -> adopt it and either keep active or verify cleanup!
				rec.ContainerID = ins.ByName.ID
				rec.ContainerStartedAt = ins.ByName.StartedAt
				rec.ContainerPID = ins.ByName.PID
				rec.ContainerPIDs = mergePIDs(rec.ContainerPIDs, ins.ByName.PID, ins.TopPIDs)
				if ins.ByName.Running {
					rec.State = "running"
					rec.LeaseState = "active"
					rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
					if unlock, lErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lErr == nil {
						_ = mgr.writeRemoteJob(reqCtx, args.Host, rec)
						unlock()
					}
					mgr.recordJob(rec)
					summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
					return jsonToolResult(jobToolResponse{
						Job:            rec,
						RunSummaryPath: summaryPath,
						SummaryWritten: sumOK,
						SummaryError:   sumErr,
						Error:          fmt.Sprintf("%s; container %s is running and lease remains active—use job_status/job_stop to manage it", causeMsg, rec.ContainerID),
					}, true)
				}
				ec := ins.ByName.ExitCode
				rec.ExitCode = &ec
				rec = s.verifyAndFinalizeCleanup(reqCtx, args.Host, group, cfg, rec, "failed", true)
				summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
				return jsonToolResult(jobToolResponse{
					Job:            rec,
					RunSummaryPath: summaryPath,
					SummaryWritten: sumOK,
					SummaryError:   sumErr,
					Error:          causeMsg,
				}, true)
			}
			if !ins.ByNameConfirmedMissing {
				// Inspection did NOT explicitly confirm container absence -> fail closed into cleanup_pending!
				rec.State = "cleanup_pending"
				rec.LeaseState = "cleanup_pending"
				rec.CleanupStatus = "pending"
				rec.CleanupError = fmt.Sprintf("%s; docker inspect did not confirm container absence", causeMsg)
				rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
				if unlock, lErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lErr == nil {
					_ = mgr.writeRemoteJob(reqCtx, args.Host, rec)
					unlock()
				}
				mgr.recordJob(rec)
				summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
				return jsonToolResult(jobToolResponse{
					Job:            rec,
					RunSummaryPath: summaryPath,
					SummaryWritten: sumOK,
					SummaryError:   sumErr,
					Error:          rec.CleanupError,
				}, true)
			}
			// Docker CONFIRMED container absence (no error, explicit ByNameConfirmedMissing) -> safe to release lease!
			return abortConfirmedNotStarted(errors.New(causeMsg))
		}

		// SSH interrupted mid-launch: keep lease active (starting) and instruct caller to call job_status to recover without duplicate launch.
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("SSH interrupted during container launch (%v); lease kept active—call job_status(host=%q, job_id=%q) to recover without launching a duplicate container", launchErr, args.Host, jobID))
		rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          fmt.Sprintf("container launch result unknown (%v); call job_status to recover", launchErr),
		}, true)
	}

	// buildDockerLaunchScript already persisted running metadata atomically under per-job lock
	// before releasing the lock & spawning the detached exit watcher. Update local cache cleanly
	// without overwriting remote JSON (avoiding races with a fast exit watcher).
	rec.ContainerID = cid
	rec.ContainerStartedAt = startedAt
	rec.ContainerPID = cpid
	rec.ContainerPIDs = mergePIDs(rec.ContainerPIDs, cpid, topPIDs)
	rec.State = "running"
	rec.LeaseState = "active"
	rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
	mgr.recordJob(rec)

	// If container exited instantaneously during launch, check latest remote state (watcher may have already finished)
	// and reconcile if still active.
	if !running && startedAt != "" {
		if latest, found, rErr := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID); rErr == nil && found {
			latest.PhysicalKey = group.Key.stringKey()
			latest.PhysicalHost = group.PhysicalHost
			rec = latest
		}
		if rec.LeaseState != "released" && rec.State != "cleanup_pending" {
			ec := exitCode
			rec.ExitCode = &ec
			targetState := "completed"
			if ec != 0 {
				targetState = "failed"
			}
			removeCtr := rec.AutoCleanupOnExit || ec != 0
			rec = s.verifyAndFinalizeCleanup(reqCtx, args.Host, group, cfg, rec, targetState, removeCtr)
		}
		mgr.recordJob(rec)
	}

	summaryPath, sumOK, sumErr = mgr.writeSummaryOutcome(cfg, mgr.currentTime())
	return jsonToolResult(jobToolResponse{
		Job:            rec,
		RunSummaryPath: summaryPath,
		SummaryWritten: sumOK,
		SummaryError:   sumErr,
	}, rec.State == "cleanup_pending")
}

func parseSafeguardOutput(stdout string, rec *JobRecord) {
	rec.AutoReclaimSupported = false
	rec.ReclaimBackend = "none"
	rec.ReclaimUnit = ""
	rec.SentinelPID = 0
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, jobMarkerSafeguard) {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, jobMarkerSafeguard))
		if len(fields) < 1 {
			continue
		}
		switch fields[0] {
		case "systemd-user", "systemd-system":
			if len(fields) >= 2 && fields[1] != "" {
				rec.ReclaimBackend = fields[0]
				rec.ReclaimUnit = fields[1]
				rec.AutoReclaimSupported = true
			}
		case "sentinel":
			if len(fields) >= 2 {
				if pid, err := strconv.Atoi(fields[1]); err == nil && pid > 0 {
					rec.ReclaimBackend = "sentinel"
					rec.SentinelPID = pid
					rec.AutoReclaimSupported = true
				}
			}
		default:
			rec.ReclaimBackend = "none"
			rec.AutoReclaimSupported = false
		}
	}
}

func parseLaunchOutput(stdout string) (cid, startedAt string, pid int, running bool, exitCode int, topPIDs []int) {
	running = true
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, jobMarkerCID):
			cid = strings.TrimSpace(strings.TrimPrefix(line, jobMarkerCID))
		case strings.HasPrefix(line, jobMarkerInspect):
			body := strings.TrimSpace(strings.TrimPrefix(line, jobMarkerInspect))
			parts := strings.Split(body, "|")
			if len(parts) >= 5 {
				if parts[0] != "" {
					cid = parts[0]
				}
				startedAt = parts[1]
				pid, _ = strconv.Atoi(parts[2])
				running = parts[3] == "true"
				exitCode, _ = strconv.Atoi(parts[4])
			}
		case strings.HasPrefix(line, jobMarkerTop):
			for _, f := range strings.Fields(strings.TrimPrefix(line, jobMarkerTop)) {
				if p, err := strconv.Atoi(f); err == nil && p > 0 {
					topPIDs = append(topPIDs, p)
				}
			}
		}
	}
	return cid, startedAt, pid, running, exitCode, topPIDs
}

func mergePIDs(existing []int, mainPID int, extra []int) []int {
	seen := map[int]bool{}
	var out []int
	add := func(p int) {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range existing {
		add(p)
	}
	add(mainPID)
	for _, p := range extra {
		add(p)
	}
	slices.Sort(out)
	return out
}

type inspectedContainer struct {
	Exists       bool
	ID           string
	Name         string
	StartedAt    string
	Running      bool
	ExitCode     int
	PID          int
	LabelJobID   string
	RestartCount int
}

type containerInspectResult struct {
	ByID                   inspectedContainer
	ByName                 inspectedContainer
	ByIDConfirmedMissing   bool
	ByNameConfirmedMissing bool
	TopPIDs                []int
	DockerError            string
}

func parseInspectLine(body string) inspectedContainer {
	parts := strings.Split(strings.TrimSpace(body), "|")
	if len(parts) < 6 || parts[0] == "" {
		return inspectedContainer{}
	}
	exitCode, _ := strconv.Atoi(parts[4])
	pid, _ := strconv.Atoi(parts[5])
	label := ""
	if len(parts) >= 7 {
		label = strings.TrimSpace(parts[6])
	}
	restartCount := 0
	if len(parts) >= 8 {
		restartCount, _ = strconv.Atoi(strings.TrimSpace(parts[7]))
	}
	return inspectedContainer{
		Exists:       true,
		ID:           strings.TrimSpace(parts[0]),
		Name:         strings.TrimPrefix(strings.TrimSpace(parts[1]), "/"),
		StartedAt:    strings.TrimSpace(parts[2]),
		Running:      strings.TrimSpace(parts[3]) == "true",
		ExitCode:     exitCode,
		PID:          pid,
		LabelJobID:   label,
		RestartCount: restartCount,
	}
}

func parseContainerInspectOutput(stdout string) containerInspectResult {
	var res containerInspectResult
	var dockerErrs []string
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == jobMarkerByIDMissing:
			res.ByIDConfirmedMissing = true
		case line == jobMarkerByNameMiss:
			res.ByNameConfirmedMissing = true
		case strings.HasPrefix(line, jobMarkerByID+" "):
			parsed := parseInspectLine(strings.TrimPrefix(line, jobMarkerByID+" "))
			if !parsed.Exists {
				dockerErrs = append(dockerErrs, "malformed docker inspect by-id output")
			} else {
				res.ByID = parsed
			}
		case strings.HasPrefix(line, jobMarkerByName+" "):
			parsed := parseInspectLine(strings.TrimPrefix(line, jobMarkerByName+" "))
			if !parsed.Exists {
				dockerErrs = append(dockerErrs, "malformed docker inspect by-name output")
			} else {
				res.ByName = parsed
			}
		case strings.HasPrefix(line, jobMarkerDockerErr):
			msg := strings.TrimSpace(strings.TrimPrefix(line, jobMarkerDockerErr))
			if msg == "" {
				msg = "docker inspect failed"
			}
			dockerErrs = append(dockerErrs, msg)
		case strings.HasPrefix(line, jobMarkerTop):
			for _, f := range strings.Fields(strings.TrimPrefix(line, jobMarkerTop)) {
				if p, err := strconv.Atoi(f); err == nil && p > 0 {
					res.TopPIDs = append(res.TopPIDs, p)
				}
			}
		}
	}
	if len(dockerErrs) > 0 {
		res.DockerError = strings.Join(dockerErrs, "; ")
	}
	return res
}

// checkContainerOwnership enforces Iron Law 1 (Item 4):
// BOTH nonempty container_id AND nonempty StartedAt must match the recorded job JSON,
// and container_name must not belong to a foreign/recreated container.
// Returns needsPersist=true when a missing StartedAt/ContainerID was verified via
// matching remote_mcp.job_id label + RestartCount==0 + nonempty StartedAt and must be persisted before destructive stop.
func checkContainerOwnership(rec *JobRecord, ins containerInspectResult) (owned *inspectedContainer, needsPersist bool, mismatchErr error) {
	if rec.ContainerID != "" {
		if rec.ContainerStartedAt == "" {
			// Refuse empty StartedAt bypass unless inspect proves exact label + RestartCount==0 + nonempty StartedAt.
			if ins.ByID.Exists {
				if ins.ByID.ID != rec.ContainerID || ins.ByID.LabelJobID != rec.JobID || ins.ByID.RestartCount != 0 || ins.ByID.StartedAt == "" {
					return nil, false, fmt.Errorf("ownership mismatch: container_id %s lacks recorded started_at and failed label/restart verification (label=%q restart_count=%d started_at=%q); refusing destructive stop",
						rec.ContainerID, ins.ByID.LabelJobID, ins.ByID.RestartCount, ins.ByID.StartedAt)
				}
				if ins.ByName.Exists && (ins.ByName.ID != rec.ContainerID || ins.ByName.StartedAt != ins.ByID.StartedAt) {
					return nil, false, fmt.Errorf("ownership mismatch: container name %q belongs to %s (started_at=%s), expected %s (started_at=%s); refusing to touch foreign container",
						rec.ContainerName, ins.ByName.ID, ins.ByName.StartedAt, rec.ContainerID, ins.ByID.StartedAt)
				}
				rec.ContainerStartedAt = ins.ByID.StartedAt
				if rec.ContainerPID == 0 && ins.ByID.PID > 0 {
					rec.ContainerPID = ins.ByID.PID
				}
				c := ins.ByID
				return &c, true, nil
			}
			if ins.ByName.Exists {
				return nil, false, fmt.Errorf("ownership mismatch: container name %q now belongs to container %s (expected %s); refusing to touch foreign container",
					rec.ContainerName, ins.ByName.ID, rec.ContainerID)
			}
			return nil, false, nil
		}

		// Both ContainerID and ContainerStartedAt are recorded: require strict exact match on both!
		if ins.ByName.Exists {
			if ins.ByName.ID != rec.ContainerID || ins.ByName.StartedAt != rec.ContainerStartedAt {
				return nil, false, fmt.Errorf("ownership mismatch: container name %q now belongs to container %s (started_at=%s), expected %s (started_at=%s); refusing to touch foreign container",
					rec.ContainerName, ins.ByName.ID, ins.ByName.StartedAt, rec.ContainerID, rec.ContainerStartedAt)
			}
		}
		if ins.ByID.Exists {
			if ins.ByID.ID != rec.ContainerID || ins.ByID.StartedAt != rec.ContainerStartedAt {
				return nil, false, fmt.Errorf("ownership mismatch: container_id %s has started_at=%s, expected %s; refusing to stop",
					rec.ContainerID, ins.ByID.StartedAt, rec.ContainerStartedAt)
			}
			c := ins.ByID
			return &c, false, nil
		}
		return nil, false, nil
	}

	// ContainerID not recorded yet (e.g. SSH dropped during starting):
	// adopt ONLY if label matches job_id, RestartCount == 0, and StartedAt is nonempty.
	if ins.ByName.Exists {
		if ins.ByName.LabelJobID != rec.JobID || ins.ByName.RestartCount != 0 || ins.ByName.StartedAt == "" {
			return nil, false, fmt.Errorf("ownership mismatch: container name %q has label remote_mcp.job_id=%q restart_count=%d started_at=%q (expected job %q); refusing to touch foreign container",
				rec.ContainerName, ins.ByName.LabelJobID, ins.ByName.RestartCount, ins.ByName.StartedAt, rec.JobID)
		}
		rec.ContainerID = ins.ByName.ID
		rec.ContainerStartedAt = ins.ByName.StartedAt
		rec.ContainerPID = ins.ByName.PID
		c := ins.ByName
		return &c, true, nil
	}
	return nil, false, nil
}

func (s *toolService) inspectJobContainer(ctx context.Context, host string, rec JobRecord) (containerInspectResult, error) {
	res, err := s.pool.Run(ctx, host, buildInspectContainerScript(rec.ContainerID, rec.ContainerName), "", jobCommandTimeout, false)
	if err != nil {
		return containerInspectResult{}, err
	}
	if res.Code != 0 {
		return containerInspectResult{}, fmt.Errorf("docker inspect failed (exit %d): %s", res.Code, strings.TrimSpace(res.Stderr))
	}
	parsed := parseContainerInspectOutput(res.Stdout)
	if parsed.DockerError != "" {
		return parsed, fmt.Errorf("docker daemon inspect error: %s", parsed.DockerError)
	}
	return parsed, nil
}

type releaseVerification struct {
	Passed   bool
	Failures []string
}

func parseAndVerifyRelease(stdout string, rec JobRecord) releaseVerification {
	var (
		ctrState       string
		alivePIDs      []int
		openPorts      []int
		portErrMsg     string
		sawPIDsMarker  bool
		sawPortsMarker bool
		gpuSection     strings.Builder
		inGPU          bool
		gpuExitCode    = -1
	)

	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if inGPU {
			if strings.HasPrefix(trimmed, jobMarkerVerifyGPUEnd) {
				inGPU = false
				fields := strings.Fields(strings.TrimPrefix(trimmed, jobMarkerVerifyGPUEnd))
				if len(fields) >= 1 {
					gpuExitCode, _ = strconv.Atoi(fields[0])
				}
				continue
			}
			gpuSection.WriteString(line)
			gpuSection.WriteByte('\n')
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, jobMarkerVerifyCtr):
			ctrState = strings.TrimSpace(strings.TrimPrefix(trimmed, jobMarkerVerifyCtr))
		case strings.HasPrefix(trimmed, jobMarkerVerifyPIDs):
			sawPIDsMarker = true
			for _, f := range strings.Fields(strings.TrimPrefix(trimmed, jobMarkerVerifyPIDs)) {
				if p, err := strconv.Atoi(f); err == nil && p > 0 {
					alivePIDs = append(alivePIDs, p)
				}
			}
		case strings.HasPrefix(trimmed, jobMarkerVerifyPorts):
			sawPortsMarker = true
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, jobMarkerVerifyPorts))
			if strings.HasPrefix(strings.ToUpper(rest), "ERROR") {
				portErrMsg = rest
			} else {
				for _, f := range strings.Fields(rest) {
					if p, err := strconv.Atoi(f); err == nil && p > 0 {
						openPorts = append(openPorts, p)
					}
				}
			}
		case trimmed == jobMarkerVerifyGPU:
			inGPU = true
		}
	}

	var failures []string
	// Assertion (a): own container is exited or confirmed absent (NEVER mask Docker errors!)
	if ctrState == "" {
		failures = append(failures, "assertion(a): could not confirm container state")
	} else if strings.HasPrefix(strings.ToUpper(ctrState), "ERROR") {
		failures = append(failures, fmt.Sprintf("assertion(a): docker inspect failed (%s)", ctrState))
	} else if strings.EqualFold(ctrState, "true") || strings.EqualFold(ctrState, "RUNNING") {
		failures = append(failures, fmt.Sprintf("assertion(a): own container %s is still running", rec.ContainerID))
	}

	// Assertion (b): own PID(s) and job-owned declared listening ports are gone (fail closed if markers missing or ss/netstat failed!)
	if len(rec.ContainerPIDs) > 0 && !sawPIDsMarker {
		failures = append(failures, "assertion(b): PID verification output incomplete")
	}
	if len(alivePIDs) > 0 {
		failures = append(failures, fmt.Sprintf("assertion(b): job PID(s) %v still alive", alivePIDs))
	}
	if len(rec.Ports) > 0 && !sawPortsMarker {
		failures = append(failures, "assertion(b): port verification output incomplete")
	} else if portErrMsg != "" {
		failures = append(failures, fmt.Sprintf("assertion(b): port check failed (%s)", portErrMsg))
	} else if len(openPorts) > 0 {
		failures = append(failures, fmt.Sprintf("assertion(b): declared job port(s) %v still listening", openPorts))
	}

	// Assertion (c): strictly scoped to rec.GPUIDs — none of this job's PIDs remain in SMI
	// and EVERY allocated GPU has a verified MiB OR percent VRAM reading within baseline + tolerance.
	needGPUCheck := len(rec.PreStartVRAMMiB) > 0 || len(rec.PreStartVRAMPct) > 0 || rec.GPUMode != "none"
	if needGPUCheck {
		if gpuExitCode < 0 {
			failures = append(failures, "assertion(c): GPU verification output incomplete")
		} else if strings.Contains(gpuSection.String(), jobMarkerGPUPidErr) {
			failures = append(failures, "assertion(c): SMI process ownership query failed")
		} else {
			parsed, parseErr := parseGPUProbeOutput(gpuSection.String(), gpuExitCode, "")
			if parseErr != nil {
				failures = append(failures, fmt.Sprintf("assertion(c): GPU probe failed (%v)", parseErr))
			} else if len(parsed.Cards) == 0 {
				failures = append(failures, "assertion(c): GPU probe returned 0 cards")
			} else {
				ownPIDSet := map[int]bool{}
				for _, p := range rec.ContainerPIDs {
					ownPIDSet[p] = true
				}
				if rec.ContainerPID > 0 {
					ownPIDSet[rec.ContainerPID] = true
				}
				allocGPUSet := map[int]bool{}
				for _, g := range rec.GPUIDs {
					allocGPUSet[g] = true
				}
				// (c1) Check only this job's PIDs on allocated GPU IDs (colleagues' PIDs never fail verification).
				for _, proc := range parsed.Processes {
					if !ownPIDSet[proc.PID] {
						continue
					}
					onAlloc := len(proc.Cards) == 0
					for _, cIdx := range proc.Cards {
						if allocGPUSet[cIdx] {
							onAlloc = true
							break
						}
					}
					if onAlloc {
						failures = append(failures, fmt.Sprintf("assertion(c): job PID %d still holds allocated GPU(s) %v", proc.PID, proc.Cards))
					}
				}
				// (c2) Check VRAM regression strictly on EVERY allocated GPU ID (NEVER silently skip missing readings!).
				cardByIdx := map[int]GPUCard{}
				for _, c := range parsed.Cards {
					cardByIdx[c.Index] = c
				}
				for _, gid := range rec.GPUIDs {
					card, ok := cardByIdx[gid]
					if !ok {
						failures = append(failures, fmt.Sprintf("assertion(c): allocated GPU %d missing from post-stop probe", gid))
						continue
					}
					if baseline, hasMiB := rec.PreStartVRAMMiB[gid]; hasMiB && card.UsedMiB >= 0 {
						totalMiB := card.TotalMiB
						if totalMiB <= 0 {
							totalMiB = rec.TotalVRAMMiB[gid]
						}
						tol := vramMinToleranceMiB
						if totalMiB > 0 {
							pctTol := int(math.Ceil(float64(totalMiB) * vramToleranceFraction))
							if pctTol > tol {
								tol = pctTol
							}
						}
						if card.UsedMiB > baseline+tol {
							failures = append(failures, fmt.Sprintf("assertion(c): GPU %d VRAM remained at %d MiB (pre-start %d MiB + tolerance %d MiB = %d MiB)",
								gid, card.UsedMiB, baseline, tol, baseline+tol))
						}
					} else if basePct, hasPct := rec.PreStartVRAMPct[gid]; hasPct && card.UsedPct >= 0 {
						if card.UsedPct > basePct+vramPctTolerance {
							failures = append(failures, fmt.Sprintf("assertion(c): GPU %d VRAM use remained at %d%% (pre-start %d%% + %d%% tolerance)",
								gid, card.UsedPct, basePct, vramPctTolerance))
						}
					} else {
						failures = append(failures, fmt.Sprintf("assertion(c): GPU %d lacks usable baseline/post-stop VRAM MiB or percent measurement", gid))
					}
				}
			}
		}
	}

	return releaseVerification{
		Passed:   len(failures) == 0,
		Failures: failures,
	}
}

// verifyAndFinalizeCleanup executes Laws 1, 2, and 3 for stop/exit/timeout cleanup.
// Safeguard timer/sentinel is canceled ONLY AFTER Law 2 passes and terminal released state is persisted (Item 10).
func (s *toolService) verifyAndFinalizeCleanup(ctx context.Context, host string, group physicalHostGroup, cfg *config, rec JobRecord, targetState string, removeContainer bool) JobRecord {
	mgr := s.jobMgr()
	rec.PhysicalKey = group.Key.stringKey()
	rec.PhysicalHost = group.PhysicalHost

	markPending := func(status, detail string, mismatch bool) JobRecord {
		rec.State = "cleanup_pending"
		rec.LeaseState = "cleanup_pending"
		rec.CleanupStatus = status
		rec.CleanupError = detail
		rec.OwnershipMismatch = rec.OwnershipMismatch || mismatch
		rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
		if unlock, err := mgr.hostLocks.lock(ctx, group.Key.stringKey()); err == nil {
			_ = mgr.writeRemoteJob(ctx, host, rec)
			unlock()
		}
		mgr.recordJob(rec)
		return rec
	}

	// Law 1: Inspect and verify container ownership BEFORE stopping or removing anything.
	ins, insErr := s.inspectJobContainer(ctx, host, rec)
	if insErr != nil {
		return markPending("pending", fmt.Sprintf("unable to inspect container for ownership verification: %v", insErr), false)
	}
	owned, needsPersist, mismatchErr := checkContainerOwnership(&rec, ins)
	if mismatchErr != nil {
		return markPending("mismatch", mismatchErr.Error(), true)
	}
	if needsPersist {
		rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
		unlock, lErr := mgr.hostLocks.lock(ctx, group.Key.stringKey())
		if lErr != nil {
			return markPending("pending", fmt.Sprintf("failed acquiring lock to persist verified ownership before stop: %v", lErr), false)
		}
		wErr := mgr.writeRemoteJob(ctx, host, rec)
		unlock()
		if wErr != nil {
			return markPending("pending", fmt.Sprintf("failed persisting verified container_started_at before stop: %v", wErr), false)
		}
	}
	if owned != nil {
		rec.ContainerPIDs = mergePIDs(rec.ContainerPIDs, owned.PID, ins.TopPIDs)
		if !owned.Running && rec.ExitCode == nil {
			ec := owned.ExitCode
			rec.ExitCode = &ec
		}
		if owned.Running || removeContainer {
			stopRes, stopErr := s.pool.Run(ctx, host, buildStopContainerScript(rec.StateDir, rec.JobID, rec.ContainerID, removeContainer), "", jobStopTimeout, true)
			if stopErr != nil {
				return markPending("pending", fmt.Sprintf("docker stop/rm interrupted: %v", stopErr), false)
			}
			if stopRes.Code != 0 || !strings.Contains(stopRes.Stdout, jobMarkerStopDone) {
				return markPending("pending", fmt.Sprintf("docker stop/rm failed (exit %d): %s", stopRes.Code, strings.TrimSpace(stopRes.Stderr+stopRes.Stdout)), false)
			}
		}
	}

	// Law 2: Targeted triple assertion (container gone/exited, own PIDs & owned ports gone, allocated GPU PIDs & VRAM released).
	verifyRes, verifyErr := s.pool.Run(ctx, host, buildVerifyReleaseScript(rec.ContainerID, rec.ContainerPIDs, rec.Ports, rec.PreStartOpenPorts), "", jobCommandTimeout, false)
	if verifyErr != nil {
		return markPending("pending", fmt.Sprintf("post-stop release verification failed: %v", verifyErr), false)
	}
	if verifyRes.Code != 0 {
		return markPending("pending", fmt.Sprintf("post-stop release verification exited with code %d: %s", verifyRes.Code, strings.TrimSpace(verifyRes.Stderr)), false)
	}
	v := parseAndVerifyRelease(verifyRes.Stdout, rec)
	if !v.Passed {
		return markPending("pending", strings.Join(v.Failures, "; "), false)
	}

	// Law 3: All assertions passed -> persist terminal state & lease_state = "released" under flock FIRST.
	rec.State = targetState
	rec.LeaseState = "released"
	rec.CleanupStatus = "verified"
	rec.CleanupError = ""
	rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)

	unlock, lockErr := mgr.hostLocks.lock(ctx, group.Key.stringKey())
	if lockErr != nil {
		return markPending("pending", fmt.Sprintf("failed acquiring lock to release lease: %v", lockErr), false)
	}
	writeErr := mgr.writeRemoteJob(ctx, host, rec)
	unlock()
	if writeErr != nil {
		return markPending("pending", fmt.Sprintf("release verified but failed persisting released state: %v", writeErr), false)
	}

	// Cancel remote safeguard timer/sentinel ONLY AFTER Law 2 verification AND persistence succeeded (Item 10).
	if rec.ReclaimBackend != "none" {
		_, _ = s.pool.Run(ctx, host, buildCancelSafeguardScript(rec), "", jobCommandTimeout, true)
	}

	mgr.recordJob(rec)
	return rec
}

func (s *toolService) jobStatus(ctx context.Context, args jobStatusArgs) (*mcp.CallToolResult, error) {
	reqCtx, n, group, cfg, err := s.validateJobHost(ctx, args.Host, false)
	if err != nil {
		return nil, err
	}
	jobID, err := validateJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	mgr := s.jobMgr()
	unlockJob, err := mgr.jobLocks.lock(reqCtx, jobID)
	if err != nil {
		return nil, err
	}
	defer unlockJob()

	stateDir := resolveConfiguredStateDir(cfg)
	rec, found, err := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("job %q not found on physical host %s", jobID, group.PhysicalHost)
	}
	rec.PhysicalKey = group.Key.stringKey()
	rec.PhysicalHost = group.PhysicalHost
	if rec.StateDir == "" {
		rec.StateDir = stateDir
	}

	if rec.LeaseState == "released" {
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{Job: rec, RunSummaryPath: summaryPath, SummaryWritten: sumOK, SummaryError: sumErr}, false)
	}

	// Item 10: NEVER overwrite cleanup_pending or ownership_mismatch back to running/active!
	if rec.State == "cleanup_pending" || rec.LeaseState == "cleanup_pending" || rec.OwnershipMismatch {
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		errMsg := nonEmptyString(rec.CleanupError, "job is in cleanup_pending state; resolve issue or run job_stop to re-verify")
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          errMsg,
		}, true)
	}

	ins, insErr := s.inspectJobContainer(reqCtx, args.Host, rec)
	if insErr != nil {
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          fmt.Sprintf("failed inspecting container: %v", insErr),
		}, true)
	}

	owned, needsPersist, mismatchErr := checkContainerOwnership(&rec, ins)
	if mismatchErr != nil {
		rec.State = "cleanup_pending"
		rec.LeaseState = "cleanup_pending"
		rec.CleanupStatus = "mismatch"
		rec.CleanupError = mismatchErr.Error()
		rec.OwnershipMismatch = true
		rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
		if !args.InspectOnly && n.Access == "full" {
			if writeCtx, _, wErr := s.pool.BeginRequest(ctx, args.Host, true); wErr == nil {
				if unlock, lErr := mgr.hostLocks.lock(writeCtx, group.Key.stringKey()); lErr == nil {
					_ = mgr.writeRemoteJob(writeCtx, args.Host, rec)
					unlock()
				}
			}
		}
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          mismatchErr.Error(),
		}, true)
	}

	now := mgr.currentTime()
	expired := false
	if exp, parseErr := time.Parse(time.RFC3339, rec.ExpiresAt); parseErr == nil && !now.Before(exp) {
		expired = true
	}

	// Strict read-only inspection mode: report live container/expiry/exit state WITHOUT
	// mutating remote JSON or running stop/cleanup.
	if args.InspectOnly {
		if owned != nil {
			rec.ContainerPID = owned.PID
			rec.ContainerPIDs = mergePIDs(rec.ContainerPIDs, owned.PID, ins.TopPIDs)
			if !owned.Running {
				ec := owned.ExitCode
				rec.ExitCode = &ec
				rec.Warnings = append(rec.Warnings, fmt.Sprintf("inspect_only=true: container exited (exit_code=%d); run job_status(inspect_only=false) or job_stop to execute verified cleanup and release lease", ec))
			} else if expired {
				rec.Warnings = append(rec.Warnings, "inspect_only=true: TTL expired while container is still running; run job_status(inspect_only=false) or job_stop to stop and verify release")
			}
		} else {
			rec.Warnings = append(rec.Warnings, "inspect_only=true: container is no longer present; run job_status(inspect_only=false) or job_stop to verify GPU release and clear lease")
		}
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, now)
		return jsonToolResult(jobToolResponse{Job: rec, RunSummaryPath: summaryPath, SummaryWritten: sumOK, SummaryError: sumErr}, false)
	}

	switch {
	case owned != nil && owned.Running && !expired:
		changed := needsPersist || rec.State != "running" || len(ins.TopPIDs) > 0
		rec.State = "running"
		rec.LeaseState = "active"
		rec.ContainerPID = owned.PID
		rec.ContainerPIDs = mergePIDs(rec.ContainerPIDs, owned.PID, ins.TopPIDs)
		if changed && n.Access == "full" {
			rec.UpdatedAt = now.UTC().Format(time.RFC3339)
			if writeCtx, _, wErr := s.pool.BeginRequest(ctx, args.Host, true); wErr == nil {
				if unlock, lErr := mgr.hostLocks.lock(writeCtx, group.Key.stringKey()); lErr == nil {
					writeErr := mgr.writeRemoteJobIfState(writeCtx, args.Host, rec, "starting|active", "running|active")
					unlock()
					if errors.Is(writeErr, errRemoteStateConflict) {
						if latest, found, rErr := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID); rErr == nil && found {
							latest.PhysicalKey = group.Key.stringKey()
							latest.PhysicalHost = group.PhysicalHost
							mgr.recordJob(latest)
							summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, now)
							return jsonToolResult(jobToolResponse{
								Job:            latest,
								RunSummaryPath: summaryPath,
								SummaryWritten: sumOK,
								SummaryError:   sumErr,
								Error:          latest.CleanupError,
							}, latest.State == "cleanup_pending" || latest.OwnershipMismatch)
						}
					}
				}
			}
		}
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, now)
		return jsonToolResult(jobToolResponse{Job: rec, RunSummaryPath: summaryPath, SummaryWritten: sumOK, SummaryError: sumErr}, false)

	case owned != nil && owned.Running && expired:
		if n.Access != "full" {
			return nil, fmt.Errorf("%w: job %s expired and needs cleanup, which requires full access", ErrAccessDenied, jobID)
		}
		writeCtx, _, wErr := s.pool.BeginRequest(ctx, args.Host, true)
		if wErr != nil {
			return nil, wErr
		}
		rec.StopReason = "ttl_expired"
		rec = s.verifyAndFinalizeCleanup(writeCtx, args.Host, group, cfg, rec, "stopped", true)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          rec.CleanupError,
		}, rec.State == "cleanup_pending")

	default:
		targetState := "failed"
		removeCtr := true
		if owned != nil {
			ec := owned.ExitCode
			rec.ExitCode = &ec
			if ec == 0 {
				targetState = "completed"
				removeCtr = rec.AutoCleanupOnExit
			} else {
				targetState = "failed"
				removeCtr = true
			}
		} else if rec.ExitCode != nil && *rec.ExitCode == 0 {
			targetState = "completed"
		}
		if n.Access != "full" {
			return nil, fmt.Errorf("%w: job %s exited and needs verified cleanup, which requires full access", ErrAccessDenied, jobID)
		}
		writeCtx, _, wErr := s.pool.BeginRequest(ctx, args.Host, true)
		if wErr != nil {
			return nil, wErr
		}
		rec = s.verifyAndFinalizeCleanup(writeCtx, args.Host, group, cfg, rec, targetState, removeCtr)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
			Error:          rec.CleanupError,
		}, rec.State == "cleanup_pending")
	}
}

func (s *toolService) jobStop(ctx context.Context, args jobStopArgs) (*mcp.CallToolResult, error) {
	reqCtx, _, group, cfg, err := s.validateJobHost(ctx, args.Host, true)
	if err != nil {
		return nil, err
	}
	jobID, err := validateJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	mgr := s.jobMgr()
	unlockJob, err := mgr.jobLocks.lock(reqCtx, jobID)
	if err != nil {
		return nil, err
	}
	defer unlockJob()

	stateDir := resolveConfiguredStateDir(cfg)
	rec, found, err := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("job %q not found on physical host %s", jobID, group.PhysicalHost)
	}
	rec.PhysicalKey = group.Key.stringKey()
	rec.PhysicalHost = group.PhysicalHost
	if rec.StateDir == "" {
		rec.StateDir = stateDir
	}
	if reason := strings.TrimSpace(args.Reason); reason != "" {
		rec.StopReason = reason
	}

	s.audit(args.Host, "job_stop", fmt.Sprintf("job_id=%s reason=%q", jobID, rec.StopReason))

	if rec.LeaseState == "released" {
		mgr.recordJob(rec)
		summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
		return jsonToolResult(jobToolResponse{
			Job:            rec,
			RunSummaryPath: summaryPath,
			SummaryWritten: sumOK,
			SummaryError:   sumErr,
		}, false)
	}

	// Preserve existing cleanup_pending / ownership_mismatch until verification succeeds;
	// only mark "stopping" from active starting/running states.
	if rec.State != "cleanup_pending" {
		rec.State = "stopping"
		rec.UpdatedAt = mgr.currentTime().UTC().Format(time.RFC3339)
		if unlock, lockErr := mgr.hostLocks.lock(reqCtx, group.Key.stringKey()); lockErr == nil {
			_ = mgr.writeRemoteJob(reqCtx, args.Host, rec)
			unlock()
		}
	}

	rec = s.verifyAndFinalizeCleanup(reqCtx, args.Host, group, cfg, rec, "stopped", true)
	summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
	isErr := rec.OwnershipMismatch || rec.State == "cleanup_pending" || rec.LeaseState != "released"
	return jsonToolResult(jobToolResponse{
		Job:            rec,
		RunSummaryPath: summaryPath,
		SummaryWritten: sumOK,
		SummaryError:   sumErr,
		Error:          rec.CleanupError,
	}, isErr)
}

func (s *toolService) jobTail(ctx context.Context, args jobTailArgs) (*mcp.CallToolResult, error) {
	reqCtx, _, group, cfg, err := s.validateJobHost(ctx, args.Host, false)
	if err != nil {
		return nil, err
	}
	jobID, err := validateJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	lines := defaultJobTailLines
	if args.Lines != nil {
		lines = *args.Lines
		if lines < 1 {
			lines = 1
		}
		if lines > maxJobTailLines {
			lines = maxJobTailLines
		}
	}

	mgr := s.jobMgr()
	stateDir := resolveConfiguredStateDir(cfg)
	rec, found, err := mgr.readRemoteJob(reqCtx, args.Host, stateDir, jobID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("job %q not found on physical host %s", jobID, group.PhysicalHost)
	}
	if rec.StateDir == "" {
		rec.StateDir = stateDir
	}

	res, err := s.pool.Run(reqCtx, args.Host, buildTailLogScript(rec.StateDir, rec.JobID, rec.ContainerID, lines), "", jobCommandTimeout, false)
	if err != nil {
		return nil, err
	}
	output := res.Stdout
	if !res.StdoutTruncated {
		output = truncateOutput(output)
	}
	summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
	return jsonToolResult(jobTailResponse{
		JobID:          rec.JobID,
		PhysicalHost:   group.PhysicalHost,
		LinesRequested: lines,
		Output:         output,
		RunSummaryPath: summaryPath,
		SummaryWritten: sumOK,
		SummaryError:   sumErr,
	}, false)
}

func (s *toolService) jobList(ctx context.Context, args jobListArgs) (*mcp.CallToolResult, error) {
	mgr := s.jobMgr()
	cfg := s.pool.Snapshot()
	stateDir := resolveConfiguredStateDir(cfg)

	var targets []struct {
		alias string
		group physicalHostGroup
	}
	if strings.TrimSpace(args.Host) != "" {
		_, _, group, _, err := s.validateJobHost(ctx, args.Host, false)
		if err != nil {
			return nil, err
		}
		targets = append(targets, struct {
			alias string
			group physicalHostGroup
		}{alias: strings.TrimSpace(args.Host), group: group})
	} else {
		for _, g := range normalizePhysicalHosts(cfg) {
			if !g.HasHostAlias {
				continue
			}
			targets = append(targets, struct {
				alias string
				group physicalHostGroup
			}{alias: g.PhysicalHost, group: g})
		}
	}

	var (
		mu       sync.Mutex
		allJobs  []JobRecord
		warnings []string
		wg       sync.WaitGroup
		sem      = make(chan struct{}, fleetRefreshWorkers)
	)
	for _, tgt := range targets {
		wg.Add(1)
		go func(alias string, group physicalHostGroup) {
			defer wg.Done()
			if err := take(ctx, sem); err != nil {
				return
			}
			defer func() { <-sem }()
			listCtx := ctx
			if strings.TrimSpace(args.Host) == "" {
				n := cfg.Nodes[alias]
				if n.Via != "direct" {
					if bName, bErr := cfg.routeBastion(n); bErr != nil || !s.pool.bastionLive(bName) {
						reason := fmt.Sprintf("bastion %s not connected", bName)
						mgr.markLeaseSyncFailed(group.Key.stringKey(), reason)
						mu.Lock()
						warnings = append(warnings, fmt.Sprintf("%s: %s", group.PhysicalHost, reason))
						mu.Unlock()
						return
					}
				}
				listCtx = withNoPrompt(ctx)
			}
			recs, complete, fetchWarns, err := mgr.fetchRemoteJobs(listCtx, alias, stateDir)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				mgr.markLeaseSyncFailed(group.Key.stringKey(), err.Error())
				warnings = append(warnings, fmt.Sprintf("%s: %v", group.PhysicalHost, err))
				return
			}
			activeIDs := make(map[string]bool, len(recs))
			for _, r := range recs {
				if r.PhysicalKey == "" {
					r.PhysicalKey = group.Key.stringKey()
				}
				if r.PhysicalHost == "" {
					r.PhysicalHost = group.PhysicalHost
				}
				if r.LeaseState != "released" {
					activeIDs[r.JobID] = true
				}
				mgr.recordJob(r)
				if args.IncludeFinished || r.LeaseState != "released" {
					allJobs = append(allJobs, r)
				}
			}
			if !complete {
				for _, fw := range fetchWarns {
					warnings = append(warnings, fmt.Sprintf("%s: %s", group.PhysicalHost, fw))
				}
				mgr.markLeaseSyncFailed(group.Key.stringKey(), strings.Join(fetchWarns, "; "))
				return
			}
			// Reconcile stale active cache entries when remote job scan completed cleanly.
			physKey := group.Key.stringKey()
			mgr.mu.Lock()
			for id, existing := range mgr.jobs {
				if existing.PhysicalKey == physKey && existing.LeaseState != "released" && !activeIDs[id] {
					existing.LeaseState = "released"
					mgr.jobs[id] = existing
				}
			}
			delete(mgr.leaseSyncErr, physKey)
			mgr.leaseSyncAt[physKey] = mgr.currentTime()
			mgr.mu.Unlock()
		}(tgt.alias, tgt.group)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	slices.SortFunc(allJobs, func(a, b JobRecord) int {
		if a.CreatedAt != b.CreatedAt {
			return strings.Compare(b.CreatedAt, a.CreatedAt)
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	slices.Sort(warnings)
	if allJobs == nil {
		allJobs = []JobRecord{}
	}
	summaryPath, sumOK, sumErr := mgr.writeSummaryOutcome(cfg, mgr.currentTime())
	return jsonToolResult(jobListResponse{
		Jobs:           allJobs,
		Warnings:       warnings,
		RunSummaryPath: summaryPath,
		SummaryWritten: sumOK,
		SummaryError:   sumErr,
	}, false)
}
