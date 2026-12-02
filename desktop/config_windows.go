//go:build windows

package desktop

import (
	"fmt"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type configurationEditor struct {
	app         *application
	window      *walk.Dialog
	entriesView *walk.TableView
	fieldsView  *walk.TableView
	editor      *walk.LineEdit
	browse      *walk.PushButton
	showSecret  *walk.CheckBox
	info        *walk.Label

	draft           configDraft
	entries         []configEntry
	fields          []configField
	entriesModel    rows
	fieldsModel     rows
	activeSelection configEntry
	activeField     int
	loading         bool
	dirty           bool
}

func (a *application) openConfig() {
	raw, err := a.backend.LoadConfig()
	if err != nil {
		a.report("读取配置", err)
		return
	}
	draft, err := parseDraft(raw)
	if err != nil {
		walk.MsgBox(a.window, "配置编辑", "现有 TOML 无法解析，将打开原始文本供修改。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
		a.rawConfig(raw, func(text string) bool {
			message, err := a.backend.SaveConfig(text)
			if err != nil {
				a.report("保存配置", err)
				return false
			}
			a.log("保存配置: " + message)
			return true
		})
		return
	}
	editor := configurationEditor{app: a, draft: draft, activeField: -1, loading: true}
	if err := editor.build(); err != nil {
		a.report("打开配置编辑", err)
		return
	}
	editor.loading = false
	editor.loadEntries(configEntry{section: "daemon"})
	editor.window.Closing().Attach(func(cancel *bool, _ walk.CloseReason) {
		*cancel = !editor.allowClose()
	})
	editor.window.Run()
}

func (e *configurationEditor) build() error {
	return (Dialog{
		AssignTo: &e.window, Title: "配置编辑", Size: Size{Width: 840, Height: 562},
		MinSize: Size{Width: 686, Height: 440}, Layout: VBox{},
		Children: []Widget{
			HSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, MinSize: Size{Width: 240}, Children: []Widget{
					TableView{AssignTo: &e.entriesView, Model: &e.entriesModel,
						Columns:               []TableViewColumn{{Title: "配置项", Width: 235}},
						OnCurrentIndexChanged: e.selectEntry,
					},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						PushButton{Text: "新增节点", OnClicked: func() { e.add("host", false) }},
						PushButton{Text: "复制节点", OnClicked: func() { e.add("host", true) }},
					}},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						PushButton{Text: "新增跳板机", OnClicked: func() { e.add("bastion", false) }},
						PushButton{Text: "重命名", OnClicked: e.rename},
						PushButton{Text: "删除", OnClicked: e.remove},
					}},
				}},
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					TableView{AssignTo: &e.fieldsView, Model: &e.fieldsModel,
						Columns:               []TableViewColumn{{Title: "字段", Width: 180}, {Title: "值", Width: 260}},
						OnCurrentIndexChanged: e.selectField,
					},
					Label{AssignTo: &e.info},
					LineEdit{AssignTo: &e.editor, OnTextChanged: func() {
						if !e.loading {
							e.dirty = true
						}
					}},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						CheckBox{AssignTo: &e.showSecret, Text: "显示密码", OnCheckedChanged: e.refreshMask},
						PushButton{AssignTo: &e.browse, Text: "选择文件…", OnClicked: e.pickFile},
					}},
				}},
			}},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				PushButton{Text: "编辑原始 TOML…", OnClicked: e.editRaw},
				HSpacer{},
				PushButton{Text: "保存并应用", OnClicked: e.save},
				PushButton{Text: "关闭", OnClicked: e.window.Cancel},
			}},
		},
	}).Create(e.app.window)
}

func (e *configurationEditor) loadEntries(want configEntry) {
	e.loading = true
	defer func() { e.loading = false }()
	e.entries = e.draft.entries()
	items := make([][]string, 0, len(e.entries))
	pick := 0
	for i, entry := range e.entries {
		label := map[string]string{"daemon": "服务设置", "hosts": "节点白名单", "skills": "Skills",
			"bastion": "跳板机", "host": "节点"}[entry.section]
		if entry.name != "" {
			label += "  " + entry.name
		}
		items = append(items, []string{label})
		if entry == want {
			pick = i
		}
	}
	e.entriesModel.set(items)
	_ = e.entriesView.SetCurrentIndex(pick)
	e.loadFields(e.entries[pick])
}

func (e *configurationEditor) selectEntry() {
	if e.loading {
		return
	}
	i := e.entriesView.CurrentIndex()
	if i < 0 || i >= len(e.entries) || e.entries[i] == e.activeSelection {
		return
	}
	if !e.applyField() {
		for i, entry := range e.entries {
			if entry == e.activeSelection {
				_ = e.entriesView.SetCurrentIndex(i)
				break
			}
		}
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	e.loadFields(e.entries[i])
}

func (e *configurationEditor) loadFields(entry configEntry) {
	e.activeSelection = entry
	e.fields = configurationFields[entry.section]
	e.activeField = -1
	e.updateFields()
	_ = e.fieldsView.SetCurrentIndex(0)
	e.showField(0)
}

func (e *configurationEditor) updateFields() {
	data := e.draft.fields(e.activeSelection)
	items := make([][]string, 0, len(e.fields))
	for _, field := range e.fields {
		value := configFieldValue(data[field.key])
		if field.kind == "secret" && value != "" {
			value = "●●●●●●"
		}
		items = append(items, []string{field.label, value})
	}
	e.fieldsModel.set(items)
}

func (e *configurationEditor) selectField() {
	if e.loading || e.fieldsView.CurrentIndex() < 0 || e.fieldsView.CurrentIndex() == e.activeField {
		return
	}
	next := e.fieldsView.CurrentIndex()
	if !e.applyField() {
		e.loading = true
		_ = e.fieldsView.SetCurrentIndex(e.activeField)
		e.loading = false
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	e.updateFields()
	_ = e.fieldsView.SetCurrentIndex(next)
	e.showField(next)
}

func (e *configurationEditor) showField(i int) {
	field := e.fields[i]
	e.activeField = i
	e.showSecret.SetChecked(false)
	e.showSecret.SetVisible(field.kind == "secret")
	e.browse.SetVisible(field.kind == "path")
	description := field.label
	if e.activeSelection.section == "hosts" && field.key == "allowed" {
		description += "。留空表示不限已配置节点，[] 表示拒绝全部。"
	}
	_ = e.info.SetText(description)
	_ = e.editor.SetText(configFieldValue(e.draft.fields(e.activeSelection)[field.key]))
	e.refreshMask()
}

func (e *configurationEditor) refreshMask() {
	if e.activeField >= 0 {
		e.editor.SetPasswordMode(e.fields[e.activeField].kind == "secret" && !e.showSecret.Checked())
	}
}

func (e *configurationEditor) pickFile() {
	dialog := walk.FileDialog{Title: "选择文件", FilePath: e.editor.Text()}
	accepted, err := dialog.ShowOpen(e.window)
	if err != nil {
		e.report("选择文件", err)
	} else if accepted {
		_ = e.editor.SetText(dialog.FilePath)
	}
}

func (e *configurationEditor) applyField() bool {
	if e.activeField < 0 || e.editor == nil {
		return true
	}
	field := e.fields[e.activeField]
	fields := e.draft.fields(e.activeSelection)
	raw := e.editor.Text()
	if raw == configFieldValue(fields[field.key]) {
		return true
	}
	result, err := parseConfigValue(field, raw)
	if err != nil {
		e.report(field.label, err)
		return false
	}
	if result == nil {
		delete(fields, field.key)
	} else {
		fields[field.key] = result
	}
	e.dirty = true
	return true
}

func (e *configurationEditor) add(section string, copyCurrent bool) {
	if !e.applyField() {
		return
	}
	var source configEntry
	prefix := "node"
	if section == "bastion" {
		prefix = "bastion"
	}
	if copyCurrent {
		source = e.activeSelection
		if source.section != "host" {
			return
		}
		prefix = source.name + "-copy"
	}
	name, ok := shortInput(e.window, "设置名称", "名称", prefix)
	if !ok {
		return
	}
	entry := configEntry{section: section, name: strings.TrimSpace(name)}
	if err := e.draft.add(entry, source); err != nil {
		e.report("新增配置", err)
		return
	}
	e.dirty = true
	e.loadEntries(entry)
}

func (e *configurationEditor) rename() {
	before := e.activeSelection
	if before.name == "" || !e.applyField() {
		return
	}
	raw, ok := shortInput(e.window, "重命名", "名称", before.name)
	if !ok {
		return
	}
	name := strings.TrimSpace(raw)
	if err := e.draft.rename(before, name); err != nil {
		e.report("重命名", err)
		return
	}
	e.dirty = true
	e.loadEntries(configEntry{section: before.section, name: name})
}

func (e *configurationEditor) remove() {
	entry := e.activeSelection
	if entry.name == "" || walk.MsgBox(e.window, "删除配置", "删除 "+entry.name+"？",
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	e.draft.remove(entry)
	e.dirty = true
	e.loadEntries(configEntry{section: "daemon"})
}

func (e *configurationEditor) save() {
	if !e.applyField() {
		return
	}
	text, err := e.draft.serialize()
	if err != nil {
		e.report("校验配置", err)
		return
	}
	message, err := e.app.backend.SaveConfig(text)
	if err != nil {
		e.report("保存配置", err)
		return
	}
	e.dirty = false
	e.app.log("保存配置: " + message)
	walk.MsgBox(e.window, "配置已保存", message, walk.MsgBoxOK|walk.MsgBoxIconInformation)
}

func (e *configurationEditor) editRaw() {
	if !e.applyField() {
		return
	}
	text, err := e.draft.serialize()
	if err != nil {
		e.report("打开原始 TOML", err)
		return
	}
	e.app.rawConfig(text, func(text string) bool {
		updated, err := parseDraft(text)
		if err != nil {
			e.report("校验 TOML", err)
			return false
		}
		e.draft, e.dirty = updated, true
		e.loadEntries(e.activeSelection)
		return true
	})
}

func (e *configurationEditor) report(label string, err error) {
	walk.MsgBox(e.window, label, err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
}

func (e *configurationEditor) allowClose() bool {
	return !e.dirty || walk.MsgBox(e.window, "配置尚未保存", "放弃当前编辑？",
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) == walk.DlgCmdYes
}

func shortInput(owner walk.Form, title, label, initial string) (string, bool) {
	var dialog *walk.Dialog
	var input *walk.LineEdit
	var save, cancel *walk.PushButton
	var entered string
	err := (Dialog{AssignTo: &dialog, Title: title, MinSize: Size{Width: 388}, Layout: VBox{},
		DefaultButton: &save, CancelButton: &cancel, Children: []Widget{
			Label{Text: label}, LineEdit{AssignTo: &input, Text: initial},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &save, Text: "确定", OnClicked: func() {
					entered = input.Text()
					dialog.Accept()
				}},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dialog.Cancel() }},
			}},
		}}).Create(owner)
	if err != nil {
		walk.MsgBox(owner, title, fmt.Sprint(err), walk.MsgBoxOK|walk.MsgBoxIconError)
		return "", false
	}
	accepted := dialog.Run() == walk.DlgCmdOK
	return entered, accepted
}

func (a *application) rawConfig(initial string, apply func(text string) bool) {
	var dialog *walk.Dialog
	var input *walk.TextEdit
	err := (Dialog{AssignTo: &dialog, Title: "编辑原始 TOML", Size: Size{Width: 780, Height: 590},
		Layout: VBox{}, Children: []Widget{
			TextEdit{AssignTo: &input, Text: initial, VScroll: true, HScroll: true},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{Text: "应用", OnClicked: func() {
					if apply(input.Text()) {
						dialog.Accept()
					}
				}},
				PushButton{Text: "取消", OnClicked: func() { dialog.Cancel() }},
			}},
		}}).Create(a.window)
	if err != nil {
		a.report("打开原始 TOML", err)
		return
	}
	dialog.Run()
}
