package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type mockContainer struct {
	ID           string
	Name         string
	StartedAt    string
	Running      bool
	ExitCode     int
	PID          int
	TopPIDs      []int
	LabelJobID   string
	RestartCount int
	Logs         string
	Removed      bool
}

type mockGPUCardState struct {
	Index    int
	UsedMiB  int
	TotalMiB int
	UsedPct  int
}

type mockGPUProcState struct {
	PID         int
	Cards       []int
	UsedMiB     int
	User        string
	ContainerID string
	Container   string
	Command     string
}

type mockRemoteHost struct {
	mu                 sync.Mutex
	listener           net.Listener
	key, trust         string
	jobs               map[string]JobRecord // jobID -> persisted remote JSON
	reclaimScripts     map[string]string    // jobID -> reclaim script content
	logs               map[string]string    // jobID -> persisted log file
	containersByID     map[string]*mockContainer
	containersByName   map[string]*mockContainer
	cards              []mockGPUCardState
	gpuProcs           []mockGPUProcState
	alivePIDs          map[int]bool
	listeningPorts     map[int]bool
	preExistingPorts   map[int]bool
	safeguardMode      string // "systemd-user" | "systemd-system" | "sentinel" | "none"
	armedUnits         []string
	canceledUnits      []string
	canceledPIDs       []int
	commandLog         []string
	stoppedIDs         []string
	dockerRunCount     int
	nextCID            int
	nextPID            int
	dropOnLaunch       bool // simulates SSH disconnect right AFTER container starts on remote host
	timeoutOnLaunch    bool // simulates GNU timeout (exit 124 without __RMCP_DOCKER_RUN_FAILED__) AFTER container starts
	failNextDocker     bool
	dockerInspectErr   string // simulates Docker daemon error on inspect
	dockerVerifyErr    string // simulates Docker daemon error on verify
	portErrOnVerify    bool   // simulates missing ss/netstat on verify
	corruptReserveFile string // simulates a corrupt JSON file during reserve
	percentOnlyGPU     bool   // emits __HY_PCT__ instead of __HY_CSV__
	leakVRAMOnStop     bool   // leaves VRAM elevated after container stop
	keepPortOnStop     bool   // leaves job port listening after container stop
	keepPIDOnStop      bool   // leaves job PID alive after container stop
	onContainerStart   func(c *mockContainer, jobID string)
}

func startMockRemoteHost(t *testing.T) *mockRemoteHost {
	t.Helper()
	m := &mockRemoteHost{
		jobs:             map[string]JobRecord{},
		reclaimScripts:   map[string]string{},
		logs:             map[string]string{},
		containersByID:   map[string]*mockContainer{},
		containersByName: map[string]*mockContainer{},
		cards: []mockGPUCardState{
			{Index: 0, UsedMiB: 4, TotalMiB: 98288},
			{Index: 1, UsedMiB: 4, TotalMiB: 98288},
			{Index: 2, UsedMiB: 4, TotalMiB: 98288},
			{Index: 3, UsedMiB: 4, TotalMiB: 98288},
		},
		alivePIDs:        map[int]bool{},
		listeningPorts:   map[int]bool{},
		preExistingPorts: map[int]bool{},
		safeguardMode:    "systemd-user",
		nextCID:          1000,
		nextPID:          5000,
	}

	listener := loopbackListener(t)
	keyPath := writePrivateKey(t)
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := newSigner(t)
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if string(k.Marshal()) != string(clientKey.PublicKey().Marshal()) {
				return nil, fmt.Errorf("unexpected key")
			}
			return nil, nil
		},
	}
	srvCfg.AddHostKey(hostKey)

	trust := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(listener.Addr().String())}, hostKey.PublicKey())
	fixtureFile(t, trust, []byte(line+"\n"))

	m.listener = listener
	m.key = keyPath
	m.trust = trust

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go m.serveSSH(conn, srvCfg)
		}
	}()
	return m
}

func (m *mockRemoteHost) hostPort(t *testing.T) (string, uint16) {
	t.Helper()
	h, pStr, err := net.SplitHostPort(m.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.ParseUint(pStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return h, uint16(p)
}

func (m *mockRemoteHost) serveSSH(conn net.Conn, cfg *ssh.ServerConfig) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			_ = ch.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		stream, requests, err := ch.Accept()
		if err != nil {
			return
		}
		go func(stream ssh.Channel, requests <-chan *ssh.Request) {
			defer stream.Close()
			for req := range requests {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				var payload struct{ Command string }
				if ssh.Unmarshal(req.Payload, &payload) != nil {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				stdinBytes, _ := io.ReadAll(stream)
				stdout, stderr, code, drop := m.handleCommand(payload.Command, string(stdinBytes))
				if drop {
					// Simulate abrupt SSH drop without exit-status.
					_ = stream.Close()
					return
				}
				if stdout != "" {
					_, _ = io.WriteString(stream, stdout)
				}
				if stderr != "" {
					_, _ = io.WriteString(stream.Stderr(), stderr)
				}
				_, _ = stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
				return
			}
		}(stream, requests)
	}
}

func extractQuotedArgAfter(cmd, flag string) string {
	idx := strings.Index(cmd, flag)
	if idx < 0 {
		return ""
	}
	rest := cmd[idx+len(flag):]
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, "'") {
		rest = rest[1:]
		if end := strings.Index(rest, "'"); end >= 0 {
			return rest[:end]
		}
	}
	fields := strings.Fields(rest)
	if len(fields) > 0 {
		return fields[0]
	}
	return ""
}

func (m *mockRemoteHost) renderGPUProbe() string {
	var b strings.Builder
	if m.percentOnlyGPU {
		b.WriteString("__HY_PCT__\n")
		for _, c := range m.cards {
			fmt.Fprintf(&b, "HCU[%d]\t\t: HCU memory use (%%): %d\n", c.Index, c.UsedPct)
		}
	} else {
		b.WriteString("__HY_CSV__\n")
		b.WriteString("device,vram Total Memory (MiB),vram Total Used Memory (MiB)\n")
		for _, c := range m.cards {
			fmt.Fprintf(&b, "card%d,%d,%d\n", c.Index, c.TotalMiB, c.UsedMiB)
		}
	}
	if len(m.gpuProcs) > 0 {
		b.WriteString("__GPU_HY_PROCS__\n")
		for _, p := range m.gpuProcs {
			fmt.Fprintf(&b, "PID: %d\n", p.PID)
			fmt.Fprintf(&b, "HCU Index: %s\n", joinIntsCSV(p.Cards))
			fmt.Fprintf(&b, "VRAM USED(MiB): %d\n", p.UsedMiB)
		}
		b.WriteString("__GPU_PS__\n")
		for _, p := range m.gpuProcs {
			fmt.Fprintf(&b, "%d\t%s\t%s\t%s\n", p.PID, p.User, p.ContainerID, p.Command)
		}
		hasDocker := false
		for _, p := range m.gpuProcs {
			if p.ContainerID != "" {
				hasDocker = true
				break
			}
		}
		if hasDocker {
			b.WriteString("__GPU_DOCKER__\n")
			seen := map[string]bool{}
			for _, p := range m.gpuProcs {
				if p.ContainerID == "" || seen[p.ContainerID] {
					continue
				}
				seen[p.ContainerID] = true
				fmt.Fprintf(&b, "%s\t/%s\t%s\t\t\n", p.ContainerID, p.Container, p.User)
			}
		}
	}
	return b.String()
}

func (m *mockRemoteHost) handleCommand(wrapped, stdin string) (stdout, stderr string, code int, drop bool) {
	// Unwrap commandTimeout single-quoted inner command when present.
	cmd := wrapped
	cmd = strings.ReplaceAll(cmd, `'"'"'`, `'`)

	m.mu.Lock()
	defer m.mu.Unlock()

	switch {
	case strings.Contains(cmd, jobMarkerReserved) && strings.Contains(cmd, jobMarkerConflict):
		m.commandLog = append(m.commandLog, "reserve_lease")
		if m.corruptReserveFile != "" {
			return fmt.Sprintf("%s %s\n", jobMarkerCorrupt, m.corruptReserveFile), "", 0, false
		}
		var incoming JobRecord
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdin)), &incoming); err != nil {
			return "", "bad incoming json: " + err.Error(), 1, false
		}
		wantSet := map[int]bool{}
		for _, g := range incoming.GPUIDs {
			wantSet[g] = true
		}
		var conflicts []string
		for _, existing := range m.jobs {
			if existing.LeaseState == "released" {
				continue
			}
			overlap := false
			for _, g := range existing.GPUIDs {
				if wantSet[g] {
					overlap = true
					break
				}
			}
			if overlap {
				raw, _ := json.Marshal(existing)
				conflicts = append(conflicts, string(raw))
			}
		}
		if len(conflicts) > 0 {
			return jobMarkerConflict + "\n" + strings.Join(conflicts, "\n"+jobMarkerFileSep+"\n") + "\n", "", 0, false
		}
		m.jobs[incoming.JobID] = incoming
		return jobMarkerReserved + "\n", "", 0, false

	case strings.Contains(cmd, jobMarkerWritten):
		m.commandLog = append(m.commandLog, "write_job")
		var rec JobRecord
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdin)), &rec); err != nil {
			return "", "bad job json: " + err.Error(), 1, false
		}
		m.jobs[rec.JobID] = rec
		return jobMarkerWritten + "\n", "", 0, false

	case strings.Contains(cmd, jobMarkerJobJSON) && strings.Contains(cmd, jobMarkerNotFound):
		m.commandLog = append(m.commandLog, "read_job")
		for id, rec := range m.jobs {
			if strings.Contains(cmd, id+".json") || strings.Contains(cmd, "'"+id+"'") {
				raw, _ := json.MarshalIndent(rec, "", "  ")
				return jobMarkerJobJSON + "\n" + string(raw) + "\n", "", 0, false
			}
		}
		return jobMarkerNotFound + "\n", "", 0, false

	case strings.Contains(cmd, "RMCP_ACT_PY"):
		// Active leases bounded scan (Item 14)
		m.commandLog = append(m.commandLog, "list_active_leases")
		if m.corruptReserveFile != "" {
			return fmt.Sprintf("%s %s\n", jobMarkerCorrupt, m.corruptReserveFile), "", 0, false
		}
		var parts []string
		for _, rec := range m.jobs {
			if rec.LeaseState == "released" {
				continue
			}
			compact := map[string]any{
				"job_id":        rec.JobID,
				"physical_host": rec.PhysicalHost,
				"gpu_ids":       rec.GPUIDs,
				"state":         rec.State,
				"lease_state":   rec.LeaseState,
				"owner":         rec.Owner,
				"expires_at":    rec.ExpiresAt,
			}
			raw, _ := json.Marshal(compact)
			parts = append(parts, string(raw))
		}
		if len(parts) == 0 {
			return jobMarkerEmpty + "\n", "", 0, false
		}
		return strings.Join(parts, "\n"+jobMarkerFileSep+"\n") + "\n", "", 0, false

	case strings.Contains(cmd, jobMarkerEmpty) && strings.Contains(cmd, jobMarkerFileSep):
		m.commandLog = append(m.commandLog, "list_jobs")
		if len(m.jobs) == 0 && m.corruptReserveFile == "" {
			return jobMarkerEmpty + "\n", "", 0, false
		}
		var parts []string
		for _, rec := range m.jobs {
			raw, _ := json.Marshal(rec)
			parts = append(parts, string(raw))
		}
		if m.corruptReserveFile != "" {
			parts = append(parts, "{broken json")
		}
		return strings.Join(parts, "\n"+jobMarkerFileSep+"\n") + "\n", "", 0, false

	case strings.Contains(cmd, jobMarkerPortsOpen) && strings.Contains(cmd, jobMarkerPortsErr):
		m.commandLog = append(m.commandLog, "probe_ports")
		var open []string
		for pt := range m.preExistingPorts {
			if m.preExistingPorts[pt] {
				open = append(open, strconv.Itoa(pt))
			}
		}
		return fmt.Sprintf("%s %s\n", jobMarkerPortsOpen, strings.Join(open, " ")), "", 0, false

	case strings.Contains(cmd, jobMarkerSafeguard):
		m.commandLog = append(m.commandLog, "arm_safeguard")
		unit := extractQuotedArgAfter(cmd, "_unit=")
		jobID := strings.TrimPrefix(unit, "rmcp-reclaim-")
		m.reclaimScripts[jobID] = stdin
		switch m.safeguardMode {
		case "systemd-user":
			m.armedUnits = append(m.armedUnits, unit)
			return fmt.Sprintf("%s systemd-user %s\n", jobMarkerSafeguard, unit), "", 0, false
		case "systemd-system":
			m.armedUnits = append(m.armedUnits, unit)
			return fmt.Sprintf("%s systemd-system %s\n", jobMarkerSafeguard, unit), "", 0, false
		case "sentinel":
			spid := 8800 + len(m.armedUnits)
			m.armedUnits = append(m.armedUnits, fmt.Sprintf("sentinel:%d", spid))
			return fmt.Sprintf("%s sentinel %d\n", jobMarkerSafeguard, spid), "", 0, false
		default:
			return fmt.Sprintf("%s none 0\n", jobMarkerSafeguard), "", 0, false
		}

	case strings.Contains(cmd, "systemctl") || strings.Contains(cmd, "kill -TERM"):
		m.commandLog = append(m.commandLog, "cancel_safeguard")
		m.canceledUnits = append(m.canceledUnits, cmd)
		return "", "", 0, false

	case strings.Contains(cmd, jobMarkerCID) && strings.Contains(cmd, "docker run -d"):
		m.commandLog = append(m.commandLog, "docker_run")
		if m.failNextDocker {
			m.failNextDocker = false
			return fmt.Sprintf("%s 125\n", jobMarkerDockerRunFailed), "docker: image pull failed", 125, false
		}
		m.dockerRunCount++
		m.nextCID++
		m.nextPID++
		cid := fmt.Sprintf("ctr%012d", m.nextCID)
		pid := m.nextPID
		cname := extractQuotedArgAfter(cmd, "--name ")
		jobID := strings.TrimPrefix(cname, "rmcp-")
		startedAt := "2026-12-22T12:00:01.123456Z"
		ctr := &mockContainer{
			ID:         cid,
			Name:       cname,
			StartedAt:  startedAt,
			Running:    true,
			ExitCode:   0,
			PID:        pid,
			TopPIDs:    []int{pid},
			LabelJobID: jobID,
			Logs:       fmt.Sprintf("line1 job %s started\nline2 running\n", jobID),
		}
		m.containersByID[cid] = ctr
		m.containersByName[cname] = ctr
		m.alivePIDs[pid] = true

		// Simulate GPU VRAM & PID occupancy on job's allocated GPUs.
		if rec, ok := m.jobs[jobID]; ok {
			for _, gid := range rec.GPUIDs {
				for i := range m.cards {
					if m.cards[i].Index == gid {
						m.cards[i].UsedMiB += 40000
						m.cards[i].UsedPct += 60
					}
				}
			}
			m.gpuProcs = append(m.gpuProcs, mockGPUProcState{
				PID:         pid,
				Cards:       slices.Clone(rec.GPUIDs),
				UsedMiB:     40000,
				User:        rec.Owner,
				ContainerID: cid,
				Container:   cname,
				Command:     rec.Command,
			})
			for _, pt := range rec.Ports {
				m.listeningPorts[pt] = true
			}
		}
		if m.onContainerStart != nil {
			m.onContainerStart(ctr, jobID)
		}
		if m.dropOnLaunch {
			m.dropOnLaunch = false
			return "", "", 0, true
		}
		if m.timeoutOnLaunch {
			m.timeoutOnLaunch = false
			return "", "timed out", 124, false
		}
		// Match real buildDockerLaunchScript: persist running metadata atomically under per-job lock!
		if rec, ok := m.jobs[jobID]; ok {
			rec.ContainerID = ctr.ID
			rec.ContainerStartedAt = ctr.StartedAt
			rec.ContainerPID = ctr.PID
			rec.ContainerPIDs = mergePIDs(rec.ContainerPIDs, ctr.PID, ctr.TopPIDs)
			rec.State = "running"
			rec.LeaseState = "active"
			m.jobs[jobID] = rec
		}
		var out strings.Builder
		fmt.Fprintf(&out, "%s %s\n", jobMarkerCID, cid)
		fmt.Fprintf(&out, "%s %s|%s|%d|%t|%d|%d\n", jobMarkerInspect, ctr.ID, ctr.StartedAt, ctr.PID, ctr.Running, ctr.ExitCode, ctr.RestartCount)
		fmt.Fprintf(&out, "%s %d\n", jobMarkerTop, ctr.PID)
		return out.String(), "", 0, false

	case (strings.Contains(cmd, jobMarkerByID) || strings.Contains(cmd, jobMarkerByIDMissing)) && strings.Contains(cmd, jobMarkerByName):
		m.commandLog = append(m.commandLog, "inspect_container")
		if m.dockerInspectErr != "" {
			return fmt.Sprintf("%s %s\n", jobMarkerDockerErr, m.dockerInspectErr), "", 0, false
		}
		var out strings.Builder
		var matchedByID, matchedByName *mockContainer
		for id, c := range m.containersByID {
			if !c.Removed && strings.Contains(cmd, "'"+id+"'") {
				matchedByID = c
				break
			}
		}
		for name, c := range m.containersByName {
			if !c.Removed && strings.Contains(cmd, "'"+name+"'") {
				matchedByName = c
				break
			}
		}
		if matchedByID != nil {
			fmt.Fprintf(&out, "%s %s|/%s|%s|%t|%d|%d|%s|%d\n",
				jobMarkerByID, matchedByID.ID, matchedByID.Name, matchedByID.StartedAt, matchedByID.Running, matchedByID.ExitCode, matchedByID.PID, matchedByID.LabelJobID, matchedByID.RestartCount)
		} else {
			fmt.Fprintf(&out, "%s\n", jobMarkerByIDMissing)
		}
		if matchedByName != nil {
			fmt.Fprintf(&out, "%s %s|/%s|%s|%t|%d|%d|%s|%d\n",
				jobMarkerByName, matchedByName.ID, matchedByName.Name, matchedByName.StartedAt, matchedByName.Running, matchedByName.ExitCode, matchedByName.PID, matchedByName.LabelJobID, matchedByName.RestartCount)
		} else {
			fmt.Fprintf(&out, "%s\n", jobMarkerByNameMiss)
		}
		topTarget := matchedByID
		if topTarget == nil {
			topTarget = matchedByName
		}
		if topTarget != nil && topTarget.Running {
			pidStrs := make([]string, len(topTarget.TopPIDs))
			for i, p := range topTarget.TopPIDs {
				pidStrs[i] = strconv.Itoa(p)
			}
			fmt.Fprintf(&out, "%s %s\n", jobMarkerTop, strings.Join(pidStrs, " "))
		} else {
			fmt.Fprintf(&out, "%s\n", jobMarkerTop)
		}
		return out.String(), "", 0, false

	case strings.Contains(cmd, jobMarkerStopDone):
		m.commandLog = append(m.commandLog, "docker_stop")
		cid := extractQuotedArgAfter(cmd, "_cid=")
		if c, ok := m.containersByID[cid]; ok && !c.Removed {
			m.stoppedIDs = append(m.stoppedIDs, cid)
			jobID := strings.TrimPrefix(c.Name, "rmcp-")
			m.logs[jobID] = c.Logs
			c.Running = false
			if strings.Contains(cmd, "docker rm -f") {
				c.Removed = true
				if m.containersByName[c.Name] == c {
					delete(m.containersByName, c.Name)
				}
			}
			m.releaseContainerResourcesLocked(c, jobID)
		}
		return jobMarkerStopDone + "\n", "", 0, false

	case strings.Contains(cmd, jobMarkerVerifyCtr) && strings.Contains(cmd, jobMarkerVerifyGPU):
		m.commandLog = append(m.commandLog, "verify_release")
		var out strings.Builder
		ctrState := "GONE"
		if m.dockerVerifyErr != "" {
			ctrState = "ERROR " + m.dockerVerifyErr
		} else {
			for id, c := range m.containersByID {
				if strings.Contains(cmd, "'"+id+"'") && !c.Removed {
					if c.Running {
						ctrState = "true"
					} else {
						ctrState = "false"
					}
					break
				}
			}
		}
		fmt.Fprintf(&out, "%s %s\n", jobMarkerVerifyCtr, ctrState)

		var stillAlive []string
		if idx := strings.Index(cmd, "for _p in "); idx >= 0 {
			rest := cmd[idx+len("for _p in "):]
			if end := strings.Index(rest, ";"); end >= 0 {
				for _, f := range strings.Fields(rest[:end]) {
					if pid, err := strconv.Atoi(f); err == nil && m.alivePIDs[pid] {
						stillAlive = append(stillAlive, f)
					}
				}
			}
		}
		fmt.Fprintf(&out, "%s %s\n", jobMarkerVerifyPIDs, strings.Join(stillAlive, " "))

		if m.portErrOnVerify {
			fmt.Fprintf(&out, "%s ERROR: neither ss nor netstat succeeded\n", jobMarkerVerifyPorts)
		} else {
			var stillPorts []string
			if idx := strings.Index(cmd, "_check_job_ports '"); idx >= 0 {
				rest := cmd[idx+len("_check_job_ports '"):]
				if end := strings.Index(rest, "'"); end >= 0 {
					for _, f := range strings.Fields(rest[:end]) {
						if pt, err := strconv.Atoi(f); err == nil && m.listeningPorts[pt] && !m.preExistingPorts[pt] {
							stillPorts = append(stillPorts, f)
						}
					}
				}
			}
			fmt.Fprintf(&out, "%s %s\n", jobMarkerVerifyPorts, strings.Join(stillPorts, " "))
		}

		fmt.Fprintf(&out, "%s\n%s%s 0\n", jobMarkerVerifyGPU, m.renderGPUProbe(), jobMarkerVerifyGPUEnd)
		return out.String(), "", 0, false

	case strings.Contains(cmd, "docker logs --tail"):
		m.commandLog = append(m.commandLog, "tail_logs")
		cid := extractQuotedArgAfter(cmd, "_cid=")
		var text string
		if c, ok := m.containersByID[cid]; ok && !c.Removed {
			text = c.Logs
		} else {
			for id, lg := range m.logs {
				if strings.Contains(cmd, id) {
					text = lg
					break
				}
			}
		}
		if text == "" {
			text = "(no logs available)\n"
		}
		return text, "", 0, false

	case strings.Contains(cmd, "__HY_CSV__") || strings.Contains(cmd, "nvidia-smi"):
		m.commandLog = append(m.commandLog, "gpu_probe")
		return m.renderGPUProbe(), "", 0, false

	default:
		return "", "", 0, false
	}
}

func (m *mockRemoteHost) releaseContainerResourcesLocked(c *mockContainer, jobID string) {
	if !m.keepPIDOnStop {
		delete(m.alivePIDs, c.PID)
		for _, p := range c.TopPIDs {
			delete(m.alivePIDs, p)
		}
		filtered := m.gpuProcs[:0]
		for _, gp := range m.gpuProcs {
			if gp.PID != c.PID && !slices.Contains(c.TopPIDs, gp.PID) {
				filtered = append(filtered, gp)
			}
		}
		m.gpuProcs = filtered
	}
	if rec, ok := m.jobs[jobID]; ok {
		if !m.leakVRAMOnStop {
			for _, gid := range rec.GPUIDs {
				for i := range m.cards {
					if m.cards[i].Index == gid {
						if base, has := rec.PreStartVRAMMiB[gid]; has {
							m.cards[i].UsedMiB = base
						} else if m.cards[i].UsedMiB >= 40000 {
							m.cards[i].UsedMiB -= 40000
						}
						if basePct, has := rec.PreStartVRAMPct[gid]; has {
							m.cards[i].UsedPct = basePct
						} else if m.cards[i].UsedPct >= 60 {
							m.cards[i].UsedPct -= 60
						}
					}
				}
			}
		}
		if !m.keepPortOnStop {
			for _, pt := range rec.Ports {
				delete(m.listeningPorts, pt)
			}
		}
	}
}

func newJobTestService(t *testing.T, mock *mockRemoteHost, extraNodes map[string]node) (*toolService, string) {
	t.Helper()
	h, p := mock.hostPort(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	nodes := map[string]node{
		"bw63": {
			Via: "direct", Address: h, Port: p, User: "fixture", Auth: "key",
			Key: mock.key, KnownHosts: mock.trust, Access: "full",
		},
		"bw63-dev": {
			Via: "direct", Address: h, Port: p, User: "fixture", Auth: "key",
			Key: mock.key, KnownHosts: mock.trust, Access: "full",
		},
		"bw63-ro": {
			Via: "direct", Address: h, Port: p, User: "fixture", Auth: "key",
			Key: mock.key, KnownHosts: mock.trust, Access: "read_only",
		},
	}
	for k, v := range extraNodes {
		nodes[k] = v
	}
	cfg := &config{
		ConfigPath: cfgPath,
		Daemon:     daemonConfig{Port: 8765, ConnectTimeout: 10, GPUPollInterval: 300},
		Bastions: map[string]bastionConfig{
			"jump": {Host: h, Port: p, User: "fixture", Auth: "key", Key: mock.key, KnownHosts: mock.trust},
		},
		Nodes: nodes,
	}
	cfg.Hosts.Allowed = []string{"*"}
	pool := newPool(cfg, nil)
	t.Cleanup(pool.Reset)
	svc := &toolService{pool: pool, configFile: cfgPath, timeout: 10 * time.Second}
	_ = svc.jobMgr()
	return svc, dir
}

func decodeJobResult(t *testing.T, res *mcp.CallToolResult) jobToolResponse {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatal("empty CallToolResult")
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	var out jobToolResponse
	if err := json.Unmarshal([]byte(txt), &out); err != nil {
		t.Fatalf("failed to decode jobToolResponse: %v\nraw:\n%s", err, txt)
	}
	return out
}

func TestJobScopeBoundaryAndArgValidation(t *testing.T) {
	mock := startMockRemoteHost(t)
	svc, _ := newJobTestService(t, mock, map[string]node{
		"hop-host": {Via: "hop", Bastion: "jump", Node: "nmz28", Access: "full"},
		"hop-ctr":  {Via: "hop", Bastion: "jump", Node: "nmz28", Container: "my-box", Access: "full"},
	})
	ctx := context.Background()

	// 1. Reject read_only host on job_start
	if _, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63-ro", Image: "img:1", Command: "echo hi", GPUIDs: []int{0}}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read_only rejection, got: %v", err)
	}

	// 2. Reject container-mapped host alias with physical host hint
	if _, err := svc.jobStart(ctx, jobStartArgs{Host: "hop-ctr", Image: "img:1", Command: "echo hi", GPUIDs: []int{0}}); err == nil || !strings.Contains(err.Error(), "hop-host") {
		t.Fatalf("expected container rejection with physical host hint 'hop-host', got: %v", err)
	}
	if _, err := svc.jobStatus(ctx, jobStatusArgs{Host: "hop-ctr", JobID: "job-1"}); err == nil || !strings.Contains(err.Error(), "hop-host") {
		t.Fatalf("expected job_status container rejection with hint, got: %v", err)
	}

	// 3. Reject invalid gpu_ids, ttl, gpu_mode, and forbidden docker_args
	badCases := []struct {
		name string
		args jobStartArgs
	}{
		{"empty gpu_ids", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: nil}},
		{"negative gpu_id", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{-1}}},
		{"duplicate gpu_id", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{1, 1}}},
		{"ttl too high", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, TTLSeconds: 99999}},
		{"bad gpu_mode", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, GPUMode: "tpu"}},
		{"override --name", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, DockerArgs: []string{"--name", "hijack"}}},
		{"override -d", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, DockerArgs: []string{"-d"}}},
		{"override -itd", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, DockerArgs: []string{"-itd"}}},
		{"override --cidfile", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, DockerArgs: []string{"--cidfile=/tmp/x"}}},
		{"override reserved label", jobStartArgs{Host: "bw63", Image: "img:1", Command: "echo", GPUIDs: []int{0}, DockerArgs: []string{"--label", "remote_mcp.job_id=fake"}}},
	}
	for _, tc := range badCases {
		if _, err := svc.jobStart(ctx, tc.args); err == nil {
			t.Errorf("case %q: expected validation error, got nil", tc.name)
		}
	}
}

// Acceptance Case 1: Two Agents concurrently request overlapping GPUs on the same physical host via DIFFERENT aliases.
func TestJobAcceptance1_ConcurrentOverlappingGPULeaseAcrossAliases(t *testing.T) {
	mock := startMockRemoteHost(t)
	svc, _ := newJobTestService(t, mock, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type outcome struct {
		res *mcp.CallToolResult
		err error
	}
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	startBarrier := make(chan struct{})

	reqs := []jobStartArgs{
		{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0, 1}, Owner: "agy"},
		{Host: "bw63-dev", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{1, 2}, Owner: "codex"},
	}
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-startBarrier
			res, err := svc.jobStart(ctx, reqs[i])
			results[i] = outcome{res: res, err: err}
		}(i)
	}
	close(startBarrier)
	wg.Wait()

	var winners, conflicts int
	var winnerID string
	for _, r := range results {
		if r.err != nil {
			t.Fatalf("unexpected transport error: %v", r.err)
		}
		txt := r.res.Content[0].(*mcp.TextContent).Text
		if !r.res.IsError {
			winners++
			got := decodeJobResult(t, r.res)
			winnerID = got.Job.JobID
			if got.Job.LeaseState != "active" || got.Job.State != "running" {
				t.Fatalf("winner job unexpected state: %+v", got.Job)
			}
		} else {
			conflicts++
			var cf jobConflictResponse
			if err := json.Unmarshal([]byte(txt), &cf); err != nil {
				t.Fatalf("conflict response not structured JSON: %v\n%s", err, txt)
			}
			if !cf.Conflict || len(cf.ConflictingJobs) != 1 || cf.ConflictingJobs[0].JobID == "" || cf.ConflictingJobs[0].ExpiresAt == "" || len(cf.ConflictingJobs[0].GPUIDs) == 0 {
				t.Fatalf("incomplete conflict payload: %+v", cf)
			}
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("expected strictly 1 winner and 1 conflict, got winners=%d conflicts=%d", winners, conflicts)
	}

	// Non-overlapping GPUs [3] on the same physical host succeeds.
	res3, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63-dev", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{3}, Owner: "claude"})
	if err != nil || res3.IsError {
		t.Fatalf("non-overlapping GPU [3] should succeed: err=%v res=%+v", err, res3)
	}

	// Verify fleet_status reflects active managed_job_id and lease_state.
	if _, _, err := svc.pool.PollNodeGPU(ctx, "bw63"); err != nil {
		t.Fatalf("PollNodeGPU failed: %v", err)
	}
	fleetRaw, err := svc.fleetStatus(ctx, fleetStatusArgs{Hosts: []string{"bw63"}})
	if err != nil {
		t.Fatalf("fleetStatus failed: %v", err)
	}
	fleet := decodeFleetResponse(t, fleetRaw)
	if len(fleet.PhysicalHosts) != 1 || len(fleet.PhysicalHosts[0].Cards) != 4 {
		t.Fatalf("unexpected fleet cards: %+v", fleet.PhysicalHosts)
	}
	if fleet.PhysicalHosts[0].Cards[1].ManagedJobID != winnerID || fleet.PhysicalHosts[0].Cards[1].LeaseState != "active" {
		t.Fatalf("card 1 should show winner lease %q, got %+v", winnerID, fleet.PhysicalHosts[0].Cards[1])
	}
}

// Acceptance Case 2: Normal exit preserves result/logs, releases container & GPUs, passes verification, updates run-summary.
func TestJobAcceptance2_NormalExitVerifiedReleaseAndRunSummary(t *testing.T) {
	mock := startMockRemoteHost(t)
	svc, cfgDir := newJobTestService(t, mock, nil)
	ctx := context.Background()

	startRes, err := svc.jobStart(ctx, jobStartArgs{
		Host:          "bw63",
		Image:         "sglang:test",
		Command:       "python bench.py",
		GPUIDs:        []int{0, 1},
		Ports:         []int{30000},
		Owner:         "agy",
		Question:      "Does PCP2/TP4 beat PCP1/TP8 at 100K?",
		Baseline:      "results/tp8-baseline.json",
		StopCondition: "3 cold-cache runs with <2% variance",
		ResultPath:    "results/pcp2-tp4-run1.json",
	})
	if err != nil || startRes.IsError {
		t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
	}
	started := decodeJobResult(t, startRes)
	jobID := started.Job.JobID
	if started.RunSummaryPath == "" {
		t.Fatal("expected run_summary_path in job_start response")
	}

	// Simulate normal container exit (exit_code=0, resources freed).
	mock.mu.Lock()
	ctr := mock.containersByID[started.Job.ContainerID]
	ctr.Running = false
	ctr.ExitCode = 0
	mock.releaseContainerResourcesLocked(ctr, jobID)
	mock.mu.Unlock()

	statusRes, err := svc.jobStatus(ctx, jobStatusArgs{Host: "bw63", JobID: jobID})
	if err != nil || statusRes.IsError {
		t.Fatalf("jobStatus after normal exit failed: err=%v res=%+v", err, statusRes)
	}
	done := decodeJobResult(t, statusRes)
	if done.Job.State != "completed" || done.Job.LeaseState != "released" || done.Job.CleanupStatus != "verified" {
		t.Fatalf("expected completed+released+verified, got %+v", done.Job)
	}
	if done.Job.ExitCode == nil || *done.Job.ExitCode != 0 {
		t.Fatalf("expected exit_code=0, got %+v", done.Job.ExitCode)
	}

	// Logs remain accessible via job_tail after container removal.
	hugeLines := 5000
	tailRes, err := svc.jobTail(ctx, jobTailArgs{Host: "bw63", JobID: jobID, Lines: &hugeLines})
	if err != nil || tailRes.IsError {
		t.Fatalf("jobTail failed: err=%v res=%+v", err, tailRes)
	}
	var tail jobTailResponse
	_ = json.Unmarshal([]byte(tailRes.Content[0].(*mcp.TextContent).Text), &tail)
	if tail.LinesRequested != 1000 || !strings.Contains(tail.Output, jobID) {
		t.Fatalf("unexpected jobTail response: %+v", tail)
	}

	// Verify run-summary.md & run-summary.json contents.
	mdBytes, err := os.ReadFile(filepath.Join(cfgDir, "run-summary.md"))
	if err != nil {
		t.Fatalf("missing run-summary.md: %v", err)
	}
	mdText := string(mdBytes)
	for _, want := range []string{"Does PCP2/TP4 beat PCP1/TP8", "results/tp8-baseline.json", "results/pcp2-tp4-run1.json", "3 cold-cache runs", jobID} {
		if !strings.Contains(mdText, want) {
			t.Fatalf("run-summary.md missing %q:\n%s", want, mdText)
		}
	}
	jsonBytes, err := os.ReadFile(filepath.Join(cfgDir, "run-summary.json"))
	if err != nil {
		t.Fatalf("missing run-summary.json: %v", err)
	}
	var sum runSummaryArtifact
	if err := json.Unmarshal(jsonBytes, &sum); err != nil {
		t.Fatalf("invalid run-summary.json: %v", err)
	}
	if sum.Question == "" || sum.Baseline == "" || sum.LatestResultPath == "" || sum.StopCondition == "" {
		t.Fatalf("incomplete run-summary.json: %+v", sum)
	}

	// GPUs [0, 1] can now be re-leased cleanly.
	reStart, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "sglang:test", Command: "echo ok", GPUIDs: []int{0, 1}})
	if err != nil || reStart.IsError {
		t.Fatalf("expected GPUs [0, 1] to be available after verified release: err=%v res=%+v", err, reStart)
	}
}

// Acceptance Case 3: Abnormal exit, TTL timeout, and mid-launch SSH disconnect recovery without duplicate launch.
func TestJobAcceptance3_AbnormalExitTimeoutAndSSHDropRecovery(t *testing.T) {
	t.Run("ssh drop mid-launch recovers without duplicate container", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.dropOnLaunch = true
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()

		startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 300", GPUIDs: []int{0}})
		if err != nil {
			t.Fatalf("expected structured error result on SSH launch drop, got raw err: %v", err)
		}
		if !startRes.IsError {
			t.Fatal("expected IsError=true when SSH drops mid-launch")
		}
		partial := decodeJobResult(t, startRes)
		if partial.Job.JobID == "" || partial.Job.LeaseState != "active" || partial.Job.ContainerID != "" {
			t.Fatalf("expected active starting lease awaiting recovery, got %+v", partial.Job)
		}

		// Calling job_status recovers container_id and transitions to running WITHOUT launching a second container.
		stRes, err := svc.jobStatus(ctx, jobStatusArgs{Host: "bw63", JobID: partial.Job.JobID})
		if err != nil || stRes.IsError {
			body := ""
			if stRes != nil && len(stRes.Content) > 0 {
				body = stRes.Content[0].(*mcp.TextContent).Text
			}
			t.Fatalf("jobStatus recovery failed: err=%v body=%s", err, body)
		}
		recovered := decodeJobResult(t, stRes)
		if recovered.Job.State != "running" || recovered.Job.ContainerID == "" || recovered.Job.ContainerStartedAt == "" {
			t.Fatalf("jobStatus did not recover running container: %+v", recovered.Job)
		}
		mock.mu.Lock()
		runs := mock.dockerRunCount
		mock.mu.Unlock()
		if runs != 1 {
			t.Fatalf("expected exactly 1 docker run (no duplicate launch), got %d", runs)
		}
	})

	t.Run("abnormal exit with leaked VRAM falls into cleanup_pending and blocks GPUs", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.leakVRAMOnStop = true
		svc, cfgDir := newJobTestService(t, mock, nil)
		ctx := context.Background()

		startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "python crash.py", GPUIDs: []int{0, 1}})
		if err != nil || startRes.IsError {
			t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
		}
		started := decodeJobResult(t, startRes)

		// Container crashes (exit_code=137) and VRAM stays leaked on GPU 0 & 1.
		mock.mu.Lock()
		ctr := mock.containersByID[started.Job.ContainerID]
		ctr.Running = false
		ctr.ExitCode = 137
		mock.mu.Unlock()

		stRes, err := svc.jobStatus(ctx, jobStatusArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || !stRes.IsError {
			t.Fatalf("expected cleanup_pending error on leaked VRAM, got err=%v res=%+v", err, stRes)
		}
		pending := decodeJobResult(t, stRes)
		if pending.Job.State != "cleanup_pending" || pending.Job.LeaseState != "cleanup_pending" || !strings.Contains(pending.Job.CleanupError, "VRAM") {
			t.Fatalf("expected cleanup_pending with VRAM diagnostic, got %+v", pending.Job)
		}

		// Lease MUST still block another agent from taking GPU 0!
		conflictRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "echo hi", GPUIDs: []int{0}})
		if err != nil || !conflictRes.IsError || !strings.Contains(conflictRes.Content[0].(*mcp.TextContent).Text, `"conflict": true`) {
			t.Fatalf("cleanup_pending job must keep blocking GPU 0, got err=%v res=%+v", err, conflictRes)
		}

		// run-summary must record cleanup_pending as a blocker.
		rawSum, _ := os.ReadFile(filepath.Join(cfgDir, "run-summary.json"))
		if !strings.Contains(string(rawSum), "cleanup_pending") {
			t.Fatalf("expected cleanup_pending blocker in run-summary.json:\n%s", rawSum)
		}

		// Once VRAM leak clears, job_stop re-verifies and transitions cleanly to released.
		mock.mu.Lock()
		mock.leakVRAMOnStop = false
		mock.cards[0].UsedMiB = 4
		mock.cards[1].UsedMiB = 4
		mock.mu.Unlock()

		stopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID, Reason: "recheck after driver reset"})
		if err != nil || stopRes.IsError {
			t.Fatalf("jobStop after leak cleared failed: err=%v res=%+v", err, stopRes)
		}
		cleared := decodeJobResult(t, stopRes)
		if cleared.Job.State != "stopped" || cleared.Job.LeaseState != "released" || cleared.Job.CleanupStatus != "verified" {
			t.Fatalf("expected verified release after leak cleared, got %+v", cleared.Job)
		}
	})

	t.Run("TTL expiry triggers cleanup and stuck port fails assertion b", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.keepPortOnStop = true
		svc, _ := newJobTestService(t, mock, nil)
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		svc.jobMgr().now = func() time.Time { return now }
		ctx := context.Background()

		startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "serve", GPUIDs: []int{2}, Ports: []int{30001}, TTLSeconds: 60})
		if err != nil || startRes.IsError {
			t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
		}
		started := decodeJobResult(t, startRes)

		// Advance past TTL -> job_status triggers cleanup, catches port 30001 still open -> cleanup_pending!
		now = now.Add(65 * time.Second)
		stRes, err := svc.jobStatus(ctx, jobStatusArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || !stRes.IsError {
			t.Fatalf("expected cleanup_pending when port 30001 remains open, got err=%v res=%+v", err, stRes)
		}
		pending := decodeJobResult(t, stRes)
		if pending.Job.State != "cleanup_pending" || !strings.Contains(pending.Job.CleanupError, "30001") {
			t.Fatalf("expected port 30001 diagnostic in cleanup_error, got %+v", pending.Job)
		}
	})

	t.Run("stuck job PID fails assertion b and c into cleanup_pending", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.keepPIDOnStop = true
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()

		startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "train", GPUIDs: []int{0}})
		if err != nil || startRes.IsError {
			t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
		}
		started := decodeJobResult(t, startRes)

		stopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID, Reason: "abort"})
		if err != nil || !stopRes.IsError {
			t.Fatalf("expected cleanup_pending when job PID remains alive, got err=%v res=%+v", err, stopRes)
		}
		pending := decodeJobResult(t, stopRes)
		if pending.Job.State != "cleanup_pending" || pending.Job.LeaseState != "cleanup_pending" ||
			!strings.Contains(pending.Job.CleanupError, "assertion(b)") || !strings.Contains(pending.Job.CleanupError, "assertion(c)") {
			t.Fatalf("expected both assertion(b) and assertion(c) PID diagnostics, got %+v", pending.Job)
		}
	})
}

// Acceptance Case 4: Recreated same-name container (or restarted StartedAt mismatch) refuses to stop foreign container.
func TestJobAcceptance4_RecreatedSameNameContainerOwnershipMismatchRefusal(t *testing.T) {
	mock := startMockRemoteHost(t)
	svc, cfgDir := newJobTestService(t, mock, nil)
	ctx := context.Background()

	startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0}})
	if err != nil || startRes.IsError {
		t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
	}
	started := decodeJobResult(t, startRes)

	// Replace container with a brand-new foreign container sharing the SAME container_name!
	mock.mu.Lock()
	orig := mock.containersByID[started.Job.ContainerID]
	orig.Removed = true
	foreign := &mockContainer{
		ID:         "ctr999999999999",
		Name:       started.Job.ContainerName,
		StartedAt:  "2026-12-22T12:30:00.000000Z",
		Running:    true,
		PID:        7777,
		TopPIDs:    []int{7777},
		LabelJobID: "some-other-job",
	}
	mock.containersByID[foreign.ID] = foreign
	mock.containersByName[foreign.Name] = foreign
	mock.mu.Unlock()

	stopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID, Reason: "manual stop"})
	if err != nil {
		t.Fatalf("unexpected raw err: %v", err)
	}
	if !stopRes.IsError {
		t.Fatal("expected IsError=true on ownership mismatch")
	}
	got := decodeJobResult(t, stopRes)
	if !got.Job.OwnershipMismatch || got.Job.State != "cleanup_pending" || got.Job.LeaseState != "cleanup_pending" {
		t.Fatalf("expected ownership_mismatch + cleanup_pending, got %+v", got.Job)
	}

	mock.mu.Lock()
	foreignStillRunning := foreign.Running && !foreign.Removed
	stoppedForeign := slices.Contains(mock.stoppedIDs, foreign.ID)
	mock.mu.Unlock()
	if !foreignStillRunning || stoppedForeign {
		t.Fatalf("foreign recreated container MUST remain untouched (running=%v stoppedForeign=%v)", foreignStillRunning, stoppedForeign)
	}

	rawSum, _ := os.ReadFile(filepath.Join(cfgDir, "run-summary.json"))
	if !strings.Contains(string(rawSum), "ownership_mismatch") {
		t.Fatalf("expected ownership_mismatch blocker in run-summary.json:\n%s", rawSum)
	}

	// Subcase: same container_id restarted (StartedAt changed) must ALSO be refused!
	startRes2, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{2}})
	if err != nil || startRes2.IsError {
		t.Fatalf("jobStart #2 failed: err=%v res=%+v", err, startRes2)
	}
	started2 := decodeJobResult(t, startRes2)
	mock.mu.Lock()
	c2 := mock.containersByID[started2.Job.ContainerID]
	c2.StartedAt = "2026-12-22T12:45:00.000000Z"
	mock.mu.Unlock()

	stopRes2, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started2.Job.JobID, Reason: "stop restarted"})
	if err != nil || !stopRes2.IsError {
		t.Fatalf("expected StartedAt mismatch refusal, got err=%v res=%+v", err, stopRes2)
	}
	got2 := decodeJobResult(t, stopRes2)
	if !got2.Job.OwnershipMismatch || got2.Job.LeaseState != "cleanup_pending" {
		t.Fatalf("expected ownership_mismatch on StartedAt change, got %+v", got2.Job)
	}
	mock.mu.Lock()
	stillRunning2 := c2.Running && !c2.Removed
	mock.mu.Unlock()
	if !stillRunning2 {
		t.Fatal("container with changed StartedAt must NOT be stopped")
	}
}

// Acceptance Case 5: Colleague workload on shared node is untouched and causes zero false release failures.
func TestJobAcceptance5_ColleagueWorkloadOnSharedNodeNonInterference(t *testing.T) {
	mock := startMockRemoteHost(t)
	// Seed colleague workload on cards 2,3 + pre-existing baseline VRAM (2000 MiB) on card 0.
	mock.cards = []mockGPUCardState{
		{Index: 0, UsedMiB: 2000, TotalMiB: 98288},
		{Index: 1, UsedMiB: 4, TotalMiB: 98288},
		{Index: 2, UsedMiB: 82000, TotalMiB: 98288},
		{Index: 3, UsedMiB: 84000, TotalMiB: 98288},
	}
	colleague := &mockContainer{
		ID: "colleague0001", Name: "alice-train", StartedAt: "2026-12-22T09:00:00Z", Running: true, PID: 9001, TopPIDs: []int{9001},
	}
	mock.containersByID[colleague.ID] = colleague
	mock.containersByName[colleague.Name] = colleague
	mock.alivePIDs[9001] = true
	mock.gpuProcs = []mockGPUProcState{
		{PID: 9001, Cards: []int{2, 3}, UsedMiB: 82000, User: "alice", ContainerID: colleague.ID, Container: colleague.Name, Command: "python train_qwen.py"},
	}

	svc, _ := newJobTestService(t, mock, nil)
	ctx := context.Background()

	// By default (allow_shared_gpu=false), card 0 with 2000 MiB occupied VRAM OR card 2 with active colleague PID
	// MUST be blocked BEFORE container launch!
	blockedColleague, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "python bench.py", GPUIDs: []int{2}, Owner: "agy"})
	if err != nil || !blockedColleague.IsError || !strings.Contains(decodeJobResult(t, blockedColleague).Error, "alice") {
		t.Fatalf("expected jobStart to block on colleague-occupied card 2, got err=%v res=%+v", err, blockedColleague)
	}
	blockedHighVRAM, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "python bench.py", GPUIDs: []int{0}, Owner: "agy"})
	if err != nil || !blockedHighVRAM.IsError || !strings.Contains(decodeJobResult(t, blockedHighVRAM).Error, "2000/98288") {
		t.Fatalf("expected jobStart to block by default on high-VRAM card 0, got err=%v res=%+v", err, blockedHighVRAM)
	}

	// Explicit allow_shared_gpu=true permits sharing card 0 with pre-existing 2000 MiB baseline while still protecting cards 2,3!
	startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "python bench.py", GPUIDs: []int{0, 1}, Owner: "agy", AllowSharedGPU: true})
	if err != nil || startRes.IsError {
		t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
	}
	started := decodeJobResult(t, startRes)
	if started.Job.PreStartVRAMMiB[0] != 2000 || started.Job.PreStartVRAMMiB[1] != 4 {
		t.Fatalf("expected pre_start_vram_mib {0:2000, 1:4}, got %+v", started.Job.PreStartVRAMMiB)
	}

	stopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID, Reason: "done"})
	if err != nil || stopRes.IsError {
		t.Fatalf("jobStop should pass cleanly despite colleague workload on cards 2,3 and baseline on card 0: err=%v res=%+v", err, stopRes)
	}
	stopped := decodeJobResult(t, stopRes)
	if stopped.Job.State != "stopped" || stopped.Job.LeaseState != "released" || stopped.Job.CleanupStatus != "verified" {
		t.Fatalf("expected verified stop, got %+v", stopped.Job)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !colleague.Running || colleague.Removed || !mock.alivePIDs[9001] {
		t.Fatalf("colleague workload was harmed: %+v alive=%v", colleague, mock.alivePIDs[9001])
	}
	if mock.cards[2].UsedMiB != 82000 || mock.cards[3].UsedMiB != 84000 {
		t.Fatalf("colleague cards VRAM changed: %+v", mock.cards)
	}
}

// Acceptance Case 6: Remote safeguard armed BEFORE container launch (systemd-run, sentinel fallback, and explicit unsupported).
func TestJobAcceptance6_RemoteSafeguardBackendsAndOrder(t *testing.T) {
	for _, tc := range []struct {
		mode        string
		wantSupport bool
		wantBackend string
	}{
		{"systemd-user", true, "systemd-user"},
		{"sentinel", true, "sentinel"},
		{"none", false, "none"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mock := startMockRemoteHost(t)
			mock.safeguardMode = tc.mode
			svc, cfgDir := newJobTestService(t, mock, nil)
			ctx := context.Background()

			// When safeguard is unsupported (mode=="none"), default require_auto_reclaim=true MUST refuse BEFORE docker_run!
			if tc.mode == "none" {
				refusedRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0}, TTLSeconds: 120})
				if err != nil || !refusedRes.IsError {
					t.Fatalf("expected default require_auto_reclaim=true to refuse unsupported host before launch, got err=%v res=%+v", err, refusedRes)
				}
				refused := decodeJobResult(t, refusedRes)
				if !strings.Contains(refused.Error, "require_auto_reclaim=false") || refused.Job.LeaseState != "released" {
					t.Fatalf("unexpected refusal response: %+v", refused)
				}
				mock.mu.Lock()
				hasRun := slices.Contains(mock.commandLog, "docker_run")
				mock.commandLog = nil
				mock.mu.Unlock()
				if hasRun {
					t.Fatal("default require_auto_reclaim=true must NOT invoke docker_run when safeguard is unsupported")
				}
			}

			allowNoReclaim := false
			startArgs := jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0}, TTLSeconds: 120}
			if tc.mode == "none" {
				startArgs.RequireAutoReclaim = &allowNoReclaim
			}
			res, err := svc.jobStart(ctx, startArgs)
			if err != nil || res.IsError {
				t.Fatalf("jobStart(%s) failed: err=%v res=%+v", tc.mode, err, res)
			}
			got := decodeJobResult(t, res)
			if got.Job.AutoReclaimSupported != tc.wantSupport || got.Job.ReclaimBackend != tc.wantBackend {
				t.Fatalf("safeguard fields = (supported=%v backend=%q), want (%v %q)",
					got.Job.AutoReclaimSupported, got.Job.ReclaimBackend, tc.wantSupport, tc.wantBackend)
			}

			// Verify safeguard was armed STRICTLY BEFORE docker_run!
			mock.mu.Lock()
			armIdx := slices.Index(mock.commandLog, "arm_safeguard")
			runIdx := slices.Index(mock.commandLog, "docker_run")
			script := mock.reclaimScripts[got.Job.JobID]
			mock.mu.Unlock()
			if armIdx < 0 || runIdx < 0 || armIdx >= runIdx {
				t.Fatalf("safeguard MUST be armed BEFORE docker_run; command log = %v", mock.commandLog)
			}

			// Verify autonomous reclaim script checks container_id + StartedAt and NEVER uses global kfd=0.
			if !strings.Contains(script, "container_started_at") || !strings.Contains(script, "ownership mismatch") {
				t.Fatalf("reclaim script missing Law 1 ownership check:\n%s", script)
			}
			if strings.Contains(script, "kfd=0") {
				t.Fatal("reclaim script must NEVER use global kfd=0 check")
			}

			if tc.mode == "systemd-user" && got.Job.ReclaimUnit == "" {
				t.Fatal("expected non-empty reclaim_unit for systemd-user")
			}
			if tc.mode == "sentinel" && got.Job.SentinelPID <= 0 {
				t.Fatal("expected sentinel_pid > 0 for sentinel backend")
			}
			if tc.mode == "none" {
				if len(got.Job.Warnings) == 0 || !strings.Contains(strings.Join(got.Job.Warnings, " "), "auto_reclaim_supported=false") {
					t.Fatalf("expected explicit auto_reclaim_supported=false warning, got %v", got.Job.Warnings)
				}
				sumRaw, _ := os.ReadFile(filepath.Join(cfgDir, "run-summary.json"))
				if !strings.Contains(string(sumRaw), "auto_reclaim_unsupported") {
					t.Fatalf("expected auto_reclaim_unsupported blocker in run-summary.json:\n%s", sumRaw)
				}
			}

			// Verify job_list returns the active job (and hides finished when include_finished=false).
			listRes, err := svc.jobList(ctx, jobListArgs{Host: "bw63"})
			if err != nil || listRes.IsError {
				t.Fatalf("jobList failed: err=%v res=%+v", err, listRes)
			}
			var listed jobListResponse
			_ = json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &listed)
			if len(listed.Jobs) != 1 || listed.Jobs[0].JobID != got.Job.JobID {
				t.Fatalf("jobList missing active job: %+v", listed)
			}

			// Simulate local MCP process exit + restart (fresh toolService with empty in-memory job cache):
			// fleet_status(refresh=true) and job_status recover active job & lease state cleanly from remote host!
			restartedSvc, _ := newJobTestService(t, mock, nil)
			fleetRaw, err := restartedSvc.fleetStatus(ctx, fleetStatusArgs{Hosts: []string{"bw63"}, Refresh: true})
			if err != nil {
				t.Fatalf("restarted fleet_status(refresh=true) failed: %v", err)
			}
			fleet := decodeFleetResponse(t, fleetRaw)
			if len(fleet.PhysicalHosts) != 1 || len(fleet.PhysicalHosts[0].Cards) < 1 ||
				fleet.PhysicalHosts[0].Cards[0].ManagedJobID != got.Job.JobID || fleet.PhysicalHosts[0].Cards[0].LeaseState != "active" {
				t.Fatalf("fresh MCP process did not sync remote lease on fleet_status(refresh=true): %+v", fleet.PhysicalHosts)
			}
		})
	}
}

// Item 11: Multi-GPU NVIDIA --gpus CSV quoting preserves literal double quotes inside single quotes.
func TestJobNvidiaMultiGPUGPUsCSVQuoting(t *testing.T) {
	single := buildDockerLaunchScript(JobRecord{
		JobID: "j1", PhysicalHost: "nv1", ContainerName: "rmcp-j1", Owner: "agy", GPUIDs: []int{0}, AutoCleanupOnExit: true,
	}, jobStartArgs{Image: "nvcr.io/img:1", Command: "nvidia-smi"}, "nvidia")
	if !strings.Contains(single, `--gpus '"device=0"'`) {
		t.Fatalf("single-GPU NVIDIA --gpus quoting wrong:\n%s", single)
	}

	multi := buildDockerLaunchScript(JobRecord{
		JobID: "j2", PhysicalHost: "nv1", ContainerName: "rmcp-j2", Owner: "agy", GPUIDs: []int{0, 1, 3}, AutoCleanupOnExit: true,
	}, jobStartArgs{Image: "nvcr.io/img:1", Command: "nvidia-smi"}, "nvidia")
	if !strings.Contains(multi, `--gpus '"device=0,1,3"'`) {
		t.Fatalf("multi-GPU NVIDIA --gpus CSV quoting wrong:\n%s", multi)
	}
}

// Items 3 & 4: Empty StartedAt cannot bypass ownership check; Docker daemon error is NEVER treated as GONE.
func TestJobEmptyStartedAtRefusalAndDockerErrorNotGone(t *testing.T) {
	mock := startMockRemoteHost(t)
	svc, _ := newJobTestService(t, mock, nil)
	ctx := context.Background()

	res, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0}})
	if err != nil || res.IsError {
		t.Fatalf("jobStart failed: err=%v res=%+v", err, res)
	}
	started := decodeJobResult(t, res)

	// Subcase A: Empty StartedAt + RestartCount > 0 -> refused destructive stop!
	mock.mu.Lock()
	rec := mock.jobs[started.Job.JobID]
	rec.ContainerStartedAt = ""
	mock.jobs[started.Job.JobID] = rec
	ctr := mock.containersByID[started.Job.ContainerID]
	ctr.RestartCount = 2
	mock.mu.Unlock()

	stopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
	if err != nil || !stopRes.IsError {
		t.Fatalf("expected ownership refusal for empty StartedAt + RestartCount>0, got err=%v res=%+v", err, stopRes)
	}
	got := decodeJobResult(t, stopRes)
	if !got.Job.OwnershipMismatch || got.Job.State != "cleanup_pending" {
		t.Fatalf("expected ownership_mismatch+cleanup_pending, got %+v", got.Job)
	}
	mock.mu.Lock()
	if !ctr.Running || len(mock.stoppedIDs) != 0 || len(mock.canceledUnits) != 0 {
		t.Fatalf("container must remain untouched and safeguard armed on refusal: running=%v stopped=%v canceled=%v", ctr.Running, mock.stoppedIDs, mock.canceledUnits)
	}
	// Subcase B: Docker inspect error -> cleanup_pending, NEVER treated as GONE, safeguard NOT canceled!
	rec.ContainerStartedAt = ctr.StartedAt
	rec.State = "running"
	rec.LeaseState = "active"
	rec.OwnershipMismatch = false
	mock.jobs[started.Job.JobID] = rec
	ctr.RestartCount = 0
	mock.dockerInspectErr = "Cannot connect to the Docker daemon"
	mock.mu.Unlock()

	stopErrRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
	if err != nil || !stopErrRes.IsError {
		t.Fatalf("expected cleanup_pending on Docker inspect error, got err=%v res=%+v", err, stopErrRes)
	}
	gotErr := decodeJobResult(t, stopErrRes)
	if gotErr.Job.State != "cleanup_pending" || gotErr.Job.LeaseState != "cleanup_pending" {
		t.Fatalf("Docker error must NEVER release lease, got %+v", gotErr.Job)
	}
	mock.mu.Lock()
	if len(mock.canceledUnits) != 0 {
		t.Fatalf("safeguard must NOT be canceled when Docker inspect fails: %v", mock.canceledUnits)
	}
	mock.dockerInspectErr = ""
	mock.mu.Unlock()
}

// Item 5: Ambiguous launch timeout (exit 124 without __RMCP_DOCKER_RUN_FAILED__) inspects host before releasing lease.
func TestJobAmbiguousLaunchReconciliation(t *testing.T) {
	t.Run("timeout after container started adopts container and retains active lease", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.timeoutOnLaunch = true
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()

		res, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0}})
		if err != nil || !res.IsError {
			t.Fatalf("expected error result reporting running adopted container, got err=%v res=%+v", err, res)
		}
		got := decodeJobResult(t, res)
		if got.Job.LeaseState != "active" || got.Job.State != "running" || got.Job.ContainerID == "" || got.Job.ContainerStartedAt == "" {
			t.Fatalf("ambiguous timeout where container exists MUST keep lease active and adopt ID/StartedAt, got %+v", got.Job)
		}
		mock.mu.Lock()
		canceled := len(mock.canceledUnits)
		mock.mu.Unlock()
		if canceled != 0 {
			t.Fatalf("safeguard must remain armed when container exists after timeout, canceled=%d", canceled)
		}
	})

	t.Run("clean docker run failure with confirmed absence releases lease", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.failNextDocker = true
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()

		res, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bad:img", Command: "echo hi", GPUIDs: []int{1}})
		if err != nil || !res.IsError {
			t.Fatalf("expected error on docker run failure, got err=%v res=%+v", err, res)
		}
		got := decodeJobResult(t, res)
		if got.Job.State != "failed" || got.Job.LeaseState != "released" || got.Job.CleanupStatus != "not_started" {
			t.Fatalf("confirmed absent container after docker run failure should cleanly release lease, got %+v", got.Job)
		}
	})
}

// Item 10: job_status NEVER downgrades cleanup_pending back to running; safeguard canceled ONLY after Law 2 verify passes.
func TestJobCleanupPendingPreservedAndSafeguardCanceledOnlyAfterVerify(t *testing.T) {
	mock := startMockRemoteHost(t)
	mock.leakVRAMOnStop = true
	svc, _ := newJobTestService(t, mock, nil)
	ctx := context.Background()

	res, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "sleep 60", GPUIDs: []int{0}})
	if err != nil || res.IsError {
		t.Fatalf("jobStart failed: err=%v res=%+v", err, res)
	}
	started := decodeJobResult(t, res)

	// Force stop failure (leaked VRAM) -> cleanup_pending, safeguard MUST NOT be canceled yet!
	stop1, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
	if err != nil || !stop1.IsError {
		t.Fatalf("expected cleanup_pending on leaked VRAM, got err=%v res=%+v", err, stop1)
	}
	mock.mu.Lock()
	if len(mock.canceledUnits) != 0 {
		t.Fatalf("safeguard was canceled BEFORE Law 2 verification passed! %v", mock.canceledUnits)
	}
	// Even if a container is somehow still running while record is cleanup_pending, job_status MUST preserve cleanup_pending!
	if c := mock.containersByID[started.Job.ContainerID]; c != nil {
		c.Running = true
		c.Removed = false
	}
	mock.mu.Unlock()

	stRes, err := svc.jobStatus(ctx, jobStatusArgs{Host: "bw63", JobID: started.Job.JobID})
	if err != nil || !stRes.IsError {
		t.Fatalf("jobStatus on cleanup_pending must return IsError=true, got err=%v res=%+v", err, stRes)
	}
	stGot := decodeJobResult(t, stRes)
	if stGot.Job.State != "cleanup_pending" || stGot.Job.LeaseState != "cleanup_pending" {
		t.Fatalf("jobStatus overwrote cleanup_pending back to %s/%s!", stGot.Job.State, stGot.Job.LeaseState)
	}

	// Now clear the leak -> job_stop verifies release, persists released, and THEN cancels safeguard!
	mock.mu.Lock()
	mock.leakVRAMOnStop = false
	mock.cards[0].UsedMiB = 4
	mock.mu.Unlock()

	stop2, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
	if err != nil || stop2.IsError {
		t.Fatalf("second jobStop after leak cleared failed: err=%v res=%+v", err, stop2)
	}
	mock.mu.Lock()
	canceledAfter := len(mock.canceledUnits)
	mock.mu.Unlock()
	if canceledAfter != 1 {
		t.Fatalf("expected safeguard canceled exactly once after verified release, got %d", canceledAfter)
	}
}

// Items 12 & 13: Percent-only VRAM fallback works & fails closed; pre-existing colleague ports don't fail; missing ss/netstat fails closed.
func TestJobPercentOnlyVRAMAndPortOwnership(t *testing.T) {
	t.Run("percent-only VRAM verified and fail-closed on leak", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.percentOnlyGPU = true
		mock.cards = []mockGPUCardState{{Index: 0, UsedPct: 2}, {Index: 1, UsedPct: 1}}
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()

		res, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "run", GPUIDs: []int{0}})
		if err != nil || res.IsError {
			t.Fatalf("jobStart(pct-only) failed: err=%v res=%+v", err, res)
		}
		started := decodeJobResult(t, res)
		if started.Job.PreStartVRAMPct[0] != 2 {
			t.Fatalf("expected PreStartVRAMPct[0]=2, got %+v", started.Job.PreStartVRAMPct)
		}

		// Leak percent VRAM (62% > 2% + 5%) -> cleanup_pending!
		mock.mu.Lock()
		mock.leakVRAMOnStop = true
		mock.mu.Unlock()
		stopFail, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || !stopFail.IsError {
			t.Fatalf("expected cleanup_pending on leaked pct VRAM, got err=%v res=%+v", err, stopFail)
		}
		if got := decodeJobResult(t, stopFail); !strings.Contains(got.Job.CleanupError, "62%") {
			t.Fatalf("expected pct VRAM error diagnostic, got %+v", got.Job.CleanupError)
		}

		// Drop back to 4% (<= 2% + 5%) -> verified release!
		mock.mu.Lock()
		mock.leakVRAMOnStop = false
		mock.cards[0].UsedPct = 4
		mock.mu.Unlock()
		stopOK, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || stopOK.IsError {
			t.Fatalf("expected verified release when pct VRAM drops, got err=%v res=%+v", err, stopOK)
		}
	})

	t.Run("missing VRAM baseline/post-stop never silently skips", func(t *testing.T) {
		v := parseAndVerifyRelease(
			jobMarkerVerifyCtr+" GONE\n"+jobMarkerVerifyPIDs+"\n"+jobMarkerVerifyPorts+"\n"+
				jobMarkerVerifyGPU+"\n__HY_CSV__\ndevice,vram Total Memory (MiB),vram Total Used Memory (MiB)\ncard0,98288,4\n"+
				jobMarkerVerifyGPUEnd+" 0\n",
			JobRecord{JobID: "j-missing", GPUIDs: []int{0}, GPUMode: "hygon"}, // no PreStartVRAMMiB or PreStartVRAMPct!
		)
		if v.Passed || !strings.Contains(strings.Join(v.Failures, ";"), "lacks usable baseline") {
			t.Fatalf("missing baseline VRAM must fail closed, got %+v", v)
		}
	})

	t.Run("pre-existing colleague port does not fail release while missing ss/netstat fails closed", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		mock.preExistingPorts[30000] = true
		mock.listeningPorts[30000] = true
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()

		res, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "serve", GPUIDs: []int{0}, Ports: []int{30000, 30001}})
		if err != nil || res.IsError {
			t.Fatalf("jobStart failed: err=%v res=%+v", err, res)
		}
		started := decodeJobResult(t, res)
		if !slices.Equal(started.Job.PreStartOpenPorts, []int{30000}) {
			t.Fatalf("expected PreStartOpenPorts=[30000], got %v", started.Job.PreStartOpenPorts)
		}

		// When ss/netstat fails -> cleanup_pending!
		mock.mu.Lock()
		mock.portErrOnVerify = true
		mock.mu.Unlock()
		stopErr, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || !stopErr.IsError {
			t.Fatalf("expected cleanup_pending when ss/netstat unavailable, got err=%v res=%+v", err, stopErr)
		}

		// When ss/netstat works: port 30001 closed, pre-existing colleague port 30000 still listening -> PASS!
		mock.mu.Lock()
		mock.portErrOnVerify = false
		mock.listeningPorts[30000] = true
		mock.mu.Unlock()
		stopOK, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || stopOK.IsError {
			t.Fatalf("pre-existing colleague port 30000 must not falsely block release: err=%v res=%+v", err, stopOK)
		}
	})
}

// Items 7 & 14: Corrupt remote lease JSON fails closed on reserve AND marks fleet_status lease_state="unknown".
func TestJobCorruptLeaseFailsClosed(t *testing.T) {
	mock := startMockRemoteHost(t)
	mock.corruptReserveFile = "/state/corrupt-job.json"
	svc, _ := newJobTestService(t, mock, nil)
	ctx := context.Background()

	if _, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "echo hi", GPUIDs: []int{0}}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("expected corrupt lease fail-closed error, got: %v", err)
	}

	rawFleet, err := svc.fleetStatus(ctx, fleetStatusArgs{Hosts: []string{"bw63"}, Refresh: true})
	if err != nil {
		t.Fatalf("fleetStatus failed: %v", err)
	}
	fleet := decodeFleetResponse(t, rawFleet)
	if len(fleet.Warnings) == 0 || !strings.Contains(strings.Join(fleet.Warnings, " "), "corrupt") {
		t.Fatalf("expected corrupt lease warning in fleet_status, got %v", fleet.Warnings)
	}
	if len(fleet.PhysicalHosts) != 1 || len(fleet.PhysicalHosts[0].Cards) == 0 || fleet.PhysicalHosts[0].Cards[0].LeaseState != "unknown" {
		t.Fatalf("expected lease_state=unknown when remote lease scan hits corrupt JSON, got %+v", fleet.PhysicalHosts)
	}
}

// Item 18: Executable real POSIX shell tests running actual generated scripts from jobs_scripts.go
// against controlled stub binaries (docker, hy-smi, ss, ps, loginctl, systemd-run) in temp PATH!
func TestJobRealPOSIXShellScriptsEndToEnd(t *testing.T) {
	bashPath, posixDirs := findTestBash()
	if bashPath == "" {
		t.Skip("POSIX bash not available on this host")
	}

	runRealScript := func(t *testing.T, binDir, script, stdin string, extraEnv ...string) (string, string, int) {
		t.Helper()
		pathParts := append([]string{binDir}, posixDirs...)
		if runtime.GOOS != "windows" {
			pathParts = append(pathParts, "/usr/bin", "/bin")
		}
		env := []string{
			"PATH=" + strings.Join(pathParts, string(os.PathListSeparator)),
			"LC_ALL=C",
		}
		if runtime.GOOS == "windows" {
			if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
				env = append(env, "SystemRoot="+sysRoot)
			}
			if tmp := os.Getenv("TEMP"); tmp != "" {
				env = append(env, "TEMP="+tmp, "TMP="+tmp)
			}
		}
		env = append(env, extraEnv...)
		scriptFile := filepath.Join(t.TempDir(), "run.sh")
		if err := os.WriteFile(scriptFile, []byte(script), 0o700); err != nil {
			t.Fatalf("failed writing temp script: %v", err)
		}
		cmd := exec.Command(bashPath, filepath.ToSlash(scriptFile))
		cmd.Env = env
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else {
				t.Fatalf("failed executing bash script: %v (stderr=%q)", err, errBuf.String())
			}
		}
		return outBuf.String(), errBuf.String(), code
	}

	t.Run("scenario1_real_locking_and_corrupt_fail_closed", func(t *testing.T) {
		stateDir := filepath.ToSlash(t.TempDir())
		binDir := t.TempDir()

		rec1 := JobRecord{JobID: "job-race-1", PhysicalHost: "bw63", GPUIDs: []int{0, 1}, Owner: "agy", State: "starting", LeaseState: "active", ExpiresAt: "2026-12-22T20:00:00Z"}
		rec2 := JobRecord{JobID: "job-race-2", PhysicalHost: "bw63", GPUIDs: []int{1, 2}, Owner: "codex", State: "starting", LeaseState: "active", ExpiresAt: "2026-12-22T20:00:00Z"}
		raw1, _ := json.MarshalIndent(rec1, "", "  ")
		raw2, _ := json.MarshalIndent(rec2, "", "  ")

		script1 := buildReserveLeaseScript(stateDir, rec1.JobID, rec1.GPUIDs)
		script2 := buildReserveLeaseScript(stateDir, rec2.JobID, rec2.GPUIDs)

		type res struct {
			out, errOut string
			code        int
		}
		outcomes := make([]res, 2)
		var wg sync.WaitGroup
		barrier := make(chan struct{})
		for i, item := range []struct {
			script, stdin string
		}{
			{script1, string(raw1) + "\n"},
			{script2, string(raw2) + "\n"},
		} {
			wg.Add(1)
			go func(idx int, sc, in string) {
				defer wg.Done()
				<-barrier
				o, e, c := runRealScript(t, binDir, sc, in)
				outcomes[idx] = res{o, e, c}
			}(i, item.script, item.stdin)
		}
		close(barrier)
		wg.Wait()

		reserved, conflicted := 0, 0
		for _, o := range outcomes {
			if strings.Contains(o.out, jobMarkerReserved) {
				reserved++
			}
			if strings.Contains(o.out, jobMarkerConflict) {
				conflicted++
			}
		}
		if reserved != 1 || conflicted != 1 {
			t.Fatalf("real concurrent reserve must yield strictly 1 RESERVED and 1 CONFLICT; got reserved=%d conflicted=%d outcomes=%+v", reserved, conflicted, outcomes)
		}

		// Corrupt JSON file in stateDir must fail closed with __RMCP_CORRUPT__!
		corruptFile := filepath.Join(filepath.FromSlash(stateDir), "broken-job.json")
		if err := os.WriteFile(corruptFile, []byte(`{"job_id": "broken", "lease_state":`), 0o600); err != nil {
			t.Fatal(err)
		}
		rec3 := JobRecord{JobID: "job-race-3", PhysicalHost: "bw63", GPUIDs: []int{3}, Owner: "claude", State: "starting", LeaseState: "active"}
		raw3, _ := json.MarshalIndent(rec3, "", "  ")
		out3, err3, code3 := runRealScript(t, binDir, buildReserveLeaseScript(stateDir, rec3.JobID, rec3.GPUIDs), string(raw3)+"\n")
		if code3 != 0 || !strings.Contains(out3, jobMarkerCorrupt) {
			t.Fatalf("expected __RMCP_CORRUPT__ fail-closed, got code=%d out=%q err=%q", code3, out3, err3)
		}
		if _, err := os.Stat(filepath.Join(filepath.FromSlash(stateDir), "job-race-3.json")); !os.IsNotExist(err) {
			t.Fatal("job-race-3.json must NOT be created when corrupt lease file exists")
		}
	})

	t.Run("scenario6_autonomous_reclaim_sentinel_and_linger_guard", func(t *testing.T) {
		rootDir := t.TempDir()
		stateDir := filepath.ToSlash(filepath.Join(rootDir, "state"))
		if err := os.MkdirAll(filepath.FromSlash(stateDir), 0o700); err != nil {
			t.Fatal(err)
		}
		binDir := filepath.Join(rootDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		stateFile := filepath.ToSlash(filepath.Join(rootDir, "ctr-running"))
		stopLog := filepath.ToSlash(filepath.Join(rootDir, "docker-stop.log"))
		systemdUserHit := filepath.ToSlash(filepath.Join(rootDir, "systemd-user-called"))
		_ = os.WriteFile(filepath.FromSlash(stateFile), []byte("running"), 0o600)

		jobID := "job-auto-1"
		cid := "cidauto000001"
		startedAt := "2026-12-22T12:00:01Z"
		rec := JobRecord{
			JobID:              jobID,
			PhysicalHost:       "bw63",
			GPUIDs:             []int{0},
			GPUMode:            "hygon",
			ContainerName:      "rmcp-" + jobID,
			ContainerID:        cid,
			ContainerStartedAt: startedAt,
			ContainerPID:       424242,
			ContainerPIDs:      []int{424242},
			Owner:              "agy",
			State:              "running",
			LeaseState:         "active",
			PreStartVRAMMiB:    map[int]int{0: 4},
			TotalVRAMMiB:       map[int]int{0: 98288},
			Ports:              []int{30050},
			ReclaimBackend:     "sentinel",
		}
		rawRec, _ := json.MarshalIndent(rec, "", "  ")
		jobJSONPath := filepath.Join(filepath.FromSlash(stateDir), jobID+".json")
		if err := os.WriteFile(jobJSONPath, append(rawRec, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}

		// Stub loginctl reporting Linger=no -> buildArmSafeguardScript MUST skip systemd-run --user!
		writeFakeExecutable(t, binDir, "loginctl", `echo "no"`)
		writeFakeExecutable(t, binDir, "id", `
if [ "$1" = "-u" ]; then echo "1000"; else echo "tester"; fi
`)
		writeFakeExecutable(t, binDir, "systemd-run", fmt.Sprintf(`
for a in "$@"; do
  if [ "$a" = "--user" ]; then
    echo "CALLED" > %q
    exit 0
  fi
done
exit 1
`, systemdUserHit))
		writeFakeExecutable(t, binDir, "docker", fmt.Sprintf(`
case "$1" in
  inspect)
    if [ ! -f %q ]; then
      echo "Error: No such object: $*" >&2
      exit 1
    fi
    case "$*" in
      *"{{.Id}}"*)
        echo "%s|/rmcp-%s|%s|true|0|424242|%s|0"
        ;;
      *"{{.State.Running}}"*)
        echo "true"
        ;;
      *)
        echo "%s|/rmcp-%s|%s|true|0|424242|%s|0"
        ;;
    esac
    ;;
  top)
    echo "PID"
    [ -f %q ] && echo "424242"
    ;;
  logs)
    echo "autonomous log line"
    ;;
  stop)
    echo "stop $*" >> %q
    rm -f %q
    ;;
  rm)
    echo "rm $*" >> %q
    rm -f %q
    ;;
esac
`, stateFile, cid, jobID, startedAt, jobID, cid, jobID, startedAt, jobID, stateFile, stopLog, stateFile, stopLog, stateFile))
		writeFakeExecutable(t, binDir, "ps", `exit 0`)
		writeFakeExecutable(t, binDir, "ss", fmt.Sprintf(`
if [ -f %q ]; then
  echo 'LISTEN 0 128 0.0.0.0:30050 0.0.0.0:* users:(("python",pid=424242,fd=3))'
fi
`, stateFile))
		writeFakeExecutable(t, binDir, "hy-smi", fmt.Sprintf(`
case "$*" in
  *"--showmeminfo vram --csv"*)
    echo "device,vram Total Memory (MiB),vram Total Used Memory (MiB)"
    if [ -f %q ]; then
      echo "card0,98288,42000"
    else
      echo "card0,98288,4"
    fi
    ;;
  *"--showpids"*)
    if [ -f %q ]; then
      echo "PID: 424242"
      echo "HCU Index: 0"
      echo "VRAM USED(MiB): 42000"
    fi
    ;;
esac
`, stateFile, stateFile))

		reclaimBody := buildReclaimScriptContent(stateDir, jobID)
		armScript := buildArmSafeguardScript(stateDir, jobID, "rmcp-reclaim-"+jobID, 1)
		armOut, armErr, armCode := runRealScript(t, binDir, armScript, reclaimBody)
		if armCode != 0 || !strings.Contains(armOut, jobMarkerSafeguard+" sentinel ") {
			t.Fatalf("expected sentinel fallback when Linger=no, got code=%d out=%q err=%q", armCode, armOut, armErr)
		}
		if _, err := os.Stat(systemdUserHit); !os.IsNotExist(err) {
			t.Fatal("systemd-run --user MUST NOT be invoked when loginctl reports Linger=no")
		}

		// Wait WITHOUT calling job_status or job_stop: autonomous sentinel must fire reclaim.sh!
		deadline := time.Now().Add(10 * time.Second)
		var updated JobRecord
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(jobJSONPath); err == nil {
				if json.Unmarshal(data, &updated) == nil && updated.LeaseState == "released" {
					break
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		if updated.State != "stopped" || updated.LeaseState != "released" || updated.CleanupStatus != "verified" {
			rawNow, _ := os.ReadFile(jobJSONPath)
			t.Fatalf("autonomous reclaim did not transition job to stopped/released/verified:\n%s", rawNow)
		}
		if stopBytes, err := os.ReadFile(stopLog); err != nil || !strings.Contains(string(stopBytes), cid) {
			t.Fatalf("expected stub docker stop/rm called on %s, got %q (%v)", cid, string(stopBytes), err)
		}
	})

	t.Run("reclaim_negative_paths_and_detached_exit_watcher", func(t *testing.T) {
		// (a) Recreated container ownership mismatch -> cleanup_pending + ownership_mismatch=true, NO docker stop!
		t.Run("recreated_container_mismatch", func(t *testing.T) {
			rootDir := t.TempDir()
			stateDir := filepath.ToSlash(filepath.Join(rootDir, "state"))
			_ = os.MkdirAll(filepath.FromSlash(stateDir), 0o700)
			binDir := filepath.Join(rootDir, "bin")
			_ = os.MkdirAll(binDir, 0o755)
			stopLog := filepath.ToSlash(filepath.Join(rootDir, "stop-called"))

			jobID := "job-mm-1"
			rec := JobRecord{
				JobID: jobID, PhysicalHost: "bw63", GPUIDs: []int{0}, GPUMode: "hygon",
				ContainerName: "rmcp-" + jobID, ContainerID: "cid-orig", ContainerStartedAt: "2026-12-22T12:00:01Z",
				State: "running", LeaseState: "active", PreStartVRAMMiB: map[int]int{0: 4}, TotalVRAMMiB: map[int]int{0: 98288},
			}
			raw, _ := json.MarshalIndent(rec, "", "  ")
			jobPath := filepath.Join(filepath.FromSlash(stateDir), jobID+".json")
			_ = os.WriteFile(jobPath, append(raw, '\n'), 0o600)

			writeFakeExecutable(t, binDir, "docker", fmt.Sprintf(`
case "$1" in
  inspect)
    case "$*" in
      *"cid-orig"*)
        echo "Error: No such object: cid-orig" >&2
        exit 1
        ;;
      *"rmcp-%s"*)
        echo "cid-foreign|/rmcp-%s|2026-12-22T12:15:00Z|true|0|9999|other-job|0"
        ;;
    esac
    ;;
  stop|rm)
    echo "FORBIDDEN" > %q
    ;;
esac
`, jobID, jobID, stopLog))

			reclaimPath := filepath.Join(filepath.FromSlash(stateDir), jobID+"-reclaim.sh")
			_ = os.WriteFile(reclaimPath, []byte(buildReclaimScriptContent(stateDir, jobID)), 0o700)
			_, _, code := runRealScript(t, binDir, fmt.Sprintf("/bin/sh %s", shellQuote(filepath.ToSlash(reclaimPath))), "")
			if code == 0 {
				t.Fatal("reclaim.sh must exit non-zero on ownership mismatch")
			}
			if _, err := os.Stat(stopLog); !os.IsNotExist(err) {
				t.Fatal("reclaim.sh MUST NOT invoke docker stop/rm on recreated foreign container")
			}
			var after JobRecord
			data, _ := os.ReadFile(jobPath)
			_ = json.Unmarshal(data, &after)
			if !after.OwnershipMismatch || after.State != "cleanup_pending" || after.LeaseState != "cleanup_pending" {
				t.Fatalf("expected ownership_mismatch + cleanup_pending, got %+v\nraw:\n%s", after, data)
			}
		})

		// (b) Docker daemon error & failing SMI -> cleanup_pending (NEVER falsely released!)
		t.Run("docker_daemon_error_and_smi_failure_fail_closed", func(t *testing.T) {
			for _, mode := range []string{"docker-err", "smi-err"} {
				rootDir := t.TempDir()
				stateDir := filepath.ToSlash(filepath.Join(rootDir, "state"))
				_ = os.MkdirAll(filepath.FromSlash(stateDir), 0o700)
				binDir := filepath.Join(rootDir, "bin")
				_ = os.MkdirAll(binDir, 0o755)

				jobID := "job-" + mode
				rec := JobRecord{
					JobID: jobID, PhysicalHost: "bw63", GPUIDs: []int{0}, GPUMode: "hygon",
					ContainerName: "rmcp-" + jobID, ContainerID: "cid-1", ContainerStartedAt: "2026-12-22T12:00:01Z",
					State: "running", LeaseState: "active", PreStartVRAMMiB: map[int]int{0: 4}, TotalVRAMMiB: map[int]int{0: 98288},
				}
				raw, _ := json.MarshalIndent(rec, "", "  ")
				jobPath := filepath.Join(filepath.FromSlash(stateDir), jobID+".json")
				_ = os.WriteFile(jobPath, append(raw, '\n'), 0o600)

				if mode == "docker-err" {
					writeFakeExecutable(t, binDir, "docker", `echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock" >&2; exit 1`)
				} else {
					writeFakeExecutable(t, binDir, "docker", `echo "Error: No such container: cid-1" >&2; exit 1`)
					writeFakeExecutable(t, binDir, "hy-smi", `echo "driver error" >&2; exit 1`)
				}
				writeFakeExecutable(t, binDir, "ps", `exit 0`)

				reclaimPath := filepath.Join(filepath.FromSlash(stateDir), jobID+"-reclaim.sh")
				_ = os.WriteFile(reclaimPath, []byte(buildReclaimScriptContent(stateDir, jobID)), 0o700)
				_, _, code := runRealScript(t, binDir, fmt.Sprintf("/bin/sh %s", shellQuote(filepath.ToSlash(reclaimPath))), "")
				if code == 0 {
					t.Fatalf("%s: reclaim.sh must fail non-zero", mode)
				}
				var after JobRecord
				data, _ := os.ReadFile(jobPath)
				_ = json.Unmarshal(data, &after)
				if after.State != "cleanup_pending" || after.LeaseState != "cleanup_pending" {
					t.Fatalf("%s: must land in cleanup_pending (never released), got %+v\nraw:\n%s", mode, after, data)
				}
			}
		})

		// (c) Detached exit watcher on normal exit (exit 0) completes verified cleanup immediately without waiting for TTL!
		// (d) Also verifies launch-vs-reclaim per-job lock serialization aborts late launch cleanly!
		t.Run("detached_exit_watcher_and_launch_serialization", func(t *testing.T) {
			rootDir := t.TempDir()
			stateDir := filepath.ToSlash(filepath.Join(rootDir, "state"))
			_ = os.MkdirAll(filepath.FromSlash(stateDir), 0o700)
			binDir := filepath.Join(rootDir, "bin")
			_ = os.MkdirAll(binDir, 0o755)
			removedFlag := filepath.ToSlash(filepath.Join(rootDir, "removed"))

			jobID := "job-watch-1"
			cid := "cidwatch00001"
			startedAt := "2026-12-22T12:00:01Z"
			rec := JobRecord{
				JobID: jobID, PhysicalHost: "bw63", GPUIDs: []int{0}, GPUMode: "hygon",
				ContainerName: "rmcp-" + jobID, Owner: "agy", State: "starting", LeaseState: "active",
				AutoCleanupOnExit: true, StateDir: stateDir,
				PreStartVRAMMiB: map[int]int{0: 4}, TotalVRAMMiB: map[int]int{0: 98288},
			}
			raw, _ := json.MarshalIndent(rec, "", "  ")
			jobPath := filepath.Join(filepath.FromSlash(stateDir), jobID+".json")
			_ = os.WriteFile(jobPath, append(raw, '\n'), 0o600)
			reclaimPath := filepath.Join(filepath.FromSlash(stateDir), jobID+"-reclaim.sh")
			_ = os.WriteFile(reclaimPath, []byte(buildReclaimScriptContent(stateDir, jobID)), 0o700)

			writeFakeExecutable(t, binDir, "docker", fmt.Sprintf(`
case "$1" in
  run)
    echo "%s"
    ;;
  inspect)
    if [ -f %q ]; then
      echo "Error: No such object: $*" >&2
      exit 1
    fi
    case "$*" in
      *"{{.Name}}"*)
        echo "%s|/rmcp-%s|%s|false|0|0|%s|0"
        ;;
      *"{{.Id}}"*)
        echo "%s|%s|0|true|0|0"
        ;;
      *"{{.State.Running}}"*)
        echo "false"
        ;;
      *)
        echo "%s|%s|0|true|0|0"
        ;;
    esac
    ;;
  top)
    echo "PID"
    ;;
  logs)
    echo "watcher captured stdout ok"
    ;;
  wait)
    sleep 0.2
    echo "0"
    ;;
  stop)
    exit 0
    ;;
  rm)
    touch %q
    ;;
esac
`, cid, removedFlag, cid, jobID, startedAt, jobID, cid, startedAt, cid, startedAt, removedFlag))
			writeFakeExecutable(t, binDir, "ps", `exit 0`)
			writeFakeExecutable(t, binDir, "hy-smi", `
case "$*" in
  *"--showmeminfo vram --csv"*)
    echo "device,vram Total Memory (MiB),vram Total Used Memory (MiB)"
    echo "card0,98288,4"
    ;;
  *"--showpids"*)
    exit 0
    ;;
esac
`)

			launchScript := buildDockerLaunchScript(rec, jobStartArgs{Image: "bench:v1", Command: "echo done"}, "hygon")
			lOut, lErr, lCode := runRealScript(t, binDir, launchScript, "")
			if lCode != 0 || !strings.Contains(lOut, jobMarkerCID+" "+cid) {
				t.Fatalf("real launch script failed: code=%d out=%q err=%q", lCode, lOut, lErr)
			}

			// Wait for detached exit watcher to invoke reclaim.sh completed 0 true!
			deadline := time.Now().Add(10 * time.Second)
			var doneRec JobRecord
			for time.Now().Before(deadline) {
				if data, err := os.ReadFile(jobPath); err == nil {
					if json.Unmarshal(data, &doneRec) == nil && doneRec.LeaseState == "released" {
						break
					}
				}
				time.Sleep(150 * time.Millisecond)
			}
			if doneRec.State != "completed" || doneRec.LeaseState != "released" || doneRec.CleanupStatus != "verified" || doneRec.ExitCode == nil || *doneRec.ExitCode != 0 {
				rawNow, _ := os.ReadFile(jobPath)
				t.Fatalf("detached exit watcher did not complete verified cleanup (exit_code=0): got %+v\nraw:\n%s", doneRec, rawNow)
			}
			logBytes, err := os.ReadFile(filepath.Join(filepath.FromSlash(stateDir), jobID+".log"))
			if err != nil || !strings.Contains(string(logBytes), "watcher captured stdout ok") {
				t.Fatalf("expected detached watcher to persist container logs, got %q (%v)", string(logBytes), err)
			}

			// Now verify launch-vs-reclaim serialization: running buildDockerLaunchScript again after job is released
			// MUST abort with __RMCP_LAUNCH_ABORTED__ without starting Docker!
			abortOut, abortErr, abortCode := runRealScript(t, binDir, launchScript, "")
			if abortCode != 0 || !strings.Contains(abortOut, jobMarkerLaunchAborted) {
				t.Fatalf("late launch after terminal state must emit %s, got code=%d out=%q err=%q", jobMarkerLaunchAborted, abortCode, abortOut, abortErr)
			}
		})

		t.Run("round2_real_scripts_fd8_unlock_docker_wait_retry_and_corrupt_guards", func(t *testing.T) {
			rootDir := t.TempDir()
			stateDir := filepath.ToSlash(filepath.Join(rootDir, "state"))
			_ = os.MkdirAll(filepath.FromSlash(stateDir), 0o700)
			binDir := filepath.Join(rootDir, "bin")
			_ = os.MkdirAll(binDir, 0o755)

			// 1. Corrupt active lease with empty gpu_ids: [] and malformed [1 2] must fail closed!
			corruptEmpty := filepath.Join(filepath.FromSlash(stateDir), "bad-empty.json")
			_ = os.WriteFile(corruptEmpty, []byte(`{"job_id":"bad-empty","lease_state":"active","gpu_ids":[]}`+"\n"), 0o600)
			newRec := JobRecord{JobID: "new-j1", PhysicalHost: "bw63", GPUIDs: []int{0}, State: "starting", LeaseState: "active"}
			newRaw, _ := json.MarshalIndent(newRec, "", "  ")
			out, _, _ := runRealScript(t, binDir, buildReserveLeaseScript(stateDir, "new-j1", []int{0}), string(newRaw)+"\n")
			if !strings.Contains(out, jobMarkerCorrupt) || strings.Contains(out, jobMarkerReserved) {
				t.Fatalf("empty gpu_ids active lease must emit CORRUPT, got %q", out)
			}
			_ = os.Remove(corruptEmpty)

			// Test AWK fallback explicitly by shadowing python3 with a failing stub
			noPyBin := filepath.Join(rootDir, "bin-nopy")
			_ = os.MkdirAll(noPyBin, 0o755)
			writeFakeExecutable(t, noPyBin, "python3", `exit 127`)
			corruptSpace := filepath.Join(filepath.FromSlash(stateDir), "bad-space.json")
			_ = os.WriteFile(corruptSpace, []byte("{\n  \"job_id\": \"bad-space\",\n  \"lease_state\": \"active\",\n  \"gpu_ids\": [1 2]\n}\n"), 0o600)
			out, _, _ = runRealScript(t, noPyBin, buildReserveLeaseScript(stateDir, "new-j2", []int{0}), string(newRaw)+"\n")
			if !strings.Contains(out, jobMarkerCorrupt) || strings.Contains(out, jobMarkerReserved) {
				t.Fatalf("malformed [1 2] lease must emit CORRUPT, got %q", out)
			}
			_ = os.Remove(corruptSpace)

			// 2. Conditional write guard refuses overwriting cleanup_pending/released with stale running/starting
			guardJob := filepath.Join(filepath.FromSlash(stateDir), "j-guard.json")
			_ = os.WriteFile(guardJob, []byte("{\n  \"job_id\": \"j-guard\",\n  \"state\": \"cleanup_pending\",\n  \"lease_state\": \"cleanup_pending\",\n  \"gpu_ids\": [0]\n}\n"), 0o600)
			staleRaw, _ := json.MarshalIndent(JobRecord{JobID: "j-guard", State: "running", LeaseState: "active", GPUIDs: []int{0}}, "", "  ")
			gOut, _, gCode := runRealScript(t, binDir, buildWriteJobScript(stateDir, "j-guard", "starting|active", "running|active"), string(staleRaw)+"\n")
			if gCode != 0 || !strings.Contains(gOut, jobMarkerStateConflict) || strings.Contains(gOut, jobMarkerWritten) {
				t.Fatalf("conditional write must reject clobbering cleanup_pending, got code=%d out=%q", gCode, gOut)
			}
			_ = os.Remove(guardJob)

			// 3. NVIDIA memory.used=N/A in reclaim.sh must fail closed to cleanup_pending (never coerce N/A -> 0!)
			naJobID := "j-nv-na"
			naRec := JobRecord{
				JobID: naJobID, PhysicalHost: "nv1", GPUIDs: []int{0}, GPUMode: "nvidia",
				ContainerName: "rmcp-" + naJobID, ContainerID: "cidnvna", ContainerStartedAt: "2026-12-22T12:00:00Z",
				State: "running", LeaseState: "active", StateDir: stateDir,
				PreStartVRAMMiB: map[int]int{0: 100}, TotalVRAMMiB: map[int]int{0: 46068},
			}
			naRaw, _ := json.MarshalIndent(naRec, "", "  ")
			naPath := filepath.Join(filepath.FromSlash(stateDir), naJobID+".json")
			_ = os.WriteFile(naPath, append(naRaw, '\n'), 0o600)
			nvBin := filepath.Join(rootDir, "bin-nvna")
			_ = os.MkdirAll(nvBin, 0o755)
			writeFakeExecutable(t, nvBin, "docker", `echo "Error: No such object" >&2; exit 1`)
			writeFakeExecutable(t, nvBin, "ps", `exit 0`)
			writeFakeExecutable(t, nvBin, "nvidia-smi", `
case "$*" in
  *"--query-gpu="*) echo "0, GPU-AAA, N/A, 46068" ;;
  *"--query-compute-apps="*) exit 0 ;;
esac
`)
			naReclaim := filepath.Join(filepath.FromSlash(stateDir), naJobID+"-reclaim.sh")
			_ = os.WriteFile(naReclaim, []byte(buildReclaimScriptContent(stateDir, naJobID)), 0o700)
			_, _, naCode := runRealScript(t, nvBin, fmt.Sprintf("/bin/sh %s", shellQuote(filepath.ToSlash(naReclaim))), "")
			if naCode == 0 {
				t.Fatalf("NVIDIA N/A VRAM must fail reclaim.sh non-zero")
			}
			var naAfter JobRecord
			naData, _ := os.ReadFile(naPath)
			_ = json.Unmarshal(naData, &naAfter)
			if naAfter.State != "cleanup_pending" || naAfter.LeaseState != "cleanup_pending" {
				t.Fatalf("NVIDIA N/A VRAM must land in cleanup_pending, got %+v", naAfter)
			}
			_ = os.Remove(naPath)

			// 4. Combined launch + still-running detached watcher (with transient docker wait failure!) + TTL reclaim
			// Proves BOTH: (a) watcher does NOT hold FD 8 lock blocking TTL reclaim, AND (b) transient docker wait
			// error while container is Running=true does NOT kill the workload!
			wJobID := "j-watch-lock"
			wCID := "cidwatchlock1"
			wStarted := "2026-12-22T12:10:00Z"
			waitCountFile := filepath.ToSlash(filepath.Join(rootDir, "wait-count"))
			stoppedFlag := filepath.ToSlash(filepath.Join(rootDir, "stopped"))
			wRec := JobRecord{
				JobID: wJobID, PhysicalHost: "bw63", GPUIDs: []int{0}, GPUMode: "hygon",
				ContainerName: "rmcp-" + wJobID, Owner: "agy", State: "starting", LeaseState: "active",
				AutoCleanupOnExit: true, StateDir: stateDir,
				PreStartVRAMMiB: map[int]int{0: 4}, TotalVRAMMiB: map[int]int{0: 98288},
			}
			wRaw, _ := json.MarshalIndent(wRec, "", "  ")
			wPath := filepath.Join(filepath.FromSlash(stateDir), wJobID+".json")
			_ = os.WriteFile(wPath, append(wRaw, '\n'), 0o600)
			wReclaim := filepath.Join(filepath.FromSlash(stateDir), wJobID+"-reclaim.sh")
			_ = os.WriteFile(wReclaim, []byte(buildReclaimScriptContent(stateDir, wJobID)), 0o700)

			writeFakeExecutable(t, binDir, "docker", fmt.Sprintf(`
case "$1" in
  run) echo "%s" ;;
  inspect)
    if [ -f %q ]; then
      echo "Error: No such object: $*" >&2
      exit 1
    fi
    case "$*" in
      *"{{.Name}}"*) echo "%s|/rmcp-%s|%s|true|0|0|%s|0" ;;
      *"{{.Id}}"*) echo "%s|%s|0|true|0|0" ;;
      *"{{.State.Running}}|{{.State.ExitCode}}"*) echo "true|0" ;;
      *"{{.State.Running}}"*) echo "true" ;;
      *) echo "%s|%s|0|true|0|0" ;;
    esac
    ;;
  top) echo "PID" ;;
  logs) sleep 0.1 ;;
  wait)
    if [ ! -f %q ]; then
      echo 1 > %q
      exit 1
    fi
    _i=0
    while [ ! -f %q ] && [ "$_i" -lt 40 ]; do
      sleep 0.1
      _i=$((_i + 1))
    done
    echo "137"
    ;;
  stop|rm)
    touch %q
    ;;
esac
`, wCID, stoppedFlag, wCID, wJobID, wStarted, wJobID, wCID, wStarted, wCID, wStarted, waitCountFile, waitCountFile, stoppedFlag, stoppedFlag))
			writeFakeExecutable(t, binDir, "ps", `exit 0`)
			writeFakeExecutable(t, binDir, "hy-smi", `
case "$*" in
  *"--showmeminfo vram --csv"*)
    echo "device,vram Total Memory (MiB),vram Total Used Memory (MiB)"
    echo "card0,98288,4"
    ;;
  *"--showpids"*) exit 0 ;;
esac
`)

			lScript := buildDockerLaunchScript(wRec, jobStartArgs{Image: "bench:v1", Command: "sleep 60"}, "hygon")
			lOut, lErr, lCode := runRealScript(t, binDir, lScript, "")
			if lCode != 0 || !strings.Contains(lOut, jobMarkerCID+" "+wCID) {
				t.Fatalf("launch failed: code=%d out=%q err=%q", lCode, lOut, lErr)
			}
			// Give watcher time to hit the transient docker wait failure and verify it did NOT kill the running container!
			time.Sleep(400 * time.Millisecond)
			if _, err := os.Stat(stoppedFlag); err == nil {
				t.Fatalf("transient docker wait failure must NOT stop a still-running container")
			}
			// Now run TTL reclaim while the detached watcher is STILL waiting -> must acquire per-job lock immediately and succeed!
			rOut, rErr, rCode := runRealScript(t, binDir, fmt.Sprintf("/bin/sh %s", shellQuote(filepath.ToSlash(wReclaim))), "")
			wData, _ := os.ReadFile(wPath)
			if rCode != 0 {
				t.Fatalf("TTL reclaim failed while detached watcher was still alive (FD 8 lock leak?): code=%d out=%q err=%q\njson:\n%s", rCode, rOut, rErr, string(wData))
			}
			var wAfter JobRecord
			_ = json.Unmarshal(wData, &wAfter)
			if wAfter.State != "stopped" || wAfter.LeaseState != "released" || wAfter.CleanupStatus != "verified" {
				t.Fatalf("expected TTL reclaim to finish stopped/released/verified cleanly, got %+v", wAfter)
			}
		})
	})
}

func TestRound2RegressionFixes(t *testing.T) {
	t.Run("malformed_inspect_and_missing_verify_markers_fail_closed", func(t *testing.T) {
		ins := parseContainerInspectOutput(jobMarkerByName + " WARNING: something unexpected\n")
		if ins.DockerError == "" || ins.ByNameConfirmedMissing || ins.ByName.Exists {
			t.Fatalf("malformed inspect line must set DockerError and never mark absent: %+v", ins)
		}
		insMissing := parseContainerInspectOutput(jobMarkerByIDMissing + "\n" + jobMarkerByNameMiss + "\n")
		if insMissing.DockerError != "" || !insMissing.ByIDConfirmedMissing || !insMissing.ByNameConfirmedMissing {
			t.Fatalf("explicit missing markers expected confirmed missing flags: %+v", insMissing)
		}

		// Missing port/PID markers on verify output must fail closed even with gpu_mode=none!
		rec := JobRecord{
			JobID: "j-miss", ContainerID: "cid1", GPUMode: "none",
			ContainerPIDs: []int{4242}, Ports: []int{8000},
		}
		v := parseAndVerifyRelease(jobMarkerVerifyCtr+" GONE\n", rec)
		if v.Passed || !strings.Contains(strings.Join(v.Failures, ";"), "incomplete") {
			t.Fatalf("missing PID/port markers must fail verification, got %+v", v)
		}

		// Failed SMI process query marker must fail closed even if VRAM looks free!
		recGPU := JobRecord{
			JobID: "j-smi-pid-err", ContainerID: "cid2", GPUMode: "hygon", GPUIDs: []int{0},
			PreStartVRAMMiB: map[int]int{0: 4}, TotalVRAMMiB: map[int]int{0: 98288},
		}
		vGPU := parseAndVerifyRelease(
			jobMarkerVerifyCtr+" GONE\n"+
				jobMarkerVerifyPIDs+" \n"+
				jobMarkerVerifyPorts+" \n"+
				jobMarkerVerifyGPU+"\n__HY_CSV__\n"+jobMarkerGPUPidErr+"\n"+
				jobMarkerVerifyGPUEnd+" 1\n",
			recGPU,
		)
		if vGPU.Passed {
			t.Fatalf("failed SMI process query must fail verification, got %+v", vGPU)
		}
	})

	t.Run("job_status_inspect_only_and_summary_write_failure_reporting", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		svc, cfgDir := newJobTestService(t, mock, nil)
		ctx := context.Background()

		startRes, err := svc.jobStart(ctx, jobStartArgs{Host: "bw63", Image: "bench:v1", Command: "echo ok", GPUIDs: []int{0}, TTLSeconds: 120})
		if err != nil || startRes.IsError {
			t.Fatalf("jobStart failed: err=%v res=%+v", err, startRes)
		}
		started := decodeJobResult(t, startRes)
		if started.SummaryWritten == nil || !*started.SummaryWritten || started.SummaryError != "" {
			t.Fatalf("expected summary_written=true on success, got %+v", started)
		}

		// Mark container exited on remote, then call job_status(inspect_only=true) -> MUST NOT stop/remove or release lease!
		mock.mu.Lock()
		mock.containersByID[started.Job.ContainerID].Running = false
		mock.containersByID[started.Job.ContainerID].ExitCode = 0
		mock.mu.Unlock()

		inspRes, err := svc.jobStatus(ctx, jobStatusArgs{Host: "bw63", JobID: started.Job.JobID, InspectOnly: true})
		if err != nil || inspRes.IsError {
			t.Fatalf("jobStatus(inspect_only=true) failed: err=%v res=%+v", err, inspRes)
		}
		insp := decodeJobResult(t, inspRes)
		if insp.Job.LeaseState != "active" || insp.Job.ExitCode == nil || *insp.Job.ExitCode != 0 {
			t.Fatalf("inspect_only=true must report exit_code=0 without mutating active lease, got %+v", insp.Job)
		}

		// Force writeRunSummary failure by placing a directory at run-summary.md and verify summary_written=false + summary_error!
		sumPath := filepath.Join(cfgDir, "run-summary.md")
		_ = os.Remove(sumPath)
		if err := os.Mkdir(sumPath, 0o700); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(sumPath)
		stopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || stopRes.IsError {
			t.Fatalf("jobStop should still succeed remotely even if local summary write fails: err=%v res=%+v", err, stopRes)
		}
		stopped := decodeJobResult(t, stopRes)
		if stopped.SummaryWritten == nil || *stopped.SummaryWritten || stopped.SummaryError == "" {
			t.Fatalf("expected summary_written=false and non-empty summary_error when summary path is unwritable, got %+v", stopped)
		}

		// Duplicate stop of an already-released job and job_tail must ALSO surface summary_written=false!
		dupStopRes, err := svc.jobStop(ctx, jobStopArgs{Host: "bw63", JobID: started.Job.JobID})
		if err != nil || dupStopRes.IsError {
			t.Fatalf("duplicate jobStop failed: err=%v res=%+v", err, dupStopRes)
		}
		dupStopped := decodeJobResult(t, dupStopRes)
		if dupStopped.SummaryWritten == nil || *dupStopped.SummaryWritten || dupStopped.SummaryError == "" {
			t.Fatalf("duplicate stop must report summary_written=false, got %+v", dupStopped)
		}

		tailLines := 10
		tailRes, err := svc.jobTail(ctx, jobTailArgs{Host: "bw63", JobID: started.Job.JobID, Lines: &tailLines})
		if err != nil || tailRes.IsError {
			t.Fatalf("jobTail failed: err=%v res=%+v", err, tailRes)
		}
		var tailResp jobTailResponse
		if err := json.Unmarshal([]byte(tailRes.Content[0].(*mcp.TextContent).Text), &tailResp); err != nil {
			t.Fatalf("decode jobTail failed: %v", err)
		}
		if tailResp.SummaryWritten == nil || *tailResp.SummaryWritten || tailResp.SummaryError == "" {
			t.Fatalf("jobTail must report summary_written=false and summary_error, got %+v", tailResp)
		}
	})

	t.Run("per_job_question_preserved_and_corrupt_job_list_invalidates_lease_sync", func(t *testing.T) {
		mock := startMockRemoteHost(t)
		svc, _ := newJobTestService(t, mock, nil)
		ctx := context.Background()
		cfg := svc.pool.Snapshot()
		mgr := svc.jobMgr()

		// Two distinct experiments plus one untitled job must each retain their own Question after cold restart.
		now := mgr.currentTime()
		mgr.recordJob(JobRecord{
			JobID: "j-acc", PhysicalHost: "bw63", GPUIDs: []int{0}, Owner: "alice",
			State: "running", LeaseState: "active", ExpiresAt: now.Add(time.Hour).UTC().Format(time.RFC3339),
			UpdatedAt: now.UTC().Format(time.RFC3339), Question: "精度回归",
		})
		mgr.recordJob(JobRecord{
			JobID: "j-tput", PhysicalHost: "bw63", GPUIDs: []int{1}, Owner: "bob",
			State: "running", LeaseState: "active", ExpiresAt: now.Add(time.Hour).UTC().Format(time.RFC3339),
			UpdatedAt: now.Add(-time.Minute).UTC().Format(time.RFC3339), Question: "吞吐压测",
		})
		mgr.recordJob(JobRecord{
			JobID: "j-plain", PhysicalHost: "bw63", GPUIDs: []int{2}, Owner: "carol",
			State: "running", LeaseState: "active", ExpiresAt: now.Add(time.Hour).UTC().Format(time.RFC3339),
			UpdatedAt: now.Add(-2 * time.Minute).UTC().Format(time.RFC3339),
		})
		if _, err := mgr.writeRunSummary(cfg, now); err != nil {
			t.Fatalf("writeRunSummary failed: %v", err)
		}
		restored := loadSummaryJobsForDisplay(cfg)
		byID := map[string]JobRecord{}
		for _, r := range restored {
			byID[r.JobID] = r
		}
		if byID["j-acc"].Question != "精度回归" || byID["j-tput"].Question != "吞吐压测" || byID["j-plain"].Question != "" {
			t.Fatalf("cold-restarted jobs must preserve per-job Question without leaking global question, got %+v", byID)
		}

		// Clean sync sets leaseSyncedAt; subsequent corrupt record in job_list OR syncHostLeases MUST invalidate it!
		grp, _ := resolvePhysicalHostGroup(cfg, "bw63")
		physKey := grp.Key.stringKey()
		if err := mgr.syncHostLeases(ctx, "bw63"); err != nil {
			t.Fatalf("initial clean syncHostLeases failed: %v", err)
		}
		if _, ok := mgr.leaseSyncedAt(physKey); !ok {
			t.Fatal("expected leaseSyncedAt populated after clean sync")
		}

		// Inject a corrupt lease file on the remote host.
		mock.mu.Lock()
		mock.corruptReserveFile = "corrupt.json"
		mock.mu.Unlock()

		// job_list must warn and invalidate lease sync (NOT re-certify leaseSyncedAt!).
		listRes, err := svc.jobList(ctx, jobListArgs{Host: "bw63"})
		if err != nil {
			t.Fatalf("jobList returned unexpected error: %v", err)
		}
		var listResp jobListResponse
		if err := json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &listResp); err != nil {
			t.Fatalf("decode jobList failed: %v", err)
		}
		if len(listResp.Warnings) == 0 {
			t.Fatalf("expected warning on corrupt job JSON in job_list, got %+v", listResp)
		}
		if _, ok := mgr.leaseSyncedAt(physKey); ok {
			t.Fatal("corrupt job_list must invalidate prior leaseSyncedAt")
		}
		if _, failed := mgr.leaseSyncFailed(physKey); !failed {
			t.Fatal("corrupt job_list must mark leaseSyncFailed=true")
		}

		// Re-seed clean sync, then fail syncHostLeases -> must also invalidate leaseSyncedAt!
		mgr.markLeaseSynced(physKey, now)
		if err := mgr.syncHostLeases(ctx, "bw63"); err == nil {
			t.Fatal("expected syncHostLeases to fail on corrupt record")
		}
		if _, ok := mgr.leaseSyncedAt(physKey); ok {
			t.Fatal("failed syncHostLeases must clear prior leaseSyncedAt")
		}
		if _, failed := mgr.leaseSyncFailed(physKey); !failed {
			t.Fatal("failed syncHostLeases must record leaseSyncFailed")
		}
	})

	t.Run("zero_byte_lease_file_truncated_job_list_and_offline_bastion_invalidate_sync", func(t *testing.T) {
		// 1. Blank output without __RMCP_EMPTY__ and empty separator chunks MUST fail validation.
		if _, inv := parseRemoteJobListChecked("\n"); inv == 0 {
			t.Fatal("blank stdout without __RMCP_EMPTY__ must be treated as invalid")
		}
		validRec, _ := json.Marshal(JobRecord{JobID: "j-ok", LeaseState: "active", GPUIDs: []int{0}})
		if recs, inv := parseRemoteJobListChecked(string(validRec) + "\n" + jobMarkerFileSep + "\n   \n"); len(recs) != 1 || inv != 1 {
			t.Fatalf("expected 1 valid record + 1 invalid empty chunk, got recs=%d inv=%d", len(recs), inv)
		}
		if _, err := parseStrictRemoteJobList("\n"); err == nil {
			t.Fatal("parseStrictRemoteJobList must fail on blank stdout without __RMCP_EMPTY__")
		}

		// 2. Real POSIX shell execution of buildListJobsScript with a 0-byte .json file must emit __RMCP_CORRUPT__ (never __RMCP_EMPTY__).
		if bashPath, posixDirs := findTestBash(); bashPath != "" {
			stateDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(stateDir, "empty.json"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			script := buildListJobsScript(filepath.ToSlash(stateDir))
			scriptFile := filepath.Join(t.TempDir(), "list.sh")
			if err := os.WriteFile(scriptFile, []byte(strings.ReplaceAll(script, "\r\n", "\n")), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bashPath, filepath.ToSlash(scriptFile))
			pathParts := append(slices.Clone(posixDirs), "/usr/bin", "/bin")
			cmd.Env = []string{"PATH=" + strings.Join(pathParts, string(os.PathListSeparator)), "LC_ALL=C"}
			if runtime.GOOS == "windows" {
				if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
					cmd.Env = append(cmd.Env, "SystemRoot="+sysRoot)
				}
			}
			outBytes, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("buildListJobsScript real bash failed: %v\nout:\n%s", err, string(outBytes))
			}
			outStr := string(outBytes)
			if strings.Contains(outStr, jobMarkerEmpty) {
				t.Fatalf("0-byte lease file must NEVER emit __RMCP_EMPTY__, got:\n%s", outStr)
			}
			if corrupt := parseCorruptFiles(outStr); len(corrupt) != 1 || !strings.HasSuffix(corrupt[0], "empty.json") {
				t.Fatalf("0-byte lease file must emit __RMCP_CORRUPT__ empty.json, got corrupt=%v out=%q", corrupt, outStr)
			}
		}

		// 3. Truncated (>256 KiB) job_list output must warn, invalidate leaseSyncAt, and keep existing active lease intact.
		mock := startMockRemoteHost(t)
		svc, _ := newJobTestService(t, mock, map[string]node{
			"bw-offline": {Via: "hop", Bastion: "jump", Access: "full"},
		})
		ctx := context.Background()
		cfg := svc.pool.Snapshot()
		mgr := svc.jobMgr()
		now := mgr.currentTime()
		grp, _ := resolvePhysicalHostGroup(cfg, "bw63")
		physKey := grp.Key.stringKey()

		// Seed an active lease in local cache + clean leaseSyncAt.
		mgr.recordJob(JobRecord{
			JobID: "j-cached-active", PhysicalHost: "bw63", PhysicalKey: physKey,
			GPUIDs: []int{0}, Owner: "alice", State: "running", LeaseState: "active",
			ExpiresAt: now.Add(time.Hour).UTC().Format(time.RFC3339),
		})
		mgr.markLeaseSynced(physKey, now)

		// Put a >260 KiB finished record on the mock remote host so pool.Run truncates stdout at 256 KiB.
		mock.mu.Lock()
		mock.jobs["j-huge"] = JobRecord{
			JobID: "j-huge", PhysicalHost: "bw63", GPUIDs: []int{1}, Owner: "bob",
			State: "completed", LeaseState: "released", Command: strings.Repeat("x", 270*1024),
		}
		mock.mu.Unlock()

		listRes, err := svc.jobList(ctx, jobListArgs{Host: "bw63", IncludeFinished: true})
		if err != nil {
			t.Fatalf("jobList returned error: %v", err)
		}
		var listResp jobListResponse
		if err := json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &listResp); err != nil {
			t.Fatalf("decode jobList failed: %v", err)
		}
		if len(listResp.Warnings) == 0 || !strings.Contains(strings.Join(listResp.Warnings, ";"), "truncated") {
			t.Fatalf("expected truncation warning from job_list, got %+v", listResp.Warnings)
		}
		if _, ok := mgr.leaseSyncedAt(physKey); ok {
			t.Fatal("truncated job_list must clear prior leaseSyncedAt")
		}
		if _, failed := mgr.leaseSyncFailed(physKey); !failed {
			t.Fatal("truncated job_list must mark leaseSyncFailed")
		}
		if leases := mgr.cardLeasesForHost(physKey); leases[0].LeaseState != "active" {
			t.Fatalf("truncated job_list must NOT release previously known active lease, got %+v", leases)
		}

		// 4. Full job_list (host="") encountering an offline bastion MUST also invalidate prior leaseSyncAt!
		grpOff, _ := resolvePhysicalHostGroup(cfg, "bw-offline")
		offKey := grpOff.Key.stringKey()
		mgr.markLeaseSynced(offKey, now)
		allRes, err := svc.jobList(ctx, jobListArgs{})
		if err != nil {
			t.Fatalf("full jobList returned error: %v", err)
		}
		var allResp jobListResponse
		if err := json.Unmarshal([]byte(allRes.Content[0].(*mcp.TextContent).Text), &allResp); err != nil {
			t.Fatalf("decode full jobList failed: %v", err)
		}
		if _, ok := mgr.leaseSyncedAt(offKey); ok {
			t.Fatal("offline bastion in full job_list must invalidate prior leaseSyncedAt")
		}
		if _, failed := mgr.leaseSyncFailed(offKey); !failed {
			t.Fatal("offline bastion in full job_list must mark leaseSyncFailed")
		}
	})
}
