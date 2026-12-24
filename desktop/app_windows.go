//go:build windows

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

const mcpVersion = "2026-07-28"

type rows struct {
	walk.TableModelBase
	items [][]string
}

func (r *rows) RowCount() int { return len(r.items) }

// maxTableCellUTF16 keeps every virtual TableView cell strictly below lxn/walk's
// hardcoded (*[264]uint16) buffer in LVN_GETDISPINFO (tableview.go:2121-2124),
// preventing out-of-bounds panics when Windows tooltips, UIA, or IME query cells
// with CchTextMax > 264.
const maxTableCellUTF16 = 240

func sanitizeWinText(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		return strings.ReplaceAll(s, "\x00", " ")
	}
	return s
}

func sanitizeTableCell(s string, maxUnits int) string {
	s = sanitizeWinText(s)
	if maxUnits <= 0 || len(s) <= maxUnits {
		return s
	}
	units := 0
	cutAt := -1
	for i, r := range s {
		step := 1
		if r > 0xFFFF {
			step = 2
		}
		if cutAt < 0 && units+step > maxUnits-1 {
			cutAt = i
		}
		units += step
		if units > maxUnits {
			if cutAt < 0 {
				cutAt = i
			}
			return s[:cutAt] + "…"
		}
	}
	return s
}

func (r *rows) Value(row, column int) any {
	if row < 0 || row >= len(r.items) || column < 0 || column >= len(r.items[row]) {
		return ""
	}
	return sanitizeTableCell(r.items[row][column], maxTableCellUTF16)
}

func (r *rows) set(items [][]string) bool {
	if reflect.DeepEqual(r.items, items) {
		return false
	}
	sameLen := len(r.items) == len(items)
	r.items = items
	if sameLen && len(items) > 0 {
		r.PublishRowsChanged(0, len(items)-1)
		return true
	}
	r.PublishRowsReset()
	if len(items) > 0 {
		r.PublishRowsChanged(0, len(items)-1)
	}
	return true
}

type application struct {
	backend Backend
	ctx     context.Context
	cancel  context.CancelFunc
	closing atomic.Bool
	service sync.Mutex

	window             *walk.MainWindow
	icon               *walk.Icon
	tray               *walk.NotifyIcon
	status             *walk.Label
	overviewBar        *walk.Label
	url                *walk.LineEdit
	remoteAuthBox      *walk.CheckBox
	health             *walk.Label
	actionDetail       *walk.TextEdit
	actionResult       *walk.Label
	panelToggle        *walk.PushButton
	logToggle          *walk.PushButton
	recovery           *walk.Label
	recover            *walk.PushButton
	logView            *walk.TextEdit
	nodePanel          *walk.Composite
	nodeTable          *walk.TableView
	jobTable           *walk.TableView
	refreshJobsButton  *walk.PushButton
	stopJobButton      *walk.PushButton
	inspectJobButton   *walk.PushButton
	activity           *walk.TableView
	testNode           *walk.PushButton
	testAll            *walk.PushButton
	inspect            *walk.PushButton
	reconnect          *walk.PushButton
	deleteNodeAction   *walk.Action
	refreshGPUButton   *walk.PushButton
	gpuUsageButton     *walk.PushButton
	gpuIntervalButton  *walk.PushButton
	startAction        *walk.Action
	stopAction         *walk.Action
	relaunchAction     *walk.Action
	reconnectAll       *walk.Action
	remoteAuthAction   *walk.Action
	check              *walk.Action
	copyURL            *walk.Action
	changePortAction   *walk.Action
	refreshGPUAction   *walk.Action
	gpuUsageAction     *walk.Action
	gpuIntervalAction  *walk.Action
	installClaude      *walk.Action
	installCodex       *walk.Action
	installAntigravity *walk.Action
	installAll         *walk.Action
	trayStop           *walk.Action

	data              Status
	uiTransition      string
	nodeBusy          bool
	gpuRefreshing     bool
	checking          bool
	allowClose        bool
	minimizeAgain     bool
	inTray            bool
	syncingRemoteAuth bool
	pinnedAlias       string
	pinnedDetail      string
	promptGate        chan struct{}
	pendingAuth       *authentication
	credentials       *walk.Dialog
	gpuUsage          *gpuUsageWindow
	logCh             chan string
	logLines          []string
	nodeRows          rows
	jobRows           rows
	activityRows      rows
	jobsRefreshing    bool
	renderingJobs     bool
	selectedJobID     string
}

type authentication struct {
	ctx      context.Context
	text     string
	echo     bool
	complete func(string, error)
}

// Run opens the Windows desktop application on its own locked UI thread.
func Run(backend Backend) (runErr error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		if r := recover(); r != nil {
			trace := string(debug.Stack())
			if sink, ok := backend.(interface{ AppendLog(string) }); ok {
				sink.AppendLog(time.Now().Format("15:04:05 ") + fmt.Sprintf("未捕获异常 (panic): %v\n%s", r, trace))
			}
			walk.MsgBox(nil, "Remote MCP 异常退出", fmt.Sprintf("程序遇到未捕获异常：%v\n\n详细堆栈已写入 app.log。", r), walk.MsgBoxOK|walk.MsgBoxIconError)
			runErr = fmt.Errorf("desktop panic: %v", r)
		}
	}()

	release, err := activateCommonControls()
	if err != nil {
		return err
	}
	defer release()

	panicHandle := walk.App().Panicking().Attach(func(err error) {
		if sink, ok := backend.(interface{ AppendLog(string) }); ok {
			sink.AppendLog(time.Now().Format("15:04:05 ") + fmt.Sprintf("界面事件异常 (walk panic): %v\n%s", err, string(debug.Stack())))
		}
	})
	defer walk.App().Panicking().Detach(panicHandle)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &application{backend: backend, ctx: ctx, cancel: cancel, promptGate: make(chan struct{}, 1), logCh: make(chan string, 256)}
	if icon, err := loadAppIcon(); err == nil {
		a.icon = icon
		defer func() {
			if a.icon != nil {
				a.icon.Dispose()
				a.icon = nil
			}
		}()
	}
	if err := a.create(); err != nil {
		return err
	}
	if a.icon != nil {
		_ = a.window.SetIcon(a.icon)
	}
	if err := a.createTray(); err != nil {
		a.log("初始化系统托盘失败: " + err.Error())
	}
	if a.tray != nil {
		defer a.tray.Dispose()
	}
	a.refresh()
	go a.tick()
	if a.backend.AutoStart() {
		a.start()
	}
	a.window.Run()
	a.closing.Store(true)
	return nil
}

func (a *application) create() error {
	return (MainWindow{
		AssignTo: &a.window,
		Title:    "Remote MCP",
		Size:     Size{Width: 1060, Height: 650},
		MinSize:  Size{Width: 880, Height: 510},
		Layout:   VBox{},
		MenuItems: []MenuItem{
			Menu{Text: "服务", Items: []MenuItem{
				Action{AssignTo: &a.startAction, Text: "启动服务", OnTriggered: a.start},
				Action{AssignTo: &a.stopAction, Text: "停止服务", OnTriggered: a.stop},
				Action{AssignTo: &a.reconnectAll, Text: "重新连接节点", OnTriggered: func() {
					a.operate("重新连接节点", a.backend.ReconnectAll)
				}},
				Action{AssignTo: &a.remoteAuthAction, Text: "远程认证模式（通过 MCP 输动态码）", Checkable: true, OnTriggered: func() {
					if !a.syncingRemoteAuth {
						a.setRemoteAuth(a.remoteAuthAction.Checked())
					}
				}},
				Separator{},
				Action{AssignTo: &a.relaunchAction, Text: "重启应用", OnTriggered: a.relaunchApp},
				Action{Text: "退出", OnTriggered: a.requestExit},
			}},
			Menu{Text: "配置", Items: []MenuItem{
				Action{Text: "配置编辑…", OnTriggered: a.openConfig},
				Separator{},
				Action{AssignTo: &a.deleteNodeAction, Text: "删除选中节点…", OnTriggered: a.deleteSelectedNode},
			}},
			Menu{Text: "工具", Items: []MenuItem{
				Action{AssignTo: &a.check, Text: "检查 MCP 接入", OnTriggered: a.checkMCP},
				Action{AssignTo: &a.copyURL, Text: "复制 MCP 地址", OnTriggered: func() { a.copy(a.data.URL) }},
				Action{AssignTo: &a.changePortAction, Text: "修改监听端口…", OnTriggered: a.changePort},
				Separator{},
				Action{AssignTo: &a.refreshGPUAction, Text: "立即刷新卡状态", OnTriggered: a.refreshGPU},
				Action{AssignTo: &a.gpuUsageAction, Text: "卡占用监控…", OnTriggered: func() { a.openGPUUsage("") }},
				Action{AssignTo: &a.gpuIntervalAction, Text: "卡状态刷新间隔…", OnTriggered: a.changeGPUInterval},
				Separator{},
				Action{Text: "批量配置免密 / 导入节点…", OnTriggered: a.openSSHKeySetup},
				Separator{},
				Action{AssignTo: &a.installClaude, Text: "安装到 Claude Code", OnTriggered: func() { a.installClient("claude", "Claude Code") }},
				Action{AssignTo: &a.installCodex, Text: "安装到 Codex", OnTriggered: func() { a.installClient("codex", "Codex") }},
				Action{AssignTo: &a.installAntigravity, Text: "安装到 Antigravity", OnTriggered: func() { a.installClient("antigravity", "Antigravity") }},
				Action{AssignTo: &a.installAll, Text: "一键安装到全部客户端", OnTriggered: func() { a.installClient("all", "全部客户端") }},
				Separator{},
				Action{Text: "清空日志", OnTriggered: a.clearLog},
			}},
			Menu{Text: "Skills", Items: []MenuItem{
				Action{Text: "Skills 管理…", OnTriggered: func() { a.openSkills(skillManage) }},
				Action{Text: "新建 Skill…", OnTriggered: func() { a.openSkills(skillNew) }},
				Action{Text: "导入 Skill 文件夹…", OnTriggered: func() { a.openSkills(skillImport) }},
				Separator{},
				Action{Text: "打开本地 Skills 目录", OnTriggered: a.openSkillsRoot},
			}},
		},
		Children: []Widget{
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				Label{AssignTo: &a.status, Text: "未启动", MinSize: Size{Width: 94}},
				LineEdit{AssignTo: &a.url, ReadOnly: true, CueBanner: "服务启动后显示地址"},
				CheckBox{
					AssignTo:    &a.remoteAuthBox,
					Text:        "允许 AI 提交跳板机动态码",
					ToolTipText: "开启后跳板机断线不弹本地窗口，改由 AI 通过 authenticate_bastion 提交用户实时一次性动态码（仅本次运行生效，永久保存请在配置编辑中修改）",
					OnCheckedChanged: func() {
						if !a.syncingRemoteAuth {
							a.setRemoteAuth(a.remoteAuthBox.Checked())
						}
					},
				},
			}},
			Label{AssignTo: &a.overviewBar, Text: " ", EllipsisMode: EllipsisEnd},
			Label{AssignTo: &a.health, Text: " ", EllipsisMode: EllipsisEnd},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				Label{AssignTo: &a.recovery},
				PushButton{AssignTo: &a.recover, Text: "输入验证", OnClicked: a.recoverBastion},
			}},
			HSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "我的受管任务（实验与租约）"},
						HSpacer{},
						PushButton{AssignTo: &a.refreshJobsButton, Text: "刷新任务", OnClicked: a.refreshJobs},
						PushButton{AssignTo: &a.inspectJobButton, Text: "查看原因", OnClicked: a.inspectSelectedJob},
						PushButton{AssignTo: &a.stopJobButton, Text: "停止并验卡", OnClicked: a.stopSelectedJob},
					}},
					TableView{
						AssignTo: &a.jobTable, Model: &a.jobRows,
						MinSize: Size{Height: 110}, LastColumnStretched: true,
						Columns: []TableViewColumn{
							{Title: "任务 / 实验", Width: 130},
							{Title: "物理机", Width: 76},
							{Title: "卡号", Width: 56},
							{Title: "状态", Width: 78, StyleCell: a.styleJobState},
							{Title: "剩余时间", Width: 76},
							{Title: "归属", Width: 64},
						},
						OnCurrentIndexChanged: a.onJobSelectionChanged,
						OnItemActivated:       a.inspectSelectedJob,
					},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "最近的 AI 操作"},
						HSpacer{},
						PushButton{AssignTo: &a.inspect, Text: "查看节点", OnClicked: a.inspectActivity},
						PushButton{AssignTo: &a.logToggle, Text: "展开诊断日志", OnClicked: func() {
							a.showLogPanel(!a.logView.Visible())
						}},
						PushButton{AssignTo: &a.panelToggle, Text: "收起节点", OnClicked: func() {
							a.showNodePanel(!a.nodePanel.Visible())
						}},
					}},
					TableView{AssignTo: &a.activity, Model: &a.activityRows,
						MinSize: Size{Height: 84}, MaxSize: Size{Height: 116},
						Columns: []TableViewColumn{{Title: "时间", Width: 74}, {Title: "节点", Width: 96},
							{Title: "操作", Width: 85}, {Title: "结果", Width: 96}},
						OnCurrentIndexChanged: a.updateActions,
					},
					TextEdit{AssignTo: &a.logView, ReadOnly: true, VScroll: true, Visible: false, MinSize: Size{Height: 110}},
				}},
				Composite{AssignTo: &a.nodePanel, Layout: VBox{MarginsZero: true}, MinSize: Size{Width: 480}, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{Text: "节点与跳板机状态"},
						HSpacer{},
						PushButton{AssignTo: &a.refreshGPUButton, Text: "刷新卡状态", OnClicked: a.refreshGPU},
						PushButton{AssignTo: &a.gpuUsageButton, Text: "卡占用…", ToolTipText: "打开卡占用监控窗口查看占用用户与各卡明细", OnClicked: func() {
							a.openGPUUsage(a.selectedNode())
						}},
						PushButton{AssignTo: &a.gpuIntervalButton, Text: "每 5 分钟", ToolTipText: "点击自定义卡状态自动刷新间隔", OnClicked: a.changeGPUInterval},
					}},
					TableView{AssignTo: &a.nodeTable, Model: &a.nodeRows, MinSize: Size{Height: 125}, LastColumnStretched: true, Columns: []TableViewColumn{
						{Title: "节点 / 跳板机", Width: 120}, {Title: "路由", Width: 64}, {Title: "连接状态", Width: 96, StyleCell: a.styleConnection}, {Title: "卡状态", Width: 86, StyleCell: a.styleGPU}, {Title: "AI 权限", Width: 68},
					}, OnCurrentIndexChanged: a.updateActions, OnItemActivated: func() {
						if alias := a.selectedNode(); alias != "" {
							// Defer opening/activating gpuUsage until after SysListView32 finishes
							// WM_LBUTTONDBLCLK; activating synchronously mid-click lets MainWindow
							// reclaim foreground Z-order when double-click handling returns.
							a.dispatch(func() {
								a.openGPUUsage(alias)
							})
						}
					}},
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						PushButton{AssignTo: &a.testAll, Text: "测试全部", OnClicked: func() { a.operate("测试全部", a.backend.TestAll) }},
						PushButton{AssignTo: &a.testNode, Text: "测试选中", OnClicked: func() { a.operateNode(false) }},
						PushButton{AssignTo: &a.reconnect, Text: "重连选中", OnClicked: func() { a.operateNode(true) }},
						PushButton{Text: "配置免密…", OnClicked: a.openSSHKeySetup},
					}},
					Label{AssignTo: &a.actionResult, Text: " ", EllipsisMode: EllipsisEnd},
					TextEdit{AssignTo: &a.actionDetail, ReadOnly: true, VScroll: true,
						MinSize: Size{Height: 48}, MaxSize: Size{Height: 66}},
				}},
			}},
		},
	}).Create()
}

func (a *application) createTray() error {
	a.window.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if a.allowClose {
			return
		}
		*canceled = true
		// Never block Windows shutdown or non-user close requests with a modal dialog.
		if a.ctx.Err() != nil || reason != walk.CloseReasonUnknown || !a.window.Visible() {
			a.exit(false)
			return
		}
		if a.tray == nil {
			a.requestExit()
			return
		}
		if a.minimizeAgain {
			a.hide()
			return
		}
		switch walk.MsgBox(a.window, "关闭窗口", "是否隐藏到系统托盘？\n\n是：隐藏。否：退出应用。取消：保持打开。",
			walk.MsgBoxYesNoCancel|walk.MsgBoxIconQuestion) {
		case walk.DlgCmdYes:
			a.hide()
		case walk.DlgCmdNo:
			a.exit(false)
		}
	})
	icon := a.icon
	ownedIcon := false
	if icon == nil {
		var err error
		icon, err = walk.NewIconFromSysDLL("shell32", 18)
		if err != nil {
			return err
		}
		ownedIcon = true
	}
	tray, err := walk.NewNotifyIcon(a.window)
	if err != nil {
		if ownedIcon {
			icon.Dispose()
		}
		return err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			_ = tray.Dispose()
			if ownedIcon {
				icon.Dispose()
			}
		}
	}()
	if err = tray.SetIcon(icon); err != nil {
		return err
	}
	if err = tray.SetToolTip("Remote MCP"); err != nil {
		return err
	}
	tray.MouseUp().Attach(func(_, _ int, button walk.MouseButton) {
		if button == walk.LeftButton {
			a.restore()
		}
	})
	tray.MessageClicked().Attach(a.restore)
	for _, item := range []struct {
		label   string
		handler func()
	}{
		{"打开窗口", a.restore}, {"停止服务", a.stop}, {"退出", a.requestExit},
	} {
		action := walk.NewAction()
		_ = action.SetText(item.label)
		action.Triggered().Attach(item.handler)
		if err := tray.ContextMenu().Actions().Add(action); err != nil {
			return err
		}
		if item.label == "停止服务" {
			a.trayStop = action
		}
	}
	a.tray = tray
	a.window.Disposing().Attach(func() {
		_ = tray.Dispose()
		if ownedIcon {
			icon.Dispose()
		}
	})
	succeeded = true
	return nil
}

func (a *application) hide() {
	if a.tray == nil {
		return
	}
	if err := a.tray.SetVisible(true); err != nil {
		a.report("收起到系统托盘", err)
		return
	}
	a.minimizeAgain = true
	a.inTray = true
	a.window.Hide()
}

func (a *application) restore() {
	a.reveal()
	a.openPendingAuth()
}

func (a *application) reveal() {
	a.window.Show()
	if win.IsIconic(a.window.Handle()) {
		win.ShowWindow(a.window.Handle(), win.SW_RESTORE)
	}
	_ = a.window.Activate()
	a.inTray = false
	if a.tray != nil {
		_ = a.tray.SetVisible(false)
	}
}

func (a *application) requestExit() { a.exit(true) }

func (a *application) exit(confirm bool) {
	if a.closing.Load() {
		return
	}
	if confirm && a.state() != "stopped" && walk.MsgBox(a.window, "退出 Remote MCP", "退出服务并关闭应用？",
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	a.closing.Store(true)
	a.cancel()
	if a.gpuUsage != nil {
		a.gpuUsage.close()
	}
	if a.credentials != nil {
		a.credentials.Cancel()
	}
	if a.pendingAuth != nil {
		a.finishAuth(a.pendingAuth, "", ErrPromptCanceled)
	}
	go func() {
		a.service.Lock()
		err := a.backend.Stop()
		a.service.Unlock()
		a.window.Synchronize(func() {
			if err != nil {
				a.report("停止服务", err)
			}
			a.allowClose = true
			_ = a.window.Close()
		})
	}()
}

func (a *application) state() string {
	if a.uiTransition != "" {
		return a.uiTransition
	}
	if a.data.State == "" {
		return "stopped"
	}
	return a.data.State
}

func (a *application) start() { a.lifecycle("starting", a.startBackend) }

func (a *application) startBackend() error {
	url, err := a.backend.Start(a.prompt, a.log)
	if err == nil {
		a.log("正在监听 " + url)
	}
	return err
}

func (a *application) stop() { a.lifecycle("stopping", a.backend.Stop) }

func (a *application) relaunchApp() {
	if a.closing.Load() {
		return
	}
	wasRunning := a.state() == "running" || a.state() == "starting"
	a.closing.Store(true)
	if a.gpuUsage != nil {
		a.gpuUsage.close()
	}
	if a.credentials != nil {
		a.credentials.Cancel()
	}
	if a.pendingAuth != nil {
		a.finishAuth(a.pendingAuth, "", ErrPromptCanceled)
	}
	go func() {
		a.service.Lock()
		stopErr := a.backend.Stop()
		var launchErr error
		if stopErr == nil {
			launchErr = a.backend.Relaunch(wasRunning)
		}
		a.service.Unlock()
		a.window.Synchronize(func() {
			if stopErr != nil {
				a.closing.Store(false)
				a.refresh()
				a.report("停止服务", stopErr)
				return
			}
			if launchErr != nil {
				a.closing.Store(false)
				a.refresh()
				a.report("重启应用", launchErr)
				return
			}
			a.cancel()
			a.allowClose = true
			_ = a.window.Close()
		})
	}()
}

func (a *application) lifecycle(transition string, operation func() error) {
	if a.closing.Load() || a.uiTransition != "" {
		return
	}
	a.uiTransition = transition
	a.updateActions()
	go func() {
		a.service.Lock()
		var err error
		if !a.closing.Load() {
			err = operation()
		}
		a.service.Unlock()
		a.dispatch(func() {
			a.uiTransition = ""
			a.refresh()
			if err != nil {
				a.report("服务操作", err)
			} else if a.state() == "running" {
				a.checkMCP()
			}
		})
	}()
}

func (a *application) dispatch(callback func()) {
	if !a.closing.Load() {
		a.window.Synchronize(func() {
			if !a.closing.Load() {
				callback()
			}
		})
	}
}

func (a *application) refresh() {
	a.render(a.backend.Status())
}

func (a *application) render(next Status) {
	if reflect.DeepEqual(a.data, next) {
		a.updateActions()
		return
	}
	selected := a.selectedNode()
	currentActivity := a.activity.CurrentIndex()
	a.data = next
	nodes := make([][]string, 0, len(next.Bastions)+len(next.Nodes))
	for _, bastion := range next.Bastions {
		status := "未登录"
		if bastion.Connected {
			status = "已连接"
		}
		nodes = append(nodes, []string{"跳板机 " + bastion.Name, "跳板机", status, "—", "—"})
	}
	for _, node := range next.Nodes {
		route := map[string]string{"direct": "直连", "bastion": "隧道", "hop": "经跳板"}[node.Route]
		access := map[string]string{"full": "读写", "read_only": "只读", "denied": "已拒绝"}[node.Access]
		nodes = append(nodes, []string{node.Alias, route, connectionText(node), gpuText(node), access})
	}
	if len(nodes) == 0 {
		placeholder := "启动服务后显示节点"
		if next.State == "running" {
			placeholder = "暂无配置节点"
		}
		nodes = append(nodes, []string{placeholder, "", "", "", ""})
	}
	if a.nodeRows.set(nodes) {
		forceTableRepaint(a.nodeTable)
	}
	if selected != "" && a.selectedNode() != selected {
		a.selectNode(selected)
	}
	if a.overviewBar != nil {
		setLabelTextNoLayout(a.overviewBar, formatMainOverview(next))
	}
	if a.jobTable != nil {
		wantJobID := a.selectedJobID
		if wantJobID == "" {
			if idx := a.jobTable.CurrentIndex(); idx >= 0 && idx < len(a.data.Jobs) {
				wantJobID = a.data.Jobs[idx].JobID
			}
		}
		now := time.Now()
		jobTableRows := make([][]string, 0, len(next.Jobs))
		for _, j := range next.Jobs {
			title := j.JobID
			if strings.TrimSpace(j.Question) != "" {
				title = j.Question + " (" + j.JobID + ")"
			}
			jobTableRows = append(jobTableRows, []string{
				title,
				j.PhysicalHost,
				formatJobGPUs(j.GPUIDs),
				formatJobStateLabel(j),
				formatJobRemaining(j, now),
				j.Owner,
			})
		}
		if len(jobTableRows) == 0 {
			jobTableRows = append(jobTableRows, []string{"暂无受管任务（点「刷新任务」从远端同步）", "", "", "", "", ""})
		}
		targetIdx, nextJobID := resolveSelectedJobIndex(next.Jobs, wantJobID)
		a.selectedJobID = nextJobID
		prevRenderingJobs := a.renderingJobs
		a.renderingJobs = true
		if a.jobRows.set(jobTableRows) {
			forceTableRepaint(a.jobTable)
		}
		if targetIdx >= 0 && targetIdx < len(next.Jobs) {
			if a.jobTable.CurrentIndex() != targetIdx {
				_ = a.jobTable.SetCurrentIndex(targetIdx)
			}
		} else if a.jobTable.CurrentIndex() != -1 {
			_ = a.jobTable.SetCurrentIndex(-1)
		}
		a.renderingJobs = prevRenderingJobs
	}
	activities := make([][]string, 0, len(next.Activity))
	for _, action := range next.Activity {
		activities = append(activities, []string{action.At.Format("15:04:05"), action.Alias, action.Action, action.Result})
	}
	if a.activityRows.set(activities) {
		forceTableRepaint(a.activity)
	}
	if currentActivity >= 0 && currentActivity < len(activities) && a.activity.CurrentIndex() != currentActivity {
		_ = a.activity.SetCurrentIndex(currentActivity)
	}
	if a.url.Text() != next.URL {
		_ = a.url.SetText(next.URL)
		if next.URL == "" {
			setLabelTextNoLayout(a.health, "")
		}
	}
	if a.gpuUsage != nil {
		a.gpuUsage.render(next)
	}
	a.updateActions()
}

func connectionText(node Node) string {
	switch {
	case node.Access == "denied":
		return "白名单外"
	case node.Connection == "connected":
		return "已连接"
	case node.Connection == "via-bastion" && !node.ProbeAt.IsZero():
		return "探测通过"
	case node.Connection == "via-bastion":
		return "节点待验证"
	case node.Connection == "idle":
		return "尚未连接"
	case node.Detail == "waiting for password":
		return "等待密码"
	case node.Detail == "bastion disconnected":
		return "跳板机离线"
	default:
		return "连接失败"
	}
}

func (a *application) styleConnection(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(a.nodeRows.items) || len(a.nodeRows.items[row]) <= 2 {
		return
	}
	switch a.nodeRows.items[row][2] {
	case "已连接", "探测通过":
		style.TextColor = walk.RGB(22, 114, 53)
	case "连接失败", "跳板机离线", "未登录":
		style.TextColor = walk.RGB(173, 41, 47)
	}
}

func gpuVendorLabel(vendor string) string {
	switch vendor {
	case "hygon":
		return "DCU"
	case "nv":
		return "NV"
	default:
		return ""
	}
}

func gpuDetailPrefix(vendor string) string {
	switch vendor {
	case "hygon":
		return "DCU 卡"
	case "nv":
		return "NV 卡"
	default:
		return "卡状态"
	}
}

func gpuText(node Node) string {
	if node.Access == "denied" || node.Connection == "offline" {
		return "—"
	}
	if node.GPUKnown && node.GPUTotal > 0 {
		ratio := formatSummaryCardRatio(node)
		if label := gpuVendorLabel(node.GPUVendor); label != "" {
			return label + " " + ratio
		}
		return ratio
	}
	return "—"
}

func gpuTextHasZeroAvail(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		if strings.HasPrefix(f, "0/") {
			return true
		}
	}
	return false
}

func (a *application) styleGPU(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(a.nodeRows.items) || len(a.nodeRows.items[row]) <= 3 {
		return
	}
	text := a.nodeRows.items[row][3]
	if strings.Contains(text, "未知") {
		style.TextColor = walk.RGB(154, 103, 0)
		return
	}
	if strings.Contains(text, "/") {
		if gpuTextHasZeroAvail(text) {
			style.TextColor = walk.RGB(173, 41, 47)
		} else {
			style.TextColor = walk.RGB(22, 114, 53)
		}
		return
	}
	style.TextColor = walk.RGB(108, 117, 125)
}

func formatGPUIntervalButton(seconds int) string {
	if seconds <= 0 {
		return "刷新: 关"
	}
	if seconds%60 == 0 {
		return fmt.Sprintf("每 %d 分钟", seconds/60)
	}
	if seconds < 60 {
		return fmt.Sprintf("每 %d 秒", seconds)
	}
	return fmt.Sprintf("每 %dm%ds", seconds/60, seconds%60)
}

func formatGPUIntervalInput(seconds int) string {
	if seconds <= 0 {
		return "0"
	}
	if seconds%60 == 0 {
		return strconv.Itoa(seconds / 60)
	}
	return strconv.FormatFloat(float64(seconds)/60.0, 'f', -1, 64)
}

func parseGPUIntervalMinutes(input string) (int, error) {
	text := strings.TrimSpace(input)
	if text == "" {
		return 0, errors.New("请输入有效的分钟数（例如 5，填 0 关闭自动刷新）")
	}
	mins, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(mins) || math.IsInf(mins, 0) || mins < 0 {
		return 0, errors.New("请输入不小于 0 的数字（单位：分钟）")
	}
	if mins == 0 {
		return 0, nil
	}
	seconds := int(math.Round(mins * 60))
	if seconds < 10 {
		return 0, errors.New("开启自动刷新时间隔不能小于 10 秒（约 0.2 分钟）")
	}
	if seconds > 86400 {
		return 0, errors.New("自动刷新间隔不能超过 1440 分钟（24 小时）")
	}
	return seconds, nil
}

func (a *application) tick() {
	timer := time.NewTicker(600 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-timer.C:
			next := a.backend.Status()
			lines := a.pendingLogs()
			a.dispatch(func() {
				a.render(next)
				a.appendLog(lines)
			})
		}
	}
}

func (a *application) pendingLogs() []string {
	var lines []string
	for range cap(a.logCh) {
		select {
		case line := <-a.logCh:
			lines = append(lines, line)
		default:
			return lines
		}
	}
	return lines
}

func formatLogLines(lines []string) string {
	text := sanitizeWinText(strings.ReplaceAll(strings.Join(lines, "\n")+"\n", "\r\n", "\n"))
	return strings.ReplaceAll(text, "\n", "\r\n")
}

func (a *application) appendLog(lines []string) {
	if len(lines) == 0 {
		return
	}
	a.logLines = append(a.logLines, lines...)
	if len(a.logLines) > 800 {
		a.logLines = append([]string(nil), a.logLines[len(a.logLines)-800:]...)
		_ = a.logView.SetText(formatLogLines(a.logLines))
		end := a.logView.TextLength()
		a.logView.SetTextSelection(end, end)
		a.logView.SendMessage(win.EM_SCROLLCARET, 0, 0)
		return
	}
	a.logView.AppendText(formatLogLines(lines))
}

func (a *application) log(text string) {
	if len(text) > 2000 {
		text = strings.ToValidUTF8(text[:2000], "�")
	}
	line := time.Now().Format("15:04:05 ") + strings.TrimRight(text, "\r\n")
	if sink, ok := a.backend.(interface{ AppendLog(string) }); ok {
		sink.AppendLog(line)
	}
	select {
	case a.logCh <- line:
	default:
	}
}

func (a *application) clearLog() {
	a.pendingLogs()
	a.logLines = nil
	_ = a.logView.SetText("")
}

func (a *application) report(label string, err error) {
	a.log(label + ": " + err.Error())
	walk.MsgBox(a.window, label, err.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
}

func statusAppearance(state string) (string, walk.Color) {
	switch state {
	case "starting":
		return "● 启动中…", walk.RGB(191, 135, 0)
	case "running":
		return "● 运行中", walk.RGB(22, 114, 53)
	case "stopping":
		return "● 停止中…", walk.RGB(191, 135, 0)
	default:
		return "● 未启动", walk.RGB(108, 117, 125)
	}
}

func formatUptime(since, now time.Time) string {
	d := now.Sub(since)
	if d < time.Minute {
		return "<1m"
	}
	mins := int(d / time.Minute)
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%dh%dm", mins/60, mins%60)
}

func (a *application) setRemoteAuth(enabled bool) {
	if err := a.backend.SetRemoteAuth(enabled); err != nil {
		a.report("远程认证模式", err)
		a.refresh()
		return
	}
	if enabled {
		a.log("已开启远程认证模式：跳板机断线不再弹本地验证窗，可通过 MCP authenticate_bastion 提交一次性动态码")
	} else {
		a.log("已关闭远程认证模式：恢复本地弹窗认证")
	}
	a.refresh()
}

func formatMainOverview(s Status) string {
	if s.ConfigIsExample {
		return "首次使用提示：尚未创建 config.toml — 请点击「配置 → 配置编辑…」连通第一台机器并保存"
	}
	var connected, needAuth, runningJobs, pendingJobs int
	for _, n := range s.Nodes {
		if n.Access == "denied" {
			continue
		}
		if n.Connection == "connected" || n.Connection == "via-bastion" {
			connected++
		} else if n.Detail == "bastion disconnected" || n.Detail == "waiting for password" {
			needAuth++
		}
	}
	for _, j := range s.Jobs {
		if j.State == "cleanup_pending" || j.LeaseState == "cleanup_pending" || j.OwnershipMismatch {
			pendingJobs++
		} else if j.LeaseState != "released" {
			runningJobs++
		}
	}
	return fmt.Sprintf("已连接 %d 台   ·   待认证 %d 台   ·   运行任务 %d 个   ·   待清理 %d 个", connected, needAuth, runningJobs, pendingJobs)
}

func formatJobGPUs(ids []int) string {
	if len(ids) == 0 {
		return "—"
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ",")
}

func formatJobStateLabel(j ManagedJob) string {
	switch {
	case j.OwnershipMismatch:
		return "所有权冲突"
	case j.State == "cleanup_pending" || j.LeaseState == "cleanup_pending":
		return "等待释放"
	case j.LeaseState == "released":
		switch j.State {
		case "completed":
			return "已完成"
		case "failed":
			return "已失败"
		default:
			return "已停止"
		}
	case j.State == "starting":
		return "启动中"
	case j.State == "stopping":
		return "停止中"
	default:
		return "运行中"
	}
}

func formatJobRemaining(j ManagedJob, now time.Time) string {
	if j.LeaseState == "released" {
		return "已释放"
	}
	if j.ExpiresAt == "" {
		return "—"
	}
	exp, err := time.Parse(time.RFC3339, j.ExpiresAt)
	if err != nil {
		return "—"
	}
	rem := exp.Sub(now)
	if rem <= 0 {
		return "已超时"
	}
	if rem < time.Minute {
		return "<1 分钟"
	}
	mins := int(rem / time.Minute)
	if mins < 60 {
		return fmt.Sprintf("%d 分钟", mins)
	}
	return fmt.Sprintf("%dh%dm", mins/60, mins%60)
}

func (a *application) styleJobState(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(a.jobRows.items) || len(a.jobRows.items[row]) <= 3 {
		return
	}
	switch a.jobRows.items[row][3] {
	case "运行中", "已完成":
		style.TextColor = walk.RGB(22, 114, 53)
	case "等待释放", "所有权冲突", "已失败":
		style.TextColor = walk.RGB(173, 41, 47)
	case "启动中", "停止中":
		style.TextColor = walk.RGB(191, 135, 0)
	}
}

func resolveSelectedJobIndex(jobs []ManagedJob, selectedID string) (int, string) {
	if len(jobs) == 0 {
		return -1, ""
	}
	if selectedID != "" {
		for i, j := range jobs {
			if j.JobID == selectedID {
				return i, j.JobID
			}
		}
	}
	return -1, ""
}

func (a *application) onJobSelectionChanged() {
	if a.renderingJobs {
		return
	}
	if a.jobTable != nil {
		idx := a.jobTable.CurrentIndex()
		if idx >= 0 && idx < len(a.data.Jobs) {
			a.selectedJobID = a.data.Jobs[idx].JobID
		} else {
			a.selectedJobID = ""
		}
	}
	a.updateActions()
}

func (a *application) selectedJob() *ManagedJob {
	if a.jobTable == nil {
		return nil
	}
	if a.selectedJobID != "" {
		for _, j := range a.data.Jobs {
			if j.JobID == a.selectedJobID {
				copyJob := j
				return &copyJob
			}
		}
	}
	idx := a.jobTable.CurrentIndex()
	if idx < 0 || idx >= len(a.data.Jobs) {
		return nil
	}
	j := a.data.Jobs[idx]
	return &j
}

func (a *application) refreshJobs() {
	if a.jobsRefreshing || a.state() != "running" {
		return
	}
	a.jobsRefreshing = true
	a.updateActions()
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		summary, err := a.backend.RefreshJobs(ctx)
		a.dispatch(func() {
			a.jobsRefreshing = false
			if err != nil {
				a.log("刷新受管任务失败: " + err.Error())
			} else {
				a.log("刷新受管任务: " + summary)
			}
			a.refresh()
		})
	}()
}

func (a *application) inspectSelectedJob() {
	j := a.selectedJob()
	if j == nil {
		return
	}
	lines := []string{
		fmt.Sprintf("任务 ID：%s", j.JobID),
		fmt.Sprintf("物理宿主机：%s   |   卡号：%s   |   归属：%s", j.PhysicalHost, formatJobGPUs(j.GPUIDs), j.Owner),
		fmt.Sprintf("状态：%s（state=%s, lease=%s）", formatJobStateLabel(*j), j.State, j.LeaseState),
		fmt.Sprintf("TTL 截止：%s   |   自动回收保障：%t", j.ExpiresAt, j.AutoReclaimSupported),
	}
	if strings.TrimSpace(j.Question) != "" {
		lines = append(lines, "实验问题："+j.Question)
	}
	if j.OwnershipMismatch {
		lines = append(lines, "⚠ 所有权不匹配：容器已被重建或替换，系统已拒绝误杀。")
	}
	if strings.TrimSpace(j.CleanupError) != "" {
		lines = append(lines, "待清理原因："+j.CleanupError)
	}
	walk.MsgBox(a.window, "任务详情 — "+j.JobID, strings.Join(lines, "\n"), walk.MsgBoxOK|walk.MsgBoxIconInformation)
}

func (a *application) stopSelectedJob() {
	j := a.selectedJob()
	if j == nil || a.state() != "running" || j.LeaseState == "released" {
		return
	}
	if walk.MsgBox(a.window, "停止受管任务", fmt.Sprintf("停止 %s 上的任务 %s（卡 %s）并校验释卡？", j.PhysicalHost, j.JobID, formatJobGPUs(j.GPUIDs)),
		walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
		return
	}
	host, jobID := j.PhysicalHost, j.JobID
	a.operate("停止任务 "+jobID, func(ctx context.Context) (string, error) {
		return a.backend.StopJob(ctx, host, jobID)
	})
}

func (a *application) showLogPanel(visible bool) {
	if a.logView == nil {
		return
	}
	a.logView.SetVisible(visible)
	if a.logToggle != nil {
		if visible {
			_ = a.logToggle.SetText("收起诊断日志")
		} else {
			_ = a.logToggle.SetText("展开诊断日志")
		}
	}
}

func remoteAuthCheckboxLabel(enabled, override bool) string {
	switch {
	case enabled && override:
		return "允许 AI 提交跳板机动态码（本次运行）"
	case enabled:
		return "允许 AI 提交跳板机动态码（已写入配置）"
	case override:
		return "允许 AI 提交跳板机动态码（本次已关闭）"
	default:
		return "允许 AI 提交跳板机动态码"
	}
}

func (a *application) updateActions() {
	if a.status == nil || a.nodeTable == nil || a.activity == nil {
		return
	}
	a.syncingRemoteAuth = true
	if a.remoteAuthBox != nil {
		if a.remoteAuthBox.Checked() != a.data.RemoteAuth {
			a.remoteAuthBox.SetChecked(a.data.RemoteAuth)
		}
		wantLabel := remoteAuthCheckboxLabel(a.data.RemoteAuth, a.data.RemoteAuthOverride)
		if a.remoteAuthBox.Text() != wantLabel {
			_ = a.remoteAuthBox.SetText(wantLabel)
		}
	}
	if a.remoteAuthAction != nil && a.remoteAuthAction.Checked() != a.data.RemoteAuth {
		_ = a.remoteAuthAction.SetChecked(a.data.RemoteAuth)
	}
	a.syncingRemoteAuth = false
	state := a.state()
	running := state == "running"
	label, color := statusAppearance(state)
	if a.status.TextColor() != color {
		a.status.SetTextColor(color)
	}
	setLabelTextNoLayout(a.status, label)
	for _, option := range []struct {
		action  *walk.Action
		enabled bool
	}{
		{a.startAction, state == "stopped"}, {a.stopAction, running},
		{a.relaunchAction, a.uiTransition == ""},
		{a.reconnectAll, running && !a.nodeBusy}, {a.check, running && !a.checking},
		{a.copyURL, running}, {a.changePortAction, a.uiTransition == ""},
		{a.refreshGPUAction, running && len(a.data.Nodes) > 0 && !a.gpuRefreshing},
		{a.gpuUsageAction, running && len(a.data.Nodes) > 0},
		{a.gpuIntervalAction, a.uiTransition == ""},
		{a.installClaude, a.uiTransition == ""}, {a.installCodex, a.uiTransition == ""},
		{a.installAntigravity, a.uiTransition == ""}, {a.installAll, a.uiTransition == ""},
		{a.trayStop, running},
	} {
		if option.action != nil {
			_ = option.action.SetEnabled(option.enabled)
		}
	}
	nodeIndex := a.nodeTable.CurrentIndex() - len(a.data.Bastions)
	nodeSelected := running && !a.nodeBusy && nodeIndex >= 0 && nodeIndex < len(a.data.Nodes)
	aliasActive := nodeSelected && a.data.Nodes[nodeIndex].Access != "denied"
	if a.testNode != nil {
		a.testAll.SetEnabled(running && len(a.data.Nodes) > 0 && !a.nodeBusy)
		a.testNode.SetEnabled(aliasActive)
		a.reconnect.SetEnabled(aliasActive)
		if a.deleteNodeAction != nil {
			_ = a.deleteNodeAction.SetEnabled(nodeSelected)
		}
		a.inspect.SetEnabled(a.activity.CurrentIndex() >= 0)
	}
	if a.refreshJobsButton != nil {
		a.refreshJobsButton.SetEnabled(running && !a.jobsRefreshing)
	}
	if a.inspectJobButton != nil {
		selJob := a.selectedJob()
		a.inspectJobButton.SetEnabled(selJob != nil)
		if a.stopJobButton != nil {
			a.stopJobButton.SetEnabled(running && !a.nodeBusy && selJob != nil && selJob.LeaseState != "released")
		}
	}
	if a.refreshGPUButton != nil {
		a.refreshGPUButton.SetEnabled(running && len(a.data.Nodes) > 0 && !a.gpuRefreshing)
	}
	if a.gpuUsageButton != nil {
		a.gpuUsageButton.SetEnabled(running && len(a.data.Nodes) > 0)
	}
	if a.gpuUsage != nil {
		a.gpuUsage.updateButtons()
	}
	if a.gpuIntervalButton != nil {
		a.gpuIntervalButton.SetEnabled(a.uiTransition == "")
		label := formatGPUIntervalButton(a.data.GPUPollSeconds)
		if a.gpuIntervalButton.Text() != label {
			_ = a.gpuIntervalButton.SetText(label)
		}
	}
	if a.actionDetail != nil {
		a.updateNodeDetail()
	}
	if a.recover != nil {
		down := a.disconnectedBastion()
		waitingForAuth := a.pendingAuth != nil
		a.recover.SetVisible(waitingForAuth || (running && down != nil))
		a.recover.SetEnabled(waitingForAuth || !a.nodeBusy)
		if waitingForAuth {
			_ = a.recover.SetText("输入验证")
			_ = a.recovery.SetText("等待连接认证")
		} else if down != nil && running {
			names := strings.Join(down.Affected, "、")
			if a.data.RemoteAuth {
				_ = a.recover.SetText("本地输入动态码")
				_ = a.recovery.SetText(fmt.Sprintf("跳板机 %s 待认证（允许 AI 通过 authenticate_bastion 提交动态码；受影响：%s）", down.Name, names))
			} else {
				_ = a.recover.SetText("输入验证")
				_ = a.recovery.SetText(fmt.Sprintf("跳板机 %s 未连接（受影响节点：%s）", down.Name, names))
			}
		} else {
			_ = a.recovery.SetText("")
		}
	}
}

func (a *application) disconnectedBastion() *Bastion {
	selected := a.selectedNode()
	for _, node := range a.data.Nodes {
		if node.Alias == selected {
			for i, bastion := range a.data.Bastions {
				if !bastion.Connected && bastion.Name == node.Bastion {
					return &a.data.Bastions[i]
				}
			}
			break
		}
	}
	for i, bastion := range a.data.Bastions {
		if !bastion.Connected && len(bastion.Affected) > 0 {
			return &a.data.Bastions[i]
		}
	}
	return nil
}

func (a *application) recoverBastion() {
	if a.pendingAuth != nil {
		a.restore()
		return
	}
	if down := a.disconnectedBastion(); down != nil {
		name := down.Name
		a.operate("重新验证 "+name, func(ctx context.Context) (string, error) {
			return a.backend.ReconnectBastion(ctx, name)
		})
	}
}

func (a *application) selectedNode() string {
	i := a.nodeTable.CurrentIndex() - len(a.data.Bastions)
	if i >= 0 && i < len(a.data.Nodes) {
		return a.data.Nodes[i].Alias
	}
	return ""
}

func (a *application) selectNode(alias string) {
	for i, node := range a.data.Nodes {
		if node.Alias == alias {
			_ = a.nodeTable.SetCurrentIndex(len(a.data.Bastions) + i)
			break
		}
	}
}

func (a *application) showNodePanel(visible bool) {
	a.nodePanel.SetVisible(visible)
	if visible {
		_ = a.panelToggle.SetText("收起节点状态")
	} else {
		_ = a.panelToggle.SetText("展开节点状态")
	}
}

const unknownResultWarningText = "上一条操作结果未知。连接测试只确认能否连接，请先核查原操作。"

func (a *application) updateNodeDetail() {
	i := a.nodeTable.CurrentIndex()
	now := time.Now()
	selectedAlias := a.selectedNode()
	if a.pinnedDetail != "" && selectedAlias != a.pinnedAlias {
		a.pinnedAlias, a.pinnedDetail = "", ""
	}
	detail := ""
	if i >= 0 && i < len(a.data.Bastions) {
		b := a.data.Bastions[i]
		detail = "跳板机 " + b.Name
		if b.Connected && !b.ConnectedAt.IsZero() {
			detail += " · 已连接 " + formatUptime(b.ConnectedAt, now)
		}
		if b.Detail != "" && b.Detail != "connected" && b.Detail != "offline" {
			detail += " · " + b.Detail
		}
	} else if i -= len(a.data.Bastions); i >= 0 && i < len(a.data.Nodes) {
		n := a.data.Nodes[i]
		detail = n.Alias + " · " + connectionText(n)
		if (n.Connection == "connected" || n.Connection == "via-bastion") && !n.ConnectedAt.IsZero() {
			detail += " · 已连接 " + formatUptime(n.ConnectedAt, now)
		}
		if n.Bastion != "" {
			detail += " · 跳板机 " + n.Bastion
		}
		if n.Detail != "" && n.Detail != "bastion connected" && n.Detail != "bastion disconnected" && n.Access != "denied" {
			detail += "\r\n" + n.Detail
		}
		if !n.ProbeAt.IsZero() && (n.Connection == "connected" || n.Connection == "via-bastion") {
			detail += fmt.Sprintf("\r\n上次通过 %s · %.1fs", n.ProbeAt.Format("15:04:05"), n.ProbeTook.Seconds())
		}
		if n.Access != "denied" && n.Connection != "offline" {
			if n.GPUKnown && n.GPUTotal > 0 {
				line := "\r\n" + formatNodeGPUDetailLine(n)
				if n.GPUFromHost != "" {
					line += "（复用 " + n.GPUFromHost + "）"
				}
				if occ := gpuOccupancySummary(n); occ != "" && occ != "空闲" && occ != "无卡" && occ != "—" {
					line += "\r\n占用: " + occ
				}
				detail += line
			} else if n.GPUKnown && n.GPUTotal == 0 && !n.GPUUpdatedAt.IsZero() {
				line := fmt.Sprintf("\r\n无加速卡 · 更新 %s", n.GPUUpdatedAt.Format("15:04:05"))
				if n.GPUFromHost != "" {
					line += "（复用 " + n.GPUFromHost + "）"
				}
				detail += line
			} else if n.GPUError != "" {
				detail += "\r\n卡状态获取失败: " + n.GPUError
			}
		}
	}
	if a.pinnedDetail != "" && selectedAlias == a.pinnedAlias {
		if detail != "" {
			detail = a.pinnedDetail + "\r\n" + detail
		} else {
			detail = a.pinnedDetail
		}
	}
	detail = sanitizeWinText(detail)
	if a.actionDetail.Text() != detail {
		_ = a.actionDetail.SetText(detail)
	}
}

func (a *application) inspectActivity() {
	i := a.activity.CurrentIndex()
	if i < 0 || i >= len(a.data.Activity) {
		return
	}
	action := a.data.Activity[i]
	a.showNodePanel(true)
	a.selectNode(action.Alias)
	if action.Detail != "" || action.Result == "结果未知" {
		warning := action.Detail
		if warning == "" {
			warning = unknownResultWarningText
		}
		a.pinnedAlias = action.Alias
		a.pinnedDetail = warning
	} else {
		a.pinnedAlias, a.pinnedDetail = "", ""
	}
	a.updateNodeDetail()
}

func (a *application) operateNode(reconnect bool) {
	alias := a.selectedNode()
	if alias == "" {
		return
	}
	label, action := "测试连接", a.backend.TestNode
	if reconnect {
		label, action = "重连节点", a.backend.ReconnectNode
	}
	a.operate(label+" "+alias, func(ctx context.Context) (string, error) {
		return action(ctx, alias)
	})
}

func (a *application) deleteSelectedNode() {
	alias := a.selectedNode()
	if alias == "" || a.nodeBusy || a.state() != "running" {
		return
	}
	msg := fmt.Sprintf("确定删除节点「%s」？\n\n将从 config.toml 移除该节点（原文件自动备份为 config.toml.bak）并立即热更新生效。", alias)
	if walk.MsgBox(a.window, "删除节点", msg, walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
		return
	}
	a.pinnedAlias = ""
	a.pinnedDetail = ""
	a.operate("删除节点 "+alias, func(ctx context.Context) (string, error) {
		return a.backend.DeleteNode(ctx, alias)
	})
}

func (a *application) operate(label string, fn func(context.Context) (string, error)) {
	if a.nodeBusy || a.state() != "running" {
		return
	}
	a.nodeBusy = true
	setLabelTextNoLayout(a.actionResult, label+"…")
	a.updateActions()
	go func() {
		message, err := fn(a.ctx)
		a.dispatch(func() {
			a.nodeBusy = false
			a.refresh()
			if err != nil {
				message = err.Error()
			}
			text := label + ": " + message
			a.log(text)
			summary, _, _ := strings.Cut(text, "\n")
			setLabelTextNoLayout(a.actionResult, summary)
		})
	}()
}

func (a *application) checkMCP() {
	if a.checking || a.data.URL == "" || a.state() != "running" {
		return
	}
	url := a.data.URL
	a.checking = true
	setLabelTextNoLayout(a.health, "正在检查 MCP 接入…")
	a.updateActions()
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		defer cancel()
		summary, err := probeMCP(ctx, url)
		a.dispatch(func() {
			a.checking = false
			if url == a.data.URL {
				if err != nil {
					summary = "MCP 接入失败: " + err.Error()
				}
				setLabelTextNoLayout(a.health, summary)
				a.log(summary)
			}
			a.updateActions()
		})
	}()
}

func probeMCP(ctx context.Context, url string) (string, error) {
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	call := func(method string, result any) error {
		const metadata = "{\"io.modelcontextprotocol/protocolVersion\":\"" + mcpVersion + "\",\"io.modelcontextprotocol/clientInfo\":{\"name\":\"remote-mcp-desktop\",\"version\":\"1\"},\"io.modelcontextprotocol/clientCapabilities\":{}}"
		body := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"" + method + "\",\"params\":{\"_meta\":" + metadata + "}}"
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Mcp-Protocol-Version", mcpVersion)
		request.Header.Set("Mcp-Method", method)
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("%s 返回 HTTP %d", method, response.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		if err != nil {
			return err
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			if line, found := bytes.CutPrefix(line, []byte("data:")); found {
				data = bytes.TrimSpace(line)
				break
			}
		}
		var envelope struct {
			Result json.RawMessage
			Error  *struct {
				Message string
			}
		}
		if err = json.Unmarshal(data, &envelope); err != nil {
			return err
		}
		if envelope.Error != nil {
			return errors.New(envelope.Error.Message)
		}
		return json.Unmarshal(envelope.Result, result)
	}
	var discovery struct {
		Capabilities struct {
			Extensions map[string]json.RawMessage
		}
	}
	if err := call("server/discover", &discovery); err != nil {
		return "", err
	}
	var tools struct {
		Tools []struct{ Name string }
	}
	if err := call("tools/list", &tools); err != nil {
		return "", err
	}
	hasListHosts := false
	for _, tool := range tools.Tools {
		if tool.Name == "list_hosts" {
			hasListHosts = true
			break
		}
	}
	if !hasListHosts {
		return "", errors.New("tools/list 未包含 list_hosts 工具")
	}
	skills := "Skills 扩展未启用"
	if _, found := discovery.Capabilities.Extensions["io.modelcontextprotocol/skills"]; found {
		skills = "Skills 扩展已启用"
	}
	return fmt.Sprintf("本地 MCP 服务正常，已发现 %d 个工具（%s）。", len(tools.Tools), skills), nil
}

func (a *application) copy(text string) {
	if text != "" {
		if err := walk.Clipboard().SetText(text); err != nil {
			a.report("复制到剪贴板", err)
		}
	}
}

func (a *application) prompt(ctx context.Context, prompt string, echo bool) (string, error) {
	select {
	case a.promptGate <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-a.ctx.Done():
		return "", ErrPromptCanceled
	}
	type reply struct {
		value string
		err   error
	}
	answer := make(chan reply, 1)
	var finish sync.Once
	auth := &authentication{
		ctx: ctx, text: prompt, echo: echo, complete: func(value string, err error) {
			finish.Do(func() {
				<-a.promptGate
				answer <- reply{value, err}
			})
		},
	}
	a.dispatch(func() {
		if ctx.Err() != nil {
			auth.complete("", ctx.Err())
			return
		}
		a.pendingAuth = auth
		a.updateActions()
		if a.inTray && a.tray != nil {
			_ = a.tray.ShowInfo("Remote MCP", "节点等待密码或验证码")
			return
		}
		if win.IsIconic(a.window.Handle()) {
			a.reveal()
		}
		a.openPendingAuth()
	})
	select {
	case response := <-answer:
		return response.value, response.err
	case <-ctx.Done():
		a.dispatch(func() {
			if a.pendingAuth == auth && a.credentials != nil {
				a.credentials.Cancel()
			} else {
				a.finishAuth(auth, "", ctx.Err())
			}
		})
		return "", ctx.Err()
	case <-a.ctx.Done():
		auth.complete("", ErrPromptCanceled)
		return "", ErrPromptCanceled
	}
}

func (a *application) finishAuth(auth *authentication, value string, err error) {
	if a.pendingAuth == auth {
		a.pendingAuth = nil
		a.updateActions()
	}
	auth.complete(value, err)
}

func (a *application) openPendingAuth() {
	auth := a.pendingAuth
	if auth == nil || a.credentials != nil || a.inTray {
		return
	}
	if err := auth.ctx.Err(); err != nil {
		a.finishAuth(auth, "", err)
		return
	}
	value, err := a.promptDialog(auth.text, auth.echo)
	a.finishAuth(auth, value, err)
}

func (a *application) promptDialog(title string, echo bool) (string, error) {
	var dialog *walk.Dialog
	var entry *walk.LineEdit
	var confirm, cancel *walk.PushButton
	var entered string
	prompt := (Dialog{
		AssignTo: &dialog, Title: "连接认证", MinSize: Size{Width: 465}, Layout: VBox{},
		DefaultButton: &confirm, CancelButton: &cancel,
		Children: []Widget{
			Label{Text: title},
			LineEdit{AssignTo: &entry, PasswordMode: !echo},
			Label{
				Text:      "取消后 10 分钟内不再为它弹窗；菜单 服务 → 重新连接节点 可立即重试。",
				TextColor: walk.RGB(108, 117, 125),
			},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &confirm, Text: "确定", OnClicked: func() {
					entered = entry.Text()
					dialog.Accept()
				}},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dialog.Cancel() }},
			}},
		},
	})
	if err := prompt.Create(a.window); err != nil {
		return "", err
	}
	a.credentials = dialog
	defer func() { a.credentials = nil }()
	_ = entry.SetFocus()
	if dialog.Run() != walk.DlgCmdOK {
		return "", ErrPromptCanceled
	}
	return entered, nil
}

func (a *application) changePort() {
	current := a.backend.CurrentPort()
	var dlg *walk.Dialog
	var input *walk.LineEdit
	var accept, cancel *walk.PushButton
	var submitted string
	code, err := Dialog{
		AssignTo:      &dlg,
		Title:         "修改监听端口",
		DefaultButton: &accept,
		CancelButton:  &cancel,
		MinSize:       Size{Width: 340, Height: 145},
		Layout:        VBox{},
		Children: []Widget{
			Label{Text: fmt.Sprintf("当前端口：%d（修改后将写入 config.toml）", current)},
			LineEdit{AssignTo: &input, Text: strconv.Itoa(current), CueBanner: "1 - 65535"},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &accept, Text: "保存", OnClicked: func() {
					submitted = strings.TrimSpace(input.Text())
					dlg.Accept()
				}},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}.Run(a.window)
	if err != nil || code != walk.DlgCmdOK {
		return
	}
	port, err := strconv.Atoi(submitted)
	if err != nil || port < 1 || port > 65535 {
		a.report("修改监听端口", errors.New("请输入 1 到 65535 之间的有效端口号"))
		return
	}
	msg, err := a.backend.SetPort(port)
	if err != nil {
		a.report("修改监听端口", err)
		return
	}
	a.log(msg)
	answer := walk.MsgBox(a.window, "修改监听端口",
		fmt.Sprintf("%s\n\n是否立即重启应用使新端口生效？\n（重启后可在「工具」菜单一键重新安装到 Claude Code / Codex / Antigravity）", msg),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion)
	if answer == walk.DlgCmdYes {
		a.relaunchApp()
	}
}

func (a *application) refreshGPU() {
	if a.gpuRefreshing || a.state() != "running" {
		return
	}
	a.gpuRefreshing = true
	if a.gpuUsage != nil {
		a.gpuUsage.beginAllRefresh(a.data.Nodes)
	}
	setLabelTextNoLayout(a.actionResult, "刷新卡状态…")
	a.updateActions()
	go func() {
		message, err := a.backend.RefreshGPU(a.ctx)
		a.dispatch(func() {
			a.gpuRefreshing = false
			a.refresh()
			if a.gpuUsage != nil {
				a.gpuUsage.finishAllRefresh(message, err)
			}
			if err != nil {
				message = err.Error()
			}
			text := "刷新卡状态: " + message
			a.log(text)
			summary, _, _ := strings.Cut(text, "\n")
			setLabelTextNoLayout(a.actionResult, summary)
		})
	}()
}

func (a *application) changeGPUInterval() {
	current := a.backend.CurrentGPUPollInterval()
	var dlg *walk.Dialog
	var input *walk.LineEdit
	var accept, cancel *walk.PushButton
	var submitted string
	code, err := Dialog{
		AssignTo:      &dlg,
		Title:         "卡状态刷新间隔",
		DefaultButton: &accept,
		CancelButton:  &cancel,
		MinSize:       Size{Width: 370, Height: 160},
		Layout:        VBox{},
		Children: []Widget{
			Label{Text: fmt.Sprintf("当前设置：%s（默认 5 分钟，填 0 关闭自动刷新，立即生效）", formatGPUIntervalButton(current))},
			LineEdit{AssignTo: &input, Text: formatGPUIntervalInput(current), CueBanner: "分钟数（例如 5，填 0 关闭）"},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &accept, Text: "保存", OnClicked: func() {
					submitted = strings.TrimSpace(input.Text())
					dlg.Accept()
				}},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}.Run(a.window)
	if err != nil || code != walk.DlgCmdOK {
		return
	}
	seconds, err := parseGPUIntervalMinutes(submitted)
	if err != nil {
		a.report("卡状态刷新间隔", err)
		return
	}
	msg, err := a.backend.SetGPUPollInterval(seconds)
	if err != nil {
		a.report("卡状态刷新间隔", err)
		return
	}
	a.log(msg)
	setLabelTextNoLayout(a.actionResult, msg)
	a.refresh()
}

func (a *application) installClient(target, label string) {
	go func() {
		msg, err := a.backend.InstallClient(target)
		a.dispatch(func() {
			if err != nil {
				a.report("安装到 "+label, err)
				return
			}
			a.log(strings.ReplaceAll(msg, "\n", " | "))
			walk.MsgBox(a.window, "安装到 "+label, msg+"\n\n重启或刷新对应客户端即可生效。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		})
	}()
}
