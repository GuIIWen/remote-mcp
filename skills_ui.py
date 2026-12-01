"""图形化 Skills 管理窗口：在本地 MCP 服务端查看、新建、导入、编辑与删除 Agent Skills。

本地新增或导入的 Skill 会保存在服务端本地 ``skills/<name>/`` 目录中，保存后
立即通过 MCP Skills 扩展（SEP-2640 / ``io.modelcontextprotocol/skills``）对外生效，
无需重启服务，Agent 可直接通过 ``skills/list``、``skills/get`` 与 ``resources/read`` 获取。
"""

from __future__ import annotations

import os
import tkinter as tk
from collections.abc import Callable
from pathlib import Path
from tkinter import filedialog, messagebox, scrolledtext, ttk

import skills_ext

ORIGIN_LABELS = {
    "local": "本地新增",
    "bundled": "内置只读",
    "external": "外部目录",
}

ORIGIN_BADGES = {
    "local": "[本地]",
    "bundled": "[内置]",
    "external": "[外部]",
}

DEFAULT_SKILL_BODY = """# 使用场景

在这里写清楚什么时候使用这个 Skill，以及 Agent 需要遵循的步骤。

## 执行步骤

1. 先核对目标节点与工作目录。
2. 按步骤执行命令并检查输出。
3. 汇总结果并给出验证依据。
"""


def _open_folder(path: Path, parent: tk.Misc) -> None:
    try:
        path.mkdir(parents=True, exist_ok=True)
        os.startfile(path)  # type: ignore[attr-defined]  # Windows only
    except Exception as exc:  # noqa: BLE001
        messagebox.showerror("无法打开目录", f"{path}\n{exc}", parent=parent)


class SkillsManager(tk.Toplevel):
    """Desktop window for managing skills served by the local Remote MCP server."""

    def __init__(
        self,
        master: tk.Misc,
        catalog: skills_ext.SkillCatalog,
        *,
        on_changed: Callable[[tuple[skills_ext.SkillEntry, ...]], None] | None = None,
    ) -> None:
        super().__init__(master)
        self.title("Skills 管理（MCP 服务端）")
        self.geometry("920x620")
        self.transient(master)

        self.catalog = catalog
        self.on_changed = on_changed
        self.entries: list[skills_ext.SkillEntry] = []
        self.mode: str = "empty"  # "new" | "view" | "empty"
        self.selected_uri: str | None = None
        self.selected_origin: str | None = None
        self.dirty: bool = False
        self._loading: bool = False

        # ── 左侧列表 + 操作按钮 ──
        left = tk.Frame(self, padx=8, pady=8)
        left.pack(side="left", fill="y")
        tk.Label(left, text="已发布的 Skills", font=("", 10, "bold"), anchor="w").pack(fill="x")
        self.listbox = tk.Listbox(left, width=28, exportselection=False, activestyle="none")
        self.listbox.pack(fill="y", expand=True, pady=(4, 0))
        self.listbox.bind("<<ListboxSelect>>", self.on_select)

        tk.Button(left, text="＋ 新建 Skill", command=self.start_new).pack(fill="x", pady=(8, 0))
        tk.Button(left, text="导入 Skill 文件夹…", command=self.import_folder).pack(fill="x", pady=(4, 0))
        self.delete_btn = tk.Button(left, text="－ 删除 Skill", command=self.delete_selected)
        self.delete_btn.pack(fill="x", pady=(4, 0))
        tk.Button(left, text="打开本地 Skills 目录", command=self.open_local_root).pack(fill="x", pady=(10, 0))

        # ── 右侧详情 / 编辑区 ──
        right = tk.Frame(self, padx=8, pady=8)
        right.pack(side="left", fill="both", expand=True)

        header = tk.Frame(right)
        header.pack(fill="x")
        self.title_lbl = tk.Label(header, text="", font=("", 11, "bold"), anchor="w")
        self.title_lbl.pack(side="left", fill="x", expand=True)
        self.copy_uri_btn = ttk.Button(header, text="复制 URI", command=self.copy_uri, state="disabled")
        self.copy_uri_btn.pack(side="right", padx=(6, 0))
        self.open_dir_btn = ttk.Button(header, text="打开所在目录", command=self.open_skill_dir, state="disabled")
        self.open_dir_btn.pack(side="right")

        self.meta_var = tk.StringVar()
        tk.Label(right, textvariable=self.meta_var, fg="gray", anchor="w", justify="left").pack(
            fill="x", pady=(2, 8)
        )

        # 名称
        name_row = tk.Frame(right)
        name_row.pack(fill="x", pady=2)
        tk.Label(name_row, text="名称 (name)", width=14, anchor="e").pack(side="left")
        self.name_var = tk.StringVar()
        self.name_var.trace_add("write", self._mark_dirty)
        self.name_entry = tk.Entry(name_row, textvariable=self.name_var, width=32)
        self.name_entry.pack(side="left", padx=6)
        tk.Label(name_row, text="小写字母、数字和连字符，如 deploy-gpu", fg="gray", anchor="w").pack(
            side="left", padx=4
        )

        # 描述
        desc_row = tk.Frame(right)
        desc_row.pack(fill="x", pady=2)
        tk.Label(desc_row, text="描述", width=14, anchor="e").pack(side="left")
        self.desc_var = tk.StringVar()
        self.desc_var.trace_add("write", self._mark_dirty)
        self.desc_entry = tk.Entry(desc_row, textvariable=self.desc_var)
        self.desc_entry.pack(side="left", fill="x", expand=True, padx=6)

        tk.Label(
            right,
            text="提示：Agent 会根据「描述」决定何时自动拉取该 Skill（支持中英文，≤ 1024 字符）。",
            fg="gray",
            anchor="w",
        ).pack(fill="x", padx=(108, 0), pady=(0, 6))

        # 正文
        tk.Label(right, text="Skill 指令正文（SKILL.md Markdown 内容）", anchor="w").pack(fill="x")
        self.body_text = scrolledtext.ScrolledText(right, wrap="word", font=("Consolas", 10), height=16)
        self.body_text.pack(fill="both", expand=True, pady=(2, 6))
        self.body_text.bind("<<Modified>>", self._on_body_modified)

        # 附属文件
        self.files_var = tk.StringVar()
        tk.Label(
            right,
            textvariable=self.files_var,
            fg="gray",
            anchor="w",
            justify="left",
            wraplength=600,
        ).pack(fill="x", pady=(0, 6))

        # 底部按钮栏
        bottom = tk.Frame(right)
        bottom.pack(fill="x")
        tk.Label(
            bottom,
            fg="#1a7f37",
            anchor="w",
            text="保存后立即生效，运行中的 MCP 服务端无需重启，Agent 可直接获取。",
        ).pack(side="left")
        tk.Button(bottom, text="关闭", width=8, command=self.close).pack(side="right")
        self.save_btn = tk.Button(bottom, text="保存", width=8, command=self.save)
        self.save_btn.pack(side="right", padx=6)
        tk.Button(bottom, text="刷新", width=6, command=self.refresh_and_keep_selection).pack(side="right")

        self.protocol("WM_DELETE_WINDOW", self.close)
        self.refresh_list()
        if self.entries:
            self.select_index(0)
        else:
            self.start_new(force=True)

    # ── 状态标记 ─────────────────────────────────────────
    def _mark_dirty(self, *_args) -> None:
        if not self._loading:
            self.dirty = True

    def _on_body_modified(self, _event=None) -> None:
        if self.body_text.edit_modified():
            if not self._loading:
                self.dirty = True
            self.body_text.edit_modified(False)

    def _confirm_discard(self) -> bool:
        if not self.dirty:
            return True
        return bool(
            messagebox.askyesno("未保存的修改", "当前 Skill 有未保存的修改，确定放弃？", parent=self)
        )

    def _set_form_editable(self, *, name_editable: bool, content_editable: bool) -> None:
        self.name_entry.configure(state="normal" if name_editable else "readonly")
        self.desc_entry.configure(state="normal" if content_editable else "readonly")
        self.body_text.configure(state="normal" if content_editable else "disabled")
        self.save_btn.configure(state="normal" if content_editable else "disabled")

    def _set_body_text(self, text: str) -> None:
        prev_state = str(self.body_text.cget("state"))
        self.body_text.configure(state="normal")
        self.body_text.delete("1.0", "end")
        self.body_text.insert("1.0", text)
        self.body_text.edit_modified(False)
        self.body_text.configure(state=prev_state)

    # ── 列表与选择 ───────────────────────────────────────
    def refresh_list(self, *, select_uri: str | None = None) -> None:
        self.entries = list(self.catalog.list_skills())
        self.listbox.delete(0, "end")
        for entry in self.entries:
            origin = self.catalog.skill_origin(entry)
            badge = ORIGIN_BADGES.get(origin, "[外部]")
            self.listbox.insert("end", f"{badge} {entry.name}")
        if select_uri is not None:
            for idx, entry in enumerate(self.entries):
                if entry.uri == select_uri:
                    self.select_index(idx)
                    return

    def refresh_and_keep_selection(self) -> None:
        if not self._confirm_discard():
            return
        target = self.selected_uri
        self.refresh_list(select_uri=target)
        if target is None or not any(e.uri == target for e in self.entries):
            if self.entries:
                self.select_index(0)
            else:
                self.start_new(force=True)

    def select_index(self, idx: int) -> None:
        if not (0 <= idx < len(self.entries)):
            return
        self.listbox.selection_clear(0, "end")
        self.listbox.selection_set(idx)
        self.listbox.see(idx)
        self.show_entry(self.entries[idx])

    def on_select(self, _event=None) -> None:
        sel = self.listbox.curselection()
        if not sel:
            return
        entry = self.entries[sel[0]]
        if self.mode == "view" and entry.uri == self.selected_uri:
            return
        if not self._confirm_discard():
            # Restore highlight on previous selection
            self.listbox.selection_clear(0, "end")
            if self.selected_uri:
                for i, e in enumerate(self.entries):
                    if e.uri == self.selected_uri:
                        self.listbox.selection_set(i)
                        break
            return
        self.show_entry(entry)

    def show_entry(self, entry: skills_ext.SkillEntry) -> None:
        origin = self.catalog.skill_origin(entry)
        self.mode = "view"
        self.selected_uri = entry.uri
        self.selected_origin = origin
        self._loading = True
        try:
            self.title_lbl.configure(text=f"Skill：{entry.name}")
            origin_txt = ORIGIN_LABELS.get(origin, origin)
            self.meta_var.set(
                f"来源：{origin_txt}   |   URI：{entry.uri}   |   共 {len(entry.resources)} 个文件"
            )
            self.name_var.set(entry.name)
            self.desc_var.set(entry.description)

            try:
                _, raw = self.catalog.read_file(entry.uri)
                _, body = skills_ext.split_skill_markdown(raw)
            except Exception as exc:  # noqa: BLE001
                body = f"（读取 SKILL.md 失败：{exc}）"

            editable = origin == "local"
            self._set_form_editable(name_editable=False, content_editable=editable)
            self._set_body_text(body)

            supporting = [r.relative_path for r in entry.resources if r.relative_path != "SKILL.md"]
            if supporting:
                preview = ", ".join(supporting[:8])
                if len(supporting) > 8:
                    preview += f" …（共 {len(supporting)} 个）"
                self.files_var.set(f"附属文件：{preview}")
            else:
                hint = "无（点击「打开所在目录」可放入 references/、scripts/ 等文件，Agent 会自动同步）"
                self.files_var.set(f"附属文件：{hint}")

            self.copy_uri_btn.configure(state="normal")
            self.open_dir_btn.configure(state="normal")
            self.delete_btn.configure(state="normal" if editable else "disabled")
            self.dirty = False
        finally:
            self._loading = False

    # ── 新建 / 导入 / 保存 / 删除 ────────────────────────
    def start_new(self, *, force: bool = False) -> None:
        if not force and not self._confirm_discard():
            return
        self.mode = "new"
        self.selected_uri = None
        self.selected_origin = "local"
        self.listbox.selection_clear(0, "end")
        self._loading = True
        try:
            self.title_lbl.configure(text="新建本地 Skill")
            self.meta_var.set(f"将保存到：{self.catalog.local_dir}（保存后立即通过 MCP 对外提供）")
            self.name_var.set("")
            self.desc_var.set("")
            self._set_form_editable(name_editable=True, content_editable=True)
            self._set_body_text(DEFAULT_SKILL_BODY)
            self.files_var.set("附属文件：保存后可点击「打开所在目录」添加 references/、scripts/ 等附属文件")
            self.copy_uri_btn.configure(state="disabled")
            self.open_dir_btn.configure(state="disabled")
            self.delete_btn.configure(state="disabled")
            self.dirty = False
        finally:
            self._loading = False
        self.name_entry.focus_set()

    def save(self) -> bool:
        name = self.name_var.get().strip()
        desc = self.desc_var.get().strip()
        body = self.body_text.get("1.0", "end-1c")

        try:
            if self.mode == "new":
                entry = skills_ext.create_local_skill(
                    name, desc, body, skills_dir=self.catalog.local_dir
                )
            elif self.mode == "view" and self.selected_origin == "local":
                entry = skills_ext.update_local_skill(
                    name, desc, body, skills_dir=self.catalog.local_dir
                )
            else:
                messagebox.showinfo("只读 Skill", "内置或外部目录的 Skill 不可在此直接修改。", parent=self)
                return False
        except skills_ext.SkillCatalogError as exc:
            messagebox.showerror("无法保存 Skill", str(exc), parent=self)
            return False
        except OSError as exc:
            messagebox.showerror("保存失败", str(exc), parent=self)
            return False

        self.dirty = False
        self.refresh_list(select_uri=entry.uri)
        self._notify_changed(f"已保存 Skill：{entry.name}（{entry.uri}）")
        messagebox.showinfo(
            "已保存",
            f"Skill「{entry.name}」已保存并立即对外生效。\nURI：{entry.uri}\n\n"
            "Agent 可直接通过 MCP 获取该 Skill（无需重启服务）。",
            parent=self,
        )
        return True

    def import_folder(self) -> None:
        if not self._confirm_discard():
            return
        folder = filedialog.askdirectory(title="选择包含 SKILL.md 的 Skill 文件夹", parent=self)
        if not folder:
            return
        try:
            entry = skills_ext.import_local_skill(folder, skills_dir=self.catalog.local_dir, overwrite=False)
        except skills_ext.SkillCatalogError as exc:
            if "已存在同名 Skill" in str(exc):
                if not messagebox.askyesno(
                    "覆盖同名 Skill",
                    f"{exc}\n\n是否覆盖服务端本地的同名 Skill？",
                    parent=self,
                ):
                    return
                try:
                    entry = skills_ext.import_local_skill(
                        folder, skills_dir=self.catalog.local_dir, overwrite=True
                    )
                except (skills_ext.SkillCatalogError, OSError) as exc2:
                    messagebox.showerror("导入失败", str(exc2), parent=self)
                    return
            else:
                messagebox.showerror("导入失败", str(exc), parent=self)
                return
        except OSError as exc:
            messagebox.showerror("导入失败", str(exc), parent=self)
            return

        self.dirty = False
        self.refresh_list(select_uri=entry.uri)
        self._notify_changed(f"已导入 Skill：{entry.name}（{entry.uri}，共 {len(entry.resources)} 个文件）")
        messagebox.showinfo(
            "导入成功",
            f"已导入 Skill「{entry.name}」（共 {len(entry.resources)} 个文件）。\n"
            f"URI：{entry.uri}\n\n运行中的 MCP 服务端无需重启，Agent 可直接获取。",
            parent=self,
        )

    def delete_selected(self) -> None:
        if self.mode != "view" or not self.selected_uri:
            messagebox.showinfo("删除 Skill", "请先在左侧选中一个本地 Skill。", parent=self)
            return
        if self.selected_origin != "local":
            messagebox.showinfo(
                "不可删除",
                "内置或外部目录的 Skill 不可在此删除；仅支持删除在本地服务端新增或导入的 Skill。",
                parent=self,
            )
            return
        name = self.name_var.get().strip()
        if not messagebox.askyesno(
            "删除 Skill",
            f"确定永久删除本地 Skill「{name}」及其目录内的全部文件？",
            parent=self,
        ):
            return
        try:
            skills_ext.delete_local_skill(name, skills_dir=self.catalog.local_dir)
        except (skills_ext.SkillCatalogError, OSError) as exc:
            messagebox.showerror("删除失败", str(exc), parent=self)
            return

        self.dirty = False
        self.selected_uri = None
        self.refresh_list()
        if self.entries:
            self.select_index(0)
        else:
            self.start_new(force=True)
        self._notify_changed(f"已删除本地 Skill：{name}")

    # ── 快捷辅助 ─────────────────────────────────────────
    def copy_uri(self) -> None:
        if not self.selected_uri:
            return
        self.clipboard_clear()
        self.clipboard_append(self.selected_uri)

    def open_skill_dir(self) -> None:
        if not self.selected_uri:
            return
        entry = next((e for e in self.entries if e.uri == self.selected_uri), None)
        if entry is not None:
            _open_folder(entry.root_path, self)

    def open_local_root(self) -> None:
        _open_folder(self.catalog.local_dir, self)

    def _notify_changed(self, log_line: str) -> None:
        print(log_line, flush=True)
        if self.on_changed:
            self.on_changed(tuple(self.entries))

    def close(self) -> None:
        if not self._confirm_discard():
            return
        self.destroy()
