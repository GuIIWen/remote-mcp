//go:build windows

package desktop

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type skillMode int

const (
	skillManage skillMode = iota
	skillNew
	skillImport
)

type skillEditor struct {
	app            *application
	dialog         *walk.Dialog
	table          *walk.TableView
	name           *walk.LineEdit
	text           *walk.TextEdit
	info           *walk.Label
	save           *walk.PushButton
	remove         *walk.PushButton
	open           *walk.PushButton
	model          rows
	entries        []Skill
	current        Skill
	loading, dirty bool
}

func (a *application) openSkills(mode skillMode) {
	editor := &skillEditor{app: a, loading: true}
	if err := editor.build(); err != nil {
		a.report("打开 Skills 管理", err)
		return
	}
	editor.loading = false
	editor.dialog.Closing().Attach(func(cancel *bool, _ walk.CloseReason) { *cancel = !editor.discard() })
	editor.reload("")
	switch mode {
	case skillNew:
		editor.newSkill()
	case skillImport:
		editor.importSkill()
	}
	editor.dialog.Run()
}

func (e *skillEditor) build() error {
	return (Dialog{AssignTo: &e.dialog, Title: "Skills 管理", Size: Size{Width: 930, Height: 620},
		MinSize: Size{Width: 720, Height: 420}, Layout: VBox{}, Children: []Widget{
			HSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, MinSize: Size{Width: 235}, Children: []Widget{
					TableView{AssignTo: &e.table, Model: &e.model, Columns: []TableViewColumn{{Title: "名称", Width: 165}, {Title: "来源", Width: 65}}, OnCurrentIndexChanged: e.selectRow},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						PushButton{Text: "新建", OnClicked: e.newSkill},
						PushButton{Text: "导入…", OnClicked: e.importSkill},
						PushButton{AssignTo: &e.remove, Text: "删除", OnClicked: e.deleteSkill},
					}},
				}},
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "名称"}, LineEdit{AssignTo: &e.name, OnTextChanged: e.markDirty},
					}},
					Label{AssignTo: &e.info},
					TextEdit{AssignTo: &e.text, VScroll: true, HScroll: true, OnTextChanged: e.markDirty},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						PushButton{AssignTo: &e.open, Text: "打开文件夹", OnClicked: e.openSelection},
						PushButton{Text: "复制 URI", OnClicked: func() { e.app.copy(e.current.ID) }},
						HSpacer{},
						PushButton{AssignTo: &e.save, Text: "保存", OnClicked: e.saveSkill},
						PushButton{Text: "关闭", OnClicked: func() { e.dialog.Cancel() }},
					}},
				}},
			}},
		}}).Create(e.app.window)
}

func (e *skillEditor) markDirty() {
	if !e.loading {
		e.dirty = true
	}
}

func (e *skillEditor) discard() bool {
	return !e.dirty || walk.MsgBox(e.dialog, "未保存的 Skill", "丢弃尚未保存的编辑？",
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) == walk.DlgCmdYes
}

func (e *skillEditor) reload(want string) {
	entries, err := e.app.backend.ListSkills()
	if err != nil {
		e.app.report("列出 Skills", err)
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	e.entries = entries
	list := make([][]string, 0, len(entries))
	pick := -1
	for i, item := range entries {
		list = append(list, []string{item.Name, item.Origin})
		if item.ID == want || item.Name == want {
			pick = i
		}
	}
	e.model.set(list)
	if pick < 0 && len(entries) > 0 {
		pick = 0
	}
	_ = e.table.SetCurrentIndex(pick)
	e.showRow(pick)
}

func (e *skillEditor) selectRow() {
	if e.loading {
		return
	}
	index := e.table.CurrentIndex()
	if !e.discard() {
		e.loading = true
		previous := -1
		for i, item := range e.entries {
			if item.ID == e.current.ID {
				previous = i
				break
			}
		}
		_ = e.table.SetCurrentIndex(previous)
		e.loading = false
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	e.showRow(index)
}

func (e *skillEditor) showRow(index int) {
	e.current = Skill{}
	e.dirty = false
	_ = e.name.SetReadOnly(true)
	_ = e.name.SetText("")
	_ = e.text.SetReadOnly(true)
	_ = e.text.SetText("")
	_ = e.info.SetText("请选择一个 Skill")
	e.save.SetEnabled(false)
	e.remove.SetEnabled(false)
	e.open.SetEnabled(false)
	if index < 0 || index >= len(e.entries) {
		return
	}
	e.current = e.entries[index]
	_ = e.name.SetText(e.current.Name)
	_ = e.info.SetText(e.current.ID)
	e.open.SetEnabled(e.current.Path != "")
	raw, err := e.app.backend.ReadSkill(e.current.ID)
	if err != nil {
		e.app.report("读取 SKILL.md", err)
		return
	}
	_ = e.text.SetText(raw)
	_ = e.text.SetReadOnly(!e.current.Editable)
	e.save.SetEnabled(e.current.Editable)
	e.remove.SetEnabled(e.current.Editable)
}

func (e *skillEditor) newSkill() {
	if !e.discard() {
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	_ = e.table.SetCurrentIndex(-1)
	e.showRow(-1)
	_ = e.name.SetReadOnly(false)
	_ = e.text.SetReadOnly(false)
	_ = e.text.SetText("---\nname: example-skill\ndescription: 简述这个 Skill 的用途\n---\n\n")
	_ = e.name.SetText("example-skill")
	_ = e.info.SetText("新建本地 Skill，名称应与 YAML 的 name 一致")
	e.save.SetEnabled(true)
	_ = e.name.SetFocus()
}

func (e *skillEditor) saveSkill() {
	name := strings.TrimSpace(e.name.Text())
	if err := e.app.backend.SaveSkill(e.current.ID, name, e.text.Text()); err != nil {
		e.app.report("保存 Skill", err)
		return
	}
	e.app.log("已保存 Skill " + name)
	e.dirty = false
	e.reload(name)
}

func (e *skillEditor) importSkill() {
	if !e.discard() {
		return
	}
	choice := walk.FileDialog{Title: "选择包含 SKILL.md 的 Skill 文件夹"}
	ok, err := choice.ShowBrowseFolder(e.dialog)
	if err != nil {
		e.app.report("选择 Skill 目录", err)
		return
	}
	if !ok {
		return
	}
	name := filepath.Base(choice.FilePath)
	overwrite := false
	for _, item := range e.entries {
		if item.Name == name && item.Editable {
			if walk.MsgBox(e.dialog, "覆盖 Skill", fmt.Sprintf("覆盖本地 Skill %s？", name),
				walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
				return
			}
			overwrite = true
			break
		}
	}
	if err = e.app.backend.ImportSkill(choice.FilePath, overwrite); err != nil {
		e.app.report("导入 Skill", err)
		return
	}
	e.app.log("已导入 Skill " + name)
	e.dirty = false
	e.reload(name)
}

func (e *skillEditor) deleteSkill() {
	if !e.current.Editable {
		return
	}
	if walk.MsgBox(e.dialog, "删除 Skill", fmt.Sprintf("删除本地 Skill %s？", e.current.Name),
		walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
		return
	}
	if err := e.app.backend.DeleteSkill(e.current.ID); err != nil {
		e.app.report("删除 Skill", err)
		return
	}
	e.app.log("已删除 Skill " + e.current.Name)
	e.dirty = false
	e.reload("")
}

func (e *skillEditor) openSelection() { e.app.openFolder(e.current.Path) }
func (a *application) openSkillsRoot() {
	path, err := a.backend.SkillsDir()
	if err != nil {
		a.report("打开本地 Skills 目录", err)
		return
	}
	a.openFolder(path)
}
func (a *application) openFolder(path string) {
	if path == "" {
		return
	}
	cmd := exec.Command("explorer.exe", path)
	if err := cmd.Start(); err != nil {
		a.report("打开文件夹", err)
		return
	}
	go func() { _ = cmd.Wait() }()
}
