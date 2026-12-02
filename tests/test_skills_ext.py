"""Unit and real Streamable HTTP E2E tests for SEP-2640 Skills over MCP.

Run from the repo root:
    .\\tools\\Scripts\\python.exe -m unittest tests.test_skills_ext -v
"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import json
import socket
import tempfile
import tkinter as tk
import unittest
from pathlib import Path
from unittest import mock

import httpx2
import uvicorn
import yaml

import app
import pool
import skills_ext
import skills_ui
import tools


def _sha256(data: bytes) -> str:
    return f"sha256:{hashlib.sha256(data).hexdigest()}"


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _parse_mcp_http_response(resp: httpx2.Response) -> dict:
    """Parse either plain application/json or text/event-stream SSE JSON-RPC reply."""
    ctype = resp.headers.get("content-type", "")
    if "text/event-stream" in ctype:
        for line in resp.text.splitlines():
            if line.startswith("data:"):
                payload = line[len("data:") :].strip()
                if payload:
                    return json.loads(payload)
        raise AssertionError(f"Empty SSE response: {resp.text!r}")
    return resp.json()


class SkillCatalogTests(unittest.TestCase):
    def test_date_metadata_is_listed_as_text_and_preserves_original_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            local_dir = Path(tmp).resolve()
            skill = local_dir / "dated-skill"
            skill.mkdir()
            raw = (
                b"---\nname: dated-skill\ndescription: Dates in metadata\nmetadata:\n"
                b"  released: 2026-12-02\n  build: [2026-12-02T01:00:00Z, 3, true]\n---\n"
            )
            (skill / "SKILL.md").write_bytes(raw)
            catalog = skills_ext.SkillCatalog(
                lambda: skills_ext.SkillsSettings(include_bundled=False), local_dir=local_dir,
            )
            entry, = catalog.list_skills()
            self.assertEqual(entry.frontmatter["metadata"], {
                "released": "2026-12-02", "build": ["2026-12-02T01:00:00Z", 3, True],
            })
            resource, data = catalog.read_file(entry.uri)
            self.assertEqual(data, raw)
            self.assertEqual(resource.digest, _sha256(raw))

    def test_discovers_bundled_remote_linux_mcp_skill(self):
        cat = skills_ext.SkillCatalog(lambda: skills_ext.SkillsSettings())
        skills = cat.list_skills()
        uris = [s.uri for s in skills]
        self.assertIn("skill://remote-linux-mcp/SKILL.md", uris)

        entry = cat.get_skill("skill://remote-linux-mcp/SKILL.md")
        self.assertEqual(entry.name, "remote-linux-mcp")
        self.assertEqual(entry.frontmatter["name"], "remote-linux-mcp")
        self.assertTrue(entry.frontmatter["description"])

        res, raw = cat.read_file(entry.uri)
        self.assertEqual(res.mime_type, "text/markdown")
        self.assertEqual(len(raw), entry.resources[0].size)
        self.assertEqual(_sha256(raw), entry.resources[0].digest)

    def test_nested_prefix_supporting_files_binary_and_crlf(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            skill_dir = root / "acme" / "billing" / "refunds"
            (skill_dir / "templates").mkdir(parents=True)
            (skill_dir / "assets").mkdir(parents=True)

            skill_md_bytes = (
                "---\r\n"
                "name: refunds\r\n"
                "description: Process refund requests\r\n"
                "license: Apache-2.0\r\n"
                "---\r\n\r\n"
                "# Refunds\r\n"
            ).encode("utf-8")
            (skill_dir / "SKILL.md").write_bytes(skill_md_bytes)

            tpl_bytes = b"# Template\nAmount:\n"
            (skill_dir / "templates" / "email.md").write_bytes(tpl_bytes)

            png_bytes = b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
            (skill_dir / "assets" / "logo.png").write_bytes(png_bytes)

            st = skills_ext.SkillsSettings(include_bundled=False, dirs=(root,))
            cat = skills_ext.SkillCatalog(lambda: st, local_dir=root / "__unused_local__")

            entries = cat.list_skills()
            self.assertEqual(len(entries), 1)
            entry = entries[0]
            self.assertEqual(entry.uri, "skill://acme/billing/refunds/SKILL.md")
            self.assertEqual(entry.frontmatter["license"], "Apache-2.0")

            by_uri = {r.uri: r for r in entry.resources}
            self.assertEqual(
                set(by_uri),
                {
                    "skill://acme/billing/refunds/SKILL.md",
                    "skill://acme/billing/refunds/templates/email.md",
                    "skill://acme/billing/refunds/assets/logo.png",
                },
            )
            self.assertEqual(by_uri[entry.uri].size, len(skill_md_bytes))
            self.assertEqual(by_uri[entry.uri].digest, _sha256(skill_md_bytes))

            # Verify CRLF is preserved verbatim when decoded as text
            text_val, mime = skills_ext._read_skill_content(cat, entry.uri)
            self.assertIsInstance(text_val, str)
            self.assertEqual(mime, "text/markdown")
            self.assertEqual(text_val.encode("utf-8"), skill_md_bytes)

            # Verify binary asset stays bytes
            bin_val, bin_mime = skills_ext._read_skill_content(cat, "skill://acme/billing/refunds/assets/logo.png")
            self.assertEqual(bin_val, png_bytes)
            self.assertEqual(bin_mime, "image/png")

            # Verify directory listing (non-recursive)
            root_children = cat.read_directory("skill://acme/billing/refunds")
            self.assertEqual(
                [(c.name, c.mime_type) for c in root_children],
                [
                    ("SKILL.md", "text/markdown"),
                    ("assets", "inode/directory"),
                    ("templates", "inode/directory"),
                ],
            )
            tpl_children = cat.read_directory("skill://acme/billing/refunds/templates")
            self.assertEqual([(c.name, c.mime_type) for c in tpl_children], [("email.md", "text/markdown")])

    def test_skips_invalid_skills_and_honors_enabled_flag(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            bad = root / "bad-name"
            bad.mkdir()
            (bad / "SKILL.md").write_text("---\nname: different\ndescription: oops\n---\n", encoding="utf-8")

            good = root / "good-skill"
            good.mkdir()
            (good / "SKILL.md").write_text("---\nname: good-skill\ndescription: valid\n---\n# Hi\n", encoding="utf-8")

            cat = skills_ext.SkillCatalog(
                lambda: skills_ext.SkillsSettings(include_bundled=False, dirs=(root,)),
                local_dir=root / "__unused_local__",
            )
            self.assertEqual([e.name for e in cat.list_skills()], ["good-skill"])

            disabled_cat = skills_ext.SkillCatalog(
                lambda: skills_ext.SkillsSettings(enabled=False, include_bundled=True, dirs=(root,)),
                local_dir=root / "__unused_local__",
            )
            self.assertEqual(disabled_cat.list_skills(), ())

    def test_validate_config_skills_section(self):
        errors, warnings = pool.validate_config(
            {
                "skills": {
                    "enabled": True,
                    "include_bundled": True,
                    "dirs": ["nonexistent-skills-dir-xyz"],
                    "ttl_ms": 60000,
                    "cache_scope": "public",
                    "page_size": 20,
                }
            }
        )
        self.assertEqual(errors, [])
        self.assertTrue(any("nonexistent-skills-dir-xyz" in w for w in warnings))

        bad_errors, _ = pool.validate_config(
            {
                "skills": {
                    "enabled": "yes",
                    "dirs": "not-a-list",
                    "ttl_ms": -1,
                    "cache_scope": "global",
                    "page_size": 0,
                }
            }
        )
        self.assertEqual(len(bad_errors), 5)


class SkillsHttpE2ETests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self._skills_root = Path(self._tmp.name)

        # Create two custom skills in temp dir to test pagination, directoryRead, and live reload.
        s1 = self._skills_root / "alpha-skill"
        (s1 / "refs").mkdir(parents=True)
        (s1 / "SKILL.md").write_bytes(
            b"---\nname: alpha-skill\ndescription: Alpha test skill\ncustom_tag: v1\n---\n\n# Alpha\n"
        )
        (s1 / "refs" / "guide.md").write_bytes(b"# Guide\nStep 1.\n")
        (s1 / "refs" / "pixel.png").write_bytes(b"\x89PNG\r\n\x1a\n1234")

        s2 = self._skills_root / "beta-skill"
        s2.mkdir()
        (s2 / "SKILL.md").write_bytes(b"---\nname: beta-skill\ndescription: Beta test skill\n---\n\n# Beta\n")

        self._saved_cfg = pool.cfg
        self._saved_local_dir = tools.skill_catalog._local_dir
        self._local_skills_dir = Path(self._tmp.name) / "__local_skills__"
        tools.skill_catalog._local_dir = self._local_skills_dir
        pool.cfg = {
            "skills": {
                "enabled": True,
                "include_bundled": True,
                "dirs": [str(self._skills_root)],
                "ttl_ms": 120000,
                "cache_scope": "private",
                "page_size": 2,
            }
        }

        self._port = _free_port()
        self._url = f"http://127.0.0.1:{self._port}/mcp"
        self._server = uvicorn.Server(
            uvicorn.Config(
                tools.mcp.streamable_http_app(host="127.0.0.1"),
                host="127.0.0.1",
                port=self._port,
                log_level="error",
                timeout_graceful_shutdown=1,
            )
        )
        self._serve_task = asyncio.create_task(self._server.serve())
        for _ in range(50):
            if self._server.started:
                break
            await asyncio.sleep(0.05)
        self.assertTrue(self._server.started, "uvicorn failed to start")

    async def asyncTearDown(self):
        self._server.should_exit = True
        await asyncio.wait_for(self._serve_task, timeout=5)
        tools.skill_catalog._local_dir = self._saved_local_dir
        pool.cfg = self._saved_cfg
        self._tmp.cleanup()

    async def test_sep2640_full_protocol_flow_2026_07_28(self):
        modern_meta = {
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientInfo": {"name": "test-client", "version": "1.0.0"},
            "io.modelcontextprotocol/clientCapabilities": {},
        }
        base_headers = {
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
            "MCP-Protocol-Version": "2026-07-28",
        }
        def _hdr(method: str, *, name: str | None = None) -> dict[str, str]:
            h = {**base_headers, "MCP-Method": method}
            if name is not None:
                h["MCP-Name"] = name
            return h

        async with httpx2.AsyncClient(trust_env=False) as client:
            # 1. server/discover advertises resources + io.modelcontextprotocol/skills
            r = await client.post(
                self._url,
                headers=_hdr("server/discover"),
                json={"jsonrpc": "2.0", "id": 1, "method": "server/discover", "params": {"_meta": modern_meta}},
            )
            self.assertEqual(r.status_code, 200, r.text)
            disc = _parse_mcp_http_response(r)["result"]
            self.assertIn("resources", disc["capabilities"])
            self.assertEqual(
                disc["capabilities"]["extensions"]["io.modelcontextprotocol/skills"],
                {"directoryRead": True},
            )

            # 2. skills/list with pagination (page_size=2 across 3 skills: alpha, beta, remote-linux-mcp)
            r = await client.post(
                self._url,
                headers=_hdr("skills/list"),
                json={"jsonrpc": "2.0", "id": 2, "method": "skills/list", "params": {"_meta": modern_meta}},
            )
            self.assertEqual(r.status_code, 200, r.text)
            page1 = _parse_mcp_http_response(r)["result"]
            self.assertEqual(page1["resultType"], "complete")
            self.assertEqual(page1["ttlMs"], 120000)
            self.assertEqual(page1["cacheScope"], "private")
            self.assertEqual(len(page1["skills"]), 2)
            self.assertIn("nextCursor", page1)

            r = await client.post(
                self._url,
                headers=_hdr("skills/list"),
                json={
                    "jsonrpc": "2.0",
                    "id": 3,
                    "method": "skills/list",
                    "params": {"_meta": modern_meta, "cursor": page1["nextCursor"]},
                },
            )
            page2 = _parse_mcp_http_response(r)["result"]
            self.assertEqual(len(page2["skills"]), 1)
            self.assertNotIn("nextCursor", page2)

            all_skills = {s["uri"]: s for s in page1["skills"] + page2["skills"]}
            self.assertEqual(
                set(all_skills),
                {
                    "skill://alpha-skill/SKILL.md",
                    "skill://beta-skill/SKILL.md",
                    "skill://remote-linux-mcp/SKILL.md",
                },
            )

            # 3. skills/get (valid + unknown -> -32602)
            r = await client.post(
                self._url,
                headers=_hdr("skills/get"),
                json={
                    "jsonrpc": "2.0",
                    "id": 4,
                    "method": "skills/get",
                    "params": {"_meta": modern_meta, "uri": "skill://alpha-skill/SKILL.md"},
                },
            )
            got = _parse_mcp_http_response(r)["result"]
            self.assertEqual(got["resultType"], "complete")
            self.assertEqual(got["skill"]["frontmatter"]["custom_tag"], "v1")

            r = await client.post(
                self._url,
                headers=_hdr("skills/get"),
                json={
                    "jsonrpc": "2.0",
                    "id": 5,
                    "method": "skills/get",
                    "params": {"_meta": modern_meta, "uri": "skill://does-not-exist/SKILL.md"},
                },
            )
            err = _parse_mcp_http_response(r)["error"]
            self.assertEqual(err["code"], -32602)

            # 4. resources/read + exact digest, size, and frontmatter verification
            alpha_manifest = {res["uri"]: res for res in got["skill"]["resources"]}
            for uri, item in alpha_manifest.items():
                r = await client.post(
                    self._url,
                    headers=_hdr("resources/read", name=uri),
                    json={
                        "jsonrpc": "2.0",
                        "id": 6,
                        "method": "resources/read",
                        "params": {"_meta": modern_meta, "uri": uri},
                    },
                )
                self.assertEqual(r.status_code, 200, r.text)
                content = _parse_mcp_http_response(r)["result"]["contents"][0]
                if "text" in content:
                    raw = content["text"].encode("utf-8")
                else:
                    raw = base64.b64decode(content["blob"])
                self.assertEqual(len(raw), item["size"], uri)
                self.assertEqual(_sha256(raw), item["digest"], uri)
                if uri.endswith("/SKILL.md"):
                    self.assertEqual(content["mimeType"], "text/markdown")
                    lines = content["text"].splitlines()
                    parsed_fm = yaml.safe_load("\n".join(lines[1 : lines.index("---", 1)]))
                    self.assertEqual(parsed_fm, got["skill"]["frontmatter"])

            # 5. resources/directory/read (root, subdir, and error on file URI)
            r = await client.post(
                self._url,
                headers=_hdr("resources/directory/read"),
                json={
                    "jsonrpc": "2.0",
                    "id": 7,
                    "method": "resources/directory/read",
                    "params": {"_meta": modern_meta, "uri": "skill://alpha-skill"},
                },
            )
            dir_res = _parse_mcp_http_response(r)["result"]
            self.assertEqual(dir_res["resultType"], "complete")
            self.assertEqual(
                [(x["name"], x["mimeType"]) for x in dir_res["resources"]],
                [("SKILL.md", "text/markdown"), ("refs", "inode/directory")],
            )

            r = await client.post(
                self._url,
                headers=_hdr("resources/directory/read"),
                json={
                    "jsonrpc": "2.0",
                    "id": 8,
                    "method": "resources/directory/read",
                    "params": {"_meta": modern_meta, "uri": "skill://alpha-skill/SKILL.md"},
                },
            )
            self.assertEqual(_parse_mcp_http_response(r)["error"]["code"], -32602)

            # 6. Live update on disk immediately refreshes digest via skills/get
            updated_bytes = b"---\nname: beta-skill\ndescription: Beta updated\n---\n\n# Beta v2\n"
            (self._skills_root / "beta-skill" / "SKILL.md").write_bytes(updated_bytes)
            r = await client.post(
                self._url,
                headers=_hdr("skills/get"),
                json={
                    "jsonrpc": "2.0",
                    "id": 9,
                    "method": "skills/get",
                    "params": {"_meta": modern_meta, "uri": "skill://beta-skill/SKILL.md"},
                },
            )
            refreshed = _parse_mcp_http_response(r)["result"]["skill"]
            self.assertEqual(refreshed["frontmatter"]["description"], "Beta updated")
            self.assertEqual(refreshed["resources"][0]["digest"], _sha256(updated_bytes))

            # 7. Adding a brand-new local skill while server is running is immediately fetchable
            created = skills_ext.create_local_skill(
                "ui-added-skill",
                "由 UI 新建并立即供 Agent 拉取",
                "# 操作步骤\n\n1. 先检查节点状态。\n",
                skills_dir=self._local_skills_dir,
            )
            r = await client.post(
                self._url,
                headers=_hdr("skills/get"),
                json={
                    "jsonrpc": "2.0",
                    "id": 10,
                    "method": "skills/get",
                    "params": {"_meta": modern_meta, "uri": created.uri},
                },
            )
            self.assertEqual(r.status_code, 200, r.text)
            live_entry = _parse_mcp_http_response(r)["result"]["skill"]
            self.assertEqual(live_entry["frontmatter"]["name"], "ui-added-skill")

            r = await client.post(
                self._url,
                headers=_hdr("resources/read", name=created.uri),
                json={
                    "jsonrpc": "2.0",
                    "id": 11,
                    "method": "resources/read",
                    "params": {"_meta": modern_meta, "uri": created.uri},
                },
            )
            self.assertEqual(r.status_code, 200, r.text)
            live_content = _parse_mcp_http_response(r)["result"]["contents"][0]["text"]
            self.assertIn("先检查节点状态", live_content)
            self.assertEqual(_sha256(live_content.encode("utf-8")), live_entry["resources"][0]["digest"])

    async def test_legacy_2025_11_25_and_app_healthcheck(self):
        # Verify app.py's real ClientSession health check works against MCPServer 2.3.0
        ok, detail = await app._check_mcp_endpoint(self._url)
        self.assertTrue(ok, detail)
        self.assertIn("9 个工具", detail)
        self.assertIn("Skills 扩展", detail)

        # Verify legacy 2025-11-25 initialize + skills/list (strips ttlMs/cacheScope/resultType)
        headers = {
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        }
        async with httpx2.AsyncClient(trust_env=False) as client:
            r = await client.post(
                self._url,
                headers=headers,
                json={
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "initialize",
                    "params": {
                        "protocolVersion": "2025-11-25",
                        "capabilities": {},
                        "clientInfo": {"name": "legacy-client", "version": "1.0.0"},
                    },
                },
            )
            self.assertEqual(r.status_code, 200, r.text)
            sid = r.headers.get("mcp-session-id")
            self.assertTrue(sid)
            init_res = _parse_mcp_http_response(r)["result"]
            self.assertEqual(init_res["protocolVersion"], "2025-11-25")

            sess_headers = {**headers, "MCP-Session-Id": sid, "MCP-Protocol-Version": "2025-11-25"}
            await client.post(
                self._url,
                headers=sess_headers,
                json={"jsonrpc": "2.0", "method": "notifications/initialized"},
            )
            r = await client.post(
                self._url,
                headers=sess_headers,
                json={"jsonrpc": "2.0", "id": 2, "method": "skills/list", "params": {}},
            )
            self.assertEqual(r.status_code, 200, r.text)
            res = _parse_mcp_http_response(r)["result"]
            self.assertNotIn("ttlMs", res)
            self.assertNotIn("cacheScope", res)
            self.assertNotIn("resultType", res)
            self.assertEqual(len(res["skills"]), 2)


class LocalSkillCrudTests(unittest.TestCase):
    def test_oversized_save_leaves_existing_skill_and_create_can_be_retried(self):
        with tempfile.TemporaryDirectory() as tmp:
            local_dir = Path(tmp).resolve()
            entry = skills_ext.create_local_skill("sample", "Sample", "Old body", skills_dir=local_dir)
            original = entry.root_path / "SKILL.md"
            old_bytes = original.read_bytes()
            limit = len(old_bytes) + 100
            with mock.patch.object(skills_ext, "MAX_TOTAL_SIZE", limit):
                with self.assertRaisesRegex(skills_ext.SkillCatalogError, "exceeds"):
                    skills_ext.update_local_skill("sample", "Sample", "A" * limit, skills_dir=local_dir)
                with self.assertRaisesRegex(skills_ext.SkillCatalogError, "exceeds"):
                    skills_ext.create_local_skill("new-sample", "New", "A" * limit, skills_dir=local_dir)
            self.assertEqual(original.read_bytes(), old_bytes)
            self.assertFalse((local_dir / "new-sample").exists())
            created = skills_ext.create_local_skill("new-sample", "New", "Body", skills_dir=local_dir)
            self.assertTrue(created.resources[0].file_path.is_file())

    def test_overwrite_import_keeps_old_files_on_copy_or_publish_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            local = root / "local"
            source = root / "external" / "sample"
            old_entry = skills_ext.create_local_skill("sample", "Old", "Old body", skills_dir=local)
            old_path = old_entry.root_path
            (old_path / "old.txt").write_bytes(b"keep this")
            old_bytes = (old_path / "SKILL.md").read_bytes()
            source.mkdir(parents=True)
            (source / "SKILL.md").write_bytes(skills_ext.render_skill_markdown(
                {"name": "sample", "description": "New"}, "New body",
            ))
            (source / "new.txt").write_bytes(b"replacement")

            rename = Path.rename

            def fail_publish_once(path, target):
                if Path(target) == old_path and (path / "new.txt").exists():
                    raise OSError("injected publish failure")
                return rename(path, target)

            for failure in (
                mock.patch.object(skills_ext.shutil, "copytree", side_effect=OSError("injected copy failure")),
                mock.patch.object(Path, "rename", autospec=True, side_effect=fail_publish_once),
            ):
                with failure, self.assertRaisesRegex(OSError, "injected"):
                    skills_ext.import_local_skill(source, skills_dir=local, overwrite=True)
                self.assertEqual((old_path / "SKILL.md").read_bytes(), old_bytes)
                self.assertEqual((old_path / "old.txt").read_bytes(), b"keep this")
                self.assertEqual(list(local.iterdir()), [old_path])

            entry = skills_ext.import_local_skill(source, skills_dir=local, overwrite=True)
            self.assertEqual(entry.description, "New")
            self.assertTrue(all(resource.file_path.is_file() for resource in entry.resources))
            self.assertFalse((old_path / "old.txt").exists())

    def test_create_update_import_delete_local_skill(self):
        with tempfile.TemporaryDirectory() as tmp:
            local_dir = Path(tmp) / "skills"
            cat = skills_ext.SkillCatalog(
                lambda: skills_ext.SkillsSettings(include_bundled=False),
                local_dir=local_dir,
            )

            # Create with Chinese description & body
            created = skills_ext.create_local_skill(
                "gpu-check",
                "检查远端 GPU / DCU 节点状态",
                "# 步骤\n\n运行 `nvidia-smi`。",
                skills_dir=local_dir,
                extra_frontmatter={"license": "MIT"},
            )
            self.assertEqual(created.uri, "skill://gpu-check/SKILL.md")
            self.assertEqual(cat.skill_origin(created), "local")

            # Add supporting file and ensure update preserves both extra frontmatter and supporting file
            (local_dir / "gpu-check" / "scripts").mkdir()
            (local_dir / "gpu-check" / "scripts" / "check.sh").write_bytes(b"#!/bin/sh\necho ok\n")
            updated = skills_ext.update_local_skill(
                "gpu-check",
                "检查远端 GPU 节点健康状态（v2）",
                "# 步骤 v2\n\n执行脚本。",
                skills_dir=local_dir,
            )
            self.assertEqual(updated.frontmatter["license"], "MIT")
            self.assertEqual(updated.frontmatter["description"], "检查远端 GPU 节点健康状态（v2）")
            self.assertEqual(len(updated.resources), 2)

            # Duplicate create without overwrite fails
            with self.assertRaises(skills_ext.SkillCatalogError):
                skills_ext.create_local_skill("gpu-check", "dup", "body", skills_dir=local_dir)

            # Invalid name fails
            with self.assertRaises(skills_ext.SkillCatalogError):
                skills_ext.create_local_skill("Bad_Name!", "desc", "body", skills_dir=local_dir)

            # Import from an external folder
            src_dir = Path(tmp) / "imported-skill"
            (src_dir / "references").mkdir(parents=True)
            (src_dir / "SKILL.md").write_text(
                "---\nname: imported-skill\ndescription: Imported from disk\n---\n\n# Imported\n",
                encoding="utf-8",
            )
            (src_dir / "references" / "ref.md").write_text("ref text\n", encoding="utf-8")
            imported = skills_ext.import_local_skill(src_dir, skills_dir=local_dir)
            self.assertEqual(imported.uri, "skill://imported-skill/SKILL.md")
            self.assertEqual(len(imported.resources), 2)

            # Delete local skill
            skills_ext.delete_local_skill("gpu-check", skills_dir=local_dir)
            self.assertEqual([e.name for e in cat.list_skills()], ["imported-skill"])


class SkillsManagerUiTests(unittest.TestCase):
    def test_ui_create_edit_and_delete_skill(self):
        with tempfile.TemporaryDirectory() as tmp:
            local_dir = Path(tmp) / "skills"
            cat = skills_ext.SkillCatalog(
                lambda: skills_ext.SkillsSettings(include_bundled=True),
                local_dir=local_dir,
            )
            changes: list[int] = []
            root = tk.Tk()
            root.withdraw()
            try:
                mgr = skills_ui.SkillsManager(root, cat, on_changed=lambda xs: changes.append(len(xs)))
                mgr.withdraw()
                initial_count = len(cat.list_skills())
                self.assertGreaterEqual(initial_count, 1)  # bundled remote-linux-mcp

                # Create a new skill in UI
                mgr.start_new()
                mgr.name_var.set("my-ui-skill")
                mgr.desc_var.set("测试 UI 新增 Skill")
                mgr.body_text.delete("1.0", "end")
                mgr.body_text.insert("1.0", "# UI Skill\n\n测试正文。")
                with mock.patch.object(skills_ui.messagebox, "showinfo"):
                    self.assertTrue(mgr.save())

                self.assertEqual(len(cat.list_skills()), initial_count + 1)
                self.assertEqual(mgr.selected_uri, "skill://my-ui-skill/SKILL.md")
                self.assertEqual(changes[-1], initial_count + 1)

                # Edit the local skill in UI
                mgr.desc_var.set("测试 UI 更新后的描述")
                with mock.patch.object(skills_ui.messagebox, "showinfo"):
                    self.assertTrue(mgr.save())
                self.assertEqual(
                    cat.get_skill("skill://my-ui-skill/SKILL.md").description,
                    "测试 UI 更新后的描述",
                )

                # Delete the local skill in UI
                with mock.patch.object(skills_ui.messagebox, "askyesno", return_value=True):
                    mgr.delete_selected()
                self.assertEqual(len(cat.list_skills()), initial_count)
                self.assertEqual(changes[-1], initial_count)
                mgr.destroy()
            finally:
                root.destroy()


if __name__ == "__main__":
    unittest.main()
