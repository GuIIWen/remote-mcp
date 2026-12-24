package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultGPUPollInterval = 300.0
	gpuProbeTimeout        = 15 * time.Second
	gpuVRAMFreePercent     = 5.0
	gpuVRAMFreeMaxMiB      = 1024.0
	gpuBastionConcurrency  = 3
	gpuDirectConcurrency   = 4
	gpuVendorNV            = "nv"
	gpuVendorHygon         = "hygon"
)

// GPUCard holds per-card VRAM availability parsed from nvidia-smi / hy-smi / rocm-smi.
type GPUCard struct {
	Index    int
	UsedMiB  int
	TotalMiB int
	UsedPct  int // >=0 only when MiB totals are unavailable (percent-only fallback), else -1
	Free     bool
}

// GPUProcess holds one active accelerator-occupying process and its resolved owner/container.
type GPUProcess struct {
	PID         int
	Cards       []int
	UsedMiB     int // -1 when unknown
	User        string
	OSUser      string
	Container   string
	ContainerID string
	Command     string
}

// GPUStatus holds the latest accelerator availability and occupancy summary for one host alias.
type GPUStatus struct {
	Known                  bool
	Vendor                 string
	Available              int
	Total                  int
	ProbeStartedAt         time.Time
	UpdatedAt              time.Time
	Error                  string
	FromHost               string
	Cards                  []GPUCard
	Processes              []GPUProcess
	ProcessProbeIncomplete bool
	probeSeq               uint64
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
_collect_pids() {
  _pids="$1"
  [ -z "$_pids" ] && return 0
  _proc="${_GPU_PROC_ROOT:-/proc}"
  echo "__GPU_PS__"
  _cids=""
  for _p in $_pids; do
    _u=$(stat -c '%U' "$_proc/$_p" 2>/dev/null)
    [ -z "$_u" ] && _u=$(ps -o user:64= -p "$_p" 2>/dev/null | head -n 1 | tr -d ' \t\r')
    [ -z "$_u" ] && _u=$(ps -o user= -p "$_p" 2>/dev/null | head -n 1 | tr -d ' \t\r')
    _c=$(ps -o args= -p "$_p" 2>/dev/null | head -n 1 | tr '\t\r\n' '   ' | cut -c1-120)
    [ -z "$_c" ] && _c=$(ps -o comm= -p "$_p" 2>/dev/null | head -n 1 | tr '\t\r\n' '   ')
    [ -z "$_u" ] && [ -z "$_c" ] && continue
    _cid=""
    if [ -r "$_proc/$_p/cgroup" ]; then
      _cid=$(grep -oE '(docker[-/]|containerd[-/]|cri-containerd-|libpod-)[0-9a-f]{12,64}' "$_proc/$_p/cgroup" 2>/dev/null | head -n 1 | grep -oE '[0-9a-f]{12,64}')
    fi
    printf '%s\t%s\t%s\t%s\n' "$_p" "$_u" "$_cid" "$_c"
    [ -n "$_cid" ] && _cids="$_cids $_cid"
  done
  if [ -n "$_cids" ] && command -v docker >/dev/null 2>&1; then
    _ucids=$(printf '%s\n' $_cids | sort -u)
    _dout=$(docker inspect --format '{{.Id}}|{{.Name}}|{{.Config.User}}|{{range .Mounts}}{{.Source}};{{end}}' $_ucids 2>/dev/null)
    if [ -n "$_dout" ]; then
      echo "__GPU_DOCKER__"
      printf '%s\n' "$_dout" | while IFS='|' read -r _did _dname _duser _dmounts; do
        _mowners=""
        _oifs="$IFS"
        IFS=';'
        for _mp in $_dmounts; do
          [ -z "$_mp" ] && continue
          case "$_mp" in
            /|/opt/*|/usr/*|/etc/*|/dev/*|/sys/*|/proc/*|/var/*|/lib/*|/lib64/*|/bin/*|/sbin/*|/run/*|/tmp|/tmp/*|/module|/module/*) continue ;;
          esac
          _mo=$(stat -c '%U' "$_mp" 2>/dev/null)
          [ -n "$_mo" ] && [ "$_mo" != "root" ] && [ "$_mo" != "UNKNOWN" ] && _mowners="${_mowners}${_mp}=${_mo};"
        done
        IFS="$_oifs"
        printf '%s\t%s\t%s\t%s\t%s\n' "$_did" "$_dname" "$_duser" "$_dmounts" "$_mowners"
      done
    fi
  fi
}

_probe_hy_smi() {
  _smi="$1"
  echo "__HY_CSV__"
  "$_smi" --showmeminfo vram --csv 2>/dev/null || { echo "__HY_TXT__"; "$_smi" --showmeminfo vram 2>/dev/null; } || { echo "__HY_PCT__"; "$_smi" --showmemuse; } || exit $?
  if _spids=$("$_smi" --showpids 2>/dev/null); then
    if [ -n "$_spids" ]; then
      echo "__GPU_HY_PROCS__"
      printf '%s\n' "$_spids"
      if ! printf '%s\n' "$_spids" | grep -qE '^[[:blank:]]*PID:[[:blank:]]*[0-9]+' && printf '%s\n' "$_spids" | grep -qE '^[[:blank:]]*[0-9]+[[:blank:]]+'; then
        if _sgpus=$("$_smi" --showpidgpus 2>/dev/null); then
          if [ -n "$_sgpus" ]; then
            echo "__GPU_ROCM_PIDGPUS__"
            printf '%s\n' "$_sgpus"
          fi
        else
          echo "__GPU_PROC_ERR__"
        fi
      fi
      _pids=$(printf '%s\n' "$_spids" | awk '/^[ \t]*PID:[ \t]*[0-9]+/ { sub(/^[ \t]*PID:[ \t]*/, ""); sub(/[^0-9].*/, ""); print; next } /^[ \t]*[0-9]+[ \t]+/ { print $1 }' | sort -u)
      _collect_pids "$_pids"
    fi
  else
    echo "__GPU_PROC_ERR__"
  fi
  exit 0
}

if command -v nvidia-smi >/dev/null 2>&1; then
  echo "__NV__"
  nvidia-smi --query-gpu=index,uuid,memory.used,memory.total --format=csv,noheader,nounits || exit $?
  if _apps=$(nvidia-smi --query-compute-apps=pid,gpu_uuid,process_name,used_memory --format=csv,noheader,nounits 2>/dev/null); then
    if [ -n "$_apps" ]; then
      echo "__GPU_NV_PROCS__"
      printf '%s\n' "$_apps"
      _pids=$(printf '%s\n' "$_apps" | awk -F',' '{gsub(/^[ \t]+|[ \t]+$/,"",$1); if($1 ~ /^[0-9]+$/) print $1}' | sort -u)
      _collect_pids "$_pids"
    fi
  else
    echo "__GPU_PROC_ERR__"
  fi
  exit 0
elif command -v hy-smi >/dev/null 2>&1; then
  _probe_hy_smi hy-smi
elif command -v rocm-smi >/dev/null 2>&1; then
  _probe_hy_smi rocm-smi
else
  echo "__NONE__"
fi`

var (
	hyTxtMemLine       = regexp.MustCompile(`(?i)(?:HCU|GPU|DCU|card)\s*\[\s*(\d+)\s*\]\s*:\s*vram\s+Total\s+(Used\s+)?Memory\s*\(([^)]+)\)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
	hyPctLine          = regexp.MustCompile(`(?i)(?:HCU|GPU|DCU|card)\s*\[\s*(\d+)\s*\]\s*:\s*.*memory\s+use\s*\(%\)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
	cardIndexDigitsRe  = regexp.MustCompile(`\d+`)
	hyPIDHeaderRe      = regexp.MustCompile(`(?i)^\s*PID\s*:\s*(\d+)`)
	hyPIDCardsRe       = regexp.MustCompile(`(?i)^\s*(?:HCU|GPU|DCU)\s+Index\s*:\s*(.*)$`)
	hyPIDVRAMRe        = regexp.MustCompile(`(?i)^\s*VRAM\s+USED\s*\(([^)]+)\)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
	rocmPIDTableLineRe = regexp.MustCompile(`^\s*(\d+)\s+(\S+)\s+(\d+)\s+(\S+)`)
	rocmPIDGPUsLineRe  = regexp.MustCompile(`(?i)PID\s+(\d+)\s+is\s+using\s+\d+\s+DRM\s+device\(s\)\s*:\s*(.*)$`)
	strictHomeUserRe   = regexp.MustCompile(`(?:^|[\s"'=])/(?:public\d*/home|home|users?)/([a-zA-Z][a-zA-Z0-9._-]{1,31})(?:/|$|[\s"'])`)
	sharePathUserRe    = regexp.MustCompile(`(?:^|[\s"'=])/parastor/share/([a-zA-Z][a-zA-Z0-9._-]{1,31})(?:/|$|[\s"'])`)
	lowercaseLinuxUser = regexp.MustCompile(`^[a-z][a-z0-9._-]{1,31}$`)
	numericOnlyRe      = regexp.MustCompile(`^\d+$`)
)

var (
	genericPathSegments = map[string]bool{
		"root": true, "shared": true, "share": true, "public": true, "data": true,
		"models": true, "model": true, "opendas": true, "common": true, "work": true,
		"workspace": true, "tmp": true, "temp": true, "admin": true, "datasets": true,
		"dataset": true, "weights": true, "cache": true, "logs": true, "log": true,
		"bin": true, "lib": true, "home": true, "users": true, "user": true,
		"checkpoints": true, "checkpoint": true, "ckpt": true, "ckpts": true,
		"eval": true, "evals": true, "results": true, "result": true,
		"output": true, "outputs": true, "scripts": true, "script": true,
		"configs": true, "config": true, "images": true, "image": true,
		"bench": true, "benchmark": true, "benchmarks": true,
		"tools": true, "tool": true, "code": true, "src": true,
		"projects": true, "project": true, "repos": true, "repo": true,
		"exp": true, "exps": true, "experiments": true, "run": true, "runs": true,
		"train": true, "training": true, "infer": true, "inference": true,
		"serve": true, "serving": true, "deploy": true, "tuning": true, "tune": true,
		"test": true, "tests": true, "demo": true, "demos": true,
		"build": true, "dist": true, "release": true, "releases": true,
		"archive": true, "backup": true, "backups": true, "scratch": true, "storage": true,
		"download": true, "downloads": true, "upload": true, "uploads": true,
		"docker": true, "containers": true, "container": true,
		"packages": true, "wheels": true, "conda": true, "envs": true, "venv": true,
		"soft": true, "software": true, "apps": true, "app": true,
		"pretrained": true, "hf_cache": true, "huggingface": true, "modelscope": true,
		"dl_data": true, "llm-models": true, "llm_models": true,
		"opt": true, "usr": true, "etc": true, "var": true, "mnt": true, "srv": true,
	}
	systemTopDirs = map[string]bool{
		"opt": true, "usr": true, "etc": true, "dev": true, "sys": true, "proc": true,
		"var": true, "lib": true, "lib64": true, "bin": true, "sbin": true, "run": true,
		"tmp": true, "module": true, "boot": true, "srv": true, "media": true, "snap": true,
	}
	sharedMountSegments = map[string]bool{
		"opendas": true, "dl_data": true, "llm-models": true, "llm_models": true,
		"models": true, "datasets": true, "weights": true, "pretrained": true,
		"hf_cache": true, "huggingface": true, "modelscope": true,
	}
	sharedTopRoots = map[string]bool{
		"public": true, "share": true, "shared": true, "home": true, "users": true,
		"user": true, "data": true, "mnt": true, "storage": true, "parastor": true,
		"nfs": true, "scratch": true, "work": true, "workspace": true, "cache": true,
		"root": true,
	}
	numberedSharedRootRe = regexp.MustCompile(`^(?:data|public)\d+$`)
)

func roundMiB(v float64) int {
	if v < 0 {
		return -1
	}
	return int(v + 0.5)
}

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

type gpuProbeSections struct {
	vramMarker  string
	vramBody    string
	nvProcs     string
	hyProcs     string
	rocmPIDGPUs string
	psBody      string
	dockerBody  string
	procErr     bool
}

func splitGPUProbeSections(stdout string) gpuProbeSections {
	occMarkers := []string{"__GPU_NV_PROCS__", "__GPU_HY_PROCS__", "__GPU_ROCM_PIDGPUS__", "__GPU_PS__", "__GPU_DOCKER__", "__GPU_PROC_ERR__"}
	type markerPos struct {
		name string
		pos  int
	}
	var occ []markerPos
	firstOcc := len(stdout)
	for _, m := range occMarkers {
		if idx := strings.Index(stdout, m); idx >= 0 {
			occ = append(occ, markerPos{name: m, pos: idx})
			if idx < firstOcc {
				firstOcc = idx
			}
		}
	}
	slices.SortFunc(occ, func(a, b markerPos) int { return a.pos - b.pos })

	vramRegion := stdout[:firstOcc]
	vramMarkers := []string{"__NONE__", "__NV__", "__HY_CSV__", "__HY_TXT__", "__HY_PCT__"}
	chosen := ""
	chosenIdx := -1
	for _, m := range vramMarkers {
		if idx := strings.LastIndex(vramRegion, m); idx > chosenIdx {
			chosenIdx = idx
			chosen = m
		}
	}

	var sec gpuProbeSections
	if chosen != "" {
		sec.vramMarker = chosen
		sec.vramBody = strings.TrimSpace(vramRegion[chosenIdx+len(chosen):])
	}
	for i, cur := range occ {
		start := cur.pos + len(cur.name)
		end := len(stdout)
		if i+1 < len(occ) {
			end = occ[i+1].pos
		}
		body := strings.TrimSpace(stdout[start:end])
		switch cur.name {
		case "__GPU_NV_PROCS__":
			sec.nvProcs = body
		case "__GPU_HY_PROCS__":
			sec.hyProcs = body
		case "__GPU_ROCM_PIDGPUS__":
			sec.rocmPIDGPUs = body
		case "__GPU_PS__":
			sec.psBody = body
		case "__GPU_DOCKER__":
			sec.dockerBody = body
		case "__GPU_PROC_ERR__":
			sec.procErr = true
		}
	}
	return sec
}

func parseGPUOutput(stdout string, exitCode int, stderr string) (available, total int, vendor string, err error) {
	st, err := parseGPUProbeOutput(stdout, exitCode, stderr)
	if err != nil {
		return 0, 0, "", err
	}
	return st.Available, st.Total, st.Vendor, nil
}

func parseGPUProbeOutput(stdout string, exitCode int, stderr string) (GPUStatus, error) {
	sec := splitGPUProbeSections(stdout)
	if sec.vramMarker == "" {
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(stdout)
			}
			if msg == "" {
				msg = fmt.Sprintf("probe exited with code %d", exitCode)
			}
			return GPUStatus{}, errors.New(msg)
		}
		return GPUStatus{}, errors.New("unexpected GPU probe output")
	}

	body := sec.vramBody
	var (
		avail, tot  int
		vendor      string
		cards       []GPUCard
		uuidToIndex map[string]int
		parseErr    error
	)

	switch sec.vramMarker {
	case "__NONE__":
		return GPUStatus{Known: true}, nil
	case "__NV__":
		combined := strings.ToLower(body + "\n" + stderr)
		if strings.Contains(combined, "no devices were found") {
			return GPUStatus{Known: true}, nil
		}
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("nvidia-smi exited with code %d", exitCode)
			}
			return GPUStatus{}, errors.New(msg)
		}
		avail, tot, cards, uuidToIndex, parseErr = parseNvidiaCSV(body)
		if parseErr != nil {
			return GPUStatus{}, parseErr
		}
		vendor = gpuVendorNV
	case "__HY_CSV__":
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("smi exited with code %d", exitCode)
			}
			return GPUStatus{}, errors.New(msg)
		}
		avail, tot, cards, parseErr = parseHYCSV(body)
		if parseErr != nil {
			// Some hy-smi/rocm-smi builds ignore --csv and emit text format.
			if a, t, txtCards, txtErr := parseHYText(body); txtErr == nil {
				avail, tot, cards, parseErr = a, t, txtCards, nil
			} else {
				return GPUStatus{}, parseErr
			}
		}
		vendor = gpuVendorHygon
	case "__HY_TXT__":
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("smi exited with code %d", exitCode)
			}
			return GPUStatus{}, errors.New(msg)
		}
		avail, tot, cards, parseErr = parseHYText(body)
		if parseErr != nil {
			return GPUStatus{}, parseErr
		}
		vendor = gpuVendorHygon
	case "__HY_PCT__":
		if exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if msg == "" {
				msg = strings.TrimSpace(body)
			}
			if msg == "" {
				msg = fmt.Sprintf("smi exited with code %d", exitCode)
			}
			return GPUStatus{}, errors.New(msg)
		}
		avail, tot, cards, parseErr = parseHYPercent(body)
		if parseErr != nil {
			return GPUStatus{}, parseErr
		}
		vendor = gpuVendorHygon
	default:
		return GPUStatus{}, errors.New("unsupported GPU probe marker")
	}

	var procs []GPUProcess
	if vendor == gpuVendorNV && sec.nvProcs != "" {
		procs = parseNvidiaComputeApps(sec.nvProcs, uuidToIndex)
	} else if vendor == gpuVendorHygon && sec.hyProcs != "" {
		procs = parseHygonPIDs(sec.hyProcs, sec.rocmPIDGPUs)
	}
	if len(procs) > 0 {
		enrichGPUProcesses(procs, sec.psBody, sec.dockerBody)
		slices.SortFunc(procs, compareGPUProcess)
	}

	return GPUStatus{
		Known:                  true,
		Vendor:                 vendor,
		Available:              avail,
		Total:                  tot,
		Cards:                  cards,
		Processes:              procs,
		ProcessProbeIncomplete: sec.procErr,
	}, nil
}

func parseNvidiaCSV(body string) (available, total int, cards []GPUCard, uuidToIndex map[string]int, err error) {
	uuidToIndex = map[string]int{}
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		var (
			idx        int
			uuid       string
			used, tot  float64
			err1, err2 error
		)
		if len(parts) >= 4 {
			parsedIdx, idxErr := strconv.Atoi(strings.TrimSpace(parts[0]))
			if idxErr != nil {
				continue
			}
			idx = parsedIdx
			uuid = strings.TrimSpace(parts[1])
			used, err1 = strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
			tot, err2 = strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
		} else if len(parts) >= 2 {
			idx = total
			used, err1 = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			tot, err2 = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		} else {
			continue
		}
		if err1 != nil || err2 != nil {
			continue
		}
		total++
		free := isCardVRAMFree(used, tot)
		if free {
			available++
		}
		if uuid != "" {
			uuidToIndex[uuid] = idx
		}
		cards = append(cards, GPUCard{
			Index:    idx,
			UsedMiB:  roundMiB(used),
			TotalMiB: roundMiB(tot),
			UsedPct:  -1,
			Free:     free,
		})
	}
	if total == 0 {
		return 0, 0, nil, nil, errors.New("no GPU memory rows parsed from nvidia-smi")
	}
	slices.SortFunc(cards, func(a, b GPUCard) int { return a.Index - b.Index })
	return available, total, cards, uuidToIndex, nil
}

func parseHYCSV(body string) (available, total int, cards []GPUCard, err error) {
	r := csv.NewReader(strings.NewReader(body))
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil || len(records) < 2 {
		return 0, 0, nil, errors.New("invalid SMI CSV output")
	}
	deviceCol, totalCol, usedCol := -1, -1, -1
	totalUnit, usedUnit := "MiB", "MiB"
	headerRow := -1
	for rowIdx, rec := range records {
		dCol, tCol, uCol := -1, -1, -1
		tUnit, uUnit := "MiB", "MiB"
		for i, col := range rec {
			lower := strings.ToLower(strings.TrimSpace(col))
			if dCol < 0 && (lower == "device" || strings.Contains(lower, "card") || strings.Contains(lower, "hcu") || strings.Contains(lower, "gpu")) {
				dCol = i
			}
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
			deviceCol, totalCol, usedCol = dCol, tCol, uCol
			totalUnit, usedUnit = tUnit, uUnit
			break
		}
	}
	if headerRow < 0 {
		return 0, 0, nil, errors.New("missing VRAM columns in SMI CSV header")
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
		idx := total
		if deviceCol >= 0 && deviceCol < len(rec) {
			if m := cardIndexDigitsRe.FindString(rec[deviceCol]); m != "" {
				if parsed, parseErr := strconv.Atoi(m); parseErr == nil {
					idx = parsed
				}
			}
		}
		usedMiB := scaleToMiB(usedVal, usedUnit)
		totMiB := scaleToMiB(totVal, totalUnit)
		free := isCardVRAMFree(usedMiB, totMiB)
		total++
		if free {
			available++
		}
		cards = append(cards, GPUCard{
			Index:    idx,
			UsedMiB:  roundMiB(usedMiB),
			TotalMiB: roundMiB(totMiB),
			UsedPct:  -1,
			Free:     free,
		})
	}
	if total == 0 {
		return 0, 0, nil, errors.New("no card rows parsed from SMI CSV")
	}
	slices.SortFunc(cards, func(a, b GPUCard) int { return a.Index - b.Index })
	return available, total, cards, nil
}

func extractParenUnit(header string) string {
	start := strings.LastIndex(header, "(")
	end := strings.LastIndex(header, ")")
	if start >= 0 && end > start+1 {
		return strings.TrimSpace(header[start+1 : end])
	}
	return "MiB"
}

func parseHYText(body string) (available, total int, cards []GPUCard, err error) {
	type cardMem struct {
		idx      int
		hasTotal bool
		hasUsed  bool
		totalMiB float64
		usedMiB  float64
	}
	cardMap := map[string]*cardMem{}
	for _, rawLine := range strings.Split(body, "\n") {
		m := hyTxtMemLine.FindStringSubmatch(rawLine)
		if m == nil {
			continue
		}
		id := m[1]
		idx, _ := strconv.Atoi(id)
		isUsed := strings.TrimSpace(m[2]) != ""
		unit := m[3]
		val, parseErr := strconv.ParseFloat(m[4], 64)
		if parseErr != nil {
			continue
		}
		c := cardMap[id]
		if c == nil {
			c = &cardMem{idx: idx}
			cardMap[id] = c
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
	for _, c := range cardMap {
		if !c.hasTotal || !c.hasUsed {
			continue
		}
		total++
		free := isCardVRAMFree(c.usedMiB, c.totalMiB)
		if free {
			available++
		}
		cards = append(cards, GPUCard{
			Index:    c.idx,
			UsedMiB:  roundMiB(c.usedMiB),
			TotalMiB: roundMiB(c.totalMiB),
			UsedPct:  -1,
			Free:     free,
		})
	}
	if total == 0 {
		return 0, 0, nil, errors.New("no card rows parsed from SMI text output")
	}
	slices.SortFunc(cards, func(a, b GPUCard) int { return a.Index - b.Index })
	return available, total, cards, nil
}

func parseHYPercent(body string) (available, total int, cards []GPUCard, err error) {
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
		idx, _ := strconv.Atoi(id)
		total++
		free := pct >= 0 && pct < gpuVRAMFreePercent
		if free {
			available++
		}
		cards = append(cards, GPUCard{
			Index:    idx,
			UsedMiB:  -1,
			TotalMiB: -1,
			UsedPct:  roundMiB(pct),
			Free:     free,
		})
	}
	if total == 0 {
		return 0, 0, nil, errors.New("no card rows parsed from SMI percent output")
	}
	slices.SortFunc(cards, func(a, b GPUCard) int { return a.Index - b.Index })
	return available, total, cards, nil
}

func parseNvidiaComputeApps(body string, uuidToIndex map[string]int) []GPUProcess {
	var procs []GPUProcess
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 4 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil || pid <= 0 {
			continue
		}
		uuid := strings.TrimSpace(parts[1])
		procName := strings.TrimSpace(strings.Join(parts[2:len(parts)-1], ","))
		usedStr := strings.TrimSpace(parts[len(parts)-1])
		usedMiB := -1
		if v, parseErr := strconv.ParseFloat(usedStr, 64); parseErr == nil && v >= 0 {
			usedMiB = roundMiB(v)
		}
		var cardList []int
		if idx, ok := uuidToIndex[uuid]; ok {
			cardList = []int{idx}
		}
		procs = append(procs, GPUProcess{
			PID:     pid,
			Cards:   cardList,
			UsedMiB: usedMiB,
			Command: procName,
		})
	}
	return procs
}

func parseHygonPIDs(body, rocmPIDGPUs string) []GPUProcess {
	var procs []GPUProcess
	var current *GPUProcess
	flush := func() {
		if current == nil {
			return
		}
		// Skip idle/launcher KFD handles with no assigned card and explicitly observed 0-1 MiB VRAM.
		// Never drop unknown-VRAM (UsedMiB < 0) PIDs so unmapped occupancy fails closed.
		if len(current.Cards) == 0 && current.UsedMiB >= 0 && current.UsedMiB <= 1 {
			current = nil
			return
		}
		slices.Sort(current.Cards)
		current.Cards = slices.Compact(current.Cards)
		procs = append(procs, *current)
		current = nil
	}

	for _, rawLine := range strings.Split(body, "\n") {
		if m := hyPIDHeaderRe.FindStringSubmatch(rawLine); m != nil {
			flush()
			pid, err := strconv.Atoi(m[1])
			if err == nil && pid > 0 {
				current = &GPUProcess{PID: pid, UsedMiB: -1}
			}
			continue
		}
		if current == nil {
			continue
		}
		if m := hyPIDCardsRe.FindStringSubmatch(rawLine); m != nil {
			for _, numStr := range cardIndexDigitsRe.FindAllString(m[1], -1) {
				if idx, err := strconv.Atoi(numStr); err == nil {
					current.Cards = append(current.Cards, idx)
				}
			}
			continue
		}
		if m := hyPIDVRAMRe.FindStringSubmatch(rawLine); m != nil {
			// Skip percentage lines such as "VRAM USED(%): 99" so they do not overwrite MiB usage.
			if unit := strings.TrimSpace(m[1]); !strings.Contains(unit, "%") {
				if val, err := strconv.ParseFloat(m[2], 64); err == nil && val >= 0 {
					current.UsedMiB = roundMiB(scaleToMiB(val, unit))
				}
			}
		}
	}
	flush()
	if len(procs) > 0 {
		return procs
	}

	// Fallback for AMD rocm-smi --showpids tabular output.
	pidCards := map[int][]int{}
	for _, rawLine := range strings.Split(rocmPIDGPUs, "\n") {
		m := rocmPIDGPUsLineRe.FindStringSubmatch(rawLine)
		if m == nil {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil || pid <= 0 {
			continue
		}
		var indices []int
		for _, numStr := range cardIndexDigitsRe.FindAllString(m[2], -1) {
			if idx, parseErr := strconv.Atoi(numStr); parseErr == nil {
				indices = append(indices, idx)
			}
		}
		slices.Sort(indices)
		pidCards[pid] = slices.Compact(indices)
	}

	for _, rawLine := range strings.Split(body, "\n") {
		m := rocmPIDTableLineRe.FindStringSubmatch(rawLine)
		if m == nil {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil || pid <= 0 {
			continue
		}
		usedMiB := -1
		if vramRaw, parseErr := strconv.ParseFloat(m[4], 64); parseErr == nil && vramRaw >= 0 {
			// rocm-smi --showpids reports VRAM USED in bytes when >= 1<<20, or 0.
			usedMiB = roundMiB(vramRaw / (1024.0 * 1024.0))
		}
		cards := slices.Clone(pidCards[pid])
		if len(cards) == 0 && usedMiB >= 0 && usedMiB <= 1 {
			continue
		}
		procs = append(procs, GPUProcess{
			PID:     pid,
			Cards:   cards,
			UsedMiB: usedMiB,
			Command: m[2],
		})
	}
	return procs
}

type gpuPSInfo struct {
	user        string
	containerID string
	command     string
}

type gpuDockerInfo struct {
	id          string
	name        string
	configUser  string
	mounts      []string
	mountOwners map[string]string
}

func parseGPUPSSection(body string) map[int]gpuPSInfo {
	out := map[int]gpuPSInfo{}
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 2 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil || pid <= 0 {
			continue
		}
		info := gpuPSInfo{user: strings.TrimSpace(parts[1])}
		if len(parts) >= 3 {
			info.containerID = strings.TrimSpace(parts[2])
		}
		if len(parts) >= 4 {
			info.command = strings.TrimSpace(parts[3])
		}
		out[pid] = info
	}
	return out
}

func parseGPUDockerSection(body string) map[string]*gpuDockerInfo {
	out := map[string]*gpuDockerInfo{}
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) < 2 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		if id == "" {
			continue
		}
		name := strings.TrimPrefix(strings.TrimSpace(parts[1]), "/")
		cfgUser := ""
		if len(parts) >= 3 {
			cfgUser = strings.TrimSpace(parts[2])
		}
		var mounts []string
		if len(parts) >= 4 {
			for _, m := range strings.Split(parts[3], ";") {
				if mp := strings.TrimSpace(m); mp != "" {
					mounts = append(mounts, mp)
				}
			}
		}
		owners := map[string]string{}
		if len(parts) >= 5 {
			for _, item := range strings.Split(parts[4], ";") {
				mp, owner, ok := strings.Cut(item, "=")
				mp = strings.TrimSpace(mp)
				owner = strings.TrimSpace(owner)
				if ok && mp != "" && owner != "" {
					owners[mp] = owner
				}
			}
		}
		info := &gpuDockerInfo{
			id:          id,
			name:        name,
			configUser:  cfgUser,
			mounts:      mounts,
			mountOwners: owners,
		}
		out[id] = info
		if len(id) >= 12 {
			out[id[:12]] = info
		}
	}
	return out
}

func isPersonalMountRoot(segs []string) bool {
	if len(segs) >= 2 && (segs[0] == "home" || segs[0] == "user" || segs[0] == "users") {
		u := segs[1]
		return !genericPathSegments[u] && !sharedMountSegments[u] && !numericOnlyRe.MatchString(u)
	}
	if len(segs) >= 3 && (segs[0] == "public" || numberedSharedRootRe.MatchString(segs[0])) && segs[1] == "home" {
		u := segs[2]
		return !genericPathSegments[u] && !sharedMountSegments[u] && !numericOnlyRe.MatchString(u)
	}
	if len(segs) >= 3 && segs[0] == "parastor" && segs[1] == "share" {
		u := segs[2]
		return !genericPathSegments[u] && !sharedMountSegments[u] && !numericOnlyRe.MatchString(u)
	}
	return false
}

func isSharedOrSystemMount(rawPath string) bool {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return true
	}
	clean := path.Clean(trimmed)
	lower := strings.ToLower(clean)
	if lower == "/" || lower == "." {
		return true
	}
	segs := strings.Split(strings.TrimPrefix(lower, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return true
	}
	if systemTopDirs[segs[0]] {
		return true
	}
	// Paths already scoped under a personal user directory (e.g. /public/home/alice/models
	// or /home/bob/hf_cache) belong to that user rather than a shared cluster store.
	if isPersonalMountRoot(segs) {
		return false
	}
	for _, seg := range segs {
		if sharedMountSegments[seg] {
			return true
		}
	}
	if len(segs) == 1 {
		return sharedTopRoots[segs[0]] || numberedSharedRootRe.MatchString(segs[0])
	}
	if len(segs) == 2 {
		switch segs[0] {
		case "parastor":
			return segs[1] == "share" || segs[1] == "shared" || segs[1] == "data"
		case "mnt", "storage":
			return sharedTopRoots[segs[1]] || numberedSharedRootRe.MatchString(segs[1]) || segs[1] == "common"
		default:
			if segs[0] == "public" || numberedSharedRootRe.MatchString(segs[0]) {
				return segs[1] == "home" || segs[1] == "share" || segs[1] == "shared" || segs[1] == "data" || segs[1] == "common"
			}
		}
	}
	if len(segs) >= 3 && segs[0] == "parastor" && segs[1] == "share" && genericPathSegments[segs[2]] {
		return true
	}
	return false
}

func extractPathSegments(s string, re *regexp.Regexp) []string {
	var out []string
	for _, match := range re.FindAllStringSubmatch(s, -1) {
		if len(match) < 2 {
			continue
		}
		candidate := strings.TrimSpace(match[1])
		lower := strings.ToLower(candidate)
		if candidate == "" || numericOnlyRe.MatchString(candidate) || genericPathSegments[lower] || sharedMountSegments[lower] {
			continue
		}
		out = appendUniqueCandidate(out, candidate)
	}
	return out
}

func extractStrictHomeUser(s string) string {
	if matches := extractPathSegments(s, strictHomeUserRe); len(matches) > 0 {
		return matches[0]
	}
	return ""
}

func extractWeakShareMountUser(mp string) string {
	for _, candidate := range extractPathSegments(mp, sharePathUserRe) {
		// Uncorroborated /parastor/share/<seg> mounts (e.g. chmod 700 user dirs) must look like
		// a lowercase Linux username so model/project dirs such as Qwen3-235B are not mistaken for users.
		if lowercaseLinuxUser.MatchString(candidate) {
			return candidate
		}
	}
	return ""
}

func isUsefulUsername(u string) bool {
	u = strings.TrimSpace(u)
	if u == "" || u == "root" || u == "UNKNOWN" || u == "nobody" || numericOnlyRe.MatchString(u) {
		return false
	}
	return true
}

func isTokenBoundary(b byte) bool {
	return !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9'))
}

func containerNameMatchesUser(containerName, user string) bool {
	name := strings.ToLower(strings.TrimSpace(containerName))
	u := strings.ToLower(strings.TrimSpace(user))
	if name == "" || u == "" {
		return false
	}
	for start := 0; start < len(name); {
		idx := strings.Index(name[start:], u)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(u)
		leftOK := pos == 0 || isTokenBoundary(name[pos-1])
		rightOK := end == len(name) || isTokenBoundary(name[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func disambiguateCandidates(candidates []string, command string, ctr *gpuDockerInfo) string {
	if len(candidates) == 1 {
		return candidates[0]
	}
	if len(candidates) == 0 {
		return ""
	}
	if command != "" {
		var cmdSegs []string
		cmdSegs = append(cmdSegs, extractPathSegments(command, strictHomeUserRe)...)
		cmdSegs = append(cmdSegs, extractPathSegments(command, sharePathUserRe)...)
		var cmdMatches []string
		for _, c := range candidates {
			for _, seg := range cmdSegs {
				if strings.EqualFold(c, seg) {
					cmdMatches = appendUniqueCandidate(cmdMatches, c)
					break
				}
			}
		}
		if len(cmdMatches) == 1 {
			return cmdMatches[0]
		}
	}
	if ctr == nil {
		return ""
	}
	var nameMatches []string
	for _, c := range candidates {
		if containerNameMatchesUser(ctr.name, c) {
			nameMatches = append(nameMatches, c)
		}
	}
	if len(nameMatches) == 1 {
		return nameMatches[0]
	}
	if cfgUser, _, _ := strings.Cut(ctr.configUser, ":"); isUsefulUsername(cfgUser) {
		for _, c := range candidates {
			if strings.EqualFold(c, cfgUser) {
				return c
			}
		}
	}
	return ""
}

func appendUniqueCandidate(list []string, candidate string) []string {
	if candidate == "" {
		return list
	}
	for _, existing := range list {
		if existing == candidate {
			return list
		}
	}
	return append(list, candidate)
}

func resolveGPUProcessUser(osUser, command string, inContainer bool, ctr *gpuDockerInfo) string {
	if !inContainer {
		if isUsefulUsername(osUser) {
			return osUser
		}
		if u := extractStrictHomeUser(command); u != "" {
			return u
		}
		return osUser
	}

	// Container process: host stat('%U') can suffer UID-namespace collisions (e.g. container UID 1000
	// mapping to an unrelated host user), so prefer explicit command/mount/docker evidence over osUser.
	// Only strict personal home directories (/home/<u>, /public*/home/<u>, /users?/<u>) may preempt
	// container mounts; uncorroborated /parastor/share/<seg> flags (such as --model-path /parastor/share/Qwen3-235B)
	// must never override mount attribution or be treated as a username.
	if u := extractStrictHomeUser(command); u != "" {
		return u
	}

	if ctr != nil {
		var strictPathCandidates []string
		var mountCandidates []string
		for _, mp := range ctr.mounts {
			if isSharedOrSystemMount(mp) {
				continue
			}
			if u := extractStrictHomeUser(mp); u != "" {
				strictPathCandidates = appendUniqueCandidate(strictPathCandidates, u)
				continue
			}
			// Real stat owner beats guessing a directory segment under /parastor/share/.
			if owner := ctr.mountOwners[mp]; isUsefulUsername(owner) {
				mountCandidates = appendUniqueCandidate(mountCandidates, owner)
			} else if u := extractWeakShareMountUser(mp); u != "" {
				mountCandidates = appendUniqueCandidate(mountCandidates, u)
			}
		}
		if len(strictPathCandidates) > 0 {
			return disambiguateCandidates(strictPathCandidates, command, ctr)
		}
		if len(mountCandidates) > 0 {
			return disambiguateCandidates(mountCandidates, command, ctr)
		}

		if cfgUser, _, _ := strings.Cut(ctr.configUser, ":"); isUsefulUsername(cfgUser) {
			return cfgUser
		}
		return ""
	}

	// Container detected via cgroup but docker inspect unavailable (e.g. permission denied):
	// fall back to host osUser (UI displays ContainerID alongside it).
	return osUser
}

func enrichGPUProcesses(procs []GPUProcess, psBody, dockerBody string) {
	psMap := parseGPUPSSection(psBody)
	dockerMap := parseGPUDockerSection(dockerBody)
	for i := range procs {
		p := &procs[i]
		info, ok := psMap[p.PID]
		if !ok {
			continue
		}
		p.OSUser = info.user
		if info.command != "" {
			p.Command = info.command
		}
		var ctr *gpuDockerInfo
		if info.containerID != "" {
			shortID := info.containerID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			p.ContainerID = shortID
			if c := dockerMap[info.containerID]; c != nil {
				ctr = c
			} else if c := dockerMap[shortID]; c != nil {
				ctr = c
			}
			if ctr != nil && ctr.name != "" {
				p.Container = ctr.name
			}
		}
		p.User = resolveGPUProcessUser(info.user, p.Command, info.containerID != "", ctr)
	}
}

func compareGPUProcess(a, b GPUProcess) int {
	ac, bc := 1<<30, 1<<30
	if len(a.Cards) > 0 {
		ac = a.Cards[0]
	}
	if len(b.Cards) > 0 {
		bc = b.Cards[0]
	}
	if ac != bc {
		return ac - bc
	}
	return a.PID - b.PID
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

func isNewerGPUProbe(existing, incoming GPUStatus) bool {
	if existing.probeSeq != 0 && incoming.probeSeq != 0 {
		return existing.probeSeq > incoming.probeSeq
	}
	if !existing.ProbeStartedAt.IsZero() && !incoming.ProbeStartedAt.IsZero() {
		return existing.ProbeStartedAt.After(incoming.ProbeStartedAt)
	}
	return false
}

func (p *Pool) setGPUStatus(alias string, snapRev, snapEpoch uint64, status GPUStatus, childRevs map[string]uint64, probeElapsed time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != snapEpoch {
		return false
	}
	aliasValid := false
	if _, ok := p.cfg.Nodes[alias]; ok && p.revisions[alias] == snapRev {
		if prev, hasPrev := p.gpuStatus[alias]; hasPrev && isNewerGPUProbe(prev, status) && (prev.Known || !status.Known) {
			return false
		}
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

// markGPUUnavailable transitions a previously observed host (and its inherited children)
// to Known=false with Error=reason while preserving its last UpdatedAt so fleet_status
// reports state="error" with observed_at/age_seconds instead of erasing history into never_polled.
// Hosts with zero prior observation history remain absent (never_polled).
func (p *Pool) markGPUUnavailable(alias string, snapRev, snapEpoch uint64, childRevs map[string]uint64, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch != snapEpoch {
		return
	}
	updateOne := func(key string, rev uint64, fromHost string) {
		if p.revisions[key] != rev {
			return
		}
		prev, existed := p.gpuStatus[key]
		if !existed || (prev.UpdatedAt.IsZero() && prev.Error == "") {
			return
		}
		p.gpuStatus[key] = GPUStatus{
			Known:          false,
			ProbeStartedAt: prev.ProbeStartedAt,
			UpdatedAt:      prev.UpdatedAt,
			Error:          reason,
			FromHost:       fromHost,
			probeSeq:       prev.probeSeq,
		}
	}
	updateOne(alias, snapRev, "")
	for child, childRev := range childRevs {
		updateOne(child, childRev, alias)
	}
}

// PollGPU probes all eligible allowed nodes for VRAM-based card availability.
// It never triggers interactive TOTP/password prompts: offline bastions and
// password-less password nodes are skipped, while direct key nodes auto-connect.
// Container aliases reuse their corresponding host's card status when configured;
// containers without a matching configured host are probed inside the container.
func (p *Pool) PollGPU(ctx context.Context) (GPUPollSummary, error) {
	var summary GPUPollSummary
	if err := ctx.Err(); err != nil {
		return summary, err
	}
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
				p.markGPUUnavailable(alias, snapRevs[alias], snapEpoch, childRevsFor(alias), fmt.Sprintf("跳板机 %s 未连接", bName))
				summary.Skipped++
				continue
			}
			if n.Via == "bastion" && n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(alias)) {
				p.markGPUUnavailable(alias, snapRevs[alias], snapEpoch, childRevsFor(alias), fmt.Sprintf("节点 %s 尚未输入密码", alias))
				summary.Skipped++
				continue
			}
			if _, ok := bastionSems[bName]; !ok {
				bastionSems[bName] = make(chan struct{}, gpuBastionConcurrency)
			}
		} else {
			if n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(alias)) {
				p.markGPUUnavailable(alias, snapRevs[alias], snapEpoch, childRevsFor(alias), fmt.Sprintf("节点 %s 尚未输入密码", alias))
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

			started := time.Now()
			probeSeq := p.gpuProbeSeq.Add(1)
			res, err := p.Run(withNoPrompt(ctx), alias, gpuProbeScript, "", gpuProbeTimeout, false)
			if ctx.Err() != nil {
				return
			}
			now := time.Now()
			elapsed := now.Sub(started)
			if err != nil {
				if p.setGPUStatus(alias, aliasRev, snapEpoch, GPUStatus{Known: false, ProbeStartedAt: started, UpdatedAt: now, Error: err.Error(), probeSeq: probeSeq}, childRevs, 0) {
					mu.Lock()
					summary.Failed++
					mu.Unlock()
				}
				return
			}
			parsed, parseErr := parseGPUProbeOutput(res.Stdout, res.Code, res.Stderr)
			if parseErr != nil {
				if p.setGPUStatus(alias, aliasRev, snapEpoch, GPUStatus{Known: false, ProbeStartedAt: started, UpdatedAt: now, Error: parseErr.Error(), probeSeq: probeSeq}, childRevs, 0) {
					mu.Lock()
					summary.Failed++
					mu.Unlock()
				}
				return
			}
			parsed.ProbeStartedAt = started
			parsed.UpdatedAt = now
			parsed.probeSeq = probeSeq
			if !p.setGPUStatus(alias, aliasRev, snapEpoch, parsed, childRevs, elapsed) {
				return
			}
			avail, tot, vendor := parsed.Available, parsed.Total, parsed.Vendor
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

// PollNodeGPU probes one allowed node (or its backing physical host for container aliases)
// for card availability and occupancy details without triggering interactive auth prompts.
func (p *Pool) PollNodeGPU(ctx context.Context, alias string) (GPUStatus, string, error) {
	if err := ctx.Err(); err != nil {
		return GPUStatus{}, "", err
	}
	cfg, snapRevs, snapEpoch := p.snapshotWithRevisions()
	if _, ok := cfg.Nodes[alias]; !ok {
		return GPUStatus{}, "", fmt.Errorf("未找到节点 %q", alias)
	}
	if !cfg.allowed(alias) {
		return GPUStatus{}, "", fmt.Errorf("节点 %q 不在白名单中", alias)
	}
	ctrToHost := containerHostMap(cfg)
	target := alias
	if hostAlias, ok := ctrToHost[alias]; ok {
		target = hostAlias
	}
	n := cfg.Nodes[target]
	var childRevs map[string]uint64
	for ctr, host := range ctrToHost {
		if host == target {
			if childRevs == nil {
				childRevs = map[string]uint64{}
			}
			childRevs[ctr] = snapRevs[ctr]
		}
	}
	if n.Via != "direct" {
		bName, err := cfg.routeBastion(n)
		if err != nil || !p.bastionLive(bName) {
			reason := fmt.Sprintf("跳板机 %s 未连接，无法刷新 %s", bName, target)
			p.markGPUUnavailable(target, snapRevs[target], snapEpoch, childRevs, reason)
			return GPUStatus{}, target, errors.New(reason)
		}
		if n.Via == "bastion" && n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(target)) {
			reason := fmt.Sprintf("节点 %s 尚未输入密码，无法刷新", target)
			p.markGPUUnavailable(target, snapRevs[target], snapEpoch, childRevs, reason)
			return GPUStatus{}, target, errors.New(reason)
		}
	} else if n.Auth == "password" && n.Password == "" && !p.hasCachedPassword(nodeAuthKey(target)) {
		reason := fmt.Sprintf("节点 %s 尚未输入密码，无法刷新", target)
		p.markGPUUnavailable(target, snapRevs[target], snapEpoch, childRevs, reason)
		return GPUStatus{}, target, errors.New(reason)
	}

	started := time.Now()
	probeSeq := p.gpuProbeSeq.Add(1)
	res, err := p.Run(withNoPrompt(ctx), target, gpuProbeScript, "", gpuProbeTimeout, false)
	if ctx.Err() != nil {
		return GPUStatus{}, target, ctx.Err()
	}
	now := time.Now()
	elapsed := now.Sub(started)
	if err != nil {
		p.setGPUStatus(target, snapRevs[target], snapEpoch, GPUStatus{Known: false, ProbeStartedAt: started, UpdatedAt: now, Error: err.Error(), probeSeq: probeSeq}, childRevs, 0)
		return GPUStatus{}, target, err
	}
	parsed, parseErr := parseGPUProbeOutput(res.Stdout, res.Code, res.Stderr)
	if parseErr != nil {
		p.setGPUStatus(target, snapRevs[target], snapEpoch, GPUStatus{Known: false, ProbeStartedAt: started, UpdatedAt: now, Error: parseErr.Error(), probeSeq: probeSeq}, childRevs, 0)
		return GPUStatus{}, target, parseErr
	}
	parsed.ProbeStartedAt = started
	parsed.UpdatedAt = now
	parsed.probeSeq = probeSeq
	p.setGPUStatus(target, snapRevs[target], snapEpoch, parsed, childRevs, elapsed)
	return parsed, target, nil
}

// MaintainGPU runs periodic background GPU status polling. Interval updates
// via SetGPUPollInterval or config reload take effect immediately.
// Optional afterPoll callbacks run after each completed poll (e.g., to keep remote
// job lease state fresh alongside periodic GPU snapshots).
func (p *Pool) MaintainGPU(ctx context.Context, afterWarmUp <-chan struct{}, afterPoll ...func(context.Context)) {
	runPoll := func() {
		if _, err := p.PollGPU(ctx); err == nil {
			for _, fn := range afterPoll {
				if fn != nil {
					fn(ctx)
				}
			}
		}
	}
	if afterWarmUp != nil {
		select {
		case <-ctx.Done():
			return
		case <-afterWarmUp:
		}
	}
	if p.GPUPollInterval() > 0 {
		runPoll()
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
			runPoll()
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
			runPoll()
		case <-p.gpuIntervalWake:
			timer.Stop()
		}
	}
}
