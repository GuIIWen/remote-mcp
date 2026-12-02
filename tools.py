import asyncio
import base64
import contextvars
import json
import posixpath
import re
import shlex
import stat
import time
from collections import deque
from functools import wraps
from itertools import count
from threading import Lock
from uuid import uuid4

import asyncssh
from mcp.server.mcpserver import MCPServer

import pool
import skills_ext

skill_catalog = skills_ext.SkillCatalog(
    lambda: skills_ext.settings_from_config(pool.cfg, base_dir=pool.CONFIG_PATH.parent)
)
skills_extension = skills_ext.SkillsExtension(skill_catalog)
mcp = MCPServer("remote-linux", extensions=[skills_extension])
skills_ext.attach_skill_resources(mcp, skill_catalog)

MAX_OUT = 30_000
MAX_GLOB_RESULTS = 200
AUDIT_LOG: str = ""
_activity = deque(maxlen=30)
_activity_ids = count(1)
_activity_lock = Lock()
_tool_status = contextvars.ContextVar("tool_status", default="进行中")

_TILDE_USER_RE = re.compile(r"^~([A-Za-z0-9_.\-]*)$")
_TILDE_PREFIX_RE = re.compile(r"^~([A-Za-z0-9_.\-]*)/")


class _RemoteFileNotFound(Exception):
    """Distinct from OSError/FileNotFoundError so pool.with_sftp's
    disconnect-retry clause (which matches OSError) doesn't swallow it."""


class _OldStrNotFound(Exception):
    pass


def recent_activity() -> list[dict]:
    with _activity_lock:
        return [dict(row) for row in reversed(_activity)]


def _node_tool(*, write: bool = False):
    """Apply one access rule and record the result at the MCP entry point."""
    def decorate(func):
        @wraps(func)
        async def invoke(host, *args, **kwargs):
            row = {"id": next(_activity_ids), "host": host, "action": func.__name__,
                   "time": time.time(), "status": "进行中"}
            with _activity_lock:
                _activity.append(row)
            token = _tool_status.set("进行中")
            try:
                with pool.node_request(host, write=write):
                    return await func(host, *args, **kwargs)
            except pool.NodeAccessDenied as exc:
                return _fmt_error(exc, brief=True)
            except asyncio.CancelledError:
                _tool_status.set("结果未知" if write else "已取消")
                raise
            except Exception as exc:
                return _fmt_error(exc)
            finally:
                status = _tool_status.get()
                with _activity_lock:
                    row["status"] = "成功" if status == "进行中" else status
                _tool_status.reset(token)
        return invoke
    return decorate


def _trunc(s: str) -> str:
    if len(s) <= MAX_OUT:
        return s
    half = MAX_OUT // 2
    return s[:half] + f"\n…[truncated {len(s) - MAX_OUT} chars]…\n" + s[-half:]


def _audit(host: str, action: str, detail: str) -> None:
    if not AUDIT_LOG:
        return
    record = json.dumps({"ts": time.time(), "host": host, "action": action, "detail": detail})
    try:
        with open(AUDIT_LOG, "a", encoding="utf-8") as f:
            f.write(record + "\n")
    except OSError:
        pass


def _scrub(msg: str) -> str:
    """Redact any configured direct-node password that might otherwise leak
    through a library's exception message (some SSH error strings echo back
    connection parameters)."""
    for pwd in pool._passwords.values():
        if pwd:
            msg = msg.replace(pwd, "***")
    return msg


def _fmt_error(e: Exception, *, brief: bool = False) -> str:
    """Format an exception for a tool's return value. `brief=True` matches
    the existing plain `error: {e}` style used for ValueError (validation
    errors, which never come from asyncssh and don't need the type name)."""
    msg = f"error: {e}" if brief else f"error: {type(e).__name__}: {e}"
    if isinstance(e, pool.RemoteResultUnknown):
        _tool_status.set("结果未知")
    elif isinstance(e, pool.NodeAccessDenied):
        _tool_status.set("拒绝")
    elif isinstance(e, (pool.RemoteTimeout, TimeoutError)):
        _tool_status.set("超时")
    else:
        _tool_status.set("失败")
    return _scrub(msg)


def _fmt(r: asyncssh.SSHCompletedProcess) -> str:
    if r.returncode != 0:
        _tool_status.set(f"失败（退出码 {r.returncode}）")
    parts = [f"exit_code: {r.returncode}"]
    if r.stdout:
        parts.append(f"stdout:\n{_trunc(r.stdout)}")
    if r.stderr:
        parts.append(f"stderr:\n{_trunc(r.stderr)}")
    return "\n".join(parts)


def _quote_cd_path(path: str) -> str:
    """shlex.quote a path used in `cd`, but keep a leading ~ or ~user (with
    only safe username characters) unquoted so the remote shell still
    expands it."""
    if _TILDE_USER_RE.match(path):
        return path
    m = _TILDE_PREFIX_RE.match(path)
    if m:
        prefix_end = m.end()  # keep the '/' itself outside the quoted remainder
        return path[:prefix_end] + shlex.quote(path[prefix_end:])
    return shlex.quote(path)


def _host_default_cwd(host: str) -> str:
    return pool.cfg.get("host", {}).get(host, {}).get("default_cwd", "")


def _cd_prefix(path: str) -> str:
    """Build a `cd {path} && ` prefix (tilde-aware), or "" if path is empty
    or already ".". Shared by every shell-based tool so a relative path
    argument resolves the same way exec's cwd does: relative to the host's
    default_cwd, or to the login/SFTP home when unset."""
    if not path or path == ".":
        return ""
    return f"cd {_quote_cd_path(path)} && "


def _glob_body_to_regex(pattern: str) -> str:
    """Translate a glob pattern into a POSIX ERE fragment, treating `**` as
    zero-or-more path segments (real globstar semantics) and `*`/`?` as
    single-segment wildcards."""
    out = []
    i, n = 0, len(pattern)
    while i < n:
        c = pattern[i]
        if c == "*" and pattern[i : i + 2] == "**":
            j = i + 2
            while j < n and pattern[j] == "*":
                j += 1
            if j < n and pattern[j] == "/":
                out.append("(.*/)?")
                j += 1
            else:
                out.append(".*")
            i = j
            continue
        if c == "*":
            out.append("[^/]*")
        elif c == "?":
            out.append("[^/]")
        elif c in ".^$+(){}|[]\\":
            out.append("\\" + c)
        else:
            out.append(c)
        i += 1
    return "".join(out)


def _glob_pattern_regex(pattern: str) -> str:
    """Build the regex passed to `find . -regex`, which prints paths in
    "./foo/bar" form when starting from ".". The base itself is never
    embedded in the regex now (glob_files `cd`s into it first and always
    searches from "."), so a `base` containing regex metacharacters can't
    corrupt the match."""
    return r"^\./" + _glob_body_to_regex(pattern) + "$"


async def _sftp_home(sftp) -> str:
    home = await sftp.realpath(".")
    return home.decode() if isinstance(home, bytes) else str(home)


async def _sftp_expand(sftp, path: str) -> str:
    """Expand a leading ~ into an absolute path via the SFTP session's
    realpath("."). Only the current user's ~ is supported (SFTP has no
    portable way to resolve another account's home directory) — ~user is
    rejected. Absolute paths and plain relative paths pass through
    unchanged, the latter left for the caller to resolve against a base."""
    m_user = _TILDE_USER_RE.match(path)
    m_prefix = _TILDE_PREFIX_RE.match(path)
    user = (m_user or m_prefix).group(1) if (m_user or m_prefix) else ""
    if user:
        raise ValueError(f"'~{user}' is not supported over SFTP (only the current user's ~ is)")
    if m_user:  # bare "~"
        return await _sftp_home(sftp)
    if m_prefix:  # "~/rest"
        return posixpath.join(await _sftp_home(sftp), path[m_prefix.end() :])
    return path


async def _sftp_resolve_path(sftp, host: str, path: str) -> str:
    """Resolve `path` the same way exec resolves a shell command's cwd:
    relative to the host's configured default_cwd, or to the SFTP/login
    home when default_cwd is unset. ~ and ~/... expand to the current
    user's home, whether in `path` itself or in default_cwd."""
    expanded = await _sftp_expand(sftp, path)
    if posixpath.isabs(expanded):
        return expanded

    default_cwd = _host_default_cwd(host)
    if default_cwd:
        base = await _sftp_expand(sftp, default_cwd)
        if not posixpath.isabs(base):
            base = posixpath.join(await _sftp_home(sftp), base)
    else:
        base = await _sftp_home(sftp)
    return posixpath.normpath(posixpath.join(base, expanded))


async def _sftp_real_path(sftp, path: str) -> str:
    """Resolve path to its real target if it is a symlink, so the atomic
    write/rename below touches the real file instead of replacing the link."""
    try:
        attrs = await sftp.lstat(path)
    except asyncssh.SFTPNoSuchFile:
        return path
    if stat.S_ISLNK(attrs.permissions):
        target = await sftp.realpath(path)
        return target.decode() if isinstance(target, bytes) else str(target)
    return path


async def _atomic_write(sftp, host: str, path: str, content: str, mode: int | None = None) -> None:
    if mode is None:
        try:
            attrs = await sftp.stat(path)
            mode = stat.S_IMODE(attrs.permissions)
        except asyncssh.SFTPNoSuchFile:
            mode = 0o644

    tmp = posixpath.join(posixpath.dirname(path), f".mcp-{uuid4().hex}.tmp")
    created = False
    try:
        pool.check_node_request(host)
        async with sftp.open(tmp, "x") as f:
            created = True
            pool.check_node_request(host)
            await f.write(content)

        pool.check_node_request(host)
        await sftp.chmod(tmp, mode)
        pool.check_node_request(host)
        await sftp.posix_rename(tmp, path)
    except (Exception, asyncio.CancelledError):
        # A revoked request may clean up only the temporary file it created.
        if created:
            try:
                await sftp.remove(tmp)
            except (Exception, asyncio.CancelledError):
                pass
        raise


# ── hop-routed file ops ─────────────────────────────────────────────────
# A hop host has no SFTP session (no direct connection to open one on — see
# pool.get_target's guard), so write_file/edit_file fall back to these
# command-based equivalents of _atomic_write / the SFTP read+stat above,
# run through pool.run() the same way exec/read_file/grep/glob_files
# already do. read_file/grep/glob_files themselves need no hop-specific
# code at all: they were already shell-command-based (never SFTP), so
# pool.run()'s route dispatch alone is enough to make them work over hop.


async def _hop_read_raw(host: str, path: str) -> tuple[str, int]:
    """Command-based equivalent of an SFTP stat+read for a hop-routed host:
    dereference a symlink the same way _sftp_real_path does, then print the
    file's permission bits followed by its base64-encoded content, so one
    pool.run() round trip yields both. base64 (rather than a raw cat) keeps
    non-UTF-8 bytes intact across the trip — pool.run() decodes command
    stdout with errors="replace", which would otherwise corrupt them."""
    quoted = _quote_cd_path(path)
    script = (
        _cd_prefix(_host_default_cwd(host))
        + f"if [ -L {quoted} ]; then t=$(readlink -f -- {quoted}); else t={quoted}; fi; "
        f'if [ ! -e "$t" ]; then exit 3; fi; '
        f'stat -c %a -- "$t" && base64 -- "$t"'
    )
    r = await pool.run(host, script)
    if r.returncode == 3:
        raise _RemoteFileNotFound(path)
    if r.returncode != 0:
        detail = (r.stderr or r.stdout).strip()
        raise RuntimeError(f"hop read failed (exit {r.returncode}): {detail}")
    mode_line, _, b64_body = r.stdout.partition("\n")
    content = base64.b64decode(b64_body).decode("utf-8")
    return content, int(mode_line.strip(), 8)


async def _hop_write_raw(host: str, path: str, content: str, mode: int | None = None) -> None:
    """Command-based equivalent of _atomic_write for a hop-routed host: the
    content travels as base64 over stdin (so arbitrary bytes/newlines
    survive the trip), gets base64-decoded into a same-directory tmp file
    on the node, then chmod+mv makes the write visible atomically. `mode`
    pins the permission bits (edit_file passes the mode it already read);
    left unset, the target's current mode is kept, or 644 for a new file —
    matching _atomic_write exactly."""
    quoted = _quote_cd_path(path)
    mode_expr = (
        f"m={mode:o}; "
        if mode is not None
        else 'if [ -e "$t" ]; then m=$(stat -c %a -- "$t"); else m=644; fi; '
    )
    script = (
        _cd_prefix(_host_default_cwd(host))
        + f"if [ -L {quoted} ]; then t=$(readlink -f -- {quoted}); else t={quoted}; fi; "
        + mode_expr
        + 'd=$(dirname -- "$t"); tmp="$d/.mcp.tmp.$$"; '
        'base64 -d > "$tmp" && chmod "$m" "$tmp" && mv -f "$tmp" "$t"; '
        'rc=$?; if [ "$rc" -ne 0 ]; then rm -f "$tmp"; fi; exit "$rc"'
    )
    b64 = base64.b64encode(content.encode("utf-8")).decode("ascii")
    r = await pool.run(host, script, stdin=b64)
    if r.returncode != 0:
        detail = (r.stderr or r.stdout).strip()
        raise RuntimeError(f"hop write failed (exit {r.returncode}): {detail}")


@mcp.tool()
async def list_hosts() -> str:
    """List bastion status, allowed hosts, connected targets, and configured
    hosts (route, auth method, connection state). Never includes passwords."""
    bs = pool.bastions()
    bastion_lines = []
    for bname, b in bs.items():
        addr = f"{b.get('user', '')}@{b.get('host', '')}:{b.get('port', 22)}"
        up = not pool._is_closed(pool._bastion_conns.get(bname))
        label = "bastion" if bname == pool.DEFAULT_BASTION else f"bastion {bname}"
        bastion_lines.append(f"{label}: {addr} ({'connected' if up else 'disconnected'})")
    if not bastion_lines:
        bastion_lines = ["bastion: (not configured)"]
    allowed = pool.cfg.get("hosts", {}).get("allowed")

    lines = [
        *bastion_lines,
        f"allowed: {allowed if allowed is not None else '(unrestricted)'}",
        "configured hosts:",
    ]
    configured = sorted(pool.cfg.get("host", {}).keys())
    if not configured:
        lines.append("  (none)")
    for host in configured:
        hc = pool.cfg["host"][host]
        route = pool._route(host)
        if route == "direct":
            route_desc = f"direct {hc.get('address', '?')}:{hc.get('port', 22)}"
            auth = hc.get("auth", "key")
            state = "connected" if not pool._is_closed(pool._target_conns.get(host)) else "disconnected"
        elif route == "hop":
            # hop hosts never get their own entry in _target_conns (see
            # pool.get_target's guard) — every call rides the one bastion
            # connection, so that's what "connected" reflects here.
            bname = pool._bastion_or_none(host)
            route_desc = "hop via bastion" + (f" {bname}" if bname and len(bs) > 1 else "")
            if hc.get("container"):
                route_desc += f" → docker:{hc['container']}"
                if hc.get("container_user"):
                    route_desc += f" (-u {hc['container_user']})"
            auth = "key"
            state = "connected" if not pool._is_closed(pool._bastion_conns.get(bname)) else "disconnected"
        else:
            bname = pool._bastion_or_none(host)
            route_desc = "bastion" + (f" {bname}" if bname and len(bs) > 1 else "")
            auth = hc.get("auth", "key")
            state = "connected" if not pool._is_closed(pool._target_conns.get(host)) else "disconnected"
        access = hc.get("access", "full") if pool._allowed(host) else "denied"
        lines.append(f"  {host}: {route_desc}, auth={auth}, {state}, access={access}")
    return "\n".join(lines)


@mcp.tool()
@_node_tool(write=True)
async def exec(host: str, command: str, cwd: str = "", timeout: int = 60) -> str:
    """Execute a shell command on the remote host. A relative `cwd` resolves
    against the host's default_cwd (same as glob_files' `base`), not the
    login directory; an absolute or ~-rooted `cwd` overrides it as usual."""
    _audit(host, "exec", command)
    # Chain _cd_prefix calls exactly like glob_files does for `base`: cd into
    # default_cwd first, then into cwd (each a no-op if unset/"."), so a
    # relative cwd lands relative to default_cwd rather than the login cwd —
    # exec(cwd="src") and glob_files(base="src") now agree on where "src" is.
    full_cmd = _cd_prefix(_host_default_cwd(host)) + _cd_prefix(cwd) + command
    try:
        r = await pool.run(host, full_cmd, timeout=timeout)
    except ValueError as e:
        return _fmt_error(e, brief=True)
    except Exception as e:
        return _fmt_error(e)
    return _fmt(r)


@mcp.tool()
@_node_tool()
async def read_file(host: str, path: str, offset: int = 1, limit: int = 2000) -> str:
    """Read a file with line numbers, starting at offset, up to limit lines."""
    end = offset + limit
    # awk treats bare relative names like "a=b" as assignments and leading
    # dashes as options. Prefix relative paths so they are always filenames.
    if not (path.startswith("/") or _TILDE_USER_RE.match(path) or _TILDE_PREFIX_RE.match(path)):
        path = "./" + path
    quoted = _quote_cd_path(path)
    cmd = (
        _cd_prefix(_host_default_cwd(host))
        + f"awk 'NR>={end}{{exit}} NR>={offset}{{printf \"%6d\\t%s\\n\", NR, $0}}' {quoted}"
    )
    try:
        r = await pool.run(host, cmd)
    except ValueError as e:
        return _fmt_error(e, brief=True)
    except Exception as e:
        return _fmt_error(e)
    if r.returncode != 0:
        return _fmt(r)
    return _trunc(r.stdout) if r.stdout else "(empty)"


@mcp.tool()
@_node_tool(write=True)
async def write_file(host: str, path: str, content: str) -> str:
    """Overwrite a remote file atomically (via SFTP, or via the bastion for
    a hop-routed host, which has no SFTP session of its own)."""
    _audit(host, "write_file", path)

    async def _do(sftp):
        abs_path = await _sftp_resolve_path(sftp, host, path)
        real_path = await _sftp_real_path(sftp, abs_path)
        await _atomic_write(sftp, host, real_path, content)

    try:
        if pool._route(host) == "hop":
            await _hop_write_raw(host, path, content)
        else:
            await pool.with_sftp(host, _do)
    except ValueError as e:
        return _fmt_error(e, brief=True)
    except Exception as e:
        return _fmt_error(e)

    return f"ok: wrote {len(content.encode('utf-8'))} bytes to {path}"


@mcp.tool()
@_node_tool(write=True)
async def edit_file(
    host: str,
    path: str,
    old_str: str,
    new_str: str,
    replace_all: bool = False,
) -> str:
    """Replace old_str with new_str in a remote file atomically."""
    if old_str == "":
        return _fmt_error(ValueError("old_str must not be empty"), brief=True)
    _audit(host, "edit_file", path)

    if pool._route(host) == "hop":
        try:
            original, file_mode = await _hop_read_raw(host, path)
            count = original.count(old_str)
            if count == 0:
                raise _OldStrNotFound(path)
            if count > 1 and not replace_all:
                raise ValueError(
                    f"old_str appears {count} times; set replace_all=true or provide more context"
                )
            updated = original.replace(old_str, new_str)
            await _hop_write_raw(host, path, updated, mode=file_mode)
        except ValueError as e:
            return _fmt_error(e, brief=True)
        except _RemoteFileNotFound:
            return _fmt_error(ValueError(f"file not found: {path}"), brief=True)
        except _OldStrNotFound:
            return _fmt_error(ValueError(f"old_str not found in {path}"), brief=True)
        except Exception as e:
            return _fmt_error(e)
        replacements = count if replace_all else 1
        return f"ok: replaced {replacements} occurrence(s) in {path}"

    result: dict = {}

    async def _do(sftp):
        abs_path = await _sftp_resolve_path(sftp, host, path)
        real_path = await _sftp_real_path(sftp, abs_path)
        try:
            attrs = await sftp.stat(real_path)
            file_mode = stat.S_IMODE(attrs.permissions)
        except asyncssh.SFTPNoSuchFile:
            raise _RemoteFileNotFound(path) from None

        async with sftp.open(real_path, "r") as f:
            original = await f.read()
        if isinstance(original, bytes):
            original = original.decode("utf-8")

        count = original.count(old_str)
        if count == 0:
            raise _OldStrNotFound(path)
        if count > 1 and not replace_all:
            raise ValueError(
                f"old_str appears {count} times; set replace_all=true or provide more context"
            )

        await _atomic_write(sftp, host, real_path, original.replace(old_str, new_str), mode=file_mode)
        result["count"] = count

    try:
        await pool.with_sftp(host, _do)
    except ValueError as e:
        return _fmt_error(e, brief=True)
    except _RemoteFileNotFound:
        return _fmt_error(ValueError(f"file not found: {path}"), brief=True)
    except _OldStrNotFound:
        return _fmt_error(ValueError(f"old_str not found in {path}"), brief=True)
    except Exception as e:
        return _fmt_error(e)

    replacements = result["count"] if replace_all else 1
    return f"ok: replaced {replacements} occurrence(s) in {path}"


@mcp.tool()
@_node_tool()
async def grep(
    host: str,
    pattern: str,
    path: str = ".",
    glob: str = "",
    context: int = 0,
) -> str:
    """Grep for a pattern in files on the remote host (uses rg if available)."""
    q_pattern = shlex.quote(pattern)
    q_path = _quote_cd_path(path)  # path may itself start with ~

    rg_glob = f"--glob={shlex.quote(glob)}" if glob else ""
    rg_ctx = f"-C {context}" if context else ""
    grep_include = f"--include={shlex.quote(glob)}" if glob else ""
    grep_ctx = f"-C {context}" if context else ""

    cmd = (
        _cd_prefix(_host_default_cwd(host))
        + f"if command -v rg >/dev/null 2>&1; then "
        f"rg -n {rg_ctx} {rg_glob} --regexp={q_pattern} -- {q_path}; "
        f"else "
        f"grep -rnE {grep_ctx} {grep_include} --exclude-dir=.git --regexp={q_pattern} -- {q_path}; "
        f"fi"
    )
    try:
        r = await pool.run(host, cmd)
    except ValueError as e:
        return _fmt_error(e, brief=True)
    except Exception as e:
        return _fmt_error(e)
    if not r.stdout and r.returncode in (0, 1):
        return "(no matches)"
    return _fmt(r)


@mcp.tool()
@_node_tool()
async def glob_files(host: str, pattern: str, base: str = ".") -> str:
    """Find files matching a glob pattern on the remote host, rooted at
    `base` (`**` matches zero or more directories). `base` resolves the same
    way exec's cwd does: relative to the host's default_cwd, or to the login
    home when unset; ~ and ~/... are expanded by the shell."""
    # cd into default_cwd, then into base (each a no-op if "." / unset) —
    # chaining two _cd_prefix calls is what makes a relative `base` land
    # relative to default_cwd rather than relative to the login directory,
    # and lets `find` itself always search from "." so the glob regex never
    # has to embed (and escape) a base path.
    cd = _cd_prefix(_host_default_cwd(host)) + _cd_prefix(base)
    regex = _glob_pattern_regex(pattern)
    cmd = (
        cd
        + f"find . -name .git -prune -o "
        f"-regextype posix-extended -regex {shlex.quote(regex)} -print | "
        f"head -n {MAX_GLOB_RESULTS + 1}"
    )
    try:
        r = await pool.run(host, cmd)
    except ValueError as e:
        return _fmt_error(e, brief=True)
    except Exception as e:
        return _fmt_error(e)
    if r.returncode != 0:
        return _fmt(r)

    # find printed "./foo/bar" (relative to base); strip the "./" so the
    # result reads like an ordinary relative path under base.
    lines = [line[2:] if line.startswith("./") else line for line in r.stdout.splitlines() if line]
    truncated = len(lines) > MAX_GLOB_RESULTS
    if truncated:
        lines = lines[:MAX_GLOB_RESULTS]
    if not lines:
        return "(no matches)"
    out = "\n".join(lines)
    if truncated:
        out += f"\n…[truncated to first {MAX_GLOB_RESULTS} results]…"
    return out


@mcp.tool()
async def reset_connections() -> str:
    """Close all SSH connections so they reconnect on next use."""
    await pool.reset_all()
    return "ok: all connections reset"


@mcp.tool()
async def reload_config() -> str:
    """Re-read config.toml and swap in its [host.*] and [hosts] sections
    without restarting. [bastion] / [daemon] changes are not applied (restart
    needed); the bastion connection is untouched. On any read/parse/validation
    error the old config stays in effect."""
    try:
        new_cfg, warnings = pool.load_config()
        s = pool.apply_config(new_cfg)
    except pool.ConfigLoadError as e:
        out = _scrub("error: " + "; ".join(e.errors) + "\n配置未改动，仍在使用旧配置")
        _audit("-", "reload_config", out.replace("\n", " | "))
        return out
    except (OSError, ValueError) as e:  # missing file, tomllib.TOMLDecodeError
        out = _fmt_error(e) + "\n配置未改动，仍在使用旧配置"
        _audit("-", "reload_config", out.replace("\n", " | "))
        return out

    # New / changed nodes get connected right away, like at startup.
    pool.connect_in_background([h for h in s["added"] + s["changed"] if h not in s["need_password"]])

    def names(xs: list[str]) -> str:
        return ", ".join(xs) if xs else "(none)"

    lines = [
        "ok: config reloaded",
        f"added: {names(s['added'])}",
        f"removed: {names(s['removed'])}",
        f"changed: {names(s['changed'])}",
        f"allowed: {'changed' if s['allowed_changed'] else 'unchanged'}",
    ]
    for sec in s["restart"]:
        lines.append(f"[{sec}] 有变化，未应用，需要重启 daemon 才生效")
    for h in s["need_password"]:
        lines.append(
            f"[host.{h}] 需要重启 daemon 后输入密码（热更无法交互输入）；在此之前调用该节点会因密码为空而认证失败"
        )
    lines += warnings
    out = _scrub("\n".join(lines))
    _audit("-", "reload_config", out.replace("\n", " | "))
    return out
