package main

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	jobMarkerReserved        = "__RMCP_RESERVED__"
	jobMarkerConflict        = "__RMCP_CONFLICT__"
	jobMarkerCorrupt         = "__RMCP_CORRUPT__"
	jobMarkerInvalidJSON     = "__RMCP_INVALID_JSON__"
	jobMarkerFileSep         = "__RMCP_FILE_SEP__"
	jobMarkerLockTimeout     = "__RMCP_LOCK_TIMEOUT__"
	jobMarkerJobJSON         = "__RMCP_JOB_JSON__"
	jobMarkerNotFound        = "__RMCP_NOT_FOUND__"
	jobMarkerEmpty           = "__RMCP_EMPTY__"
	jobMarkerWritten         = "__RMCP_WRITTEN__"
	jobMarkerStateConflict   = "__RMCP_STATE_CONFLICT__"
	jobMarkerSafeguard       = "__RMCP_SAFEGUARD__"
	jobMarkerLaunchAborted   = "__RMCP_LAUNCH_ABORTED__"
	jobMarkerDockerRunFailed = "__RMCP_DOCKER_RUN_FAILED__"
	jobMarkerCID             = "__RMCP_CID__"
	jobMarkerInspect         = "__RMCP_INSPECT__"
	jobMarkerByID            = "__RMCP_BY_ID__"
	jobMarkerByIDMissing     = "__RMCP_BY_ID_MISSING__"
	jobMarkerByName          = "__RMCP_BY_NAME__"
	jobMarkerByNameMiss      = "__RMCP_BY_NAME_MISSING__"
	jobMarkerDockerErr       = "__RMCP_DOCKER_ERR__"
	jobMarkerTop             = "__RMCP_TOP__"
	jobMarkerStopDone        = "__RMCP_STOP_DONE__"
	jobMarkerVerifyCtr       = "__RMCP_VERIFY_CTR__"
	jobMarkerVerifyPIDs      = "__RMCP_VERIFY_PIDS__"
	jobMarkerVerifyPorts     = "__RMCP_VERIFY_PORTS__"
	jobMarkerVerifyGPU       = "__RMCP_VERIFY_GPU__"
	jobMarkerVerifyGPUEnd    = "__RMCP_VERIFY_GPU_END__"
	jobMarkerGPUPidErr       = "__GPU_PID_ERR__"
	jobMarkerPortsOpen       = "__RMCP_PORTS_OPEN__"
	jobMarkerPortsErr        = "__RMCP_PORTS_ERR__"
)

// jobStrictGPUProbeScript wraps gpuProbeScript semantics with fail-closed SMI PID queries
// so failed --showpids / --query-compute-apps calls NEVER masquerade as "0 GPU processes"
// during release verification or autonomous reclaim.
func jobStrictGPUProbeScript() string {
	s := gpuProbeScript
	s = strings.Replace(s,
		`_spids=$("$_smi" --showpids 2>/dev/null)`,
		`_spids=$("$_smi" --showpids 2>/dev/null) || { echo "`+jobMarkerGPUPidErr+`"; exit 1; }`,
		1,
	)
	s = strings.Replace(s,
		`_apps=$(nvidia-smi --query-compute-apps=pid,gpu_uuid,process_name,used_memory --format=csv,noheader,nounits 2>/dev/null)`,
		`_apps=$(nvidia-smi --query-compute-apps=pid,gpu_uuid,process_name,used_memory --format=csv,noheader,nounits 2>/dev/null) || { echo "`+jobMarkerGPUPidErr+`"; exit 1; }`,
		1,
	)
	return s
}

func remoteStateDirExpr(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return `"${XDG_STATE_HOME:-$HOME/.local/state}/remote-mcp-jobs"`
	}
	return quotePath(dir)
}

func joinIntsCSV(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

// lockHelpersShell emits trap-safe lock helpers for both per-job locks (FD 8)
// and host-wide lease locks (FD 9). Lock order is ALWAYS job lock -> leases lock.
const lockHelpersShell = `_jld=""
_lld=""
_unlock_leases() {
  if [ -n "$_lld" ]; then
    rmdir "$_lld" 2>/dev/null || true
    _lld=""
  fi
  exec 9>&- 2>/dev/null || true
}
_unlock_job() {
  if [ -n "$_jld" ]; then
    rmdir "$_jld" 2>/dev/null || true
    _jld=""
  fi
  exec 8>&- 2>/dev/null || true
}
trap '_unlock_leases; _unlock_job' EXIT
_lock_leases() {
  _l_dir="$1"
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$_l_dir/leases.lock"
    flock -w 15 9 || { echo "__RMCP_LOCK_TIMEOUT__"; return 1; }
  else
    _target="$_l_dir/leases.lock.d"
    _i=0
    while ! mkdir "$_target" 2>/dev/null; do
      _i=$((_i + 1))
      [ "$_i" -ge 300 ] && { echo "__RMCP_LOCK_TIMEOUT__"; return 1; }
      sleep 0.05
    done
    _lld="$_target"
  fi
  return 0
}
_lock_job() {
  _l_dir="$1"
  _l_jid="$2"
  if command -v flock >/dev/null 2>&1; then
    exec 8>"$_l_dir/.$_l_jid.lock"
    flock -w 30 8 || { echo "__RMCP_LOCK_TIMEOUT__"; return 1; }
  else
    _target="$_l_dir/.$_l_jid.lock.d"
    _i=0
    while ! mkdir "$_target" 2>/dev/null; do
      _i=$((_i + 1))
      [ "$_i" -ge 600 ] && { echo "__RMCP_LOCK_TIMEOUT__"; return 1; }
      sleep 0.05
    done
    _jld="$_target"
  fi
  return 0
}`

const dockerNotFoundHelperShell = `_is_docker_not_found() {
  printf '%s\n' "$1" | grep -qiE 'no such (object|container)|error: no such'
}`

// jsonValidateHelperShell validates a staged JobRecord JSON file strictly before mv -f.
// Uses python3 json.load when available, else strict POSIX awk structural + field check.
const jsonValidateHelperShell = `_validate_job_json() {
  _vf="$1"
  [ -s "$_vf" ] || return 1
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_vf" <<'RMCP_VAL_PY' >/dev/null 2>&1
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    doc = json.load(fh)
assert isinstance(doc, dict)
assert isinstance(doc.get("job_id"), str) and doc["job_id"]
assert doc.get("lease_state") in ("active", "cleanup_pending", "released")
assert isinstance(doc.get("gpu_ids"), list)
for g in doc["gpu_ids"]:
    assert isinstance(g, int) and not isinstance(g, bool) and g >= 0
RMCP_VAL_PY
    return $?
  fi
  awk '
    { txt = txt $0 "\n" }
    END {
      gsub(/^[[:space:]]+|[[:space:]]+$/, "", txt)
      if (substr(txt, 1, 1) != "{" || substr(txt, length(txt), 1) != "}") exit 1
      # Walk characters to verify balanced quotes, braces, brackets
      in_str = 0; esc = 0; braces = 0; brackets = 0
      n = length(txt)
      for (i = 1; i <= n; i++) {
        ch = substr(txt, i, 1)
        if (in_str) {
          if (esc) { esc = 0 }
          else if (ch == "\\") { esc = 1 }
          else if (ch == "\"") { in_str = 0 }
        } else {
          if (ch == "\"") { in_str = 1 }
          else if (ch == "{") { braces++ }
          else if (ch == "}") { braces--; if (braces < 0) exit 1 }
          else if (ch == "[") { brackets++ }
          else if (ch == "]") { brackets--; if (brackets < 0) exit 1 }
        }
      }
      if (in_str || braces != 0 || brackets != 0) exit 1
      if (txt !~ /"job_id"[[:space:]]*:[[:space:]]*"[^"]+"/) exit 1
      if (txt !~ /"lease_state"[[:space:]]*:[[:space:]]*"(active|cleanup_pending|released)"/) exit 1
      if (txt !~ /"gpu_ids"[[:space:]]*:[[:space:]]*\[[[:space:]0-9,]*\]/) exit 1
      exit 0
    }
  ' "$_vf" >/dev/null 2>&1
}`

// jsonLeaseScanAwk classifies a single lease JSON file into HIT, OK, or CORRUPT
// without requiring python3.
const jsonLeaseScanAwk = `
  { txt = txt $0 "\n" }
  END {
    gsub(/^[[:space:]]+|[[:space:]]+$/, "", txt)
    if (length(txt) < 2 || substr(txt, 1, 1) != "{" || substr(txt, length(txt), 1) != "}") {
      print "CORRUPT"; exit 0
    }
    in_str = 0; esc = 0; braces = 0; brackets = 0
    n = length(txt)
    for (i = 1; i <= n; i++) {
      ch = substr(txt, i, 1)
      if (in_str) {
        if (esc) { esc = 0 }
        else if (ch == "\\") { esc = 1 }
        else if (ch == "\"") { in_str = 0 }
      } else {
        if (ch == "\"") { in_str = 1 }
        else if (ch == "{") { braces++ }
        else if (ch == "}") { braces--; if (braces < 0) { print "CORRUPT"; exit 0 } }
        else if (ch == "[") { brackets++ }
        else if (ch == "]") { brackets--; if (brackets < 0) { print "CORRUPT"; exit 0 } }
      }
    }
    if (in_str || braces != 0 || brackets != 0) { print "CORRUPT"; exit 0 }

    # Check top-level fields anchored by newline/indent or opening brace
    lease_ok = 0; released = 0
    if (match(txt, /(^|\n)[[:space:]]*"lease_state"[[:space:]]*:[[:space:]]*"[^"]*"/)) {
      seg = substr(txt, RSTART, RLENGTH)
      sub(/^[^:]*:[[:space:]]*"/, "", seg)
      sub(/"$/, "", seg)
      if (seg == "released") { lease_ok = 1; released = 1 }
      else if (seg == "active" || seg == "cleanup_pending") { lease_ok = 1 }
    }
    if (!lease_ok) { print "CORRUPT"; exit 0 }

    if (!match(txt, /(^|\n)[[:space:]]*"gpu_ids"[[:space:]]*:[[:space:]]*\[[^]]*\]/)) {
      print "CORRUPT"; exit 0
    }
    gseg = substr(txt, RSTART, RLENGTH)
    sub(/^[^[]*\[/, "", gseg)
    sub(/\].*$/, "", gseg)
    if (gseg !~ /^[[:space:]]*([0-9]+([[:space:]]*,[[:space:]]*[0-9]+)*)?[[:space:]]*$/) {
      print "CORRUPT"; exit 0
    }
    gsub(/[[:space:]]/, "", gseg)
    if (!released && gseg == "") {
      print "CORRUPT"; exit 0
    }
    if (released) { print "OK"; exit 0 }

    nw = split(want, w, ",")
    for (i = 1; i <= nw; i++) if (w[i] != "") req[w[i]] = 1
    ng = split(gseg, g, ",")
    for (j = 1; j <= ng; j++) {
      if (g[j] != "" && (g[j] in req)) { print "HIT"; exit 0 }
    }
    print "OK"
  }
`

// buildReserveLeaseScript atomically checks all existing job records under leases.lock
// for overlapping non-released GPU leases, fails closed on ANY corrupt/unreadable JSON,
// validates the incoming JSON before atomic mv -f, and writes the new JobRecord JSON from stdin.
func buildReserveLeaseScript(stateDir, jobID string, gpuIDs []int) string {
	wantCSV := joinIntsCSV(gpuIDs)
	return fmt.Sprintf(`set -u
_dir=%s
mkdir -p "$_dir" || exit 1
%s
%s
_lock_leases "$_dir" || exit 1
_want=%s
_conflicts=""
_corrupt=""
for _f in "$_dir"/*.json; do
  [ -e "$_f" ] || continue
  if [ ! -f "$_f" ] || [ ! -r "$_f" ]; then
    _corrupt="${_corrupt}${_f}
"
    continue
  fi
  if command -v python3 >/dev/null 2>&1; then
    _cls=$(python3 - "$_f" "$_want" <<'RMCP_SCAN_PY' 2>/dev/null
import json, sys
path, want_csv = sys.argv[1], sys.argv[2]
want = {int(x) for x in want_csv.split(",") if x.strip().isdigit()}
try:
    with open(path, "r", encoding="utf-8") as fh:
        doc = json.load(fh)
    if not isinstance(doc, dict):
        print("CORRUPT"); sys.exit(0)
    ls = doc.get("lease_state")
    if ls not in ("active", "cleanup_pending", "released"):
        print("CORRUPT"); sys.exit(0)
    gids = doc.get("gpu_ids")
    if not isinstance(gids, list):
        print("CORRUPT"); sys.exit(0)
    parsed = []
    for g in gids:
        if isinstance(g, bool) or not isinstance(g, int) or g < 0:
            print("CORRUPT"); sys.exit(0)
        parsed.append(g)
    if ls != "released" and len(parsed) == 0:
        print("CORRUPT"); sys.exit(0)
except Exception:
    print("CORRUPT"); sys.exit(0)
if ls == "released":
    print("OK")
elif any(g in want for g in parsed):
    print("HIT")
else:
    print("OK")
RMCP_SCAN_PY
    )
    [ -z "$_cls" ] && _cls="CORRUPT"
  else
    _cls=$(awk -v want="$_want" '%s' "$_f" 2>/dev/null)
    [ -z "$_cls" ] && _cls="CORRUPT"
  fi
  case "$_cls" in
    HIT)
      _conflicts="${_conflicts}${_f}
"
      ;;
    OK) ;;
    *)
      _corrupt="${_corrupt}${_f}
"
      ;;
  esac
done
if [ -n "$_corrupt" ]; then
  printf '%%s' "$_corrupt" | while IFS= read -r _cf; do
    [ -z "$_cf" ] && continue
    echo "%s $_cf"
  done
  exit 0
fi
if [ -n "$_conflicts" ]; then
  echo "%s"
  _first=1
  printf '%%s' "$_conflicts" | while IFS= read -r _cf; do
    [ -z "$_cf" ] && continue
    if [ "$_first" -eq 0 ]; then
      echo "%s"
    fi
    _first=0
    cat "$_cf"
    echo ""
  done
  exit 0
fi
_dst="$_dir/"%s".json"
_tmp="$_dir/."%s".json.tmp.$$"
cat > "$_tmp" || { rm -f "$_tmp"; exit 1; }
if ! _validate_job_json "$_tmp"; then
  rm -f "$_tmp"
  echo "%s"
  exit 1
fi
mv -f "$_tmp" "$_dst" || { rm -f "$_tmp"; exit 1; }
echo "%s"
`,
		remoteStateDirExpr(stateDir),
		lockHelpersShell,
		jsonValidateHelperShell,
		shellQuote(wantCSV),
		jsonLeaseScanAwk,
		jobMarkerCorrupt,
		jobMarkerConflict,
		jobMarkerFileSep,
		shellQuote(jobID),
		shellQuote(jobID),
		jobMarkerInvalidJSON,
		jobMarkerReserved,
	)
}

func buildWriteJobScript(stateDir, jobID string, allowedStateLeases ...string) string {
	guard := ""
	if len(allowedStateLeases) > 0 {
		var cases []string
		for _, pair := range allowedStateLeases {
			cases = append(cases, shellQuote(pair))
		}
		guard = fmt.Sprintf(`if [ -f "$_dst" ]; then
  _cur_st=$(awk '/^[[:space:]]*"state"[[:space:]]*:/ { s=$0; sub(/^[^:]*:[[:space:]]*"/, "", s); sub(/".*$/, "", s); print s; exit }' "$_dst" 2>/dev/null)
  _cur_ls=$(awk '/^[[:space:]]*"lease_state"[[:space:]]*:/ { s=$0; sub(/^[^:]*:[[:space:]]*"/, "", s); sub(/".*$/, "", s); print s; exit }' "$_dst" 2>/dev/null)
  case "${_cur_st}|${_cur_ls}" in
    %s) ;;
    *)
      echo "%s ${_cur_st}|${_cur_ls}"
      exit 0
      ;;
  esac
fi
`, strings.Join(cases, "|"), jobMarkerStateConflict)
	}
	return fmt.Sprintf(`set -u
_dir=%s
mkdir -p "$_dir" || exit 1
%s
%s
_lock_job "$_dir" %s || exit 1
_lock_leases "$_dir" || exit 1
_dst="$_dir/"%s".json"
%s_tmp="$_dir/."%s".json.tmp.$$"
cat > "$_tmp" || { rm -f "$_tmp"; exit 1; }
if ! _validate_job_json "$_tmp"; then
  rm -f "$_tmp"
  echo "%s"
  exit 1
fi
mv -f "$_tmp" "$_dst" || { rm -f "$_tmp"; exit 1; }
echo "%s"
`,
		remoteStateDirExpr(stateDir),
		lockHelpersShell,
		jsonValidateHelperShell,
		shellQuote(jobID),
		shellQuote(jobID),
		guard,
		shellQuote(jobID),
		jobMarkerInvalidJSON,
		jobMarkerWritten,
	)
}

func buildReadJobScript(stateDir, jobID string) string {
	return fmt.Sprintf(`_dir=%s
_f="$_dir/"%s".json"
if [ ! -f "$_f" ]; then
  echo "%s"
  exit 0
fi
echo "%s"
cat "$_f"
`,
		remoteStateDirExpr(stateDir),
		shellQuote(jobID),
		jobMarkerNotFound,
		jobMarkerJobJSON,
	)
}

func buildListJobsScript(stateDir string) string {
	return fmt.Sprintf(`_dir=%s
if [ ! -e "$_dir" ]; then
  echo "%s"
  exit 0
fi
if [ ! -d "$_dir" ] || [ ! -r "$_dir" ] || [ ! -x "$_dir" ]; then
  echo "lease directory unreadable: $_dir" >&2
  exit 1
fi
_found=0
for _f in "$_dir"/*.json; do
  [ -f "$_f" ] || continue
  if [ "$_found" -eq 1 ]; then
    echo "%s"
  fi
  _found=1
  cat "$_f"
  echo ""
done
if [ "$_found" -eq 0 ]; then
  echo "%s"
fi
`,
		remoteStateDirExpr(stateDir),
		jobMarkerEmpty,
		jobMarkerFileSep,
		jobMarkerEmpty,
	)
}

// buildListActiveLeasesScript emits ONLY non-released leases with compact fields
// so finished-job history cannot blow past the 256 KiB output budget.
// Any corrupt/unreadable lease directory or JSON emits __RMCP_CORRUPT__ so fleet_status fails closed to unknown.
func buildListActiveLeasesScript(stateDir string) string {
	return fmt.Sprintf(`set -u
_dir=%s
if [ ! -e "$_dir" ]; then
  echo "%s"
  exit 0
fi
if [ ! -d "$_dir" ] || [ ! -r "$_dir" ] || [ ! -x "$_dir" ]; then
  echo "%s $_dir"
  exit 0
fi
_found=0
for _f in "$_dir"/*.json; do
  [ -e "$_f" ] || continue
  if [ ! -f "$_f" ] || [ ! -r "$_f" ]; then
    echo "%s $_f"
    exit 0
  fi
  if command -v python3 >/dev/null 2>&1; then
    _out=$(python3 - "$_f" <<'RMCP_ACT_PY' 2>/dev/null
import json, sys
try:
    with open(sys.argv[1], "r", encoding="utf-8") as fh:
        doc = json.load(fh)
    if not isinstance(doc, dict):
        print("CORRUPT"); sys.exit(0)
    ls = doc.get("lease_state")
    if ls not in ("active", "cleanup_pending", "released"):
        print("CORRUPT"); sys.exit(0)
    gids = doc.get("gpu_ids")
    if not isinstance(gids, list):
        print("CORRUPT"); sys.exit(0)
    for g in gids:
        if isinstance(g, bool) or not isinstance(g, int) or g < 0:
            print("CORRUPT"); sys.exit(0)
    if ls != "released" and len(gids) == 0:
        print("CORRUPT"); sys.exit(0)
    if ls == "released":
        print("SKIP"); sys.exit(0)
    compact = {
        "job_id": doc.get("job_id", ""),
        "physical_host": doc.get("physical_host", ""),
        "gpu_ids": gids,
        "state": doc.get("state", ""),
        "lease_state": ls,
        "owner": doc.get("owner", ""),
        "expires_at": doc.get("expires_at", ""),
    }
    print(json.dumps(compact, separators=(",", ":")))
except Exception:
    print("CORRUPT")
RMCP_ACT_PY
    )
    [ -z "$_out" ] && _out="CORRUPT"
  else
    _out=$(awk '
      function jstr(k,   pat, s) {
        pat = "(^|\n)[[:space:]]*\"" k "\"[[:space:]]*:[[:space:]]*\"[^\"]*\""
        if (match(txt, pat)) {
          s = substr(txt, RSTART, RLENGTH)
          sub(/^[^:]*:[[:space:]]*"/, "", s)
          sub(/"$/, "", s)
          return s
        }
        return ""
      }
      { txt = txt $0 "\n" }
      END {
        gsub(/^[[:space:]]+|[[:space:]]+$/, "", txt)
        if (length(txt) < 2 || substr(txt, 1, 1) != "{" || substr(txt, length(txt), 1) != "}") { print "CORRUPT"; exit 0 }
        ls = jstr("lease_state")
        if (ls != "active" && ls != "cleanup_pending" && ls != "released") { print "CORRUPT"; exit 0 }
        if (!match(txt, /(^|\n)[[:space:]]*"gpu_ids"[[:space:]]*:[[:space:]]*\[[^]]*\]/)) { print "CORRUPT"; exit 0 }
        gseg = substr(txt, RSTART, RLENGTH)
        sub(/^[^[]*\[/, "", gseg); sub(/\].*$/, "", gseg)
        if (gseg !~ /^[[:space:]]*([0-9]+([[:space:]]*,[[:space:]]*[0-9]+)*)?[[:space:]]*$/) { print "CORRUPT"; exit 0 }
        gsub(/[[:space:]]/, "", gseg)
        if (ls != "released" && gseg == "") { print "CORRUPT"; exit 0 }
        if (ls == "released") { print "SKIP"; exit 0 }
        printf "{\"job_id\":\"%%s\",\"physical_host\":\"%%s\",\"gpu_ids\":[%%s],\"state\":\"%%s\",\"lease_state\":\"%%s\",\"owner\":\"%%s\",\"expires_at\":\"%%s\"}\n",
          jstr("job_id"), jstr("physical_host"), gseg, jstr("state"), ls, jstr("owner"), jstr("expires_at")
      }
    ' "$_f" 2>/dev/null)
    [ -z "$_out" ] && _out="CORRUPT"
  fi
  if [ "$_out" = "CORRUPT" ]; then
    echo "%s $_f"
    exit 0
  fi
  if [ "$_out" = "SKIP" ]; then
    continue
  fi
  if [ "$_found" -eq 1 ]; then
    echo "%s"
  fi
  _found=1
  printf '%%s\n' "$_out"
done
if [ "$_found" -eq 0 ]; then
  echo "%s"
fi
`,
		remoteStateDirExpr(stateDir),
		jobMarkerEmpty,
		jobMarkerCorrupt,
		jobMarkerCorrupt,
		jobMarkerCorrupt,
		jobMarkerFileSep,
		jobMarkerEmpty,
	)
}

// buildProbePortsScript captures any requested ports that are ALREADY listening
// prior to container start so unprivileged verification does not blame pre-existing listeners.
func buildProbePortsScript(ports []int) string {
	portStrs := make([]string, len(ports))
	for i, p := range ports {
		portStrs[i] = strconv.Itoa(p)
	}
	return fmt.Sprintf(`set -u
_listen=""
_ok=0
if command -v ss >/dev/null 2>&1; then
  if _listen=$(ss -ltnH 2>/dev/null); then
    _ok=1
  fi
fi
if [ "$_ok" -eq 0 ] && command -v netstat >/dev/null 2>&1; then
  if _listen=$(netstat -ltn 2>/dev/null); then
    _ok=1
  fi
fi
if [ "$_ok" -eq 0 ]; then
  echo "%s no working ss or netstat available"
  exit 0
fi
_open=""
for _pt in %s; do
  if printf '%%s\n' "$_listen" | grep -qE "(:|\.)($_pt)([[:space:]]|$)"; then
    _open="$_open $_pt"
  fi
done
echo "%s $_open"
`,
		jobMarkerPortsErr,
		strings.Join(portStrs, " "),
		jobMarkerPortsOpen,
	)
}

// portCheckHelperShell checks declared listening ports scoped strictly to job-owned PIDs
// (when ss -ltnpH / netstat -ltnp exposes PIDs) or to ports not already open before launch.
// Fails closed (returns 2) if neither ss nor netstat works when ports must be verified.
const portCheckHelperShell = `_check_job_ports() {
  _want_ports="$1"
  _own_pids="$2"
  _pre_open="$3"
  _port_fail=""
  [ -z "$_want_ports" ] && return 0

  _listen=""
  _has_pid_tool=0
  _ok=0
  if command -v ss >/dev/null 2>&1; then
    if _listen=$(ss -ltnpH 2>/dev/null); then
      _ok=1; _has_pid_tool=1
    elif _listen=$(ss -ltnH 2>/dev/null); then
      _ok=1
    fi
  fi
  if [ "$_ok" -eq 0 ] && command -v netstat >/dev/null 2>&1; then
    if _listen=$(netstat -ltnp 2>/dev/null); then
      _ok=1; _has_pid_tool=1
    elif _listen=$(netstat -ltn 2>/dev/null); then
      _ok=1
    fi
  fi
  if [ "$_ok" -eq 0 ]; then
    _port_fail="ERROR: neither ss nor netstat succeeded for port release verification"
    return 2
  fi

  _port_fail=$(printf '%s\n' "$_listen" | awk -v ports="$_want_ports" -v own="$_own_pids" -v pre="$_pre_open" '
    BEGIN {
      np = split(ports, pa, /[ ,]+/)
      for (i = 1; i <= np; i++) if (pa[i] != "") want[pa[i]] = 1
      no = split(own, oa, /[ ,]+/)
      for (i = 1; i <= no; i++) if (oa[i] != "") ownpid[oa[i]] = 1
      nr = split(pre, ra, /[ ,]+/)
      for (i = 1; i <= nr; i++) if (ra[i] != "") preopen[ra[i]] = 1
    }
    {
      line = $0
      for (pt in want) {
        pat = "(:|\\.)" pt "([[:space:]]|$)"
        if (line ~ pat) {
          # Check ss -p format: pid=1234
          saw_pid = 0
          tmp = line
          while (match(tmp, /pid=[0-9]+/)) {
            saw_pid = 1
            p = substr(tmp, RSTART + 4, RLENGTH - 4)
            if (p in ownpid) bad[pt] = 1
            tmp = substr(tmp, RSTART + RLENGTH)
          }
          # Check netstat -p format: 1234/prog at end of line
          if (!saw_pid && match(line, /[[:space:]][0-9]+\/[^[:space:]]+/)) {
            saw_pid = 1
            p = substr(line, RSTART, RLENGTH)
            gsub(/^[[:space:]]+/, "", p)
            sub(/\/.*$/, "", p)
            if (p in ownpid) bad[pt] = 1
          }
          if (!saw_pid) {
            if (!(pt in preopen)) bad[pt] = 1
          }
        }
      }
    }
    END {
      out = ""
      for (pt in bad) out = (out == "" ? pt : out " " pt)
      print out
    }
  ')
  [ -z "$_port_fail" ] && return 0
  return 1
}`

// posixUpdateJobJSONShell atomically updates fields in <job_id>.json under leases.lock.
// Works both with python3 and pure POSIX awk (with JSON string escaping).
const posixUpdateJobJSONShell = `_update_job_json_locked() {
  _uj_file="$1"
  _uj_state="$2"
  _uj_lease="$3"
  _uj_cstatus="$4"
  _uj_cerr="$5"
  _uj_mismatch="$6"
  _uj_cid="$7"
  _uj_started="$8"
  _uj_cpid="$9"
  shift 9
  _uj_cpids="$1"
  _uj_ec="$2"
  _uj_now=$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo "")

  _uj_dir=$(dirname "$_uj_file")
  _uj_base=$(basename "$_uj_file")
  _uj_tmp="$_uj_dir/.$_uj_base.upd.$$"

  if command -v python3 >/dev/null 2>&1; then
    python3 - "$_uj_file" "$_uj_tmp" "$_uj_state" "$_uj_lease" "$_uj_cstatus" "$_uj_cerr" "$_uj_mismatch" "$_uj_cid" "$_uj_started" "$_uj_cpid" "$_uj_cpids" "$_uj_ec" "$_uj_now" <<'RMCP_UPD_PY' || { rm -f "$_uj_tmp"; return 1; }
import json, sys
src, dst, st, ls, cs, ce, mm, cid, started, cpid, cpids, ec, now = sys.argv[1:14]
with open(src, "r", encoding="utf-8") as fh:
    doc = json.load(fh)
if st:
    doc["state"] = st
if ls:
    doc["lease_state"] = ls
if cs != "__KEEP__":
    doc["cleanup_status"] = cs
if ce != "__KEEP__":
    doc["cleanup_error"] = ce
if mm in ("true", "false"):
    doc["ownership_mismatch"] = (mm == "true")
if cid:
    doc["container_id"] = cid
if started:
    doc["container_started_at"] = started
if cpid and cpid.isdigit() and int(cpid) > 0:
    doc["container_pid"] = int(cpid)
if cpids:
    existing = set(doc.get("container_pids") or [])
    for tok in cpids.replace(",", " ").split():
        if tok.isdigit() and int(tok) > 0:
            existing.add(int(tok))
    if existing:
        doc["container_pids"] = sorted(existing)
if ec != "" and ec != "__KEEP__":
    try:
        doc["exit_code"] = int(ec)
    except ValueError:
        pass
if now:
    doc["updated_at"] = now
with open(dst, "w", encoding="utf-8") as fh:
    json.dump(doc, fh, indent=2)
    fh.write("\n")
RMCP_UPD_PY
  else
    awk -v st="$_uj_state" -v ls="$_uj_lease" -v cs="$_uj_cstatus" -v ce="$_uj_cerr" \
        -v mm="$_uj_mismatch" -v cid="$_uj_cid" -v started="$_uj_started" \
        -v cpid="$_uj_cpid" -v cpids="$_uj_cpids" -v ec="$_uj_ec" -v now="$_uj_now" '
      function jesc(s,   r) {
        r = s
        gsub(/\\/, "\\\\", r)
        gsub(/"/, "\\\"", r)
        gsub(/\r/, "", r)
        gsub(/\n/, "\\n", r)
        gsub(/\t/, "\\t", r)
        return r
      }
      function set_str(key, val,   pat, rep, repl) {
        if (val == "" || val == "__KEEP__") return
        rep = "  \"" key "\": \"" jesc(val) "\""
        pat = "(^|\n)  \"" key "\": \"[^\"]*\""
        if (match(txt, pat)) {
          prefix = substr(txt, 1, RSTART - 1)
          matched = substr(txt, RSTART, RLENGTH)
          suffix = substr(txt, RSTART + RLENGTH)
          lead = (substr(matched, 1, 1) == "\n") ? "\n" : ""
          txt = prefix lead rep suffix
        } else {
          sub(/\n}[[:space:]]*$/, ",\n" rep "\n}", txt)
        }
      }
      function set_str_allow_empty(key, val,   pat, rep) {
        if (val == "__KEEP__") return
        rep = "  \"" key "\": \"" jesc(val) "\""
        pat = "(^|\n)  \"" key "\": \"[^\"]*\""
        if (match(txt, pat)) {
          prefix = substr(txt, 1, RSTART - 1)
          matched = substr(txt, RSTART, RLENGTH)
          suffix = substr(txt, RSTART + RLENGTH)
          lead = (substr(matched, 1, 1) == "\n") ? "\n" : ""
          txt = prefix lead rep suffix
        } else if (val != "") {
          sub(/\n}[[:space:]]*$/, ",\n" rep "\n}", txt)
        }
      }
      function set_raw(key, rawval,   pat, rep) {
        if (rawval == "" || rawval == "__KEEP__") return
        rep = "  \"" key "\": " rawval
        pat = "(^|\n)  \"" key "\": (true|false|-?[0-9]+|\\[[^]]*\\])"
        if (match(txt, pat)) {
          prefix = substr(txt, 1, RSTART - 1)
          matched = substr(txt, RSTART, RLENGTH)
          suffix = substr(txt, RSTART + RLENGTH)
          lead = (substr(matched, 1, 1) == "\n") ? "\n" : ""
          txt = prefix lead rep suffix
        } else {
          sub(/\n}[[:space:]]*$/, ",\n" rep "\n}", txt)
        }
      }
      { txt = txt $0 "\n" }
      END {
        sub(/[[:space:]]+$/, "", txt)
        set_str("state", st)
        set_str("lease_state", ls)
        set_str_allow_empty("cleanup_status", cs)
        set_str_allow_empty("cleanup_error", ce)
        if (mm == "true" || mm == "false") set_raw("ownership_mismatch", mm)
        set_str("container_id", cid)
        set_str("container_started_at", started)
        if (cpid ~ /^[0-9]+$/ && (cpid + 0) > 0) set_raw("container_pid", cpid)
        if (cpids != "") {
          n = split(cpids, arr, /[ ,]+/)
          out = ""
          for (i = 1; i <= n; i++) {
            if (arr[i] ~ /^[0-9]+$/ && (arr[i] + 0) > 0 && !(arr[i] in seen)) {
              seen[arr[i]] = 1
              out = (out == "" ? arr[i] : out ", " arr[i])
            }
          }
          if (out != "") set_raw("container_pids", "[" out "]")
        }
        if (ec ~ /^-?[0-9]+$/) set_raw("exit_code", ec)
        set_str("updated_at", now)
        print txt
      }
    ' "$_uj_file" > "$_uj_tmp" || { rm -f "$_uj_tmp"; return 1; }
  fi
  if ! _validate_job_json "$_uj_tmp"; then
    rm -f "$_uj_tmp"
    return 1
  fi
  mv -f "$_uj_tmp" "$_uj_file" || { rm -f "$_uj_tmp"; return 1; }
  return 0
}`

// buildReclaimScriptContent builds the self-contained POSIX sh autonomous reclaim script
// executed by systemd-run timers, detached sentinels, or detached exit watchers even after
// the local MCP process has exited. Enforces all Three Iron Laws WITHOUT requiring python3.
func buildReclaimScriptContent(stateDir, jobID string) string {
	return fmt.Sprintf(`#!/bin/sh
# Autonomous TTL / exit reclaim safeguard for remote-mcp job %s
set -u
PATH="$PATH:/usr/local/bin:/usr/bin:/bin:/sbin:/usr/sbin:/opt/hyhal/bin:/opt/dtk/bin:/opt/rocm/bin"
_dir=%s
_job_id=%s
_json="$_dir/$_job_id.json"
_log="$_dir/$_job_id.log"
_target_state="${1:-stopped}"
_exit_code_arg="${2:-__KEEP__}"
_remove_ctr="${3:-true}"

%s
%s
%s
%s
%s

[ -f "$_json" ] || exit 0
_lock_job "$_dir" "$_job_id" || exit 1
[ -f "$_json" ] || exit 0

_read_str_field() {
  awk -v k="$1" '
    { txt = txt $0 "\n" }
    END {
      pat = "(^|\n)[[:space:]]*\"" k "\"[[:space:]]*:[[:space:]]*\"[^\"]*\""
      if (match(txt, pat)) {
        s = substr(txt, RSTART, RLENGTH)
        sub(/^[^:]*:[[:space:]]*"/, "", s)
        sub(/"$/, "", s)
        print s
      }
    }
  ' "$_json" 2>/dev/null
}

_read_int_field() {
  awk -v k="$1" '
    { txt = txt $0 "\n" }
    END {
      pat = "(^|\n)[[:space:]]*\"" k "\"[[:space:]]*:[[:space:]]*-?[0-9]+"
      if (match(txt, pat)) {
        s = substr(txt, RSTART, RLENGTH)
        sub(/^[^:]*:[[:space:]]*/, "", s)
        print s
      }
    }
  ' "$_json" 2>/dev/null
}

_read_int_array() {
  awk -v k="$1" '
    { txt = txt $0 "\n" }
    END {
      pat = "(^|\n)[[:space:]]*\"" k "\"[[:space:]]*:[[:space:]]*\\[[^]]*\\]"
      if (match(txt, pat)) {
        s = substr(txt, RSTART, RLENGTH)
        sub(/^[^[]*\[/, "", s); sub(/\].*$/, "", s)
        gsub(/[^0-9]+/, " ", s)
        gsub(/^[[:space:]]+|[[:space:]]+$/, "", s)
        print s
      }
    }
  ' "$_json" 2>/dev/null
}

_read_int_map() {
  awk -v k="$1" '
    { txt = txt $0 "\n" }
    END {
      pat = "(^|\n)[[:space:]]*\"" k "\"[[:space:]]*:[[:space:]]*\\{[^}]*\\}"
      if (match(txt, pat)) {
        s = substr(txt, RSTART, RLENGTH)
        sub(/^[^{]*\{/, "", s); sub(/\}.*$/, "", s)
        out = ""
        while (match(s, /"[0-9]+"[[:space:]]*:[[:space:]]*-?[0-9]+/)) {
          pair = substr(s, RSTART, RLENGTH)
          kpart = pair; sub(/".*$/, "", kpart)
          gsub(/"/, "", pair); gsub(/[[:space:]]/, "", pair)
          sub(/:/, "=", pair)
          out = (out == "" ? pair : out " " pair)
          s = substr(s, RSTART + RLENGTH)
        }
        print out
      }
    }
  ' "$_json" 2>/dev/null
}

_persist() {
  _lock_leases "$_dir" || return 1
  _update_job_json_locked "$_json" "$1" "$2" "$3" "$4" "$5" "$6" "$7" "$8" "$9" "${10}"
  _prc=$?
  _unlock_leases
  return $_prc
}

_fail_pending() {
  _fp_status="$1"
  _fp_err="$2"
  _fp_mm="$3"
  _persist "cleanup_pending" "cleanup_pending" "$_fp_status" "$_fp_err" "$_fp_mm" "$_cid" "$_started" "$_cpid" "$_own_pids" "$_exit_code_arg" || true
  exit 1
}

_lease=$(_read_str_field lease_state)
[ "$_lease" = "released" ] && exit 0

_cur_state=$(_read_str_field state)
_cid=$(_read_str_field container_id)
_started=$(_read_str_field container_started_at)
_cname=$(_read_str_field container_name)
_cpid=$(_read_int_field container_pid)
_own_pids=$(_read_int_array container_pids)
[ -n "$_cpid" ] && [ "$_cpid" != "0" ] && _own_pids="$_own_pids $_cpid"
_gpu_ids=$(_read_int_array gpu_ids)
_gpu_mode=$(_read_str_field gpu_mode)
_ports=$(_read_int_array ports)
_pre_open_ports=$(_read_int_array pre_start_open_ports)
_pre_vram_mib=$(_read_int_map pre_start_vram_mib)
_pre_vram_pct=$(_read_int_map pre_start_vram_pct)
_tot_vram_mib=$(_read_int_map total_vram_mib)
_r_backend=$(_read_str_field reclaim_backend)
_r_unit=$(_read_str_field reclaim_unit)
_r_spid=$(_read_int_field sentinel_pid)

# Law 1: Inspect container_name and container_id, distinguishing Docker errors from confirmed absence,
# and NEVER allowing empty container_started_at to bypass ownership checks.
_ins_fmt='{{.Id}}|{{.Name}}|{{.State.StartedAt}}|{{.State.Running}}|{{.State.ExitCode}}|{{.State.Pid}}|{{index .Config.Labels "remote_mcp.job_id"}}|{{.RestartCount}}'
_by_name_exists=0
_n_id=""; _n_st=""; _n_run=""; _n_ec=""; _n_pid=""; _n_lbl=""; _n_rcnt=""
if [ -n "$_cname" ]; then
  _n_out=$(docker inspect --format "$_ins_fmt" "$_cname" 2>&1)
  _n_rc=$?
  if [ "$_n_rc" -eq 0 ] && [ -n "$_n_out" ]; then
    _by_name_exists=1
    _n_id=$(printf '%%s' "$_n_out" | cut -d'|' -f1)
    _n_st=$(printf '%%s' "$_n_out" | cut -d'|' -f3)
    _n_run=$(printf '%%s' "$_n_out" | cut -d'|' -f4)
    _n_ec=$(printf '%%s' "$_n_out" | cut -d'|' -f5)
    _n_pid=$(printf '%%s' "$_n_out" | cut -d'|' -f6)
    _n_lbl=$(printf '%%s' "$_n_out" | cut -d'|' -f7)
    _n_rcnt=$(printf '%%s' "$_n_out" | cut -d'|' -f8)
  elif ! _is_docker_not_found "$_n_out"; then
    _fail_pending "pending" "reclaim docker inspect($_cname) error: $(printf '%%s' "$_n_out" | tr '\r\n' '  ')" "false"
  fi
fi

_by_id_exists=0
_i_id=""; _i_st=""; _i_run=""; _i_ec=""; _i_pid=""; _i_lbl=""; _i_rcnt=""
if [ -n "$_cid" ]; then
  _i_out=$(docker inspect --format "$_ins_fmt" "$_cid" 2>&1)
  _i_rc=$?
  if [ "$_i_rc" -eq 0 ] && [ -n "$_i_out" ]; then
    _by_id_exists=1
    _i_id=$(printf '%%s' "$_i_out" | cut -d'|' -f1)
    _i_st=$(printf '%%s' "$_i_out" | cut -d'|' -f3)
    _i_run=$(printf '%%s' "$_i_out" | cut -d'|' -f4)
    _i_ec=$(printf '%%s' "$_i_out" | cut -d'|' -f5)
    _i_pid=$(printf '%%s' "$_i_out" | cut -d'|' -f6)
    _i_lbl=$(printf '%%s' "$_i_out" | cut -d'|' -f7)
    _i_rcnt=$(printf '%%s' "$_i_out" | cut -d'|' -f8)
  elif ! _is_docker_not_found "$_i_out"; then
    _fail_pending "pending" "reclaim docker inspect($_cid) error: $(printf '%%s' "$_i_out" | tr '\r\n' '  ')" "false"
  fi
fi

# Ownership verification (Iron Law 1)
if [ -n "$_cid" ]; then
  if [ -z "$_started" ]; then
    # Refuse empty StartedAt unless inspect proves exact label + RestartCount==0 + nonempty StartedAt
    if [ "$_by_id_exists" -eq 1 ]; then
      if [ "$_i_id" != "$_cid" ] || [ "$_i_lbl" != "$_job_id" ] || [ "$_i_rcnt" != "0" ] || [ -z "$_i_st" ]; then
        _fail_pending "mismatch" "reclaim ownership mismatch: missing container_started_at and container $_cid failed label/restart verification" "true"
      fi
      if [ "$_by_name_exists" -eq 1 ] && { [ "$_n_id" != "$_cid" ] || [ "$_n_st" != "$_i_st" ]; }; then
        _fail_pending "mismatch" "reclaim ownership mismatch: container_name $_cname belongs to foreign container $_n_id" "true"
      fi
      _started="$_i_st"
      _persist "" "" "__KEEP__" "__KEEP__" "false" "$_cid" "$_started" "$_i_pid" "$_own_pids" "__KEEP__" || _fail_pending "pending" "failed persisting verified started_at before stop" "false"
    elif [ "$_by_name_exists" -eq 1 ]; then
      _fail_pending "mismatch" "reclaim ownership mismatch: container_name $_cname belongs to $_n_id (expected $_cid)" "true"
    fi
  else
    if [ "$_by_name_exists" -eq 1 ]; then
      if [ "$_n_id" != "$_cid" ] || [ "$_n_st" != "$_started" ]; then
        _fail_pending "mismatch" "reclaim ownership mismatch on container_name $_cname (got $_n_id/$_n_st expected $_cid/$_started)" "true"
      fi
    fi
    if [ "$_by_id_exists" -eq 1 ]; then
      if [ "$_i_id" != "$_cid" ] || [ "$_i_st" != "$_started" ]; then
        _fail_pending "mismatch" "reclaim ownership mismatch on container_id $_cid (got $_i_st expected $_started)" "true"
      fi
    fi
  fi
else
  # ContainerID empty (e.g. starting race): adopt ONLY if label matches job_id, RestartCount==0, nonempty StartedAt
  if [ "$_by_name_exists" -eq 1 ]; then
    if [ "$_n_lbl" != "$_job_id" ] || [ "$_n_rcnt" != "0" ] || [ -z "$_n_st" ]; then
      _fail_pending "mismatch" "reclaim ownership mismatch: container $_cname missing matching job label or nonzero restart count" "true"
    fi
    _cid="$_n_id"
    _started="$_n_st"
    _cpid="$_n_pid"
    _by_id_exists=1
    _i_run="$_n_run"
    _i_ec="$_n_ec"
    _i_pid="$_n_pid"
    [ -n "$_cpid" ] && [ "$_cpid" != "0" ] && _own_pids="$_own_pids $_cpid"
    _persist "" "" "__KEEP__" "__KEEP__" "false" "$_cid" "$_started" "$_cpid" "$_own_pids" "__KEEP__" || _fail_pending "pending" "failed persisting adopted container ownership" "false"
  fi
fi

# Capture exit code & container PIDs, flush logs, stop & remove ONLY verified _cid
if [ "$_by_id_exists" -eq 1 ] && [ -n "$_cid" ]; then
  [ -n "$_i_pid" ] && [ "$_i_pid" != "0" ] && _own_pids="$_own_pids $_i_pid"
  _top_pids=$(docker top "$_cid" -eo pid 2>/dev/null | awk 'NR>1 && $1 ~ /^[0-9]+$/ {printf "%%s ", $1}' || true)
  [ -n "$_top_pids" ] && _own_pids="$_own_pids $_top_pids"
  if [ "$_i_run" != "true" ] && [ "$_exit_code_arg" = "__KEEP__" ] && [ -n "$_i_ec" ]; then
    _exit_code_arg="$_i_ec"
  fi
  if [ "$_i_run" = "true" ] || [ "$_remove_ctr" = "true" ]; then
    docker logs "$_cid" > "$_log" 2>&1 || true
    if [ "$_i_run" = "true" ]; then
      docker stop -t 10 "$_cid" >/dev/null 2>&1 || true
    fi
    if [ "$_remove_ctr" = "true" ]; then
      docker rm -f "$_cid" >/dev/null 2>&1 || true
    fi
  fi
fi

# Law 2a: Confirmed own container exited or absent (NEVER confuse Docker error with absence)
if [ -n "$_cid" ]; then
  _c_out=$(docker inspect --format '{{.State.Running}}' "$_cid" 2>&1)
  _c_rc=$?
  if [ "$_c_rc" -eq 0 ]; then
    if [ "$_c_out" = "true" ]; then
      _fail_pending "pending" "assertion(a): container $_cid is still running after stop" "false"
    fi
  elif ! _is_docker_not_found "$_c_out"; then
    _fail_pending "pending" "assertion(a): docker inspect($_cid) failed: $(printf '%%s' "$_c_out" | tr '\r\n' '  ')" "false"
  fi
fi

# Law 2b1: Own container PIDs gone
for _p in $_own_pids; do
  [ -n "$_p" ] || continue
  [ "$_p" = "0" ] && continue
  _pst=$(ps -p "$_p" -o stat= 2>/dev/null | tr -d ' \t\r\n' || true)
  if [ -n "$_pst" ]; then
    case "$_pst" in
      Z*) ;;
      *) _fail_pending "pending" "assertion(b): job PID $_p still alive" "false" ;;
    esac
  fi
done

# Law 2b2: Declared job-owned ports gone (fail closed if ss/netstat unavailable)
if [ -n "$_ports" ]; then
  _check_job_ports "$_ports" "$_own_pids" "$_pre_open_ports"
  _pc_rc=$?
  if [ "$_pc_rc" -eq 2 ]; then
    _fail_pending "pending" "assertion(b): $_port_fail" "false"
  elif [ "$_pc_rc" -ne 0 ]; then
    _fail_pending "pending" "assertion(b): job port(s) $_port_fail still listening" "false"
  fi
fi

# Law 2c: Strictly scoped to allocated gpu_ids — check BOTH SMI PIDs and VRAM (MiB or pct), fail closed!
if [ "$_gpu_mode" != "none" ] || [ -n "$_pre_vram_mib" ] || [ -n "$_pre_vram_pct" ]; then
  _gpu_out=$( (
%s
  ) 2>&1 )
  _gpu_rc=$?
  if [ "$_gpu_rc" -ne 0 ]; then
    _fail_pending "pending" "assertion(c): GPU probe exited with code $_gpu_rc" "false"
  fi
  _gpu_err=$(printf '%%s\n' "$_gpu_out" | awk -v gids="$_gpu_ids" -v own="$_own_pids" -v pmib="$_pre_vram_mib" -v ppct="$_pre_vram_pct" -v tmib="$_tot_vram_mib" '
    function scale_mib(v, unit,   u) {
      u = tolower(unit)
      if (u == "b" || index(u, "byte") > 0) return v / (1024.0 * 1024.0)
      if (index(u, "kib") > 0 || index(u, "kb") > 0) return v / 1024.0
      if (index(u, "gib") > 0 || index(u, "gb") > 0) return v * 1024.0
      return v
    }
    function trim(s) { gsub(/^[[:space:]]+|[[:space:]]+$/, "", s); return s }
    BEGIN {
      ng = split(gids, ga, /[ ,]+/)
      for (i = 1; i <= ng; i++) if (ga[i] != "") alloc[ga[i]] = 1
      no = split(own, oa, /[ ,]+/)
      for (i = 1; i <= no; i++) if (oa[i] != "") ownpid[oa[i]] = 1
      nm = split(pmib, ma, /[ ]+/)
      for (i = 1; i <= nm; i++) if (split(ma[i], kv, "=") == 2) base_mib[kv[1]] = kv[2] + 0
      np = split(ppct, pa, /[ ]+/)
      for (i = 1; i <= np; i++) if (split(pa[i], kv, "=") == 2) base_pct[kv[1]] = kv[2] + 0
      nt = split(tmib, ta, /[ ]+/)
      for (i = 1; i <= nt; i++) if (split(ta[i], kv, "=") == 2) known_tot[kv[1]] = kv[2] + 0
      sec = ""; vsec = ""; cur_pid = ""; csv_hdr = 0; d_col = -1; t_col = -1; u_col = -1; t_unit = "MiB"; u_unit = "MiB"; csv_idx = 0
    }
    /^__NONE__$/ { vsec = "NONE"; sec = "NONE"; next }
    /^__NV__$/ { vsec = "NV"; sec = "NV"; next }
    /^__HY_CSV__$/ { vsec = "HY_CSV"; sec = "HY_CSV"; csv_hdr = 0; csv_idx = 0; next }
    /^__HY_TXT__$/ { vsec = "HY_TXT"; sec = "HY_TXT"; next }
    /^__HY_PCT__$/ { vsec = "HY_PCT"; sec = "HY_PCT"; next }
    /^__GPU_NV_PROCS__$/ { sec = "NV_PROCS"; next }
    /^__GPU_HY_PROCS__$/ { sec = "HY_PROCS"; cur_pid = ""; next }
    /^__GPU_ROCM_PIDGPUS__$/ { sec = "ROCM_PIDGPUS"; next }
    /^__GPU_PS__$/ || /^__GPU_DOCKER__$/ { sec = "OTHER"; next }
    {
      line = $0; gsub(/\r/, "", line)
      if (trim(line) == "") next
      if (sec == "NV") {
        n = split(line, f, ",")
        if (n >= 4) {
          idx = trim(f[1]); uuid = trim(f[2]); used_s = trim(f[3]); tot_s = trim(f[4])
          if (idx ~ /^[0-9]+$/ && used_s ~ /^[0-9]+(\.[0-9]+)?$/ && tot_s ~ /^[0-9]+(\.[0-9]+)?$/) {
            card_mib[idx] = used_s + 0; card_tot[idx] = tot_s + 0; has_mib[idx] = 1
            if (uuid != "") uuid_idx[uuid] = idx
          }
        }
      } else if (sec == "HY_CSV") {
        n = split(line, f, ",")
        if (!csv_hdr) {
          d_col = -1; t_col = -1; u_col = -1
          for (i = 1; i <= n; i++) {
            lc = tolower(trim(f[i]))
            if (d_col < 0 && (lc == "device" || index(lc, "card") > 0 || index(lc, "hcu") > 0 || index(lc, "gpu") > 0)) d_col = i
            if (index(lc, "vram") > 0 && index(lc, "used") > 0) {
              u_col = i
              u_unit = "MiB"
              if (match(f[i], /\([^)]+\)/)) u_unit = substr(f[i], RSTART+1, RLENGTH-2)
            } else if (index(lc, "vram") > 0 && index(lc, "total") > 0) {
              t_col = i
              t_unit = "MiB"
              if (match(f[i], /\([^)]+\)/)) t_unit = substr(f[i], RSTART+1, RLENGTH-2)
            }
          }
          if (t_col > 0 && u_col > 0) csv_hdr = 1
        } else if (t_col <= n && u_col <= n) {
          idx = "" csv_idx
          if (d_col > 0 && d_col <= n && match(f[d_col], /[0-9]+/)) idx = substr(f[d_col], RSTART, RLENGTH)
          tv = trim(f[t_col]); uv = trim(f[u_col])
          if (tv ~ /^[0-9]+(\.[0-9]+)?$/ && uv ~ /^[0-9]+(\.[0-9]+)?$/) {
            card_tot[idx] = scale_mib(tv + 0, t_unit)
            card_mib[idx] = scale_mib(uv + 0, u_unit)
            has_mib[idx] = 1
            csv_idx++
          }
        }
      } else if (sec == "HY_TXT") {
        lc = tolower(line)
        if (match(lc, /(hcu|gpu|dcu|card)[[:space:]]*\[[[:space:]]*[0-9]+[[:space:]]*\]/)) {
          seg = substr(lc, RSTART, RLENGTH); match(seg, /[0-9]+/); idx = substr(seg, RSTART, RLENGTH)
          unit = "MiB"
          if (match(line, /\([^)]+\)/)) unit = substr(line, RSTART+1, RLENGTH-2)
          val = line; sub(/^.*:[[:space:]]*/, "", val); val = trim(val)
          if (val ~ /^[0-9]+(\.[0-9]+)?$/) {
            if (index(lc, "used") > 0) { card_mib[idx] = scale_mib(val + 0, unit); has_mib[idx] = 1 }
            else if (index(lc, "total") > 0) { card_tot[idx] = scale_mib(val + 0, unit) }
          }
        }
      } else if (sec == "HY_PCT") {
        lc = tolower(line)
        if (match(lc, /(hcu|gpu|dcu|card)[[:space:]]*\[[[:space:]]*[0-9]+[[:space:]]*\]/) && index(lc, "memory") > 0 && index(lc, "%%") > 0) {
          seg = substr(lc, RSTART, RLENGTH); match(seg, /[0-9]+/); idx = substr(seg, RSTART, RLENGTH)
          val = line; sub(/^.*:[[:space:]]*/, "", val); val = trim(val)
          if (val ~ /^[0-9]+(\.[0-9]+)?$/) { card_pct[idx] = val + 0; has_pct[idx] = 1 }
        }
      } else if (sec == "NV_PROCS") {
        n = split(line, f, ",")
        if (n >= 2) {
          p = trim(f[1]); u = trim(f[2])
          if (p in ownpid) {
            if (!(u in uuid_idx) || (uuid_idx[u] in alloc)) pid_hits[p] = 1
          }
        }
      } else if (sec == "HY_PROCS") {
        if (match(line, /^[[:space:]]*[Pp][Ii][Dd][[:space:]]*:[[:space:]]*[0-9]+/)) {
          seg = substr(line, RSTART, RLENGTH); match(seg, /[0-9]+/); cur_pid = substr(seg, RSTART, RLENGTH)
          if (cur_pid in ownpid) pid_seen[cur_pid] = 1
        } else if (cur_pid != "" && match(tolower(line), /^[[:space:]]*(hcu|gpu|dcu)[[:space:]]+index[[:space:]]*:/)) {
          rest = line; sub(/^[^:]*:/, "", rest)
          while (match(rest, /[0-9]+/)) {
            ci = substr(rest, RSTART, RLENGTH)
            pid_has_cards[cur_pid] = 1
            if ((cur_pid in ownpid) && (ci in alloc)) pid_hits[cur_pid] = 1
            rest = substr(rest, RSTART + RLENGTH)
          }
        } else if (match(line, /^[[:space:]]*[0-9]+[[:space:]]+[^[:space:]]+[[:space:]]+[0-9]+[[:space:]]+[0-9]+/)) {
          split(trim(line), f, /[[:space:]]+/)
          if (f[1] in ownpid) pid_seen[f[1]] = 1
        }
      } else if (sec == "ROCM_PIDGPUS") {
        if (match(line, /[Pp][Ii][Dd][[:space:]]+[0-9]+/)) {
          seg = substr(line, RSTART, RLENGTH); match(seg, /[0-9]+/); rp = substr(seg, RSTART, RLENGTH)
          rest = line; sub(/^.*:/, "", rest)
          while (match(rest, /[0-9]+/)) {
            ci = substr(rest, RSTART, RLENGTH)
            pid_has_cards[rp] = 1
            if ((rp in ownpid) && (ci in alloc)) pid_hits[rp] = 1
            rest = substr(rest, RSTART + RLENGTH)
          }
        }
      }
    }
    END {
      if (vsec == "" || vsec == "NONE") {
        print "assertion(c): GPU probe returned no usable SMI data"; exit 0
      }
      for (p in pid_seen) {
        if (!(p in pid_has_cards)) pid_hits[p] = 1
      }
      for (p in pid_hits) {
        print "assertion(c): job PID " p " still holds allocated GPU"; exit 0
      }
      for (gid in alloc) {
        if ((gid in has_mib) && (gid in base_mib)) {
          tot = (gid in card_tot) ? card_tot[gid] : ((gid in known_tot) ? known_tot[gid] : 0)
          tol = 256.0
          if (tot > 0) {
            ptol = int(tot * 0.05)
            if (tot * 0.05 > ptol) ptol++
            if (ptol > tol) tol = ptol
          }
          if (card_mib[gid] > base_mib[gid] + tol) {
            printf "assertion(c): GPU %%s VRAM remained at %%.0f MiB (baseline %%.0f + tol %%.0f)\n", gid, card_mib[gid], base_mib[gid], tol
            exit 0
          }
        } else if ((gid in has_pct) && (gid in base_pct)) {
          if (card_pct[gid] > base_pct[gid] + 5.0) {
            printf "assertion(c): GPU %%s VRAM use remained at %%.0f%%%% (baseline %%.0f%%%% + 5%%%%)\n", gid, card_pct[gid], base_pct[gid]
            exit 0
          }
        } else {
          print "assertion(c): GPU " gid " missing usable baseline/post-stop VRAM MiB or percent measurement"
          exit 0
        }
      }
    }
  ' 2>/dev/null)
  if [ -n "$_gpu_err" ]; then
    _fail_pending "pending" "$_gpu_err" "false"
  fi
fi

# Law 3: ALL assertions passed -> persist terminal released state FIRST, then cancel TTL safeguard.
_persist "$_target_state" "released" "verified" "" "false" "$_cid" "$_started" "$_cpid" "$_own_pids" "$_exit_code_arg" || _fail_pending "pending" "reclaim verified release but failed persisting released JSON" "false"

# Cancel TTL safeguard only after terminal verification & persistence succeeded.
case "$_r_backend" in
  systemd-user)
    [ -n "$_r_unit" ] && { systemctl --user stop "$_r_unit.timer" >/dev/null 2>&1 || true; systemctl --user reset-failed "$_r_unit.timer" "$_r_unit.service" >/dev/null 2>&1 || true; }
    ;;
  systemd-system)
    [ -n "$_r_unit" ] && { systemctl stop "$_r_unit.timer" >/dev/null 2>&1 || true; systemctl reset-failed "$_r_unit.timer" "$_r_unit.service" >/dev/null 2>&1 || true; }
    ;;
  sentinel)
    if [ -n "$_r_spid" ] && [ "$_r_spid" != "0" ] && [ "$_r_spid" != "$$" ]; then
      _scmd=$(ps -p "$_r_spid" -o args= 2>/dev/null || true)
      case "$_scmd" in
        *"$_job_id"*) kill -TERM "$_r_spid" >/dev/null 2>&1 || true ;;
      esac
    fi
    ;;
esac
exit 0
`,
		jobID,
		remoteStateDirExpr(stateDir),
		shellQuote(jobID),
		lockHelpersShell,
		dockerNotFoundHelperShell,
		jsonValidateHelperShell,
		portCheckHelperShell,
		posixUpdateJobJSONShell,
		jobStrictGPUProbeScript(),
	)
}

// buildArmSafeguardScript installs <job_id>-reclaim.sh from stdin and arms the
// remote TTL safeguard BEFORE container launch.
// Only uses systemd-run --user when user lingering is confirmed enabled; otherwise
// tries system systemd-run (root only) -> detached setsid/nohup sentinel -> explicit none.
func buildArmSafeguardScript(stateDir, jobID, unitName string, ttlSeconds int) string {
	return fmt.Sprintf(`set -u
_dir=%s
mkdir -p "$_dir" || exit 1
_script="$_dir/"%s"-reclaim.sh"
_tmp="$_dir/."%s"-reclaim.sh.tmp.$$"
cat > "$_tmp" || { rm -f "$_tmp"; exit 1; }
chmod 700 "$_tmp" || { rm -f "$_tmp"; exit 1; }
mv -f "$_tmp" "$_script" || { rm -f "$_tmp"; exit 1; }
_unit=%s
_ttl=%d

_user_linger_ok() {
  _me=$(id -un 2>/dev/null || true)
  [ -n "$_me" ] || return 1
  if command -v loginctl >/dev/null 2>&1; then
    if loginctl show-user "$_me" -p Linger --value 2>/dev/null | grep -qi '^yes$'; then
      return 0
    fi
  fi
  [ -f "/var/lib/systemd/linger/$_me" ] && return 0
  return 1
}

if command -v systemd-run >/dev/null 2>&1; then
  if _user_linger_ok; then
    if systemd-run --user --unit="$_unit" --on-active="${_ttl}s" --timer-property=AccuracySec=1s /bin/sh "$_script" >/dev/null 2>&1; then
      echo "%s systemd-user $_unit"
      exit 0
    fi
  fi
  if [ "$(id -u 2>/dev/null || echo 1)" = "0" ]; then
    if systemd-run --unit="$_unit" --on-active="${_ttl}s" --timer-property=AccuracySec=1s /bin/sh "$_script" >/dev/null 2>&1; then
      echo "%s systemd-system $_unit"
      exit 0
    fi
  fi
fi

_spid=""
if command -v setsid >/dev/null 2>&1 && command -v nohup >/dev/null 2>&1; then
  setsid nohup /bin/sh -c 'sleep "$1"; exec /bin/sh "$2"' "rmcp-sentinel-%s" "$_ttl" "$_script" </dev/null >/dev/null 2>&1 &
  _spid=$!
elif command -v nohup >/dev/null 2>&1; then
  nohup /bin/sh -c 'sleep "$1"; exec /bin/sh "$2"' "rmcp-sentinel-%s" "$_ttl" "$_script" </dev/null >/dev/null 2>&1 &
  _spid=$!
fi

if [ -n "$_spid" ]; then
  sleep 0.05 2>/dev/null || true
  if kill -0 "$_spid" 2>/dev/null; then
    echo "%s sentinel $_spid"
    exit 0
  fi
fi

echo "%s none 0"
exit 0
`,
		remoteStateDirExpr(stateDir),
		shellQuote(jobID),
		shellQuote(jobID),
		shellQuote(unitName),
		ttlSeconds,
		jobMarkerSafeguard,
		jobMarkerSafeguard,
		jobID,
		jobID,
		jobMarkerSafeguard,
		jobMarkerSafeguard,
	)
}

func buildCancelSafeguardScript(job JobRecord) string {
	switch job.ReclaimBackend {
	case "systemd-user":
		if job.ReclaimUnit == "" {
			return "true"
		}
		u := shellQuote(job.ReclaimUnit + ".timer")
		s := shellQuote(job.ReclaimUnit + ".service")
		return fmt.Sprintf(`systemctl --user stop %s %s >/dev/null 2>&1 || true; systemctl --user reset-failed %s %s >/dev/null 2>&1 || true`, u, s, u, s)
	case "systemd-system":
		if job.ReclaimUnit == "" {
			return "true"
		}
		u := shellQuote(job.ReclaimUnit + ".timer")
		s := shellQuote(job.ReclaimUnit + ".service")
		return fmt.Sprintf(`systemctl stop %s %s >/dev/null 2>&1 || true; systemctl reset-failed %s %s >/dev/null 2>&1 || true`, u, s, u, s)
	case "sentinel":
		if job.SentinelPID <= 0 {
			return "true"
		}
		return fmt.Sprintf(`_cmd=$(ps -p %d -o args= 2>/dev/null || true); case "$_cmd" in *%s*) kill -TERM %d >/dev/null 2>&1 || true ;; esac`, job.SentinelPID, job.JobID, job.SentinelPID)
	default:
		return "true"
	}
}

// buildDockerLaunchScript serializes container launch against reclaim.sh using the per-job lock,
// checks that <job_id>.json is still starting/active before calling docker run, persists
// container_id/container_started_at/state=running atomically before releasing the lock,
// and starts a detached exit watcher that captures logs and runs verified cleanup on exit.
func buildDockerLaunchScript(job JobRecord, args jobStartArgs, resolvedGPUMode string) string {
	gpuCSV := joinIntsCSV(job.GPUIDs)
	runArgs := []string{
		"docker", "run", "-d",
		"--name", shellQuote(job.ContainerName),
		"--label", "remote_mcp.managed=true",
		"--label", shellQuote("remote_mcp.job_id=" + job.JobID),
		"--label", shellQuote("remote_mcp.owner=" + job.Owner),
		"--label", shellQuote("remote_mcp.physical_host=" + job.PhysicalHost),
	}
	if strings.TrimSpace(args.Workdir) != "" {
		runArgs = append(runArgs, "-w", shellQuote(strings.TrimSpace(args.Workdir)))
	}
	switch resolvedGPUMode {
	case "hygon":
		runArgs = append(runArgs,
			"--device=/dev/kfd",
			"--device=/dev/dri",
			"-e", shellQuote("HIP_VISIBLE_DEVICES="+gpuCSV),
			"-e", shellQuote("ROCR_VISIBLE_DEVICES="+gpuCSV),
			"-e", shellQuote("CUDA_VISIBLE_DEVICES="+gpuCSV),
		)
	case "nvidia":
		// Quote device=<csv> as a single CSV field so multi-GPU (e.g. "device=0,1") is parsed properly by Docker CLI.
		runArgs = append(runArgs,
			"--gpus", shellQuote(`"device=`+gpuCSV+`"`),
			"-e", shellQuote("NVIDIA_VISIBLE_DEVICES="+gpuCSV),
			"-e", shellQuote("CUDA_VISIBLE_DEVICES="+gpuCSV),
		)
	}
	for _, extra := range args.DockerArgs {
		runArgs = append(runArgs, shellQuote(extra))
	}
	runArgs = append(runArgs, shellQuote(args.Image), "sh", "-c", shellQuote(args.Command))

	autoCleanupStr := "false"
	if job.AutoCleanupOnExit {
		autoCleanupStr = "true"
	}

	return fmt.Sprintf(`set -u
_dir=%s
_job_id=%s
mkdir -p "$_dir" || exit 1
_json="$_dir/$_job_id.json"
_log="$_dir/$_job_id.log"
_watch="$_dir/$_job_id-watch.sh"
_reclaim="$_dir/$_job_id-reclaim.sh"
%s
%s
%s

_lock_job "$_dir" "$_job_id" || exit 1
if [ ! -f "$_json" ]; then
  echo "%s missing|missing"
  exit 0
fi
_cur_state=$(awk '/^[[:space:]]*"state"[[:space:]]*:/ { s=$0; sub(/^[^:]*:[[:space:]]*"/, "", s); sub(/".*$/, "", s); print s; exit }' "$_json" 2>/dev/null)
_cur_lease=$(awk '/^[[:space:]]*"lease_state"[[:space:]]*:/ { s=$0; sub(/^[^:]*:[[:space:]]*"/, "", s); sub(/".*$/, "", s); print s; exit }' "$_json" 2>/dev/null)
if [ "$_cur_state" != "starting" ] || [ "$_cur_lease" != "active" ]; then
  echo "%s $_cur_state|$_cur_lease"
  exit 0
fi

_run_err_file="$_dir/.$_job_id.runerr.$$"
_cid=$(%s 2>"$_run_err_file")
_run_rc=$?
if [ "$_run_rc" -ne 0 ]; then
  cat "$_run_err_file" >&2 2>/dev/null || true
  rm -f "$_run_err_file"
  echo "%s $_run_rc"
  exit "$_run_rc"
fi
rm -f "$_run_err_file"
_cid=$(printf '%%s' "$_cid" | head -n 1 | tr -d '\r\n ')
echo "%s $_cid"
_ins_err_file="$_dir/.$_job_id.inserr.$$"
_ins=$(docker inspect --format '{{.Id}}|{{.State.StartedAt}}|{{.State.Pid}}|{{.State.Running}}|{{.State.ExitCode}}|{{.RestartCount}}' "$_cid" 2>"$_ins_err_file")
_ins_rc=$?
_ins_err=$(cat "$_ins_err_file" 2>/dev/null | tr '\r\n' '  ')
rm -f "$_ins_err_file"
_ins_id=$(printf '%%s' "$_ins" | head -n 1 | cut -d'|' -f1)
_ins_started=$(printf '%%s' "$_ins" | head -n 1 | cut -d'|' -f2)
_ins_pid=$(printf '%%s' "$_ins" | head -n 1 | cut -d'|' -f3)
if [ "$_ins_rc" -ne 0 ] || [ -z "$_ins_id" ] || [ -z "$_ins_started" ]; then
  echo "%s launch inspect failed (rc=$_ins_rc): $_ins_err"
  _lock_leases "$_dir" || exit 1
  _update_job_json_locked "$_json" "cleanup_pending" "cleanup_pending" "pending" "launch-time docker inspect failed (rc=$_ins_rc): $_ins_err" "false" "$_cid" "" "" "" "__KEEP__" || { _unlock_leases; _unlock_job; exit 1; }
  _unlock_leases
  _unlock_job
  exit 0
fi
echo "%s $_ins"
_top=$(docker top "$_cid" -eo pid 2>/dev/null | awk 'NR>1 && $1 ~ /^[0-9]+$/ {printf "%%s ", $1}' || true)
echo "%s $_top"

_cid="$_ins_id"
_all_pids="$_ins_pid $_top"

_lock_leases "$_dir" || exit 1
_update_job_json_locked "$_json" "running" "active" "__KEEP__" "__KEEP__" "false" "$_cid" "$_ins_started" "$_ins_pid" "$_all_pids" "__KEEP__" || { _unlock_leases; _unlock_job; exit 1; }
_unlock_leases

# Install detached remote exit watcher (log capture + verified cleanup on confirmed exit)
_wtmp="$_dir/.$_job_id-watch.sh.tmp.$$"
cat > "$_wtmp" <<'RMCP_WATCH_EOF'
#!/bin/sh
set -u
_w_dir="$1"
_w_jid="$2"
_w_cid="$3"
_w_auto="$4"
_w_log="$_w_dir/$_w_jid.log"
_w_reclaim="$_w_dir/$_w_jid-reclaim.sh"
_w_not_found() {
  printf '%%s\n' "$1" | grep -qiE 'no such (object|container)|error: no such'
}
docker logs -f "$_w_cid" >> "$_w_log" 2>&1 &
_w_lpid=$!
_w_ec=""
_w_err_tries=0
while :; do
  _w_raw=$(docker wait "$_w_cid" 2>/dev/null)
  _w_rc=$?
  _w_cand=$(printf '%%s' "$_w_raw" | head -n 1 | tr -dc '0-9-')
  if [ "$_w_rc" -eq 0 ] && [ -n "$_w_cand" ]; then
    _w_ec="$_w_cand"
    break
  fi
  # docker wait failed (e.g. transient daemon interruption); NEVER assume exit=1 while container is running!
  _w_ins=$(docker inspect --format '{{.State.Running}}|{{.State.ExitCode}}' "$_w_cid" 2>&1)
  _w_irc=$?
  if [ "$_w_irc" -eq 0 ]; then
    _w_run=$(printf '%%s' "$_w_ins" | head -n 1 | cut -d'|' -f1)
    _w_iec=$(printf '%%s' "$_w_ins" | head -n 1 | cut -d'|' -f2 | tr -dc '0-9-')
    if [ "$_w_run" = "false" ] && [ -n "$_w_iec" ]; then
      _w_ec="$_w_iec"
      break
    fi
    _w_err_tries=0
    sleep 1
    continue
  elif _w_not_found "$_w_ins"; then
    _w_ec="1"
    break
  fi
  _w_err_tries=$((_w_err_tries + 1))
  if [ "$_w_err_tries" -ge 30 ]; then
    # Daemon remained unreachable; exit WITHOUT stopping a potentially running workload (TTL safeguard remains armed).
    wait "$_w_lpid" 2>/dev/null || true
    exit 0
  fi
  sleep 2
done
wait "$_w_lpid" 2>/dev/null || true
if [ "$_w_ec" = "0" ]; then
  exec /bin/sh "$_w_reclaim" "completed" "$_w_ec" "$_w_auto"
else
  exec /bin/sh "$_w_reclaim" "failed" "$_w_ec" "true"
fi
RMCP_WATCH_EOF
chmod 700 "$_wtmp" && mv -f "$_wtmp" "$_watch"

# Release per-job lock BEFORE spawning detached watcher AND close FDs 8/9 so watcher NEVER holds flock!
_unlock_job
if [ -x "$_watch" ] && [ -f "$_reclaim" ]; then
  if command -v setsid >/dev/null 2>&1 && command -v nohup >/dev/null 2>&1; then
    setsid nohup /bin/sh "$_watch" "$_dir" "$_job_id" "$_cid" %s </dev/null >/dev/null 2>&1 8>&- 9>&- &
  elif command -v nohup >/dev/null 2>&1; then
    nohup /bin/sh "$_watch" "$_dir" "$_job_id" "$_cid" %s </dev/null >/dev/null 2>&1 8>&- 9>&- &
  fi
fi
`,
		remoteStateDirExpr(job.StateDir),
		shellQuote(job.JobID),
		lockHelpersShell,
		jsonValidateHelperShell,
		posixUpdateJobJSONShell,
		jobMarkerLaunchAborted,
		jobMarkerLaunchAborted,
		strings.Join(runArgs, " "),
		jobMarkerDockerRunFailed,
		jobMarkerCID,
		jobMarkerDockerErr,
		jobMarkerInspect,
		jobMarkerTop,
		shellQuote(autoCleanupStr),
		shellQuote(autoCleanupStr),
	)
}

func buildInspectContainerScript(containerID, containerName string) string {
	var b strings.Builder
	b.WriteString("set -u\n")
	b.WriteString(dockerNotFoundHelperShell)
	b.WriteString("\n")
	fmtStr := `'{{.Id}}|{{.Name}}|{{.State.StartedAt}}|{{.State.Running}}|{{.State.ExitCode}}|{{.State.Pid}}|{{index .Config.Labels "remote_mcp.job_id"}}|{{.RestartCount}}'`
	if containerID != "" {
		fmt.Fprintf(&b, `_err_id=$(mktemp 2>/dev/null || echo "/tmp/.rmcp-ins-id.$$")
_out_id=$(docker inspect --format %s %s 2>"$_err_id")
_rc_id=$?
_emsg_id=$(cat "$_err_id" 2>/dev/null)
rm -f "$_err_id"
if [ "$_rc_id" -eq 0 ] && [ -n "$_out_id" ]; then
  echo "%s $(printf '%%s' "$_out_id" | head -n 1)"
elif _is_docker_not_found "$_emsg_id $_out_id"; then
  echo "%s"
else
  echo "%s id: $(printf '%%s' "$_emsg_id $_out_id" | tr '\r\n' '  ')"
fi
`, fmtStr, shellQuote(containerID), jobMarkerByID, jobMarkerByIDMissing, jobMarkerDockerErr)
	} else {
		fmt.Fprintf(&b, "echo \"%s\"\n", jobMarkerByIDMissing)
	}
	if containerName != "" {
		fmt.Fprintf(&b, `_err_nm=$(mktemp 2>/dev/null || echo "/tmp/.rmcp-ins-nm.$$")
_out_nm=$(docker inspect --format %s %s 2>"$_err_nm")
_rc_nm=$?
_emsg_nm=$(cat "$_err_nm" 2>/dev/null)
rm -f "$_err_nm"
if [ "$_rc_nm" -eq 0 ] && [ -n "$_out_nm" ]; then
  echo "%s $(printf '%%s' "$_out_nm" | head -n 1)"
elif _is_docker_not_found "$_emsg_nm $_out_nm"; then
  echo "%s"
else
  echo "%s name: $(printf '%%s' "$_emsg_nm $_out_nm" | tr '\r\n' '  ')"
fi
`, fmtStr, shellQuote(containerName), jobMarkerByName, jobMarkerByNameMiss, jobMarkerDockerErr)
	} else {
		fmt.Fprintf(&b, "echo \"%s\"\n", jobMarkerByNameMiss)
	}
	target := containerID
	if target == "" {
		target = containerName
	}
	if target != "" {
		fmt.Fprintf(&b, "_top=$(docker top %s -eo pid 2>/dev/null | awk 'NR>1 && $1 ~ /^[0-9]+$/ {printf \"%%s \", $1}' || true)\n", shellQuote(target))
		fmt.Fprintf(&b, "echo \"%s $_top\"\n", jobMarkerTop)
	}
	return b.String()
}

func buildStopContainerScript(stateDir, jobID, containerID string, removeContainer bool) string {
	rmLine := ""
	if removeContainer {
		rmLine = fmt.Sprintf(`docker rm -f %s >/dev/null 2>&1 || true`, shellQuote(containerID))
	}
	return fmt.Sprintf(`set -u
_dir=%s
mkdir -p "$_dir" || true
_log="$_dir/"%s".log"
_cid=%s
docker logs "$_cid" > "$_log" 2>&1 || true
docker stop -t 10 "$_cid" >/dev/null 2>&1 || true
%s
echo "%s"
`,
		remoteStateDirExpr(stateDir),
		shellQuote(jobID),
		shellQuote(containerID),
		rmLine,
		jobMarkerStopDone,
	)
}

func buildVerifyReleaseScript(containerID string, pids, ports, preStartOpenPorts []int) string {
	var b strings.Builder
	b.WriteString("set -u\n")
	b.WriteString(dockerNotFoundHelperShell)
	b.WriteString("\n")
	b.WriteString(portCheckHelperShell)
	b.WriteString("\n")

	// (a) Own container exited or confirmed absent (NEVER mask Docker errors as GONE)
	if containerID != "" {
		fmt.Fprintf(&b, `_c_out=$(docker inspect --format '{{.State.Running}}' %s 2>&1)
_c_rc=$?
if [ "$_c_rc" -eq 0 ]; then
  echo "%s $_c_out"
elif _is_docker_not_found "$_c_out"; then
  echo "%s GONE"
else
  echo "%s ERROR $(printf '%%s' "$_c_out" | tr '\r\n' '  ')"
fi
`, shellQuote(containerID), jobMarkerVerifyCtr, jobMarkerVerifyCtr, jobMarkerVerifyCtr)
	} else {
		fmt.Fprintf(&b, "echo \"%s GONE\"\n", jobMarkerVerifyCtr)
	}

	// (b1) Own container PIDs gone
	b.WriteString("_alive_pids=\"\"\n")
	pidStrs := make([]string, len(pids))
	for i, p := range pids {
		pidStrs[i] = strconv.Itoa(p)
	}
	if len(pids) > 0 {
		fmt.Fprintf(&b, `for _p in %s; do
  _st=$(ps -p "$_p" -o stat= 2>/dev/null | tr -d ' \t\r\n' || true)
  if [ -n "$_st" ]; then
    case "$_st" in
      Z*) ;;
      *) _alive_pids="$_alive_pids $_p" ;;
    esac
  fi
done
`, strings.Join(pidStrs, " "))
	}
	fmt.Fprintf(&b, "echo \"%s $_alive_pids\"\n", jobMarkerVerifyPIDs)

	// (b2) Job-owned listening ports gone (PID-scoped or pre-start-filtered; fail-closed on missing tools)
	portStrs := make([]string, len(ports))
	for i, pt := range ports {
		portStrs[i] = strconv.Itoa(pt)
	}
	preOpenStrs := make([]string, len(preStartOpenPorts))
	for i, pt := range preStartOpenPorts {
		preOpenStrs[i] = strconv.Itoa(pt)
	}
	if len(ports) > 0 {
		fmt.Fprintf(&b, `_check_job_ports %s %s %s
_pc_rc=$?
if [ "$_pc_rc" -eq 2 ]; then
  echo "%s $_port_fail"
else
  echo "%s $_port_fail"
fi
`,
			shellQuote(strings.Join(portStrs, " ")),
			shellQuote(strings.Join(pidStrs, " ")),
			shellQuote(strings.Join(preOpenStrs, " ")),
			jobMarkerVerifyPorts,
			jobMarkerVerifyPorts,
		)
	} else {
		fmt.Fprintf(&b, "echo \"%s \"\n", jobMarkerVerifyPorts)
	}

	// (c) Targeted GPU PID & VRAM check (strict fail-closed SMI probe in a subshell)
	fmt.Fprintf(&b, "echo \"%s\"\n(\n%s\n)\n_gpu_rc=$?\necho \"%s $_gpu_rc\"\n",
		jobMarkerVerifyGPU, jobStrictGPUProbeScript(), jobMarkerVerifyGPUEnd)
	return b.String()
}

func buildTailLogScript(stateDir, jobID, containerID string, lines int) string {
	return fmt.Sprintf(`_dir=%s
_log="$_dir/"%s".log"
_cid=%s
if [ -n "$_cid" ] && docker inspect "$_cid" >/dev/null 2>&1; then
  docker logs --tail %d "$_cid" 2>&1
elif [ -f "$_log" ]; then
  tail -n %d "$_log" 2>&1
else
  echo "(no logs available)"
fi
`,
		remoteStateDirExpr(stateDir),
		shellQuote(jobID),
		shellQuote(containerID),
		lines,
		lines,
	)
}
