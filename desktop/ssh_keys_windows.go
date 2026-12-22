//go:build windows

package desktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type sshModeOption struct {
	code  string
	label string
}

var sshModeOptions = []sshModeOption{
	{code: "local-direct", label: "本机 → 目标（直连 direct）"},
	{code: "local-bastion", label: "本机 → 目标（经跳板机隧道 bastion）"},
	{code: "bastion-hop", label: "跳板机 → 目标（hop）"},
}

type checkableNodeRow struct {
	alias   string
	route   string
	bastion string
	checked bool
}

type checkableNodeModel struct {
	walk.TableModelBase
	items    []checkableNodeRow
	onChange func()
}

func (m *checkableNodeModel) RowCount() int { return len(m.items) }

func (m *checkableNodeModel) Value(row, col int) any {
	item := m.items[row]
	switch col {
	case 0:
		return item.alias
	case 1:
		return item.route
	case 2:
		return item.bastion
	default:
		return ""
	}
}

func (m *checkableNodeModel) Checked(row int) bool {
	if row < 0 || row >= len(m.items) {
		return false
	}
	return m.items[row].checked
}

func (m *checkableNodeModel) SetChecked(row int, checked bool) error {
	if row < 0 || row >= len(m.items) {
		return nil
	}
	m.items[row].checked = checked
	m.PublishRowChanged(row)
	if m.onChange != nil {
		m.onChange()
	}
	return nil
}

func (m *checkableNodeModel) setAll(checked bool) {
	for i := range m.items {
		m.items[i].checked = checked
	}
	m.PublishRowsReset()
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *checkableNodeModel) checkByBastion(bastion string) {
	for i := range m.items {
		m.items[i].checked = m.items[i].bastion == bastion
	}
	m.PublishRowsReset()
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *checkableNodeModel) selectedTargets() []SSHKeyTarget {
	var out []SSHKeyTarget
	for _, item := range m.items {
		if item.checked {
			out = append(out, SSHKeyTarget{Alias: item.alias, FromCfg: true})
		}
	}
	return out
}

func (m *checkableNodeModel) existingRoutes() []ExistingNodeRoute {
	out := make([]ExistingNodeRoute, len(m.items))
	for i, item := range m.items {
		out[i] = ExistingNodeRoute{
			Alias:   item.alias,
			Via:     item.route,
			Bastion: item.bastion,
		}
	}
	return out
}

func (m *checkableNodeModel) applySavedRoute(aliases map[string]bool, via, bastion string) {
	if len(aliases) == 0 || via == "" {
		return
	}
	changed := false
	for i := range m.items {
		if !aliases[m.items[i].alias] {
			continue
		}
		m.items[i].route = via
		if via == "direct" {
			m.items[i].bastion = ""
		} else if bastion != "" {
			m.items[i].bastion = bastion
		}
		changed = true
	}
	if changed {
		m.PublishRowsReset()
	}
}

func defaultKeyDisplayPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "~/.ssh/id_ed25519"
	}
	return filepath.Join(home, ".ssh", "id_ed25519")
}

func (a *application) openSSHKeySetup() {
	status := a.backend.Status()
	selectedAlias := a.selectedNode()
	var bastionChoices []string
	for _, b := range status.Bastions {
		bastionChoices = append(bastionChoices, b.Name)
	}
	// Also read config.toml so bastions/nodes appear even when service is stopped.
	if raw, err := a.backend.LoadConfig(); err == nil {
		if draft, parseErr := parseDraft(raw); parseErr == nil {
			seenBastion := map[string]bool{}
			for _, name := range bastionChoices {
				seenBastion[name] = true
			}
			for _, name := range draft.bastionNames() {
				if !seenBastion[name] {
					seenBastion[name] = true
					bastionChoices = append(bastionChoices, name)
				}
			}
			if len(status.Nodes) == 0 {
				if hostTable, ok := draft["host"].(map[string]any); ok {
					aliases := make([]string, 0, len(hostTable))
					for alias := range hostTable {
						aliases = append(aliases, alias)
					}
					slices.Sort(aliases)
					for _, alias := range aliases {
						fields, _ := hostTable[alias].(map[string]any)
						via, _ := fields["via"].(string)
						if via == "" {
							via = "bastion"
						}
						bastion, _ := fields["bastion"].(string)
						status.Nodes = append(status.Nodes, Node{
							Alias:   alias,
							Route:   via,
							Bastion: bastion,
						})
					}
				}
			}
		}
	}

	selectedRoute := ""
	selectedBastion := ""
	if selectedAlias != "" {
		for _, n := range status.Nodes {
			if n.Alias == selectedAlias {
				selectedRoute = n.Route
				selectedBastion = n.Bastion
				break
			}
		}
	}

	modeLabels := make([]string, len(sshModeOptions))
	for i, opt := range sshModeOptions {
		modeLabels[i] = opt.label
	}

	defaultModeIdx := 0
	switch selectedRoute {
	case "bastion":
		defaultModeIdx = 1
	case "hop":
		defaultModeIdx = 2
	case "direct":
		defaultModeIdx = 0
	default:
		if len(bastionChoices) > 0 {
			defaultModeIdx = 2
		}
	}

	defaultBastionIdx := -1
	if len(bastionChoices) > 0 {
		defaultBastionIdx = 0
		if selectedBastion != "" {
			for i, name := range bastionChoices {
				if name == selectedBastion {
					defaultBastionIdx = i
					break
				}
			}
		}
	}

	model := &checkableNodeModel{
		items: make([]checkableNodeRow, 0, len(status.Nodes)),
	}
	for _, n := range status.Nodes {
		route := strings.TrimSpace(n.Route)
		if route == "" {
			route = "bastion"
		}
		model.items = append(model.items, checkableNodeRow{
			alias:   n.Alias,
			route:   route,
			bastion: n.Bastion,
			checked: selectedAlias != "" && n.Alias == selectedAlias,
		})
	}

	var (
		dlg                *walk.Dialog
		nodesTable         *walk.TableView
		targetsEdit        *walk.TextEdit
		targetCountLabel   *walk.Label
		modeCombo          *walk.ComboBox
		bastionCombo       *walk.ComboBox
		userEdit           *walk.LineEdit
		portEdit           *walk.LineEdit
		passwordEdit       *walk.LineEdit
		showPasswordBox    *walk.CheckBox
		keyPathEdit        *walk.LineEdit
		autoGenBox         *walk.CheckBox
		saveConfigBox      *walk.CheckBox
		authCombo          *walk.ComboBox
		accessCombo        *walk.ComboBox
		allowlistBox       *walk.CheckBox
		overwritePolicyBox *walk.CheckBox
		outputEdit         *walk.TextEdit
		runKeysBtn         *walk.PushButton
		saveOnlyBtn        *walk.PushButton
		stopBtn            *walk.PushButton
		closeBtn           *walk.PushButton
		browseKeyBtn       *walk.PushButton
		importTxtBtn       *walk.PushButton
		selectAllBtn       *walk.PushButton
		clearSelBtn        *walk.PushButton
		selectBastionBtn   *walk.PushButton
	)

	var (
		runMu     sync.Mutex
		running   bool
		runCancel context.CancelFunc
		dlgClosed atomic.Bool
	)

	safeSync := func(fn func()) bool {
		if dlgClosed.Load() || dlg == nil || dlg.IsDisposed() {
			return false
		}
		dlg.Synchronize(func() {
			if dlgClosed.Load() || dlg.IsDisposed() {
				return
			}
			fn()
		})
		return true
	}

	currentMode := func() string {
		idx := 0
		if modeCombo != nil && modeCombo.CurrentIndex() >= 0 && modeCombo.CurrentIndex() < len(sshModeOptions) {
			idx = modeCombo.CurrentIndex()
		}
		return sshModeOptions[idx].code
	}

	currentModeLabel := func() string {
		idx := 0
		if modeCombo != nil && modeCombo.CurrentIndex() >= 0 && modeCombo.CurrentIndex() < len(sshModeOptions) {
			idx = modeCombo.CurrentIndex()
		}
		return sshModeOptions[idx].label
	}

	currentBastion := func() string {
		if bastionCombo == nil {
			return ""
		}
		idx := bastionCombo.CurrentIndex()
		if idx >= 0 && idx < len(bastionChoices) {
			return bastionChoices[idx]
		}
		return ""
	}

	var defaultCountColor walk.Color

	updateTargetCount := func() {
		if targetCountLabel == nil {
			return
		}
		checked := model.selectedTargets()
		extraText := ""
		if targetsEdit != nil {
			extraText = targetsEdit.Text()
		}
		extra, parseErrs := ParseSSHTargetsText(extraText)
		merged := MergeSSHTargets(checked, extra)
		text := fmt.Sprintf("已选已有节点 %d · 导入/手填 %d · 去重合计 %d 个目标", len(checked), len(extra), len(merged))
		if len(parseErrs) > 0 {
			text += fmt.Sprintf("（%d 行格式待修正）", len(parseErrs))
		}
		mismatches := FindRouteMismatches(merged, model.existingRoutes(), currentMode(), currentBastion())
		wantColor := defaultCountColor
		if len(mismatches) > 0 {
			text += fmt.Sprintf(" · ⚠ %d 个节点路由与当前模式不一致", len(mismatches))
			wantColor = hintAmber
		}
		if targetCountLabel.TextColor() != wantColor {
			targetCountLabel.SetTextColor(wantColor)
		}
		_ = targetCountLabel.SetText(text)
	}
	model.onChange = updateTargetCount

	updateFieldStates := func() {
		runMu.Lock()
		busy := running
		runMu.Unlock()

		mode := currentMode()
		usesBastion := mode == "local-bastion" || mode == "bastion-hop"
		isLocal := mode == "local-direct" || mode == "local-bastion"
		saveOn := saveConfigBox != nil && saveConfigBox.Checked()

		if bastionCombo != nil {
			bastionCombo.SetEnabled(!busy && usesBastion && len(bastionChoices) > 0)
		}
		if selectBastionBtn != nil {
			selectBastionBtn.SetEnabled(!busy && len(bastionChoices) > 0)
		}
		if keyPathEdit != nil {
			keyPathEdit.SetEnabled(!busy && isLocal)
		}
		if browseKeyBtn != nil {
			browseKeyBtn.SetEnabled(!busy && isLocal)
		}
		if authCombo != nil {
			authCombo.SetEnabled(!busy && saveOn && isLocal)
		}
		if accessCombo != nil {
			accessCombo.SetEnabled(!busy && saveOn)
		}
		if allowlistBox != nil {
			allowlistBox.SetEnabled(!busy && saveOn)
		}
		if overwritePolicyBox != nil {
			overwritePolicyBox.SetEnabled(!busy && saveOn)
		}
		if modeCombo != nil {
			modeCombo.SetEnabled(!busy)
		}
		if userEdit != nil {
			userEdit.SetEnabled(!busy)
		}
		if portEdit != nil {
			portEdit.SetEnabled(!busy)
		}
		if passwordEdit != nil {
			passwordEdit.SetEnabled(!busy)
		}
		if autoGenBox != nil {
			autoGenBox.SetEnabled(!busy)
		}
		if saveConfigBox != nil {
			saveConfigBox.SetEnabled(!busy)
		}
		if targetsEdit != nil {
			targetsEdit.SetReadOnly(busy)
		}
		if importTxtBtn != nil {
			importTxtBtn.SetEnabled(!busy)
		}
		if selectAllBtn != nil {
			selectAllBtn.SetEnabled(!busy && len(model.items) > 0)
		}
		if clearSelBtn != nil {
			clearSelBtn.SetEnabled(!busy && len(model.items) > 0)
		}
		if runKeysBtn != nil {
			runKeysBtn.SetEnabled(!busy)
		}
		if saveOnlyBtn != nil {
			saveOnlyBtn.SetEnabled(!busy)
		}
		if stopBtn != nil {
			stopBtn.SetEnabled(busy)
		}
	}

	appendOutput := func(line string) {
		if outputEdit == nil {
			return
		}
		prev := outputEdit.Text()
		if prev == "" {
			_ = outputEdit.SetText(line)
		} else {
			_ = outputEdit.SetText(prev + "\r\n" + line)
		}
		end := len(outputEdit.Text())
		outputEdit.SetTextSelection(end, end)
	}

	startBatch := func(configOnly bool) {
		checked := model.selectedTargets()
		extra, parseErrs := ParseSSHTargetsText(targetsEdit.Text())
		if len(parseErrs) > 0 {
			walk.MsgBox(dlg, "目标列表格式错误", "请先修正以下行：\n"+strings.Join(parseErrs, "\n"), walk.MsgBoxOK|walk.MsgBoxIconWarning)
			return
		}
		targets := MergeSSHTargets(checked, extra)
		if len(targets) == 0 {
			walk.MsgBox(dlg, "批量配置免密", "请先勾选至少一个已有节点，或导入/输入目标 IP 列表。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
			return
		}

		mode := currentMode()
		bastion := currentBastion()
		if (mode == "local-bastion" || mode == "bastion-hop") && bastion == "" {
			walk.MsgBox(dlg, "批量配置免密", "当前连接方式需要先在 config.toml 中配置并选择一个跳板机。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
			return
		}

		defaultPort := 22
		if rawPort := strings.TrimSpace(portEdit.Text()); rawPort != "" {
			p, err := strconv.Atoi(rawPort)
			if err != nil || p < 1 || p > 65535 {
				walk.MsgBox(dlg, "批量配置免密", "默认端口必须是 1 到 65535 之间的整数。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
				return
			}
			defaultPort = p
		}

		saveToConfig := configOnly || saveConfigBox.Checked()
		if mismatches := FindRouteMismatches(targets, model.existingRoutes(), mode, bastion); len(mismatches) > 0 {
			warning := FormatRouteMismatchWarning(mismatches, currentModeLabel(), saveToConfig, configOnly)
			ans := walk.MsgBox(dlg, "路由方式不一致确认", warning, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2)
			if ans != walk.DlgCmdYes {
				return
			}
		}

		authVal := "key"
		if configOnly && authCombo != nil && authCombo.CurrentIndex() == 1 {
			authVal = "password"
		}
		accessVal := "full"
		if accessCombo != nil && accessCombo.CurrentIndex() == 1 {
			accessVal = "read_only"
		}

		req := SSHKeySetupRequest{
			Mode:                    mode,
			Bastion:                 bastion,
			User:                    strings.TrimSpace(userEdit.Text()),
			DefaultPort:             defaultPort,
			Password:                passwordEdit.Text(),
			KeyPath:                 strings.TrimSpace(keyPathEdit.Text()),
			AutoGenKey:              autoGenBox.Checked(),
			ConfigOnly:              configOnly,
			SaveToConfig:            saveToConfig,
			ConfigAuth:              authVal,
			ConfigAccess:            accessVal,
			AddToAllowlist:          allowlistBox.Checked(),
			OverwriteExistingPolicy: overwritePolicyBox != nil && overwritePolicyBox.Checked(),
			Targets:                 targets,
		}

		batchCtx, cancel := context.WithCancel(a.ctx)
		runMu.Lock()
		running = true
		runCancel = cancel
		runMu.Unlock()
		_ = outputEdit.SetText("")
		if configOnly {
			appendOutput(fmt.Sprintf("开始批量写入配置：共 %d 个目标（模式 %s）…", len(targets), mode))
		} else {
			appendOutput(fmt.Sprintf("开始批量配置免密：共 %d 个目标（模式 %s）…", len(targets), mode))
		}
		updateFieldStates()

		confirm := func(c context.Context, mismatch HostKeyMismatch) bool {
			if c.Err() != nil || dlgClosed.Load() {
				return false
			}
			done := make(chan bool, 1)
			ok := safeSync(func() {
				oldFP := mismatch.OldFingerprint
				if oldFP == "" {
					oldFP = "（未读取到旧指纹）"
				}
				body := fmt.Sprintf(
					"目标主机 SSH 指纹已变更，是否替换为新指纹并继续？\n\n目标节点: %s\n连接端点: %s\n记录位置: %s\n旧指纹: %s\n新指纹: %s\n\n选「是」将替换旧指纹并继续连接；选「否」将跳过该节点。",
					mismatch.Target, mismatch.Endpoint, mismatch.Location, oldFP, mismatch.NewFingerprint,
				)
				ans := walk.MsgBox(dlg, "主机指纹变更确认", body, walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2)
				done <- (ans == walk.DlgCmdYes)
			})
			if !ok {
				return false
			}
			select {
			case approved := <-done:
				return approved
			case <-c.Done():
				return false
			}
		}

		progress := func(res SSHKeyTargetResult) {
			safeSync(func() {
				if res.OK {
					appendOutput(fmt.Sprintf("[OK]   %s — %s", res.Target, res.Detail))
				} else {
					appendOutput(fmt.Sprintf("[FAIL] %s — %s", res.Target, res.Error))
				}
			})
		}

		go func() {
			summary, err := a.backend.SetupSSHKeys(batchCtx, req, confirm, progress)
			cancel()
			safeSync(func() {
				runMu.Lock()
				running = false
				runCancel = nil
				runMu.Unlock()
				updateFieldStates()

				if err != nil {
					appendOutput("执行失败: " + err.Error())
					a.log("批量配置免密失败: " + err.Error())
					walk.MsgBox(dlg, "批量配置免密", err.Error(), walk.MsgBoxOK|walk.MsgBoxIconWarning)
					return
				}
				line := fmt.Sprintf("完成：共 %d 个 · 成功 %d · 失败 %d", summary.Total, summary.Succeeded, summary.Failed)
				if summary.ConfigMsg != "" {
					line += " · " + summary.ConfigMsg
				}
				appendOutput(line)
				a.log("批量配置免密: " + line)
				if req.SaveToConfig && summary.ConfigSaved > 0 {
					saved := make(map[string]bool, summary.ConfigSaved)
					for _, r := range summary.Results {
						if r.OK && r.ConfigSaved && r.Alias != "" {
							saved[r.Alias] = true
						}
					}
					model.applySavedRoute(saved, ModeToVia(req.Mode), req.Bastion)
					updateTargetCount()
				}
				a.refresh()
			})
		}()
	}

	if err := (Dialog{
		AssignTo:      &dlg,
		Title:         "批量配置节点免密 / 导入 IP 列表",
		MinSize:       Size{Width: 780, Height: 640},
		Size:          Size{Width: 820, Height: 680},
		Layout:        VBox{},
		DefaultButton: &runKeysBtn,
		CancelButton:  &closeBtn,
		Children: []Widget{
			HSplitter{MinSize: Size{Height: 195}, Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "已配置节点（可多选）"},
						HSpacer{},
						PushButton{AssignTo: &selectAllBtn, Text: "全选", OnClicked: func() { model.setAll(true) }},
						PushButton{AssignTo: &selectBastionBtn, Text: "按跳板机", ToolTipText: "勾选当前选中跳板机下的全部节点", OnClicked: func() {
							if b := currentBastion(); b != "" {
								model.checkByBastion(b)
							}
						}},
						PushButton{AssignTo: &clearSelBtn, Text: "清空", OnClicked: func() { model.setAll(false) }},
					}},
					TableView{
						AssignTo:            &nodesTable,
						Model:               model,
						CheckBoxes:          true,
						LastColumnStretched: true,
						MinSize:             Size{Height: 150},
						Columns: []TableViewColumn{
							{Title: "节点", Width: 110},
							{Title: "路由", Width: 64},
							{Title: "跳板机", Width: 86},
						},
					},
				}},
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "导入 IP 列表（TXT / 手动粘贴）"},
						HSpacer{},
						PushButton{AssignTo: &importTxtBtn, Text: "导入 TXT…", OnClicked: func() {
							fd := walk.FileDialog{
								Title:  "选择 IP 列表 TXT 文件",
								Filter: "文本文件 (*.txt;*.list;*.csv)|*.txt;*.list;*.csv|所有文件 (*.*)|*.*",
							}
							ok, err := fd.ShowOpen(dlg)
							if err != nil || !ok || fd.FilePath == "" {
								return
							}
							raw, readErr := os.ReadFile(fd.FilePath)
							if readErr != nil {
								walk.MsgBox(dlg, "导入 TXT", "读取文件失败: "+readErr.Error(), walk.MsgBoxOK|walk.MsgBoxIconWarning)
								return
							}
							content := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
							content = strings.ReplaceAll(content, "\n", "\r\n")
							prev := strings.TrimSpace(targetsEdit.Text())
							if prev == "" {
								_ = targetsEdit.SetText(content)
							} else {
								_ = targetsEdit.SetText(prev + "\r\n" + content)
							}
							updateTargetCount()
						}},
						PushButton{Text: "清空", OnClicked: func() {
							_ = targetsEdit.SetText("")
							updateTargetCount()
						}},
					}},
					TextEdit{
						AssignTo:      &targetsEdit,
						VScroll:       true,
						MinSize:       Size{Height: 150},
						OnTextChanged: updateTargetCount,
					},
				}},
			}},
			Label{
				Text:      "TXT 每行支持：10.0.0.1 / 10.0.0.1:2222 / user@10.0.0.1 / 别名 10.0.0.1（# 开头为注释）",
				TextColor: hintGray,
			},
			Label{AssignTo: &targetCountLabel},
			GroupBox{
				Title:  "统一连接方式、用户名与认证",
				Layout: Grid{Columns: 4, Spacing: 8},
				Children: []Widget{
					Label{Text: "免密方向 / 连接方式:"},
					ComboBox{
						AssignTo:     &modeCombo,
						Model:        modeLabels,
						CurrentIndex: defaultModeIdx,
						OnCurrentIndexChanged: func() {
							updateFieldStates()
							updateTargetCount()
						},
					},
					Label{Text: "跳板机:"},
					ComboBox{
						AssignTo:              &bastionCombo,
						Model:                 bastionChoices,
						CurrentIndex:          defaultBastionIdx,
						OnCurrentIndexChanged: updateTargetCount,
					},

					Label{Text: "统一用户名:"},
					LineEdit{AssignTo: &userEdit, CueBanner: "留空则沿用已配节点的用户名"},
					Label{Text: "默认端口:"},
					LineEdit{AssignTo: &portEdit, Text: "22"},

					Label{Text: "目标登录密码:"},
					LineEdit{AssignTo: &passwordEdit, PasswordMode: true, CueBanner: "用于一次性注入公钥（不会写入 key 模式配置）"},
					CheckBox{
						AssignTo: &showPasswordBox,
						Text:     "显示密码",
						OnCheckedChanged: func() {
							passwordEdit.SetPasswordMode(!showPasswordBox.Checked())
						},
					},
					CheckBox{
						AssignTo: &autoGenBox,
						Text:     "无密钥时自动生成 ed25519",
						Checked:  true,
					},

					Label{Text: "本机私钥路径:"},
					Composite{
						ColumnSpan: 3,
						Layout:     HBox{MarginsZero: true},
						Children: []Widget{
							LineEdit{AssignTo: &keyPathEdit, Text: defaultKeyDisplayPath()},
							PushButton{AssignTo: &browseKeyBtn, Text: "浏览…", OnClicked: func() {
								fd := walk.FileDialog{Title: "选择本机 SSH 私钥", FilePath: keyPathEdit.Text()}
								if ok, err := fd.ShowOpen(dlg); err == nil && ok && fd.FilePath != "" {
									_ = keyPathEdit.SetText(fd.FilePath)
								}
							}},
						},
					},
				},
			},
			GroupBox{
				Title:  "批量写入 config.toml（可选）",
				Layout: Grid{Columns: 4, Spacing: 8},
				Children: []Widget{
					CheckBox{
						AssignTo:         &saveConfigBox,
						ColumnSpan:       2,
						Text:             "免密成功后同步写入/更新 config.toml 并热更新",
						Checked:          true,
						OnCheckedChanged: updateFieldStates,
					},
					CheckBox{
						AssignTo:   &allowlistBox,
						ColumnSpan: 2,
						Text:       "将新节点加入 [hosts].allowed 白名单",
						Checked:    true,
					},
					Label{Text: "配置认证方式:"},
					ComboBox{
						AssignTo:     &authCombo,
						Model:        []string{"key（免密密钥）", "password（仅「仅批量写入配置」生效）"},
						CurrentIndex: 0,
						ToolTipText:  "「批量配置免密」始终写入 key 认证且不保存密码；password 仅在点击「仅批量写入配置」时生效。",
					},
					Label{Text: "新节点 AI 权限:"},
					ComboBox{
						AssignTo:     &accessCombo,
						Model:        []string{"完整（读写执行）", "只读"},
						CurrentIndex: 0,
						ToolTipText:  "默认仅作用于新增节点；已有节点保持原权限不变。",
					},
					CheckBox{
						AssignTo:    &overwritePolicyBox,
						ColumnSpan:  4,
						Text:        "同时覆盖已有节点的 AI 权限并加入白名单（默认保持已有节点权限与白名单不变）",
						Checked:     false,
						ToolTipText: "勾选后，已存在于 config.toml 中的节点也会被覆盖 access 权限并加入白名单。",
					},
				},
			},
			Label{Text: "执行进度与结果（首次连接自动信任指纹，指纹变更将弹窗确认）:"},
			TextEdit{
				AssignTo: &outputEdit,
				ReadOnly: true,
				VScroll:  true,
				MinSize:  Size{Height: 110},
			},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				PushButton{AssignTo: &runKeysBtn, Text: "批量配置免密", OnClicked: func() { startBatch(false) }},
				PushButton{AssignTo: &saveOnlyBtn, Text: "仅批量写入配置", OnClicked: func() { startBatch(true) }},
				PushButton{AssignTo: &stopBtn, Text: "停止", Enabled: false, OnClicked: func() {
					runMu.Lock()
					cancel := runCancel
					runMu.Unlock()
					if cancel != nil {
						cancel()
					}
				}},
				HSpacer{},
				PushButton{AssignTo: &closeBtn, Text: "关闭", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}).Create(a.window); err != nil {
		a.report("打开批量免密窗口", err)
		return
	}

	dlg.Closing().Attach(func(cancel *bool, _ walk.CloseReason) {
		runMu.Lock()
		busy := running
		stopFn := runCancel
		runMu.Unlock()
		if busy {
			if walk.MsgBox(dlg, "批量配置免密", "批量任务正在执行，确定停止并关闭窗口？", walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
				*cancel = true
				return
			}
			dlgClosed.Store(true)
			if stopFn != nil {
				stopFn()
			}
			return
		}
		dlgClosed.Store(true)
	})

	if targetCountLabel != nil {
		defaultCountColor = targetCountLabel.TextColor()
	}
	updateTargetCount()
	updateFieldStates()
	dlg.Run()
	dlgClosed.Store(true)
}
