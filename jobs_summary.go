package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxRecentSummaryJobs = 20

type runSummaryJob struct {
	JobID                string `json:"job_id"`
	PhysicalHost         string `json:"physical_host"`
	GPUIDs               []int  `json:"gpu_ids"`
	Owner                string `json:"owner"`
	State                string `json:"state"`
	LeaseState           string `json:"lease_state"`
	ExpiresAt            string `json:"expires_at"`
	Question             string `json:"question,omitempty"`
	AutoReclaimSupported bool   `json:"auto_reclaim_supported"`
	ResultPath           string `json:"result_path,omitempty"`
	CleanupError         string `json:"cleanup_error,omitempty"`
	OwnershipMismatch    bool   `json:"ownership_mismatch,omitempty"`
}

type runSummaryArtifact struct {
	UpdatedAt        string          `json:"updated_at"`
	Question         string          `json:"question"`
	Baseline         string          `json:"baseline"`
	ActiveJobs       []runSummaryJob `json:"active_jobs"`
	RecentJobs       []runSummaryJob `json:"recent_jobs"`
	LatestResultPath string          `json:"latest_result_path"`
	Blockers         []string        `json:"blockers"`
	StopCondition    string          `json:"stop_condition"`
}

func resolveSummaryPaths(cfg *config) (mdPath, jsonPath string) {
	if cfg != nil && strings.TrimSpace(cfg.Jobs.SummaryPath) != "" {
		p := strings.TrimSpace(cfg.Jobs.SummaryPath)
		lower := strings.ToLower(p)
		switch {
		case strings.HasSuffix(lower, ".md"):
			return p, strings.TrimSuffix(p, filepath.Ext(p)) + ".json"
		case strings.HasSuffix(lower, ".json"):
			return strings.TrimSuffix(p, filepath.Ext(p)) + ".md", p
		default:
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				return filepath.Join(p, "run-summary.md"), filepath.Join(p, "run-summary.json")
			}
			if filepath.Ext(p) == "" {
				return filepath.Join(p, "run-summary.md"), filepath.Join(p, "run-summary.json")
			}
			base := strings.TrimSuffix(p, filepath.Ext(p))
			return base + ".md", base + ".json"
		}
	}
	baseDir := "."
	if cfg != nil && strings.TrimSpace(cfg.ConfigPath) != "" {
		baseDir = filepath.Dir(cfg.ConfigPath)
	}
	return filepath.Join(baseDir, "run-summary.md"), filepath.Join(baseDir, "run-summary.json")
}

func atomicWriteArtifact(filename string, data []byte) error {
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".run-summary-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filename)
}

func formatIntList(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func buildRunSummaryArtifact(records []JobRecord, now time.Time) runSummaryArtifact {
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b JobRecord) int {
		ta := a.UpdatedAt
		if ta == "" {
			ta = a.CreatedAt
		}
		tb := b.UpdatedAt
		if tb == "" {
			tb = b.CreatedAt
		}
		if ta != tb {
			return strings.Compare(tb, ta) // newest first
		}
		return strings.Compare(b.JobID, a.JobID)
	})

	artifact := runSummaryArtifact{
		UpdatedAt:  now.UTC().Format(time.RFC3339),
		ActiveJobs: []runSummaryJob{},
		RecentJobs: []runSummaryJob{},
		Blockers:   []string{},
	}

	// Prefer active jobs for question/baseline/stop_condition/result_path, then fall back to recent.
	pickField := func(extract func(JobRecord) string) string {
		for _, r := range sorted {
			if r.LeaseState != "released" {
				if v := strings.TrimSpace(extract(r)); v != "" {
					return v
				}
			}
		}
		for _, r := range sorted {
			if v := strings.TrimSpace(extract(r)); v != "" {
				return v
			}
		}
		return ""
	}
	artifact.Question = pickField(func(r JobRecord) string { return r.Question })
	artifact.Baseline = pickField(func(r JobRecord) string { return r.Baseline })
	artifact.StopCondition = pickField(func(r JobRecord) string { return r.StopCondition })
	artifact.LatestResultPath = pickField(func(r JobRecord) string { return r.ResultPath })

	for _, r := range sorted {
		item := runSummaryJob{
			JobID:                r.JobID,
			PhysicalHost:         r.PhysicalHost,
			GPUIDs:               slices.Clone(r.GPUIDs),
			Owner:                r.Owner,
			State:                r.State,
			LeaseState:           r.LeaseState,
			ExpiresAt:            r.ExpiresAt,
			Question:             r.Question,
			AutoReclaimSupported: r.AutoReclaimSupported,
			ResultPath:           r.ResultPath,
			CleanupError:         r.CleanupError,
			OwnershipMismatch:    r.OwnershipMismatch,
		}
		if r.LeaseState != "released" {
			artifact.ActiveJobs = append(artifact.ActiveJobs, item)
		} else if len(artifact.RecentJobs) < maxRecentSummaryJobs {
			artifact.RecentJobs = append(artifact.RecentJobs, item)
		}

		if r.OwnershipMismatch {
			artifact.Blockers = append(artifact.Blockers, fmt.Sprintf(
				"ownership_mismatch on %s (%s GPUs %s): %s",
				r.JobID, r.PhysicalHost, formatIntList(r.GPUIDs), nonEmptyString(r.CleanupError, "container ownership mismatch; refused to stop"),
			))
		} else if r.State == "cleanup_pending" || r.LeaseState == "cleanup_pending" {
			artifact.Blockers = append(artifact.Blockers, fmt.Sprintf(
				"cleanup_pending on %s (%s GPUs %s): %s",
				r.JobID, r.PhysicalHost, formatIntList(r.GPUIDs), nonEmptyString(r.CleanupError, "GPU release not verified"),
			))
		}
		if r.LeaseState == "active" && !r.AutoReclaimSupported && (r.State == "running" || r.State == "starting") {
			artifact.Blockers = append(artifact.Blockers, fmt.Sprintf(
				"auto_reclaim_unsupported on %s (%s GPUs %s): host has no systemd-run or sentinel; manual stop required before %s",
				r.JobID, r.PhysicalHost, formatIntList(r.GPUIDs), r.ExpiresAt,
			))
		}
	}
	return artifact
}

func renderRunSummaryMarkdown(a runSummaryArtifact) string {
	var b strings.Builder
	b.WriteString("# Run Summary\n\n")
	fmt.Fprintf(&b, "- **Updated At**: %s\n", a.UpdatedAt)
	fmt.Fprintf(&b, "- **Question**: %s\n", nonEmptyString(a.Question, "(unspecified)"))
	fmt.Fprintf(&b, "- **Baseline**: %s\n", nonEmptyString(a.Baseline, "(unspecified)"))
	fmt.Fprintf(&b, "- **Latest Result Path**: %s\n", nonEmptyString(a.LatestResultPath, "(none)"))
	fmt.Fprintf(&b, "- **Stop Condition**: %s\n\n", nonEmptyString(a.StopCondition, "(unspecified)"))

	b.WriteString("## Active / Blocking Jobs\n\n")
	if len(a.ActiveJobs) == 0 {
		b.WriteString("(none)\n\n")
	} else {
		b.WriteString("| job_id | physical_host | gpu_ids | owner | state | lease_state | expires_at | auto_reclaim |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, j := range a.ActiveJobs {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %t |\n",
				j.JobID, j.PhysicalHost, formatIntList(j.GPUIDs), j.Owner, j.State, j.LeaseState, j.ExpiresAt, j.AutoReclaimSupported)
		}
		b.WriteString("\n")
	}

	b.WriteString("## Blockers\n\n")
	if len(a.Blockers) == 0 {
		b.WriteString("(none)\n\n")
	} else {
		for _, blk := range a.Blockers {
			fmt.Fprintf(&b, "- %s\n", blk)
		}
		b.WriteString("\n")
	}

	if len(a.RecentJobs) > 0 {
		b.WriteString("## Recent Finished Jobs\n\n")
		b.WriteString("| job_id | physical_host | gpu_ids | owner | state | lease_state | expires_at | auto_reclaim |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, j := range a.RecentJobs {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %t |\n",
				j.JobID, j.PhysicalHost, formatIntList(j.GPUIDs), j.Owner, j.State, j.LeaseState, j.ExpiresAt, j.AutoReclaimSupported)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func nonEmptyString(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}

func (m *jobManager) writeRunSummary(cfg *config, now time.Time) (string, error) {
	m.summaryMu.Lock()
	defer m.summaryMu.Unlock()

	m.mu.RLock()
	records := make([]JobRecord, 0, len(m.jobs))
	for _, r := range m.jobs {
		records = append(records, r)
	}
	m.mu.RUnlock()

	mdPath, jsonPath := resolveSummaryPaths(cfg)
	// Avoid clobbering an existing non-empty summary from an empty process-local cache after cold restart.
	if len(records) == 0 {
		if existingRaw, err := os.ReadFile(jsonPath); err == nil && len(existingRaw) > 0 {
			var prev runSummaryArtifact
			if json.Unmarshal(existingRaw, &prev) == nil && (len(prev.ActiveJobs) > 0 || len(prev.RecentJobs) > 0 || len(prev.Blockers) > 0) {
				return mdPath, nil
			}
		}
	}

	artifact := buildRunSummaryArtifact(records, now)

	jsonBytes, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		return mdPath, err
	}
	jsonBytes = append(jsonBytes, '\n')
	if err := atomicWriteArtifact(jsonPath, jsonBytes); err != nil {
		return mdPath, err
	}
	if err := atomicWriteArtifact(mdPath, []byte(renderRunSummaryMarkdown(artifact))); err != nil {
		return mdPath, err
	}
	return mdPath, nil
}

// loadSummaryJobsForDisplay reads previously persisted run-summary.json records on cold startup
// so the desktop UI immediately surfaces active or pending-cleanup experiments before the first poll.
func loadSummaryJobsForDisplay(cfg *config) []JobRecord {
	_, jsonPath := resolveSummaryPaths(cfg)
	raw, err := os.ReadFile(jsonPath)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var art runSummaryArtifact
	if err := json.Unmarshal(raw, &art); err != nil {
		return nil
	}
	all := append(slices.Clone(art.ActiveJobs), art.RecentJobs...)
	out := make([]JobRecord, 0, len(all))
	for _, j := range all {
		q := j.Question
		if strings.TrimSpace(q) == "" && len(all) == 1 {
			q = art.Question
		}
		out = append(out, JobRecord{
			JobID:                j.JobID,
			PhysicalHost:         j.PhysicalHost,
			GPUIDs:               slices.Clone(j.GPUIDs),
			Owner:                j.Owner,
			State:                j.State,
			LeaseState:           j.LeaseState,
			ExpiresAt:            j.ExpiresAt,
			AutoReclaimSupported: j.AutoReclaimSupported,
			OwnershipMismatch:    j.OwnershipMismatch,
			CleanupError:         j.CleanupError,
			Question:             q,
		})
	}
	return out
}
