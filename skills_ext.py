"""MCP Skills extension (SEP-2640, ``io.modelcontextprotocol/skills``) for remote-mcp.

Serves Agent Skills directories over MCP using the official Skills extension:
- ``skills/list`` (paginated static manifests with SHA-256 digests and sizes)
- ``skills/get`` (single skill manifest lookup by ``SKILL.md`` URI)
- ``resources/directory/read`` (direct child listing for skill directories)
- ``resources/read`` & ``resources/list`` (standard MCP resources for ``skill://`` files)

By default the server exposes the repository's bundled ``.claude/skills`` tree
(which ships ``remote-linux-mcp``) plus any extra directories configured under
``[skills] dirs`` in ``config.toml``.
"""

from __future__ import annotations

import hashlib
import json
import logging
import mimetypes
import re
import shutil
import tempfile
from collections.abc import Callable, Sequence
from dataclasses import dataclass, replace
from pathlib import Path
from threading import RLock
from typing import Any, Literal
from urllib.parse import quote, unquote, urlsplit

import yaml
from mcp.server.context import HandlerResult, ServerRequestContext
from mcp.server.extension import Extension, MethodBinding
from mcp.server.mcpserver import MCPServer
from mcp.server.mcpserver.context import Context
from mcp.server.mcpserver.exceptions import ResourceNotFoundError
from mcp.server.mcpserver.resources import FunctionResource, Resource as ServerResource, ResourceTemplate
from mcp.shared.exceptions import MCPError
from mcp_types import (
    INVALID_PARAMS,
    CacheableResult,
    PaginatedRequestParams,
    PaginatedResult,
    RequestParams,
    Resource as WireResource,
)
from mcp_types.version import MODERN_PROTOCOL_VERSIONS
from pydantic import BaseModel, ConfigDict, Field, PrivateAttr
from pydantic.alias_generators import to_camel

logger = logging.getLogger(__name__)

SKILLS_EXTENSION_ID = "io.modelcontextprotocol/skills"
METHOD_LIST = "skills/list"
METHOD_GET = "skills/get"
METHOD_READ_DIRECTORY = "resources/directory/read"

DEFAULT_TTL_MS = 300_000
DEFAULT_CACHE_SCOPE: Literal["private", "public"] = "private"
DEFAULT_PAGE_SIZE = 50

MAX_RESOURCES_PER_SKILL = 512
MAX_TOTAL_SIZE = 16 * 1024 * 1024  # 16 MiB

_NAME_RE = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
_STAGING_PREFIX = ".remote-mcp-skill-"
_LOCAL_SKILLS_LOCK = RLock()

# Explicit MIME overrides because Windows registry often omits .md / .toml / .yaml.
_MIME_OVERRIDES: dict[str, str] = {
    ".md": "text/markdown",
    ".markdown": "text/markdown",
    ".txt": "text/plain",
    ".json": "application/json",
    ".yaml": "text/yaml",
    ".yml": "text/yaml",
    ".toml": "application/toml",
    ".py": "text/x-python",
    ".sh": "text/x-shellscript",
    ".bash": "text/x-shellscript",
    ".ps1": "text/plain",
    ".bat": "text/plain",
    ".cmd": "text/plain",
    ".html": "text/html",
    ".htm": "text/html",
    ".css": "text/css",
    ".js": "text/javascript",
    ".ts": "text/typescript",
    ".xml": "application/xml",
    ".svg": "image/svg+xml",
    ".png": "image/png",
    ".jpg": "image/jpeg",
    ".jpeg": "image/jpeg",
    ".gif": "image/gif",
    ".pdf": "application/pdf",
}

REPO_ROOT = Path(__file__).resolve().parent
DEFAULT_BUNDLED_SKILLS_DIR = REPO_ROOT / ".claude" / "skills"
DEFAULT_LOCAL_SKILLS_DIR = REPO_ROOT / "skills"


class SkillCatalogError(ValueError):
    """Raised when a skill directory or resource violates Agent Skills / SEP-2640 rules."""


@dataclass(frozen=True, slots=True)
class SkillFile:
    """One file inside a skill directory with precomputed integrity metadata."""

    uri: str
    relative_path: str
    digest: str
    size: int
    mime_type: str
    file_path: Path


@dataclass(frozen=True, slots=True)
class SkillEntry:
    """One validated Agent Skill discovered on disk."""

    uri: str
    skill_path: str
    name: str
    description: str
    frontmatter: dict[str, Any]
    resources: tuple[SkillFile, ...]
    root_path: Path


@dataclass(frozen=True, slots=True)
class DirectoryChild:
    """One direct child entry returned by ``resources/directory/read``."""

    uri: str
    name: str
    mime_type: str
    description: str | None = None


@dataclass(frozen=True, slots=True)
class SkillsSettings:
    """Runtime settings parsed from ``[skills]`` in ``config.toml``."""

    enabled: bool = True
    include_bundled: bool = True
    dirs: tuple[Path, ...] = ()
    ttl_ms: int = DEFAULT_TTL_MS
    cache_scope: Literal["private", "public"] = DEFAULT_CACHE_SCOPE
    page_size: int = DEFAULT_PAGE_SIZE


def settings_from_config(cfg: dict[str, Any] | None, *, base_dir: Path | None = None) -> SkillsSettings:
    """Build ``SkillsSettings`` from the optional ``[skills]`` table in ``config.toml``."""
    raw = (cfg or {}).get("skills") or {}
    enabled = bool(raw.get("enabled", True))
    include_bundled = bool(raw.get("include_bundled", True))
    root_base = base_dir or REPO_ROOT

    resolved_dirs: list[Path] = []
    for item in raw.get("dirs", []) or []:
        p = Path(str(item)).expanduser()
        if not p.is_absolute():
            p = root_base / p
        resolved_dirs.append(p)

    ttl_ms = int(raw.get("ttl_ms", DEFAULT_TTL_MS))
    cache_scope = raw.get("cache_scope", DEFAULT_CACHE_SCOPE)
    if cache_scope not in ("private", "public"):
        cache_scope = DEFAULT_CACHE_SCOPE
    page_size = int(raw.get("page_size", DEFAULT_PAGE_SIZE))
    return SkillsSettings(
        enabled=enabled,
        include_bundled=include_bundled,
        dirs=tuple(resolved_dirs),
        ttl_ms=ttl_ms,
        cache_scope=cache_scope,
        page_size=page_size,
    )


def _mime_type(path: Path) -> str:
    ext = path.suffix.lower()
    if ext in _MIME_OVERRIDES:
        return _MIME_OVERRIDES[ext]
    guessed, _ = mimetypes.guess_type(path.name)
    return guessed or "application/octet-stream"


def _is_text_mime(mime_type: str) -> bool:
    essence = mime_type.split(";", 1)[0].strip().lower()
    return (
        essence.startswith("text/")
        or essence in {"application/json", "application/xml", "application/toml", "application/javascript"}
        or essence.endswith(("+json", "+xml"))
    )


def _digest(data: bytes) -> str:
    return f"sha256:{hashlib.sha256(data).hexdigest()}"


def _encode_uri_path(rel_posix: str) -> str:
    return "/".join(quote(seg, safe="-._~") for seg in rel_posix.split("/"))


def _skill_dir_uri(skill_path: str) -> str:
    return f"skill://{_encode_uri_path(skill_path)}"


def _skill_file_uri(skill_path: str, relative_path: str) -> str:
    return f"skill://{_encode_uri_path(skill_path)}/{_encode_uri_path(relative_path)}"


def _assert_safe_file(path: Path, skill_root: Path) -> None:
    root = skill_root.resolve(strict=True)
    try:
        relative = path.relative_to(skill_root)
    except ValueError as exc:
        raise SkillCatalogError(f"resource escapes skill root: {path}") from exc

    current = skill_root
    for segment in relative.parts:
        current = current / segment
        if current.is_symlink():
            raise SkillCatalogError(f"symlinks are not allowed in skills: {current}")

    try:
        resolved = path.resolve(strict=True)
    except FileNotFoundError as exc:
        raise SkillCatalogError(f"skill resource does not exist: {path}") from exc

    if resolved != root and root not in resolved.parents:
        raise SkillCatalogError(f"resource escapes skill root: {path}")
    if not resolved.is_file():
        raise SkillCatalogError(f"skill resource is not a regular file: {path}")


class _SkillFrontmatterLoader(yaml.SafeLoader):
    pass


# Keep date and timestamp text, including values nested in optional metadata.
_SkillFrontmatterLoader.add_constructor("tag:yaml.org,2002:timestamp", yaml.SafeLoader.construct_scalar)


def _parse_frontmatter(data: bytes) -> dict[str, Any]:
    try:
        text = data.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise SkillCatalogError("SKILL.md must be valid UTF-8") from exc

    lines = text.splitlines()
    if not lines or lines[0] != "---":
        raise SkillCatalogError("SKILL.md must begin with YAML frontmatter")

    try:
        closing = lines.index("---", 1)
    except ValueError as exc:
        raise SkillCatalogError("SKILL.md frontmatter is not terminated") from exc

    try:
        loaded = yaml.load("\n".join(lines[1:closing]), Loader=_SkillFrontmatterLoader)
    except yaml.YAMLError as exc:
        raise SkillCatalogError(f"invalid SKILL.md YAML frontmatter: {exc}") from exc

    if not isinstance(loaded, dict):
        raise SkillCatalogError("SKILL.md frontmatter must be a YAML mapping")
    if not all(isinstance(key, str) for key in loaded):
        raise SkillCatalogError("SKILL.md frontmatter keys must be strings")

    try:
        json.dumps(loaded)
    except (TypeError, ValueError) as exc:
        raise SkillCatalogError("SKILL.md frontmatter must be JSON-serializable") from exc

    return dict(loaded)


def _validate_frontmatter(frontmatter: dict[str, Any], directory_name: str) -> tuple[str, str]:
    name = frontmatter.get("name")
    description = frontmatter.get("description")

    if not isinstance(name, str) or not (1 <= len(name) <= 64) or not _NAME_RE.fullmatch(name):
        raise SkillCatalogError(
            f"invalid Agent Skill name {name!r}; expected 1-64 lowercase letters, digits, and single hyphens"
        )
    if name != directory_name:
        raise SkillCatalogError(f"skill name {name!r} must match parent directory {directory_name!r}")

    if not isinstance(description, str) or not description.strip():
        raise SkillCatalogError("SKILL.md frontmatter requires non-empty string field 'description'")
    if len(description) > 1024:
        raise SkillCatalogError("Agent Skill description must be <= 1024 characters")

    return name, description


def _build_entry(skill_root: Path, skill_path: str, *, markdown: bytes | None = None) -> SkillEntry:
    if skill_root.is_symlink():
        raise SkillCatalogError(f"symlinks are not allowed in skills: {skill_root}")
    resolved_root = skill_root.resolve(strict=True)
    skill_md = resolved_root / "SKILL.md"
    if markdown is None or skill_md.exists() or skill_md.is_symlink():
        _assert_safe_file(skill_md, resolved_root)
    skill_bytes = skill_md.read_bytes() if markdown is None else markdown
    frontmatter = _parse_frontmatter(skill_bytes)
    name, description = _validate_frontmatter(frontmatter, resolved_root.name)

    resources: list[SkillFile] = []
    total_size = 0

    items = set(resolved_root.rglob("*")) | {skill_md}
    for item in sorted(items, key=lambda p: p.relative_to(resolved_root).as_posix()):
        if item == skill_md:
            raw = skill_bytes
        else:
            if item.is_symlink():
                raise SkillCatalogError(f"symlinks are not allowed in skills: {item}")
            if not item.is_file():
                continue
            _assert_safe_file(item, resolved_root)
            raw = item.read_bytes()
        rel = item.relative_to(resolved_root).as_posix()
        total_size += len(raw)
        resources.append(
            SkillFile(
                uri=_skill_file_uri(skill_path, rel),
                relative_path=rel,
                digest=_digest(raw),
                size=len(raw),
                mime_type=_mime_type(item),
                file_path=item.resolve(strict=item != skill_md or markdown is None),
            )
        )

    if len(resources) > MAX_RESOURCES_PER_SKILL:
        raise SkillCatalogError(f"skill {name!r} exceeds {MAX_RESOURCES_PER_SKILL} files ({len(resources)})")
    if total_size > MAX_TOTAL_SIZE:
        raise SkillCatalogError(f"skill {name!r} exceeds {MAX_TOTAL_SIZE} bytes ({total_size})")

    skill_uri = _skill_file_uri(skill_path, "SKILL.md")
    if not any(r.uri == skill_uri for r in resources):
        raise SkillCatalogError(f"skill {name!r} manifest does not include SKILL.md")

    return SkillEntry(
        uri=skill_uri,
        skill_path=skill_path,
        name=name,
        description=description,
        frontmatter=frontmatter,
        resources=tuple(resources),
        root_path=resolved_root,
    )


def _walk_skill_dirs(root: Path) -> list[tuple[Path, str]]:
    """Find every non-symlink directory under *root* containing a regular ``SKILL.md``."""
    found: list[tuple[Path, str]] = []
    if root.is_symlink() or not root.is_dir():
        return found

    def _visit(current: Path, rel_parts: tuple[str, ...]) -> None:
        try:
            children = sorted(current.iterdir(), key=lambda p: p.name)
        except OSError:
            return
        for child in children:
            if child.name.startswith(_STAGING_PREFIX) or child.is_symlink() or not child.is_dir():
                continue
            parts = (*rel_parts, child.name)
            skill_md = child / "SKILL.md"
            if skill_md.is_file() and not skill_md.is_symlink():
                found.append((child, "/".join(parts)))
            # Descend so both organizational prefixes and nested skills are discovered.
            _visit(child, parts)

    _visit(root, ())
    return found


class SkillCatalog:
    """Dynamic catalog of Agent Skills discovered from configured local roots.

    Reads the current ``SkillsSettings`` on demand so editing a skill file or
    running ``reload_config`` takes effect immediately with fresh SHA-256 digests.
    """

    def __init__(
        self,
        settings_provider: Callable[[], SkillsSettings],
        *,
        bundled_dir: Path | None = None,
        local_dir: Path | None = None,
    ) -> None:
        self._settings_provider = settings_provider
        self._bundled_dir = bundled_dir if bundled_dir is not None else DEFAULT_BUNDLED_SKILLS_DIR
        self._local_dir = local_dir if local_dir is not None else DEFAULT_LOCAL_SKILLS_DIR

    @property
    def settings(self) -> SkillsSettings:
        return self._settings_provider()

    @property
    def local_dir(self) -> Path:
        return self._local_dir

    @property
    def bundled_dir(self) -> Path:
        return self._bundled_dir

    def skill_origin(self, entry: SkillEntry) -> Literal["local", "bundled", "external"]:
        """Identify whether *entry* lives in the server's local dir, bundled dir, or an external dir."""
        root = entry.root_path
        for label, base in (("local", self._local_dir), ("bundled", self._bundled_dir)):
            try:
                resolved = base.resolve()
            except OSError:
                continue
            if root == resolved or resolved in root.parents:
                return label  # type: ignore[return-value]
        return "external"

    def _active_roots(self) -> list[Path]:
        st = self.settings
        if not st.enabled:
            return []
        roots: list[Path] = list(st.dirs)
        if self._local_dir.is_dir():
            roots.append(self._local_dir)
        if st.include_bundled and self._bundled_dir.is_dir():
            roots.append(self._bundled_dir)
        # Deduplicate while preserving precedence (user dirs > local UI dir > bundled).
        unique: list[Path] = []
        seen: set[Path] = set()
        for r in roots:
            try:
                key = r.resolve()
            except OSError:
                key = r
            if key not in seen:
                seen.add(key)
                unique.append(r)
        return unique

    def _snapshot(self) -> tuple[tuple[SkillEntry, ...], dict[str, SkillEntry], dict[str, tuple[SkillEntry, SkillFile]]]:
        with _LOCAL_SKILLS_LOCK:
            return self._scan()

    def _scan(self) -> tuple[tuple[SkillEntry, ...], dict[str, SkillEntry], dict[str, tuple[SkillEntry, SkillFile]]]:
        by_uri: dict[str, SkillEntry] = {}
        files_by_uri: dict[str, tuple[SkillEntry, SkillFile]] = {}

        for root in self._active_roots():
            if not root.exists():
                continue
            if root.is_symlink() or not root.is_dir():
                logger.warning("Skipping invalid skills root: %s", root)
                continue
            for skill_dir, skill_path in _walk_skill_dirs(root):
                try:
                    entry = _build_entry(skill_dir, skill_path)
                except (SkillCatalogError, OSError) as exc:
                    logger.warning("Skipping invalid skill at %s: %s", skill_dir, exc)
                    continue
                if entry.uri in by_uri:
                    continue
                by_uri[entry.uri] = entry
                for res in entry.resources:
                    files_by_uri.setdefault(res.uri, (entry, res))

        ordered = tuple(sorted(by_uri.values(), key=lambda e: e.uri))
        return ordered, by_uri, files_by_uri

    def list_skills(self) -> tuple[SkillEntry, ...]:
        ordered, _, _ = self._snapshot()
        return ordered

    def get_skill(self, uri: str) -> SkillEntry:
        _, by_uri, _ = self._snapshot()
        try:
            return by_uri[uri]
        except KeyError as exc:
            raise SkillCatalogError(f"No skill is served at {uri}") from exc

    def list_all_files(self) -> list[tuple[SkillEntry, SkillFile]]:
        ordered, _, _ = self._snapshot()
        seen: set[str] = set()
        out: list[tuple[SkillEntry, SkillFile]] = []
        for entry in ordered:
            for res in entry.resources:
                if res.uri not in seen:
                    seen.add(res.uri)
                    out.append((entry, res))
        return out

    def read_file(self, uri: str) -> tuple[SkillFile, bytes]:
        with _LOCAL_SKILLS_LOCK:
            _, _, files_by_uri = self._scan()
            try:
                entry, res = files_by_uri[uri]
            except KeyError as exc:
                raise SkillCatalogError(f"Unknown skill resource URI: {uri}") from exc

            _assert_safe_file(res.file_path, entry.root_path)
            return res, res.file_path.read_bytes()

    def read_directory(self, uri: str) -> list[DirectoryChild]:
        """Return direct children of a skill directory URI (no trailing slash)."""
        with _LOCAL_SKILLS_LOCK:
            return self._read_directory(uri)

    def _read_directory(self, uri: str) -> list[DirectoryChild]:
        parts = urlsplit(uri)
        if parts.scheme != "skill" or parts.query or parts.fragment or uri.endswith("/"):
            raise SkillCatalogError(f"{uri} is not a directory resource")

        # Reconstruct normalized relative path after skill://
        raw_rest = uri[len("skill://") :]
        if not raw_rest or "//" in raw_rest:
            raise SkillCatalogError(f"{uri} is not a directory resource")
        segments = [unquote(seg) for seg in raw_rest.split("/")]
        if any(seg in ("", ".", "..") or "/" in seg or "\\" in seg for seg in segments):
            raise SkillCatalogError(f"{uri} is not a directory resource")

        ordered, _, _ = self._scan()
        # Find the most specific skill whose skill_path is a prefix of segments.
        matched_entry: SkillEntry | None = None
        sub_segments: list[str] = []
        for entry in ordered:
            skill_segs = entry.skill_path.split("/")
            if len(segments) >= len(skill_segs) and segments[: len(skill_segs)] == skill_segs:
                if matched_entry is None or len(skill_segs) > len(matched_entry.skill_path.split("/")):
                    matched_entry = entry
                    sub_segments = segments[len(skill_segs) :]

        if matched_entry is None:
            raise SkillCatalogError(f"{uri} is not a directory resource")

        target_dir = matched_entry.root_path.joinpath(*sub_segments)
        if target_dir.is_symlink() or not target_dir.is_dir():
            raise SkillCatalogError(f"{uri} is not a directory resource")
        resolved = target_dir.resolve(strict=True)
        if resolved != matched_entry.root_path and matched_entry.root_path not in resolved.parents:
            raise SkillCatalogError(f"{uri} is not a directory resource")

        children: list[DirectoryChild] = []
        for child in sorted(target_dir.iterdir(), key=lambda p: p.name):
            if child.is_symlink():
                continue
            rel = child.relative_to(matched_entry.root_path).as_posix()
            child_uri = _skill_file_uri(matched_entry.skill_path, rel)
            if child.is_dir():
                children.append(
                    DirectoryChild(
                        uri=child_uri,
                        name=child.name,
                        mime_type="inode/directory",
                    )
                )
            elif child.is_file():
                children.append(
                    DirectoryChild(
                        uri=child_uri,
                        name=child.name,
                        mime_type=_mime_type(child),
                    )
                )
        return children


# ── SEP-2640 wire models ────────────────────────────────────────────────


class _CamelModel(BaseModel):
    model_config = ConfigDict(alias_generator=to_camel, populate_by_name=True)


class SkillResourceManifest(_CamelModel):
    uri: str
    digest: str
    size: int = Field(ge=0)


class SkillWireEntry(_CamelModel):
    uri: str
    frontmatter: dict[str, Any]
    resources: list[SkillResourceManifest]


class ListSkillsParams(PaginatedRequestParams):
    """Parameters for ``skills/list``."""


class GetSkillParams(RequestParams):
    """Parameters for ``skills/get``."""

    uri: str


class ReadDirectoryParams(PaginatedRequestParams):
    """Parameters for ``resources/directory/read``."""

    uri: str


class ListSkillsResult(PaginatedResult, CacheableResult):
    result_type: Literal["complete"] = "complete"
    skills: list[SkillWireEntry]


class GetSkillResult(CacheableResult):
    result_type: Literal["complete"] = "complete"
    skill: SkillWireEntry


class ReadDirectoryResult(PaginatedResult, CacheableResult):
    result_type: Literal["complete"] = "complete"
    resources: list[WireResource]


def _decode_cursor(cursor: str | None, total: int) -> int:
    if cursor is None:
        return 0
    if not cursor.isascii() or not cursor.isdigit():
        raise MCPError(code=INVALID_PARAMS, message=f"Invalid cursor: {cursor!r}")
    start = int(cursor)
    if start < 0 or (total > 0 and start >= total) or (total == 0 and start > 0):
        raise MCPError(code=INVALID_PARAMS, message=f"Invalid cursor: {cursor!r}")
    return start


def _finalize_result(result: CacheableResult, protocol_version: str) -> HandlerResult:
    """Keep SEP-2549/2026-07-28 fields on modern connections; strip on legacy 2025-11-25."""
    if protocol_version in MODERN_PROTOCOL_VERSIONS:
        return result
    dumped = result.model_dump(by_alias=True, mode="json", exclude_none=True)
    dumped.pop("resultType", None)
    dumped.pop("ttlMs", None)
    dumped.pop("cacheScope", None)
    return dumped


def _validate_skill_md_uri(uri: str) -> None:
    parts = urlsplit(uri)
    if not parts.scheme or parts.query or parts.fragment or not parts.path.endswith("/SKILL.md"):
        raise MCPError(code=INVALID_PARAMS, message=f"Invalid skill URI (must end in /SKILL.md): {uri}")


def _to_wire_entry(entry: SkillEntry) -> SkillWireEntry:
    return SkillWireEntry(
        uri=entry.uri,
        frontmatter=dict(entry.frontmatter),
        resources=[
            SkillResourceManifest(uri=r.uri, digest=r.digest, size=r.size)
            for r in entry.resources
        ],
    )


class SkillsExtension(Extension):
    """MCP ``io.modelcontextprotocol/skills`` extension backed by ``SkillCatalog``."""

    identifier = SKILLS_EXTENSION_ID

    def __init__(self, catalog: SkillCatalog) -> None:
        self.catalog = catalog

    def settings(self) -> dict[str, Any]:
        return {"directoryRead": True}

    def methods(self) -> Sequence[MethodBinding]:
        return (
            MethodBinding(METHOD_LIST, ListSkillsParams, self._handle_list),
            MethodBinding(METHOD_GET, GetSkillParams, self._handle_get),
            MethodBinding(METHOD_READ_DIRECTORY, ReadDirectoryParams, self._handle_read_directory),
        )

    async def _handle_list(
        self,
        ctx: ServerRequestContext[Any, Any],
        params: ListSkillsParams | None,
    ) -> HandlerResult:
        st = self.catalog.settings
        entries = self.catalog.list_skills()
        cursor = params.cursor if params is not None else None
        start = _decode_cursor(cursor, len(entries))
        page_size = max(1, st.page_size)
        end = min(start + page_size, len(entries))
        next_cursor = str(end) if end < len(entries) else None
        result = ListSkillsResult(
            skills=[_to_wire_entry(e) for e in entries[start:end]],
            next_cursor=next_cursor,
            ttl_ms=st.ttl_ms,
            cache_scope=st.cache_scope,
        )
        return _finalize_result(result, ctx.protocol_version)

    async def _handle_get(
        self,
        ctx: ServerRequestContext[Any, Any],
        params: GetSkillParams,
    ) -> HandlerResult:
        _validate_skill_md_uri(params.uri)
        try:
            entry = self.catalog.get_skill(params.uri)
        except SkillCatalogError as exc:
            raise MCPError(code=INVALID_PARAMS, message=str(exc)) from exc
        st = self.catalog.settings
        result = GetSkillResult(
            skill=_to_wire_entry(entry),
            ttl_ms=st.ttl_ms,
            cache_scope=st.cache_scope,
        )
        return _finalize_result(result, ctx.protocol_version)

    async def _handle_read_directory(
        self,
        ctx: ServerRequestContext[Any, Any],
        params: ReadDirectoryParams,
    ) -> HandlerResult:
        try:
            children = self.catalog.read_directory(params.uri)
        except SkillCatalogError as exc:
            raise MCPError(code=INVALID_PARAMS, message=str(exc)) from exc
        st = self.catalog.settings
        start = _decode_cursor(params.cursor, len(children))
        page_size = max(1, st.page_size)
        end = min(start + page_size, len(children))
        next_cursor = str(end) if end < len(children) else None
        result = ReadDirectoryResult(
            resources=[
                WireResource(
                    uri=c.uri,
                    name=c.name,
                    mime_type=c.mime_type,
                    description=c.description,
                )
                for c in children[start:end]
            ],
            next_cursor=next_cursor,
            ttl_ms=st.ttl_ms,
            cache_scope=st.cache_scope,
        )
        return _finalize_result(result, ctx.protocol_version)


# ── Standard MCP Resources integration (resources/list + resources/read) ──


def _read_skill_content(catalog: SkillCatalog, uri: str) -> tuple[str | bytes, str]:
    try:
        res, data = catalog.read_file(uri)
    except SkillCatalogError as exc:
        raise ResourceNotFoundError(str(exc)) from exc
    if _is_text_mime(res.mime_type):
        try:
            return data.decode("utf-8"), res.mime_type
        except UnicodeDecodeError as exc:
            raise MCPError(
                code=INVALID_PARAMS,
                message=f"Skill text resource is not valid UTF-8: {uri}",
            ) from exc
    return data, res.mime_type


class _SkillResourceTemplate(ResourceTemplate):
    """Dynamic ``skill://{+path}`` template preserving exact per-file MIME types and raw bytes."""

    _catalog: SkillCatalog = PrivateAttr()

    async def create_resource(
        self,
        uri: str,
        params: dict[str, Any],
        context: Context[Any, Any],
    ) -> ServerResource:
        content, mime_type = _read_skill_content(self._catalog, uri)
        return FunctionResource(
            uri=uri,  # type: ignore[arg-type]
            name=uri.rsplit("/", 1)[-1],
            mime_type=mime_type,
            fn=lambda: content,
        )


def attach_skill_resources(server: MCPServer[Any], catalog: SkillCatalog) -> None:
    """Attach dynamic ``skill://`` resource serving and live ``resources/list`` to *server*."""
    template = _SkillResourceTemplate.from_function(
        fn=lambda path: path,
        uri_template="skill://{+path}",
        name="skill-file",
        description="Read a file belonging to an Agent Skill served by remote-linux.",
        mime_type="text/markdown",
    )
    template._catalog = catalog
    server._resource_manager._templates[template.uri_template] = template

    orig_list_resources = server.list_resources

    async def _list_resources_with_skills() -> list[WireResource]:
        base = list(await orig_list_resources())
        seen = {str(r.uri) for r in base}
        for entry, res in catalog.list_all_files():
            if res.uri in seen:
                continue
            is_manifest = res.relative_path == "SKILL.md"
            base.append(
                WireResource(
                    uri=res.uri,
                    name=entry.name if is_manifest else res.relative_path,
                    description=entry.description if is_manifest else f"Agent Skill file for {entry.name}",
                    mime_type=res.mime_type,
                )
            )
            seen.add(res.uri)
        return base

    server.list_resources = _list_resources_with_skills  # type: ignore[method-assign]


# ── Local server-managed skills CRUD (used by desktop UI) ───────────────


def validate_skill_name(name: str) -> str:
    """Validate and normalize an Agent Skill name."""
    cleaned = name.strip()
    if not cleaned or len(cleaned) > 64 or not _NAME_RE.fullmatch(cleaned):
        raise SkillCatalogError(
            "Skill 名称仅支持 1-64 个小写字母、数字和单个连字符（例如 deploy-gpu-node）"
        )
    return cleaned


def split_skill_markdown(data: bytes) -> tuple[dict[str, Any], str]:
    """Split a ``SKILL.md`` raw byte payload into ``(frontmatter_dict, body_markdown)``."""
    frontmatter = _parse_frontmatter(data)
    text = data.decode("utf-8")
    lines = text.splitlines(keepends=True)
    closing = next(i for i in range(1, len(lines)) if lines[i].rstrip("\r\n") == "---")
    body = "".join(lines[closing + 1 :]).lstrip("\r\n")
    return frontmatter, body


def render_skill_markdown(frontmatter: dict[str, Any], body: str) -> bytes:
    """Render validated YAML frontmatter + Markdown body into UTF-8 bytes."""
    name = validate_skill_name(str(frontmatter.get("name", "")))
    description = str(frontmatter.get("description", "")).strip()
    if not description:
        raise SkillCatalogError("Skill 描述（description）不能为空")
    if len(description) > 1024:
        raise SkillCatalogError("Skill 描述不能超过 1024 个字符")

    ordered: dict[str, Any] = {"name": name, "description": description}
    for key, val in frontmatter.items():
        if key not in ("name", "description"):
            ordered[key] = val
    try:
        json.dumps(ordered)
    except (TypeError, ValueError) as exc:
        raise SkillCatalogError(f"Frontmatter 包含无法序列化为 JSON 的字段：{exc}") from exc

    fm_yaml = yaml.safe_dump(ordered, allow_unicode=True, sort_keys=False).strip()
    clean_body = body.replace("\r\n", "\n").strip("\n")
    content = f"---\n{fm_yaml}\n---\n\n{clean_body}\n" if clean_body else f"---\n{fm_yaml}\n---\n"
    return content.encode("utf-8")


def _safe_local_skill_dir(name: str, skills_dir: Path | None) -> tuple[Path, Path]:
    valid_name = validate_skill_name(name)
    root = (skills_dir if skills_dir is not None else DEFAULT_LOCAL_SKILLS_DIR)
    if root.is_symlink():
        raise SkillCatalogError(f"本地 Skills 目录不能是符号链接：{root}")
    root = root.resolve()
    target = root / valid_name
    if target.is_symlink() or target.resolve() != target:
        raise SkillCatalogError(f"目标 Skill 目录不能是链接：{target}")
    if target.exists() and not target.is_dir():
        raise SkillCatalogError(f"目标 Skill 路径不是目录：{target}")
    return root, target


def _entry_at(entry: SkillEntry, root: Path) -> SkillEntry:
    resources = tuple(replace(resource, file_path=root / resource.relative_path) for resource in entry.resources)
    return replace(entry, root_path=root, resources=resources)


def _save_skill_markdown(target: Path, raw: bytes) -> SkillEntry:
    """Validate the new manifest before publishing the file or the new directory."""
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=_STAGING_PREFIX, dir=target.parent, ignore_cleanup_errors=True) as temp:
        stage = Path(temp)
        if target.exists():
            entry = _build_entry(target, target.name, markdown=raw)
            markdown = stage / "SKILL.md"
            markdown.write_bytes(raw)
            markdown.replace(target / "SKILL.md")
            return entry

        candidate = stage / target.name
        candidate.mkdir()
        (candidate / "SKILL.md").write_bytes(raw)
        entry = _entry_at(_build_entry(candidate, target.name), target)
        candidate.rename(target)
        return entry


def _replace_skill_directory(candidate: Path, target: Path) -> None:
    if not target.exists():
        candidate.rename(target)
        return

    # Windows cannot replace a populated directory in one rename. Keep the old
    # directory until the candidate is installed or the old directory is restored.
    backup_dir = Path(tempfile.mkdtemp(prefix=_STAGING_PREFIX, dir=target.parent))
    backup = backup_dir / target.name
    published = False
    try:
        target.rename(backup)
        try:
            candidate.rename(target)
        except BaseException:
            try:
                backup.rename(target)
            except OSError as exc:
                raise SkillCatalogError(f"无法恢复原 Skill，备份保留在：{backup}") from exc
            raise
        published = True
    finally:
        if published or not backup.exists():
            try:
                shutil.rmtree(backup_dir)
            except OSError:
                logger.warning("Could not clean up skill staging directory: %s", backup_dir, exc_info=True)


def create_local_skill(
    name: str,
    description: str,
    body: str,
    *,
    skills_dir: Path | None = None,
    extra_frontmatter: dict[str, Any] | None = None,
    overwrite: bool = False,
) -> SkillEntry:
    """Create (or overwrite) a local server-managed skill in ``skills/<name>/SKILL.md``."""
    valid_name = validate_skill_name(name)
    fm: dict[str, Any] = dict(extra_frontmatter or {})
    fm["name"] = valid_name
    fm["description"] = description.strip()
    raw = render_skill_markdown(fm, body)

    with _LOCAL_SKILLS_LOCK:
        _, target = _safe_local_skill_dir(valid_name, skills_dir)
        if target.exists() and not overwrite:
            raise SkillCatalogError(f"本地已存在同名 Skill：{valid_name}")
        return _save_skill_markdown(target, raw)


def update_local_skill(
    name: str,
    description: str,
    body: str,
    *,
    skills_dir: Path | None = None,
    extra_frontmatter: dict[str, Any] | None = None,
) -> SkillEntry:
    """Update ``SKILL.md`` of an existing local server-managed skill while keeping supporting files."""
    valid_name = validate_skill_name(name)
    with _LOCAL_SKILLS_LOCK:
        _, target = _safe_local_skill_dir(valid_name, skills_dir)
        markdown = target / "SKILL.md"
        if not markdown.is_file():
            raise SkillCatalogError(f"本地不存在该 Skill：{valid_name}")

        _assert_safe_file(markdown, target)
        merged_fm, _ = split_skill_markdown(markdown.read_bytes())
        if extra_frontmatter:
            merged_fm.update(extra_frontmatter)
        merged_fm["name"] = valid_name
        merged_fm["description"] = description.strip()
        return _save_skill_markdown(target, render_skill_markdown(merged_fm, body))


def import_local_skill(
    source_dir: Path | str,
    *,
    skills_dir: Path | None = None,
    overwrite: bool = False,
) -> SkillEntry:
    """Validate an existing local skill directory and copy it into the server's local ``skills/`` dir."""
    src = Path(source_dir)
    if src.is_symlink() or not src.is_dir():
        raise SkillCatalogError(f"选择的路径不是有效的文件夹：{src}")
    if not (src / "SKILL.md").is_file():
        raise SkillCatalogError(f"所选文件夹根目录缺少 SKILL.md：{src}")

    with _LOCAL_SKILLS_LOCK:
        validated = _build_entry(src, src.name)
        root, target = _safe_local_skill_dir(validated.name, skills_dir)
        if validated.root_path == target:
            return validated
        if target.exists() and not overwrite:
            raise SkillCatalogError(f"服务端本地已存在同名 Skill：{validated.name}")
        if root.is_relative_to(validated.root_path):
            raise SkillCatalogError("导入来源不能包含本地 Skills 目录")

        root.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(prefix=_STAGING_PREFIX, dir=root, ignore_cleanup_errors=True) as temp:
            candidate = Path(temp) / validated.name
            shutil.copytree(validated.root_path, candidate, symlinks=True)
            entry = _entry_at(_build_entry(candidate, validated.name), target)
            _replace_skill_directory(candidate, target)
            return entry


def delete_local_skill(name: str, *, skills_dir: Path | None = None) -> None:
    """Delete a local server-managed skill directory under ``skills/``."""
    valid_name = validate_skill_name(name)
    with _LOCAL_SKILLS_LOCK:
        _, target = _safe_local_skill_dir(valid_name, skills_dir)
        if not target.exists():
            raise SkillCatalogError(f"本地不存在该 Skill：{valid_name}")
        shutil.rmtree(target)
