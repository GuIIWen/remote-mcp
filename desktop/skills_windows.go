//go:build windows

package desktop

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unsafe"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

type skillMode int

const (
	skillManage skillMode = iota
	skillNew
	skillImport
)

const defaultSkillBody = `# 使用场景

在这里写清楚什么时候使用这个 Skill，以及 Agent 需要遵循的步骤。

## 执行步骤

1. 先核对目标节点与工作目录。
2. 按步骤执行命令并检查输出。
3. 汇总结果并给出验证依据。
`

type skillEditor struct {
	app            *application
	dialog         *walk.Dialog
	filterBox      *walk.ComboBox
	table          *walk.TableView
	titleLbl       *walk.Label
	metaLbl        *walk.Label
	name           *walk.LineEdit
	desc           *walk.LineEdit
	body           *walk.TextEdit
	filesLbl       *walk.Label
	save           *walk.PushButton
	remove         *walk.PushButton
	open           *walk.PushButton
	copyURI        *walk.PushButton
	model          rows
	allEntries     []Skill
	entries        []Skill
	filterOptions  []skillFilterOption
	activeFilter   string
	current        Skill
	loading, dirty bool
}

type skillFilterOption struct {
	key   string
	label string
}

func skillHierarchyBadge(layer, category string) string {
	l := strings.TrimSpace(layer)
	c := strings.TrimSpace(category)
	switch {
	case l != "" && c != "":
		return l + "/" + c
	case l != "":
		return l
	case c != "":
		return c
	default:
		return "—"
	}
}

func skillLayerRank(layer string) int {
	switch strings.ToLower(strings.TrimSpace(layer)) {
	case "infra":
		return 0
	case "methodology":
		return 1
	case "benchmark":
		return 2
	case "":
		return 4
	default:
		return 3
	}
}

func skillCategoryRank(category string) int {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "deploy":
		return 0
	case "inference":
		return 1
	case "eval":
		return 2
	case "":
		return 4
	default:
		return 3
	}
}

func sortDesktopSkills(items []Skill) []Skill {
	out := append([]Skill(nil), items...)
	sort.Slice(out, func(i, j int) bool {
		li, lj := skillLayerRank(out[i].Layer), skillLayerRank(out[j].Layer)
		if li != lj {
			return li < lj
		}
		if out[i].Layer != out[j].Layer {
			return out[i].Layer < out[j].Layer
		}
		ci, cj := skillCategoryRank(out[i].Category), skillCategoryRank(out[j].Category)
		if ci != cj {
			return ci < cj
		}
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func buildSkillFilterOptions(items []Skill) []skillFilterOption {
	opts := []skillFilterOption{{key: "all", label: fmt.Sprintf("全部 (%d)", len(items))}}
	layerCounts := map[string]int{}
	catCounts := map[string]int{}
	unclassified := 0
	for _, item := range items {
		l := strings.ToLower(strings.TrimSpace(item.Layer))
		c := strings.ToLower(strings.TrimSpace(item.Category))
		if l != "" {
			layerCounts[l]++
		}
		if c != "" {
			catCounts[c]++
		}
		if l == "" && c == "" {
			unclassified++
		}
	}
	layers := make([]string, 0, len(layerCounts))
	for l := range layerCounts {
		layers = append(layers, l)
	}
	sort.Slice(layers, func(i, j int) bool {
		ri, rj := skillLayerRank(layers[i]), skillLayerRank(layers[j])
		if ri != rj {
			return ri < rj
		}
		return layers[i] < layers[j]
	})
	for _, l := range layers {
		opts = append(opts, skillFilterOption{
			key:   "layer:" + l,
			label: fmt.Sprintf("职责层: %s (%d)", l, layerCounts[l]),
		})
	}
	cats := make([]string, 0, len(catCounts))
	for c := range catCounts {
		cats = append(cats, c)
	}
	sort.Slice(cats, func(i, j int) bool {
		ri, rj := skillCategoryRank(cats[i]), skillCategoryRank(cats[j])
		if ri != rj {
			return ri < rj
		}
		return cats[i] < cats[j]
	})
	for _, c := range cats {
		opts = append(opts, skillFilterOption{
			key:   "category:" + c,
			label: fmt.Sprintf("类目: %s (%d)", c, catCounts[c]),
		})
	}
	if unclassified > 0 && (len(layers) > 0 || len(cats) > 0) {
		opts = append(opts, skillFilterOption{
			key:   "unclassified",
			label: fmt.Sprintf("未分层/通用 (%d)", unclassified),
		})
	}
	return opts
}

func filterDesktopSkills(items []Skill, filterKey string) []Skill {
	if filterKey == "" || filterKey == "all" {
		return items
	}
	out := make([]Skill, 0, len(items))
	switch {
	case strings.HasPrefix(filterKey, "layer:"):
		want := strings.TrimPrefix(filterKey, "layer:")
		for _, item := range items {
			if strings.EqualFold(strings.TrimSpace(item.Layer), want) {
				out = append(out, item)
			}
		}
	case strings.HasPrefix(filterKey, "category:"):
		want := strings.TrimPrefix(filterKey, "category:")
		for _, item := range items {
			if strings.EqualFold(strings.TrimSpace(item.Category), want) {
				out = append(out, item)
			}
		}
	case filterKey == "unclassified":
		for _, item := range items {
			if strings.TrimSpace(item.Layer) == "" && strings.TrimSpace(item.Category) == "" {
				out = append(out, item)
			}
		}
	default:
		return items
	}
	return out
}

func formatSkillMetaLine(item Skill) string {
	totalFiles := 1 + len(item.SupportingFiles)
	parts := []string{
		"来源：" + skillOriginLabel(item.Origin, item.ReadOnly),
	}
	if item.Layer != "" || item.Category != "" {
		parts = append(parts, "层级："+skillHierarchyBadge(item.Layer, item.Category))
	}
	if item.Version != "" {
		parts = append(parts, "版本："+item.Version)
	}
	if item.Domain != "" {
		parts = append(parts, "领域："+item.Domain)
	}
	parts = append(parts, "URI："+item.ID, fmt.Sprintf("共 %d 个文件", totalFiles))
	return strings.Join(parts, "   |   ")
}

func skillOriginLabel(origin string, readOnly bool) string {
	switch origin {
	case "local":
		if readOnly {
			return "本地只读"
		}
		return "本地新增"
	case "bundled":
		return "内置只读"
	default:
		if readOnly {
			return "外部只读"
		}
		return "外部目录"
	}
}

func skillOriginBadge(origin string, readOnly bool) string {
	switch origin {
	case "local":
		if readOnly {
			return "只读"
		}
		return "本地"
	case "bundled":
		return "内置"
	default:
		if readOnly {
			return "外只读"
		}
		return "外部"
	}
}

func formatSupportingFiles(files []string) string {
	if len(files) == 0 {
		return "附属文件：无（点击「打开所在目录」可放入 references/、scripts/ 等文件，Agent 会自动同步）"
	}
	preview := files
	suffix := ""
	if len(files) > 8 {
		preview = files[:8]
		suffix = fmt.Sprintf(" …（共 %d 个）", len(files))
	}
	return "附属文件：" + strings.Join(preview, ", ") + suffix
}

const (
	skillDialogDefaultWidth  = 960
	skillDialogDefaultHeight = 640
	skillNameMinColWidth     = 130
	skillHierarchyColWidth   = 112
	skillOriginColWidth      = 54
	skillTableColPadding     = 24
)

func skillNameColumnWidth(tableWidth96DPI int) int {
	w := tableWidth96DPI - skillHierarchyColWidth - skillOriginColWidth - skillTableColPadding
	if w < skillNameMinColWidth {
		return skillNameMinColWidth
	}
	return w
}

func centeredDialogRect(owner walk.Rectangle, size walk.Size, work walk.Rectangle, centerOnOwner bool) walk.Rectangle {
	target := walk.Rectangle{Width: size.Width, Height: size.Height}
	if centerOnOwner && owner.Width > 0 && owner.Height > 0 {
		target.X = owner.X + (owner.Width-target.Width)/2
		target.Y = owner.Y + (owner.Height-target.Height)/2
	} else {
		target.X = work.X + (work.Width-target.Width)/2
		target.Y = work.Y + (work.Height-target.Height)/2
	}
	return clampRectToWorkArea(target, work)
}

func (e *skillEditor) positionInitialBounds() {
	if e.dialog == nil || e.dialog.IsDisposed() {
		return
	}
	desired := e.dialog.SizeFrom96DPI(walk.Size{Width: skillDialogDefaultWidth, Height: skillDialogDefaultHeight})
	refHWND := e.dialog.Handle()
	var ownerBounds walk.Rectangle
	centerOnOwner := false
	if e.app != nil && e.app.window != nil && e.app.window.Visible() && !win.IsIconic(e.app.window.Handle()) {
		ownerBounds = e.app.window.BoundsPixels()
		refHWND = e.app.window.Handle()
		centerOnOwner = true
	}
	var mi win.MONITORINFO
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	if hMon := win.MonitorFromWindow(refHWND, win.MONITOR_DEFAULTTONEAREST); hMon != 0 && win.GetMonitorInfo(hMon, &mi) {
		work := walk.Rectangle{
			X:      int(mi.RcWork.Left),
			Y:      int(mi.RcWork.Top),
			Width:  int(mi.RcWork.Right - mi.RcWork.Left),
			Height: int(mi.RcWork.Bottom - mi.RcWork.Top),
		}
		target := centeredDialogRect(ownerBounds, desired, work, centerOnOwner)
		_ = e.dialog.SetBoundsPixels(target)
		return
	}
	cur := e.dialog.BoundsPixels()
	_ = e.dialog.SetBoundsPixels(walk.Rectangle{X: cur.X, Y: cur.Y, Width: desired.Width, Height: desired.Height})
}

func (e *skillEditor) resizeColumns() {
	if e.table == nil || e.table.IsDisposed() || e.table.Columns().Len() < 3 {
		return
	}
	width96 := e.table.IntTo96DPI(e.table.ClientBoundsPixels().Width)
	if width96 <= 0 {
		return
	}
	_ = e.table.Columns().At(0).SetWidth(skillNameColumnWidth(width96))
}

func (a *application) openSkills(mode skillMode) {
	editor := &skillEditor{app: a, loading: true}
	if err := editor.build(); err != nil {
		a.report("打开 Skills 管理", err)
		return
	}
	enableMinMaxButtons(editor.dialog)
	editor.loading = false
	editor.dialog.Closing().Attach(func(cancel *bool, _ walk.CloseReason) { *cancel = !editor.discard() })
	editor.reload("")
	switch mode {
	case skillNew:
		editor.newSkill()
	case skillImport:
		editor.importSkill()
	}
	// Dialog.Show() ignores Size when Layout != nil; size and clamp explicitly before running modal loop.
	editor.dialog.Show()
	editor.positionInitialBounds()
	editor.dialog.FormBase.Run()
}

func (e *skillEditor) build() error {
	var owner walk.Form
	if e.app != nil && e.app.window != nil {
		owner = e.app.window
	}
	return (Dialog{
		AssignTo: &e.dialog, Title: "Skills 管理（MCP 服务端）", Size: Size{Width: skillDialogDefaultWidth, Height: skillDialogDefaultHeight},
		MinSize: Size{Width: 760, Height: 480}, Layout: VBox{},
		Children: []Widget{
			HSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, MinSize: Size{Width: 300}, StretchFactor: 2, Children: []Widget{
					Label{Text: "已发布的 Skills", Font: Font{PointSize: 9, Bold: true}, EllipsisMode: EllipsisEnd},
					ComboBox{
						AssignTo:              &e.filterBox,
						Model:                 []string{"全部"},
						CurrentIndex:          0,
						OnCurrentIndexChanged: e.onFilterChanged,
					},
					TableView{
						AssignTo: &e.table, Model: &e.model,
						Columns:               []TableViewColumn{{Title: "名称", Width: 136}, {Title: "层/类目", Width: skillHierarchyColWidth}, {Title: "来源", Width: skillOriginColWidth}},
						OnSizeChanged:         e.resizeColumns,
						OnCurrentIndexChanged: e.selectRow,
					},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						PushButton{Text: "新建", OnClicked: e.newSkill},
						PushButton{Text: "导入…", OnClicked: e.importSkill},
						PushButton{AssignTo: &e.remove, Text: "删除", OnClicked: e.deleteSkill},
					}},
					PushButton{Text: "打开本地 Skills 目录", OnClicked: e.app.openSkillsRoot},
				}},
				Composite{Layout: VBox{MarginsZero: true}, StretchFactor: 5, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{AssignTo: &e.titleLbl, Font: Font{PointSize: 10, Bold: true}, EllipsisMode: EllipsisEnd},
						HSpacer{},
						PushButton{AssignTo: &e.open, Text: "打开所在目录", OnClicked: e.openSelection},
						PushButton{AssignTo: &e.copyURI, Text: "复制 URI", OnClicked: func() { e.app.copy(e.current.ID) }},
					}},
					Label{AssignTo: &e.metaLbl, TextColor: hintGray, EllipsisMode: EllipsisEnd},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "名称 (name)", MinSize: Size{Width: 88}, MaxSize: Size{Width: 88}},
						LineEdit{AssignTo: &e.name, MinSize: Size{Width: 210}, OnTextChanged: e.markDirty},
						Label{Text: "小写字母、数字和连字符，如 deploy-gpu", TextColor: hintGray, EllipsisMode: EllipsisEnd},
					}},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "描述", MinSize: Size{Width: 88}, MaxSize: Size{Width: 88}},
						LineEdit{AssignTo: &e.desc, OnTextChanged: e.markDirty},
					}},
					Label{Text: "提示：Agent 会根据「描述」决定何时自动拉取该 Skill（支持中英文，≤ 1024 字符）。", TextColor: hintGray, EllipsisMode: EllipsisEnd},
					Label{Text: "Skill 指令正文（SKILL.md Markdown 内容）", EllipsisMode: EllipsisEnd},
					TextEdit{
						AssignTo: &e.body, VScroll: true, HScroll: true,
						Font:          Font{Family: "Consolas", PointSize: 10},
						OnTextChanged: e.markDirty,
					},
					Label{AssignTo: &e.filesLbl, TextColor: hintGray, EllipsisMode: EllipsisEnd},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "保存后立即生效，无需重启服务", TextColor: walk.RGB(22, 114, 53), EllipsisMode: EllipsisEnd},
						HSpacer{},
						PushButton{Text: "刷新", OnClicked: e.refreshKeepSelection},
						PushButton{AssignTo: &e.save, Text: "保存", OnClicked: e.saveSkill},
						PushButton{Text: "关闭", OnClicked: func() { e.dialog.Cancel() }},
					}},
				}},
			}},
		},
	}).Create(owner)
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

func (e *skillEditor) refreshKeepSelection() {
	if !e.discard() {
		return
	}
	want := e.current.ID
	if want == "" {
		want = e.current.Name
	}
	e.reload(want)
}

func (e *skillEditor) reload(want string) {
	entries, err := e.app.backend.ListSkills()
	if err != nil {
		e.app.report("列出 Skills", err)
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	e.allEntries = sortDesktopSkills(entries)
	e.filterOptions = buildSkillFilterOptions(e.allEntries)
	if e.activeFilter == "" {
		e.activeFilter = "all"
	}
	filterIdx := 0
	labels := make([]string, len(e.filterOptions))
	for i, opt := range e.filterOptions {
		labels[i] = opt.label
		if opt.key == e.activeFilter {
			filterIdx = i
		}
	}
	e.activeFilter = e.filterOptions[filterIdx].key
	if e.filterBox != nil {
		_ = e.filterBox.SetModel(labels)
		_ = e.filterBox.SetCurrentIndex(filterIdx)
	}
	e.applyFilterLocked(want)
}

func (e *skillEditor) onFilterChanged() {
	if e.loading || e.filterBox == nil {
		return
	}
	idx := e.filterBox.CurrentIndex()
	if idx < 0 || idx >= len(e.filterOptions) {
		return
	}
	nextKey := e.filterOptions[idx].key
	if nextKey == e.activeFilter {
		return
	}
	if !e.discard() {
		e.loading = true
		for i, opt := range e.filterOptions {
			if opt.key == e.activeFilter {
				_ = e.filterBox.SetCurrentIndex(i)
				break
			}
		}
		e.loading = false
		return
	}
	want := e.current.ID
	if want == "" {
		want = e.current.Name
	}
	e.loading = true
	defer func() { e.loading = false }()
	e.activeFilter = nextKey
	e.applyFilterLocked(want)
}

func (e *skillEditor) applyFilterLocked(want string) {
	filtered := filterDesktopSkills(e.allEntries, e.activeFilter)
	e.entries = filtered
	list := make([][]string, 0, len(filtered))
	pick := -1
	for i, item := range filtered {
		list = append(list, []string{item.Name, skillHierarchyBadge(item.Layer, item.Category), skillOriginBadge(item.Origin, item.ReadOnly)})
		if want != "" && (item.ID == want || item.Name == want) {
			pick = i
		}
	}
	e.model.set(list)
	if pick < 0 && len(filtered) > 0 {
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
	_ = e.titleLbl.SetText("请选择一个 Skill")
	_ = e.metaLbl.SetText("")
	_ = e.name.SetReadOnly(true)
	_ = e.name.SetText("")
	_ = e.desc.SetReadOnly(true)
	_ = e.desc.SetText("")
	_ = e.body.SetReadOnly(true)
	_ = e.body.SetText("")
	_ = e.filesLbl.SetText("")
	e.save.SetEnabled(false)
	e.remove.SetEnabled(false)
	e.open.SetEnabled(false)
	e.copyURI.SetEnabled(false)
	if index < 0 || index >= len(e.entries) {
		return
	}
	e.current = e.entries[index]
	_ = e.titleLbl.SetText("Skill：" + e.current.Name)
	_ = e.metaLbl.SetText(formatSkillMetaLine(e.current))
	_ = e.name.SetText(e.current.Name)
	_ = e.filesLbl.SetText(formatSupportingFiles(e.current.SupportingFiles))
	e.open.SetEnabled(e.current.Path != "")
	e.copyURI.SetEnabled(e.current.ID != "")

	desc, body, err := e.app.backend.ReadSkill(e.current.ID)
	if err != nil {
		e.app.report("读取 SKILL.md", err)
		return
	}
	if desc == "" {
		desc = e.current.Description
	}
	_ = e.desc.SetText(desc)
	_ = e.body.SetText(toCRLF(body))
	_ = e.desc.SetReadOnly(!e.current.Editable)
	_ = e.body.SetReadOnly(!e.current.Editable)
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
	_ = e.titleLbl.SetText("新建本地 Skill")
	if dir, err := e.app.backend.SkillsDir(); err == nil {
		_ = e.metaLbl.SetText("将保存到：" + dir + "（保存后立即通过 MCP 对外提供）")
	} else {
		_ = e.metaLbl.SetText("新建本地 Skill（保存后立即通过 MCP 对外提供）")
	}
	_ = e.name.SetReadOnly(false)
	_ = e.desc.SetReadOnly(false)
	_ = e.body.SetReadOnly(false)
	_ = e.name.SetText("")
	_ = e.desc.SetText("")
	_ = e.body.SetText(toCRLF(defaultSkillBody))
	_ = e.filesLbl.SetText("附属文件：保存后可点击「打开所在目录」添加 references/、scripts/ 等附属文件")
	e.save.SetEnabled(true)
	_ = e.name.SetFocus()
}

func (e *skillEditor) saveSkill() {
	name := strings.TrimSpace(e.name.Text())
	desc := strings.TrimSpace(e.desc.Text())
	body := e.body.Text()
	if err := e.app.backend.SaveSkill(e.current.ID, name, desc, body); err != nil {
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
