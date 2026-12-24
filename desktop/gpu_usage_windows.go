//go:build windows

package desktop

import (
	"fmt"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

type gpuDetailEntry struct {
	Key       string
	CardLabel string
	VRAMText  string
	UserText  string
	Container string
	Process   string
	Detail    string
	Kind      string // "occupied", "free", "unknown"
}

type gpuUsageWindow struct {
	app            *application
	dialog         *walk.Dialog
	overviewLbl    *walk.Label
	statusLbl      *walk.Label
	onlyBusyNodes  *walk.CheckBox
	onlyBusyCards  *walk.CheckBox
	refreshNodeBtn *walk.PushButton
	refreshAllBtn  *walk.PushButton
	summaryTable   *walk.TableView
	detailHeader   *walk.Label
	detailTable    *walk.TableView
	cmdView        *walk.TextEdit

	summaryRows   rows
	detailRows    rows
	visibleNodes   []Node
	detailEntries  []gpuDetailEntry
	selectedAlias  string
	pendingFocus   string
	detailAlias    string
	detailNode     Node
	detailHasNode  bool
	detailOnlyBusy bool
	rendering      bool

	nodeRefreshing        bool
	lastStatusMsg         string
	waitingBgRefresh      bool
	bgRefreshBaseline     time.Time
	openRefreshBaseline   time.Time
	initialSummaryApplied bool
	initialDetailApplied  bool
	hidden                bool
	allowDestroy          bool
	closed                bool
}

func (a *application) openGPUUsage(focusAlias string) {
	if a.closing.Load() {
		return
	}
	if a.gpuUsage != nil && !a.gpuUsage.closed {
		w := a.gpuUsage
		hwnd := w.dialog.Handle()
		wasHidden := w.hidden || !win.IsWindowVisible(hwnd)
		if wasHidden {
			w.hidden = false
			if focusAlias != "" {
				w.rememberFocusAlias(a.data.Nodes, focusAlias)
			}
			w.render(a.data)
			w.bringToFront()
			w.ensureSelectionsApplied()
			w.triggerOpenRefresh()
			return
		}
		w.bringToFront()
		if focusAlias != "" {
			w.focusAlias(focusAlias)
		}
		return
	}

	w := &gpuUsageWindow{app: a}
	if err := w.build(); err != nil {
		a.report("打开卡占用监控", err)
		return
	}
	if a.icon != nil {
		_ = w.dialog.SetIcon(a.icon)
	}
	enableMinMaxButtons(w.dialog)
	w.attachLayoutSelectionFallback()
	// Hide on user close instead of disposing the walk.Dialog: disposing tears down
	// walk's layoutPerformer channels (close(done)) while layoutTree goroutines may
	// still be finishing, which can panic in a background goroutine.
	w.dialog.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if !w.allowDestroy && !a.closing.Load() {
			*canceled = true
			w.hidden = true
			w.dialog.Hide()
			return
		}
		w.closed = true
		w.hidden = true
		if a.gpuUsage == w {
			a.gpuUsage = nil
		}
	})

	a.gpuUsage = w
	if focusAlias != "" {
		w.rememberFocusAlias(a.data.Nodes, focusAlias)
	}
	w.render(a.data)
	w.dialog.Show()
	w.positionNearMain()
	w.ensureSelectionsApplied()
	w.bringToFront()
	w.triggerOpenRefresh()
}

func (w *gpuUsageWindow) bringToFront() {
	if w == nil || w.closed || w.dialog == nil {
		return
	}
	hwnd := w.dialog.Handle()
	if hwnd == 0 {
		return
	}
	_ = win.ReleaseCapture()
	if win.IsIconic(hwnd) {
		win.ShowWindow(hwnd, win.SW_RESTORE)
	} else if !win.IsWindowVisible(hwnd) {
		win.ShowWindow(hwnd, win.SW_SHOW)
	}
	win.SetWindowPos(hwnd, win.HWND_TOP, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE)
	_ = w.dialog.BringToTop()
	_ = w.dialog.Activate()
	win.SetForegroundWindow(hwnd)
}

func enableMinMaxButtons(dlg *walk.Dialog) {
	if dlg == nil {
		return
	}
	hwnd := dlg.Handle()
	if hwnd == 0 {
		return
	}
	style := win.GetWindowLong(hwnd, win.GWL_STYLE)
	style |= win.WS_MINIMIZEBOX | win.WS_MAXIMIZEBOX
	win.SetWindowLong(hwnd, win.GWL_STYLE, style)
	win.SetWindowPos(hwnd, 0, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
}

func clampRectToWorkArea(r, work walk.Rectangle) walk.Rectangle {
	if work.Width <= 0 || work.Height <= 0 {
		return r
	}
	if r.Width > work.Width {
		r.Width = work.Width
	}
	if r.Height > work.Height {
		r.Height = work.Height
	}
	if r.X+r.Width > work.X+work.Width {
		r.X = work.X + work.Width - r.Width
	}
	if r.X < work.X {
		r.X = work.X
	}
	if r.Y+r.Height > work.Y+work.Height {
		r.Y = work.Y + work.Height - r.Height
	}
	if r.Y < work.Y {
		r.Y = work.Y
	}
	return r
}

func (w *gpuUsageWindow) positionNearMain() {
	if w.dialog == nil || w.closed {
		return
	}
	desired := w.dialog.SizeFrom96DPI(walk.Size{Width: 940, Height: 640})
	curBounds := w.dialog.BoundsPixels()
	target := walk.Rectangle{X: curBounds.X, Y: curBounds.Y, Width: desired.Width, Height: desired.Height}
	refHWND := w.dialog.Handle()
	centeredOnOwner := false
	if w.app != nil && w.app.window != nil && w.app.window.Visible() && !win.IsIconic(w.app.window.Handle()) {
		ownerBounds := w.app.window.BoundsPixels()
		// Offset slightly rather than nesting completely inside MainWindow so the
		// two top-level windows remain visually distinguishable when switching.
		target.X = ownerBounds.X + 44
		target.Y = ownerBounds.Y + 40
		refHWND = w.app.window.Handle()
		centeredOnOwner = true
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
		if !centeredOnOwner {
			target.X = work.X + (work.Width-target.Width)/2
			target.Y = work.Y + (work.Height-target.Height)/2
		}
		target = clampRectToWorkArea(target, work)
	}
	_ = w.dialog.SetBoundsPixels(target)
}

func (w *gpuUsageWindow) attachLayoutSelectionFallback() {
	if w.summaryTable != nil {
		w.summaryTable.SizeChanged().Attach(func() {
			if w.closed || w.initialSummaryApplied || w.summaryTable == nil || !win.IsWindowVisible(w.summaryTable.Handle()) {
				return
			}
			if sz := w.summaryTable.SizePixels(); sz.Width <= 0 || sz.Height <= 0 {
				return
			}
			w.initialSummaryApplied = true
			if len(w.visibleNodes) > 0 {
				w.ensureSelectionsApplied()
			}
		})
	}
	if w.detailTable != nil {
		w.detailTable.SizeChanged().Attach(func() {
			if w.closed || w.initialDetailApplied || w.detailTable == nil || !win.IsWindowVisible(w.detailTable.Handle()) {
				return
			}
			if sz := w.detailTable.SizePixels(); sz.Width <= 0 || sz.Height <= 0 {
				return
			}
			w.initialDetailApplied = true
			if len(w.detailEntries) > 0 {
				w.ensureSelectionsApplied()
			}
		})
	}
}

func (w *gpuUsageWindow) ensureSelectionsApplied() {
	if w == nil || w.closed || w.hidden || w.summaryTable == nil {
		return
	}
	summaryIdx := w.selectedSummaryIndex()
	if summaryIdx < 0 && len(w.visibleNodes) > 0 {
		summaryIdx = 0
		w.selectedAlias = w.visibleNodes[0].Alias
	}
	prevRendering := w.rendering
	w.rendering = true
	if summaryIdx >= 0 && summaryIdx < len(w.visibleNodes) && w.summaryTable.CurrentIndex() != summaryIdx {
		_ = w.summaryTable.SetCurrentIndex(summaryIdx)
	}
	if w.detailTable != nil && len(w.detailEntries) > 0 {
		detailIdx := w.detailTable.CurrentIndex()
		if detailIdx < 0 || detailIdx >= len(w.detailEntries) {
			detailIdx = 0
		}
		if w.detailTable.CurrentIndex() != detailIdx {
			_ = w.detailTable.SetCurrentIndex(detailIdx)
		}
	}
	w.rendering = prevRendering
	w.onDetailSelectionChanged()
	w.updateButtons()
}

func (w *gpuUsageWindow) close() {
	if w == nil || w.closed || w.dialog == nil {
		return
	}
	w.allowDestroy = true
	w.closed = true
	w.hidden = true
	if w.app != nil && w.app.gpuUsage == w {
		w.app.gpuUsage = nil
	}
	w.dialog.Close(walk.DlgCmdClose)
}

func (w *gpuUsageWindow) build() error {
	return (Dialog{
		AssignTo: &w.dialog,
		Title:    "卡占用监控 — Remote MCP",
		Size:     Size{Width: 940, Height: 640},
		MinSize:  Size{Width: 740, Height: 480},
		Layout:   VBox{},
		Children: []Widget{
			Label{AssignTo: &w.overviewLbl, Text: " ", Font: Font{PointSize: 9, Bold: true}, EllipsisMode: EllipsisEnd},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				CheckBox{
					AssignTo: &w.onlyBusyNodes,
					Text:     "仅看有占用节点",
					OnCheckedChanged: func() {
						if w.rendering {
							return
						}
						w.pendingFocus = ""
						w.render(w.app.data)
					},
				},
				CheckBox{
					AssignTo: &w.onlyBusyCards,
					Text:     "仅看占用卡",
					OnCheckedChanged: func() {
						if w.rendering {
							return
						}
						w.renderDetail()
					},
				},
				HSpacer{},
				PushButton{
					AssignTo:  &w.refreshNodeBtn,
					Text:      "刷新选中节点",
					OnClicked: w.refreshSelectedNode,
				},
				PushButton{
					AssignTo: &w.refreshAllBtn,
					Text:     "刷新全部",
					OnClicked: func() {
						w.app.refreshGPU()
					},
				},
			}},
			Label{AssignTo: &w.statusLbl, Text: " ", TextColor: walk.RGB(108, 117, 125), EllipsisMode: EllipsisEnd},
			VSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Label{Text: "节点占用汇总（点击或上下键切换节点查看下方各卡占用明细）"},
					TableView{
						AssignTo:            &w.summaryTable,
						Model:               &w.summaryRows,
						MinSize:             Size{Height: 165},
						LastColumnStretched: true,
						Columns: []TableViewColumn{
							{Title: "节点", Width: 130},
							{Title: "类型", Width: 56},
							{Title: "候选/总数", Width: 96, StyleCell: w.styleSummaryAvail},
							{Title: "更新时间", Width: 76},
							{Title: "占用与状态汇总", Width: 350, StyleCell: w.styleSummaryUsers},
						},
						OnCurrentIndexChanged: w.onSummarySelectionChanged,
						OnKeyDown: func(key walk.Key) {
							if isTableNavKey(key) && w.app != nil {
								w.app.dispatch(func() {
									if !w.closed && !w.hidden {
										syncTableSelectionFromWin32(w.summaryTable)
									}
								})
							}
						},
						OnKeyUp: func(key walk.Key) {
							if isTableNavKey(key) && !w.closed && !w.hidden {
								syncTableSelectionFromWin32(w.summaryTable)
							}
						},
					},
				}},
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Label{AssignTo: &w.detailHeader, Text: "卡占用明细", EllipsisMode: EllipsisEnd},
					TableView{
						AssignTo:            &w.detailTable,
						Model:               &w.detailRows,
						MinSize:             Size{Height: 185},
						LastColumnStretched: true,
						Columns: []TableViewColumn{
							{Title: "卡号", Width: 68},
							{Title: "显存占用", Width: 168},
							{Title: "占用用户", Width: 135, StyleCell: w.styleDetailUser},
							{Title: "容器", Width: 195},
							{Title: "进程 / PID", Width: 260},
						},
						OnCurrentIndexChanged: w.onDetailSelectionChanged,
						OnKeyDown: func(key walk.Key) {
							if isTableNavKey(key) && w.app != nil {
								w.app.dispatch(func() {
									if !w.closed && !w.hidden {
										syncTableSelectionFromWin32(w.detailTable)
									}
								})
							}
						},
						OnKeyUp: func(key walk.Key) {
							if isTableNavKey(key) && !w.closed && !w.hidden {
								syncTableSelectionFromWin32(w.detailTable)
							}
						},
					},
					TextEdit{
						AssignTo: &w.cmdView,
						ReadOnly: true,
						VScroll:  true,
						MinSize:  Size{Height: 44},
						MaxSize:  Size{Height: 54},
					},
				}},
			}},
		},
	}).Create(nil)
}

func sanitizeStatusText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func latestGPUUpdatedAt(nodes []Node) time.Time {
	var latest time.Time
	for _, n := range nodes {
		if n.GPUUpdatedAt.After(latest) {
			latest = n.GPUUpdatedAt
		}
	}
	return latest
}

func (w *gpuUsageWindow) beginAllRefresh(nodes []Node) {
	if w == nil || w.closed {
		return
	}
	w.waitingBgRefresh = false
	w.bgRefreshBaseline = time.Time{}
	w.openRefreshBaseline = latestGPUUpdatedAt(nodes)
	w.lastStatusMsg = ""
}

func (w *gpuUsageWindow) triggerOpenRefresh() {
	if w.closed || w.app == nil {
		return
	}
	if w.app.state() != "running" {
		w.updateStatusLine()
		return
	}
	if w.app.gpuRefreshing {
		w.updateButtons()
		return
	}
	w.app.refreshGPU()
}

func (w *gpuUsageWindow) finishAllRefresh(message string, err error) {
	if w == nil || w.closed {
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "正在刷新中") {
			var currentLatest time.Time
			if w.app != nil {
				currentLatest = latestGPUUpdatedAt(w.app.data.Nodes)
			}
			if currentLatest.After(w.openRefreshBaseline) {
				w.waitingBgRefresh = false
				w.bgRefreshBaseline = time.Time{}
				w.lastStatusMsg = ""
			} else {
				w.waitingBgRefresh = true
				w.bgRefreshBaseline = currentLatest
				w.lastStatusMsg = "后台正在刷新卡状态，完成后将自动更新"
			}
		} else {
			w.waitingBgRefresh = false
			w.bgRefreshBaseline = time.Time{}
			w.lastStatusMsg = "刷新失败: " + sanitizeStatusText(err.Error())
		}
	} else {
		w.waitingBgRefresh = false
		w.bgRefreshBaseline = time.Time{}
		if message != "" {
			w.lastStatusMsg = "已刷新: " + sanitizeStatusText(message)
		}
	}
	w.updateButtons()
}

func (w *gpuUsageWindow) refreshSelectedNode() {
	if w.closed || w.nodeRefreshing || w.app == nil || w.app.gpuRefreshing || w.app.state() != "running" {
		return
	}
	alias := w.currentSelectedAlias()
	if alias == "" {
		return
	}
	w.nodeRefreshing = true
	w.waitingBgRefresh = false
	w.bgRefreshBaseline = time.Time{}
	w.lastStatusMsg = "正在刷新节点 " + alias + "…"
	w.updateButtons()
	go func() {
		// Use the application lifetime context rather than a per-window cancel context:
		// canceling mid-openSession on a hop node would close the shared bastion SSH link.
		msg, err := w.app.backend.RefreshNodeGPU(w.app.ctx, alias)
		w.app.dispatch(func() {
			w.app.refresh()
			if err != nil {
				w.app.log("刷新节点卡状态 " + alias + ": " + err.Error())
			} else {
				w.app.log("刷新节点卡状态 " + alias + ": " + msg)
			}
			if w.closed {
				return
			}
			w.nodeRefreshing = false
			if err != nil {
				w.lastStatusMsg = "刷新 " + alias + " 失败: " + sanitizeStatusText(err.Error())
			} else {
				w.lastStatusMsg = "已刷新: " + sanitizeStatusText(msg)
			}
			w.updateButtons()
		})
	}()
}

func (w *gpuUsageWindow) rememberFocusAlias(nodes []Node, alias string) string {
	target := resolveGPUFocusAlias(nodes, alias)
	w.selectedAlias = target
	w.pendingFocus = target
	return target
}

func (w *gpuUsageWindow) findVisibleNodeIndex(alias string) int {
	if alias == "" {
		return -1
	}
	for i, n := range w.visibleNodes {
		if n.Alias == alias {
			return i
		}
	}
	return -1
}

func (w *gpuUsageWindow) focusAlias(alias string) {
	if w.closed || alias == "" {
		return
	}
	var nodes []Node
	if w.app != nil {
		nodes = w.app.data.Nodes
	}
	target := w.rememberFocusAlias(nodes, alias)
	if w.summaryTable == nil {
		return
	}
	if idx := w.findVisibleNodeIndex(target); idx >= 0 {
		w.pendingFocus = ""
		w.selectedAlias = w.visibleNodes[idx].Alias
		prevRendering := w.rendering
		w.rendering = true
		if w.summaryTable.CurrentIndex() != idx {
			_ = w.summaryTable.SetCurrentIndex(idx)
		}
		w.rendering = prevRendering
		w.renderDetail()
		w.updateButtons()
		return
	}
	// If filtered out by "仅看有占用节点", clear the filter so the user sees the requested node.
	if w.onlyBusyNodes != nil && w.onlyBusyNodes.Checked() {
		prevRendering := w.rendering
		w.rendering = true
		w.onlyBusyNodes.SetChecked(false)
		w.rendering = prevRendering
		if w.app != nil {
			w.render(w.app.data)
		}
	}
}

func (w *gpuUsageWindow) tableSelectedAlias() string {
	if w.summaryTable == nil {
		return ""
	}
	idx := w.summaryTable.CurrentIndex()
	if idx >= 0 && idx < len(w.visibleNodes) {
		return w.visibleNodes[idx].Alias
	}
	return ""
}

func (w *gpuUsageWindow) selectedSummaryIndex() int {
	if w.summaryTable != nil {
		if idx := w.summaryTable.CurrentIndex(); idx >= 0 && idx < len(w.visibleNodes) {
			return idx
		}
	}
	if w.selectedAlias != "" {
		return w.findVisibleNodeIndex(w.selectedAlias)
	}
	return -1
}

func (w *gpuUsageWindow) currentSelectedAlias() string {
	if idx := w.selectedSummaryIndex(); idx >= 0 && idx < len(w.visibleNodes) {
		return w.visibleNodes[idx].Alias
	}
	return ""
}

func resolveNextSummarySelection(allNodes, visibleNodes []Node, currentAlias, selectedAlias, pendingFocus string) (idx int, nextSelected, nextPending string) {
	if len(visibleNodes) == 0 {
		return -1, selectedAlias, pendingFocus
	}
	find := func(alias string) int {
		if alias == "" {
			return -1
		}
		target := resolveGPUFocusAlias(allNodes, alias)
		for i, n := range visibleNodes {
			if n.Alias == target {
				return i
			}
		}
		return -1
	}
	if pendingFocus != "" {
		if i := find(pendingFocus); i >= 0 {
			return i, visibleNodes[i].Alias, ""
		}
	}
	keep := currentAlias
	if keep == "" {
		keep = selectedAlias
	}
	if i := find(keep); i >= 0 {
		return i, visibleNodes[i].Alias, pendingFocus
	}
	return 0, visibleNodes[0].Alias, pendingFocus
}

func selectDetailEntryIndex(entries []gpuDetailEntry, prevKey, prevCardLabel string, prevIdx int) int {
	if len(entries) == 0 {
		return -1
	}
	if prevKey != "" {
		for i, e := range entries {
			if e.Key == prevKey {
				return i
			}
		}
	}
	if prevCardLabel != "" {
		for i, e := range entries {
			if e.CardLabel == prevCardLabel {
				return i
			}
		}
	}
	if prevIdx >= 0 && prevIdx < len(entries) {
		return prevIdx
	}
	return 0
}

func (w *gpuUsageWindow) render(status Status) {
	if w == nil || w.closed || w.hidden || w.summaryTable == nil {
		return
	}
	if w.waitingBgRefresh {
		if status.State != "running" || latestGPUUpdatedAt(status.Nodes).After(w.bgRefreshBaseline) {
			w.waitingBgRefresh = false
			w.bgRefreshBaseline = time.Time{}
			w.lastStatusMsg = ""
		}
	}
	prevCurrent := w.tableSelectedAlias()
	onlyBusy := w.onlyBusyNodes != nil && w.onlyBusyNodes.Checked()
	allNodes := gpuSummaryNodes(status.Nodes, false)
	filtered := gpuSummaryNodes(status.Nodes, onlyBusy)
	unknownCount := countUnknownGPUNodes(status.Nodes)
	w.visibleNodes = filtered

	setLabelTextNoLayout(w.overviewLbl, formatGPUOverviewWithUnknown(allNodes, unknownCount))

	tableRows := make([][]string, 0, len(filtered))
	for _, n := range filtered {
		vendor := gpuVendorLabel(n.GPUVendor)
		if vendor == "" {
			vendor = "—"
		}
		availText := formatSummaryCardRatio(n)
		updated := "—"
		if !n.GPUUpdatedAt.IsZero() {
			updated = n.GPUUpdatedAt.Format("15:04:05")
		}
		tableRows = append(tableRows, []string{
			n.Alias,
			vendor,
			availText,
			updated,
			gpuOccupancySummary(n),
		})
	}
	if len(tableRows) == 0 {
		msg := "暂无有卡节点数据（请等待刷新或点击「刷新全部」）"
		if status.State != "running" {
			msg = "服务未启动"
		} else if onlyBusy && (len(allNodes) > 0 || unknownCount > 0) {
			if unknownCount > 0 {
				msg = fmt.Sprintf("未发现占用，另有 %d 台状态未知", unknownCount)
			} else {
				msg = "未发现占用（所有已探测有卡节点均无在跑进程）"
			}
		} else if unknownCount > 0 {
			msg = fmt.Sprintf("暂无已探测的有卡节点（%d 台状态未知）", unknownCount)
		}
		tableRows = append(tableRows, []string{msg, "", "", "", ""})
	}

	selectedIdx, nextSelected, nextPending := resolveNextSummarySelection(status.Nodes, filtered, prevCurrent, w.selectedAlias, w.pendingFocus)
	w.selectedAlias = nextSelected
	w.pendingFocus = nextPending

	prevRendering := w.rendering
	w.rendering = true
	if w.summaryRows.set(tableRows) {
		forceTableRepaint(w.summaryTable)
	}
	if selectedIdx >= 0 && selectedIdx < len(filtered) {
		if w.summaryTable.CurrentIndex() != selectedIdx {
			_ = w.summaryTable.SetCurrentIndex(selectedIdx)
		}
	} else if w.summaryTable.CurrentIndex() != -1 {
		_ = w.summaryTable.SetCurrentIndex(-1)
	}
	w.rendering = prevRendering

	onlyBusyCards := w.onlyBusyCards != nil && w.onlyBusyCards.Checked()
	if w.needsDetailRender(selectedIdx, onlyBusyCards) {
		w.renderDetail()
	}
	w.updateButtons()
}

func (w *gpuUsageWindow) needsDetailRender(selectedIdx int, onlyBusyCards bool) bool {
	if selectedIdx < 0 || selectedIdx >= len(w.visibleNodes) {
		return w.detailHasNode || w.detailAlias != ""
	}
	node := w.visibleNodes[selectedIdx]
	if !w.detailHasNode || w.detailAlias != node.Alias || w.detailOnlyBusy != onlyBusyCards {
		return true
	}
	return !reflect.DeepEqual(w.detailNode, node)
}

func (w *gpuUsageWindow) onSummarySelectionChanged() {
	if w.closed || w.hidden || w.rendering {
		return
	}
	w.pendingFocus = ""
	w.selectedAlias = w.tableSelectedAlias()
	w.renderDetail()
	w.updateButtons()
}

func (w *gpuUsageWindow) renderDetail() {
	if w == nil || w.closed || w.hidden || w.detailTable == nil {
		return
	}
	idx := w.selectedSummaryIndex()
	onlyBusy := w.onlyBusyCards != nil && w.onlyBusyCards.Checked()
	if idx < 0 || idx >= len(w.visibleNodes) {
		w.detailAlias = ""
		w.detailNode = Node{}
		w.detailHasNode = false
		w.detailOnlyBusy = onlyBusy
		w.detailEntries = nil
		setLabelTextNoLayout(w.detailHeader, "卡占用明细（请在上方选择一个节点）")
		prevRendering := w.rendering
		w.rendering = true
		if w.detailRows.set([][]string{{"—", "—", "未选择节点", "—", "—"}}) {
			forceTableRepaint(w.detailTable)
		}
		if w.detailTable.CurrentIndex() != -1 {
			_ = w.detailTable.SetCurrentIndex(-1)
		}
		w.rendering = prevRendering
		if w.cmdView != nil && w.cmdView.Text() != "" {
			_ = w.cmdView.SetText("")
		}
		return
	}
	node := w.visibleNodes[idx]
	sameNode := w.detailAlias == node.Alias
	prevDetailIdx := -1
	prevKey := ""
	prevCardLabel := ""
	if sameNode {
		prevDetailIdx = w.detailTable.CurrentIndex()
		if prevDetailIdx >= 0 && prevDetailIdx < len(w.detailEntries) {
			prevKey = w.detailEntries[prevDetailIdx].Key
			prevCardLabel = w.detailEntries[prevDetailIdx].CardLabel
		}
	}

	header := formatGPUDetailHeader(node)
	setLabelTextNoLayout(w.detailHeader, header)

	entries := gpuDetailRows(node, onlyBusy)
	w.detailAlias = node.Alias
	w.detailNode = node
	w.detailHasNode = true
	w.detailOnlyBusy = onlyBusy
	w.detailEntries = entries

	targetIdx := -1
	if len(entries) > 0 {
		if sameNode {
			targetIdx = selectDetailEntryIndex(entries, prevKey, prevCardLabel, prevDetailIdx)
		} else {
			targetIdx = 0
		}
	}

	rowsData := make([][]string, 0, len(entries))
	for _, e := range entries {
		rowsData = append(rowsData, []string{e.CardLabel, e.VRAMText, e.UserText, e.Container, e.Process})
	}
	if len(rowsData) == 0 {
		rowsData = append(rowsData, emptyGPUDetailPlaceholder(node, onlyBusy))
	}

	prevRendering := w.rendering
	w.rendering = true
	if w.detailRows.set(rowsData) {
		forceTableRepaint(w.detailTable)
	}
	if targetIdx >= 0 && targetIdx < len(entries) {
		if w.detailTable.CurrentIndex() != targetIdx {
			_ = w.detailTable.SetCurrentIndex(targetIdx)
		}
	} else if w.detailTable.CurrentIndex() != -1 {
		_ = w.detailTable.SetCurrentIndex(-1)
	}
	w.rendering = prevRendering
	w.onDetailSelectionChanged()
}

func (w *gpuUsageWindow) onDetailSelectionChanged() {
	if w.closed || w.hidden || w.rendering || w.cmdView == nil {
		return
	}
	idx := w.detailTable.CurrentIndex()
	text := ""
	if idx >= 0 && idx < len(w.detailEntries) {
		text = sanitizeWinText(w.detailEntries[idx].Detail)
	}
	if w.cmdView.Text() != text {
		_ = w.cmdView.SetText(text)
	}
}

func (w *gpuUsageWindow) updateButtons() {
	if w == nil || w.closed || w.hidden {
		return
	}
	running := w.app != nil && w.app.state() == "running"
	busy := w.nodeRefreshing || (w.app != nil && w.app.gpuRefreshing)
	if w.refreshAllBtn != nil {
		w.refreshAllBtn.SetEnabled(running && !busy && len(w.app.data.Nodes) > 0)
	}
	if w.refreshNodeBtn != nil {
		w.refreshNodeBtn.SetEnabled(running && !busy && w.currentSelectedAlias() != "")
	}
	w.updateStatusLine()
}

func (w *gpuUsageWindow) updateStatusLine() {
	if w == nil || w.closed || w.hidden || w.statusLbl == nil || w.app == nil {
		return
	}
	var text string
	switch {
	case w.app.state() != "running":
		text = "MCP 服务未启动"
	case w.app.gpuRefreshing:
		text = "正在刷新全部节点卡状态与占用用户…"
	case w.nodeRefreshing:
		text = w.lastStatusMsg
	default:
		interval := formatGPUIntervalButton(w.app.data.GPUPollSeconds)
		text = "自动刷新：" + interval
		if w.lastStatusMsg != "" {
			text += " · " + w.lastStatusMsg
		}
	}
	setLabelTextNoLayout(w.statusLbl, text)
}

// setLabelTextNoLayout updates an EllipsisEnd walk.Label directly via WM_SETTEXT
// without invoking walk's RequestLayout() async goroutine pipeline on every click/tick.
func setLabelTextNoLayout(lbl *walk.Label, text string) {
	if lbl == nil || lbl.IsDisposed() {
		return
	}
	text = sanitizeWinText(text)
	if lbl.Text() == text {
		return
	}
	ptr, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	hwnd := lbl.Handle()
	if hwnd == 0 {
		return
	}
	win.SendMessage(hwnd, win.WM_SETTEXT, 0, uintptr(unsafe.Pointer(ptr)))
	if child := win.GetWindow(hwnd, win.GW_CHILD); child != 0 {
		win.SendMessage(child, win.WM_SETTEXT, 0, uintptr(unsafe.Pointer(ptr)))
		win.InvalidateRect(child, nil, true)
	}
	runtime.KeepAlive(ptr)
	_ = lbl.Invalidate()
}

// forceTableRepaint works around walk.TableView's LVSICF_NOINVALIDATEALL flag on
// LVM_SETITEMCOUNT, ensuring virtual ListView rows visually repaint immediately.
func forceTableRepaint(tv *walk.TableView) {
	if tv == nil || tv.IsDisposed() {
		return
	}
	hwnd := tv.Handle()
	if hwnd == 0 {
		return
	}
	win.RedrawWindow(hwnd, nil, 0, win.RDW_INVALIDATE|win.RDW_ERASE|win.RDW_ALLCHILDREN)
}

func isTableNavKey(key walk.Key) bool {
	switch key {
	case walk.KeyUp, walk.KeyDown, walk.KeyPrior, walk.KeyNext, walk.KeyHome, walk.KeyEnd:
		return true
	default:
		return false
	}
}

// syncTableSelectionFromWin32 keeps walk.TableView.CurrentIndex in sync after
// keyboard navigation (walk's LVN_ITEMCHANGED handler ignores arrow keys).
func syncTableSelectionFromWin32(tv *walk.TableView) {
	if tv == nil || tv.IsDisposed() {
		return
	}
	hwnd := tv.Handle()
	if hwnd == 0 {
		return
	}
	// Prefer the normal (last) SysListView32 child which actually holds keyboard focus.
	sel := -1
	for child := win.GetWindow(hwnd, win.GW_CHILD); child != 0; child = win.GetWindow(child, win.GW_HWNDNEXT) {
		if idx := int(int32(win.SendMessage(child, win.LVM_GETNEXTITEM, ^uintptr(0), win.LVNI_SELECTED))); idx >= 0 {
			sel = idx
		}
	}
	if sel < 0 {
		return
	}
	if model := tv.TableModel(); model != nil && sel >= model.RowCount() {
		return
	}
	if tv.CurrentIndex() != sel {
		_ = tv.SetCurrentIndex(sel)
	}
}

func (w *gpuUsageWindow) styleSummaryAvail(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(w.summaryRows.items) || len(w.summaryRows.items[row]) <= 2 {
		return
	}
	text := w.summaryRows.items[row][2]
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

func (w *gpuUsageWindow) styleSummaryUsers(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(w.summaryRows.items) || len(w.summaryRows.items[row]) <= 4 {
		return
	}
	text := w.summaryRows.items[row][4]
	switch {
	case text == "空闲":
		style.TextColor = walk.RGB(22, 114, 53)
	case strings.HasPrefix(text, "获取失败"):
		style.TextColor = walk.RGB(173, 41, 47)
	case strings.Contains(text, "未识别") || strings.Contains(text, "未知") || strings.Contains(text, "未查") || strings.Contains(text, "过期"):
		style.TextColor = walk.RGB(154, 103, 0)
	case text == "" || text == "—" || text == "无卡":
		style.TextColor = walk.RGB(108, 117, 125)
	default:
		style.TextColor = walk.RGB(24, 78, 138)
	}
}

func (w *gpuUsageWindow) styleDetailUser(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(w.detailEntries) {
		return
	}
	switch w.detailEntries[row].Kind {
	case "free":
		style.TextColor = walk.RGB(22, 114, 53)
	case "unknown":
		style.TextColor = walk.RGB(154, 103, 0)
	case "occupied":
		style.TextColor = walk.RGB(24, 78, 138)
	}
}

func resolveGPUFocusAlias(nodes []Node, alias string) string {
	present := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		present[n.Alias] = true
	}
	for _, n := range nodes {
		if n.Alias == alias && n.GPUFromHost != "" && present[n.GPUFromHost] {
			return n.GPUFromHost
		}
	}
	return alias
}

func desktopUnknownReasonLabel(reason string) string {
	switch reason {
	case "process_probe_incomplete":
		return "进程探测失败"
	case "stale_gpu":
		return "卡数据已过期"
	case "unmapped_process":
		return "存在未归属进程"
	case "lease_unknown":
		return "租约同步失败"
	case "lease_stale":
		return "租约已过期"
	case "lease_unchecked":
		return "租约未查"
	default:
		return "状态未知"
	}
}

func desktopCardUnknownReason(node Node, card GPUCard) string {
	if card.UnknownReason != "" {
		return desktopUnknownReasonLabel(card.UnknownReason)
	}
	switch {
	case node.GPUProcessIncomplete:
		return "进程探测失败"
	case node.GPUFreshness == "stale":
		return "卡数据已过期"
	case card.LeaseState == "unknown" || (card.LeaseState == "" && node.GPULeaseState == "unknown"):
		return "租约同步失败"
	case card.LeaseState == "stale" || (card.LeaseState == "" && node.GPULeaseState == "stale"):
		return "租约已过期"
	case card.LeaseState == "unchecked" || (card.LeaseState == "" && node.GPULeaseState == "unchecked"):
		return "租约未查"
	default:
		return "状态未知"
	}
}

func desktopNodeUnknownReason(node Node) string {
	switch {
	case node.GPUProcessIncomplete:
		return "进程探测失败"
	case node.GPUFreshness == "stale":
		return "卡数据已过期"
	case node.GPULeaseState == "unknown":
		return "租约同步失败"
	case node.GPULeaseState == "stale":
		return "租约已过期"
	case node.GPULeaseState == "unchecked":
		return "租约未查"
	}
	for _, c := range node.GPUCards {
		if c.UnknownReason != "" {
			return desktopUnknownReasonLabel(c.UnknownReason)
		}
		if c.LeaseState == "unknown" || c.LeaseState == "stale" || c.LeaseState == "unchecked" {
			return desktopCardUnknownReason(node, c)
		}
	}
	return "状态未知"
}

// desktopNodeCardCounts returns unified (candidate, blocked, unknown) card counts for a node.
// When populated by desktopBackend via evaluateHostGPU, it mirrors MCP fleet_status exactly.
func desktopNodeCardCounts(n Node) (candidate, blocked, unknown int) {
	if !n.GPUKnown || n.GPUTotal <= 0 {
		return 0, 0, 0
	}
	if n.GPUTruthEvaluated {
		if n.GPUCandidateCount+n.GPUBlockedCount+n.GPUUnknownCount == n.GPUTotal {
			return n.GPUCandidateCount, n.GPUBlockedCount, n.GPUUnknownCount
		}
	}
	if len(n.GPUCards) == n.GPUTotal {
		cardHasProc := map[int]bool{}
		hasUnmapped := false
		for _, p := range n.GPUProcesses {
			if len(p.Cards) == 0 {
				hasUnmapped = true
				continue
			}
			for _, idx := range p.Cards {
				cardHasProc[idx] = true
			}
		}
		for _, c := range n.GPUCards {
			if c.State == "candidate" {
				candidate++
				continue
			}
			if c.State == "blocked" {
				blocked++
				continue
			}
			if c.State == "unknown" {
				unknown++
				continue
			}
			ls := c.LeaseState
			if ls == "" {
				ls = n.GPULeaseState
			}
			hasBlockingLease := ls == "active" || ls == "cleanup_pending"
			hasActive := cardHasProc[c.Index] || !c.Free
			isUnknown := n.GPUProcessIncomplete || n.GPUFreshness == "stale" || hasUnmapped || ls == "unknown" || ls == "stale" || ls == "unchecked"
			switch {
			case hasBlockingLease || hasActive:
				blocked++
			case isUnknown:
				unknown++
			default:
				candidate++
			}
		}
		return candidate, blocked, unknown
	}
	ls := n.GPULeaseState
	if n.GPUProcessIncomplete || n.GPUFreshness == "stale" || ls == "unknown" || ls == "stale" || ls == "unchecked" {
		return 0, 0, n.GPUTotal
	}
	avail := n.GPUAvailable
	if avail < 0 {
		avail = 0
	}
	if avail > n.GPUTotal {
		avail = n.GPUTotal
	}
	return avail, n.GPUTotal - avail, 0
}

func formatSummaryCardRatio(n Node) string {
	if !n.GPUKnown || n.GPUTotal <= 0 {
		return "—"
	}
	cand, blk, unk := desktopNodeCardCounts(n)
	if unk > 0 {
		if cand == 0 && blk == 0 {
			return fmt.Sprintf("未知/%d", n.GPUTotal)
		}
		return fmt.Sprintf("%d/%d (未知%d)", cand, n.GPUTotal, unk)
	}
	return fmt.Sprintf("%d/%d", cand, n.GPUTotal)
}

func formatGPUDetailHeader(node Node) string {
	header := fmt.Sprintf("明细：%s", node.Alias)
	if node.GPUKnown && node.GPUTotal > 0 {
		cand, blk, unk := desktopNodeCardCounts(node)
		prefix := gpuDetailPrefix(node.GPUVendor)
		if unk > 0 {
			header += fmt.Sprintf(" · %s 共 %d 卡（可候选 %d / 占用 %d / 未知 %d · %s）", prefix, node.GPUTotal, cand, blk, unk, desktopNodeUnknownReason(node))
		} else {
			header += fmt.Sprintf(" · %s %d/%d 可候选（占用 %d）", prefix, cand, node.GPUTotal, blk)
		}
	}
	if !node.GPUUpdatedAt.IsZero() {
		header += " · 更新 " + node.GPUUpdatedAt.Format("15:04:05")
	}
	if node.GPUError != "" && !node.GPUKnown {
		header += " · 获取失败"
	}
	return header
}

func emptyGPUDetailPlaceholder(node Node, onlyBusy bool) []string {
	if node.GPUError != "" && !node.GPUKnown {
		return []string{"—", "—", "获取失败", "—", sanitizeStatusText(node.GPUError)}
	}
	if onlyBusy {
		if _, _, unk := desktopNodeCardCounts(node); unk > 0 {
			return []string{"—", "—", "未发现明确占用", "—", fmt.Sprintf("另有 %d 张卡状态未知（%s）", unk, desktopNodeUnknownReason(node))}
		}
		return []string{"—", "—", "当前无占用卡", "—", "—"}
	}
	return []string{"—", "—", "暂无卡明细", "—", "—"}
}

func formatNodeGPUDetailLine(node Node) string {
	cand, blk, unk := desktopNodeCardCounts(node)
	prefix := gpuDetailPrefix(node.GPUVendor)
	var line string
	if unk > 0 {
		line = fmt.Sprintf("%s 共 %d 卡（可候选 %d / 占用 %d / 未知 %d · %s）", prefix, node.GPUTotal, cand, blk, unk, desktopNodeUnknownReason(node))
	} else {
		line = fmt.Sprintf("%s %d/%d 可候选（占用 %d）", prefix, cand, node.GPUTotal, blk)
	}
	if !node.GPUUpdatedAt.IsZero() {
		line += " · 更新 " + node.GPUUpdatedAt.Format("15:04:05")
	}
	return line
}

func gpuSummaryNodes(nodes []Node, onlyOccupied bool) []Node {
	present := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.Access != "denied" && n.Connection != "offline" {
			present[n.Alias] = true
		}
	}
	var out []Node
	for _, n := range nodes {
		if n.Access == "denied" || n.Connection == "offline" {
			continue
		}
		if n.GPUFromHost != "" && present[n.GPUFromHost] {
			continue
		}
		hasCards := n.GPUKnown && n.GPUTotal > 0
		hasErr := !n.GPUKnown && n.GPUError != ""
		if !hasCards && !hasErr {
			continue
		}
		if onlyOccupied {
			_, blk, _ := desktopNodeCardCounts(n)
			if !hasCards || (blk == 0 && len(n.GPUProcesses) == 0) {
				continue
			}
		}
		out = append(out, n)
	}
	return out
}

func countUnknownGPUNodes(nodes []Node) int {
	present := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.Access != "denied" {
			present[n.Alias] = true
		}
	}
	unknown := 0
	for _, n := range nodes {
		if n.Access == "denied" {
			continue
		}
		if n.GPUFromHost != "" && present[n.GPUFromHost] {
			continue
		}
		_, _, unk := desktopNodeCardCounts(n)
		if n.Connection == "offline" || !n.GPUKnown || n.GPUProcessIncomplete || unk > 0 {
			unknown++
		}
	}
	return unknown
}

func formatGPUOverview(nodes []Node) string {
	return formatGPUOverviewWithUnknown(nodes, countUnknownGPUNodes(nodes))
}

func formatGPUOverviewWithUnknown(nodes []Node, unknownCount int) string {
	var totalNodes, busyNodes, totalCards, candCards, usedCards, unknownCards int
	for _, n := range nodes {
		if !n.GPUKnown || n.GPUTotal <= 0 {
			continue
		}
		totalNodes++
		totalCards += n.GPUTotal
		cand, blk, unk := desktopNodeCardCounts(n)
		candCards += cand
		usedCards += blk
		unknownCards += unk
		if blk > 0 || len(n.GPUProcesses) > 0 {
			busyNodes++
		}
	}
	if totalNodes == 0 {
		if unknownCount > 0 {
			return fmt.Sprintf("暂无已探测的有卡节点 · 未知 %d 节点", unknownCount)
		}
		return "暂无已探测的有卡节点"
	}
	base := fmt.Sprintf("共 %d 个有卡节点 · 可候选 %d/%d 卡 · 占用 %d 卡（%d 节点在用）", totalNodes, candCards, totalCards, usedCards, busyNodes)
	if unknownCards > 0 {
		base += fmt.Sprintf(" · 未知 %d 卡", unknownCards)
	}
	if unknownCount > 0 {
		base += fmt.Sprintf(" · 未知 %d 节点", unknownCount)
	}
	return base
}

func gpuProcessDisplayUser(p GPUProcess) string {
	if p.User != "" {
		return p.User
	}
	if p.OSUser == "root" || (p.Container == "" && p.ContainerID == "" && p.OSUser != "") {
		return p.OSUser
	}
	return "未知"
}

func gpuProcessDisplayContainer(p GPUProcess) string {
	if p.Container != "" {
		return p.Container
	}
	if p.ContainerID != "" {
		return "容器 " + p.ContainerID
	}
	return "宿主机"
}

func gpuProcessSummaryLabel(p GPUProcess) string {
	user := gpuProcessDisplayUser(p)
	if p.Container != "" {
		return fmt.Sprintf("%s (%s)", user, p.Container)
	}
	if p.ContainerID != "" {
		return fmt.Sprintf("%s (容器 %s)", user, p.ContainerID)
	}
	return user
}

func gpuOccupancySummary(node Node) string {
	if !node.GPUKnown {
		if node.GPUError != "" {
			return "获取失败: " + sanitizeStatusText(node.GPUError)
		}
		return "—"
	}
	if node.GPUTotal == 0 {
		return "无卡"
	}
	_, blk, unk := desktopNodeCardCounts(node)
	var parts []string
	if len(node.GPUProcesses) > 0 {
		type groupStats struct {
			label string
			cards map[int]bool
			procs int
		}
		groups := map[string]*groupStats{}
		for _, p := range node.GPUProcesses {
			label := gpuProcessSummaryLabel(p)
			g := groups[label]
			if g == nil {
				g = &groupStats{label: label, cards: map[int]bool{}}
				groups[label] = g
			}
			g.procs++
			for _, c := range p.Cards {
				g.cards[c] = true
			}
		}
		list := make([]*groupStats, 0, len(groups))
		for _, g := range groups {
			list = append(list, g)
		}
		slices.SortFunc(list, func(a, b *groupStats) int {
			if len(a.cards) != len(b.cards) {
				return len(b.cards) - len(a.cards)
			}
			if a.procs != b.procs {
				return b.procs - a.procs
			}
			return strings.Compare(a.label, b.label)
		})
		for _, g := range list {
			if len(g.cards) > 0 {
				parts = append(parts, fmt.Sprintf("%s · %d卡", g.label, len(g.cards)))
			} else {
				parts = append(parts, fmt.Sprintf("%s · %d进程", g.label, g.procs))
			}
		}
	}
	// Surface managed leases that occupy cards without visible processes yet.
	procCards := map[int]bool{}
	for _, p := range node.GPUProcesses {
		for _, idx := range p.Cards {
			procCards[idx] = true
		}
	}
	activeLeaseCards, pendingLeaseCards := 0, 0
	for _, c := range node.GPUCards {
		if procCards[c.Index] {
			continue
		}
		switch c.LeaseState {
		case "cleanup_pending":
			pendingLeaseCards++
		case "active":
			activeLeaseCards++
		}
	}
	if pendingLeaseCards > 0 {
		parts = append(parts, fmt.Sprintf("待清理租约 · %d卡", pendingLeaseCards))
	}
	if activeLeaseCards > 0 {
		parts = append(parts, fmt.Sprintf("受管租约 · %d卡", activeLeaseCards))
	}
	if len(parts) == 0 && blk > 0 {
		parts = append(parts, fmt.Sprintf("占用 %d 卡（未识别进程）", blk))
	}
	if unk > 0 {
		parts = append(parts, fmt.Sprintf("%s（状态未知）", desktopNodeUnknownReason(node)))
	}
	if len(parts) == 0 {
		return "空闲"
	}
	return strings.Join(parts, "，")
}

func formatMiBHuman(mib int) string {
	if mib < 0 {
		return "—"
	}
	if mib >= 1024 {
		return fmt.Sprintf("%.1f GiB", float64(mib)/1024.0)
	}
	return fmt.Sprintf("%d MiB", mib)
}

func formatVRAMUsage(usedMiB, totalMiB, usedPct int) string {
	if usedMiB >= 0 && totalMiB > 0 {
		pct := int(float64(usedMiB)*100.0/float64(totalMiB) + 0.5)
		return fmt.Sprintf("%s / %s (%d%%)", formatMiBHuman(usedMiB), formatMiBHuman(totalMiB), pct)
	}
	if usedMiB >= 0 {
		return formatMiBHuman(usedMiB)
	}
	if usedPct >= 0 {
		return fmt.Sprintf("%d%%", usedPct)
	}
	return "—"
}

func shortProcessCommand(cmd string, pid int) string {
	short := shortenCommandName(cmd)
	if short == "" {
		return fmt.Sprintf("PID %d", pid)
	}
	return fmt.Sprintf("%s (PID %d)", short, pid)
}

func shortenCommandName(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return ""
	}
	exe := path.Base(fields[0])
	lowerExe := strings.ToLower(exe)
	if strings.HasPrefix(lowerExe, "python") && len(fields) > 1 {
		for _, arg := range fields[1:] {
			if arg == "-u" || arg == "-B" || arg == "-O" {
				continue
			}
			if arg == "-m" {
				break
			}
			if arg == "-c" {
				return exe
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			return exe + " " + path.Base(arg)
		}
		for i := 1; i+1 < len(fields); i++ {
			if fields[i] == "-m" {
				return exe + " -m " + fields[i+1]
			}
		}
	}
	return exe
}

func formatProcessDetail(cardLabel string, p GPUProcess) string {
	var parts []string
	if cardLabel != "" {
		parts = append(parts, cardLabel)
	}
	parts = append(parts, fmt.Sprintf("PID %d", p.PID))
	if p.User != "" {
		if p.OSUser != "" && p.OSUser != p.User {
			parts = append(parts, fmt.Sprintf("用户 %s (进程属主 %s)", p.User, p.OSUser))
		} else {
			parts = append(parts, "用户 "+p.User)
		}
	} else if p.OSUser != "" {
		parts = append(parts, "进程属主 "+p.OSUser)
	}
	if p.Container != "" {
		if p.ContainerID != "" {
			parts = append(parts, fmt.Sprintf("容器 %s (%s)", p.Container, p.ContainerID))
		} else {
			parts = append(parts, "容器 "+p.Container)
		}
	} else if p.ContainerID != "" {
		parts = append(parts, "容器 ID "+p.ContainerID)
	}
	if p.UsedMiB >= 0 {
		parts = append(parts, "进程显存 "+formatMiBHuman(p.UsedMiB))
	}
	line1 := strings.Join(parts, " · ")
	if p.Command != "" {
		return line1 + "\r\n命令: " + p.Command
	}
	return line1
}

func formatCardIndices(cards []int) string {
	if len(cards) == 0 {
		return "—"
	}
	parts := make([]string, len(cards))
	for i, c := range cards {
		parts[i] = strconv.Itoa(c)
	}
	return "卡 " + strings.Join(parts, ",")
}

func gpuDetailRows(node Node, onlyOccupied bool) []gpuDetailEntry {
	if !node.GPUKnown || node.GPUTotal == 0 {
		return nil
	}
	byCard := map[int][]GPUProcess{}
	var unmapped []GPUProcess
	cardKnown := map[int]bool{}
	for _, c := range node.GPUCards {
		cardKnown[c.Index] = true
	}
	for _, p := range node.GPUProcesses {
		if len(p.Cards) == 0 {
			unmapped = append(unmapped, p)
			continue
		}
		mappedAny := false
		for _, idx := range p.Cards {
			if cardKnown[idx] || len(node.GPUCards) == 0 {
				byCard[idx] = append(byCard[idx], p)
				mappedAny = true
			}
		}
		if !mappedAny {
			unmapped = append(unmapped, p)
		}
	}

	var entries []gpuDetailEntry
	for _, card := range node.GPUCards {
		cardLabel := fmt.Sprintf("卡 %d", card.Index)
		procs := byCard[card.Index]
		if len(procs) > 0 {
			for _, p := range procs {
				vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
				if len(procs) > 1 && len(p.Cards) == 1 && p.UsedMiB >= 0 {
					vram = fmt.Sprintf("%s / %s", formatMiBHuman(p.UsedMiB), formatMiBHuman(card.TotalMiB))
				}
				detail := formatProcessDetail(cardLabel, p)
				if card.ManagedJobID != "" && (card.LeaseState == "active" || card.LeaseState == "cleanup_pending") {
					detail += fmt.Sprintf("\r\n受管租约: %s (%s)", card.ManagedJobID, card.LeaseState)
				}
				entries = append(entries, gpuDetailEntry{
					Key:       fmt.Sprintf("card:%d:pid:%d", card.Index, p.PID),
					CardLabel: cardLabel,
					VRAMText:  vram,
					UserText:  gpuProcessDisplayUser(p),
					Container: gpuProcessDisplayContainer(p),
					Process:   shortProcessCommand(p.Command, p.PID),
					Detail:    detail,
					Kind:      "occupied",
				})
			}
			continue
		}
		if card.LeaseState == "active" || card.LeaseState == "cleanup_pending" {
			vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
			userLabel := "受管租约"
			procLabel := "受管任务占用"
			if card.LeaseState == "cleanup_pending" {
				userLabel = "待清理租约"
				procLabel = "等待释放校验"
			}
			if card.LeaseOwner != "" {
				userLabel += " (" + card.LeaseOwner + ")"
			}
			ctr := "—"
			if card.ManagedJobID != "" {
				ctr = card.ManagedJobID
			}
			entries = append(entries, gpuDetailEntry{
				Key:       fmt.Sprintf("card:%d:lease:%s", card.Index, card.ManagedJobID),
				CardLabel: cardLabel,
				VRAMText:  vram,
				UserText:  userLabel,
				Container: ctr,
				Process:   procLabel,
				Detail:    fmt.Sprintf("%s · %s · 任务 %s · 显存 %s", cardLabel, userLabel, ctr, vram),
				Kind:      "occupied",
			})
			continue
		}
		if !card.Free {
			vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
			entries = append(entries, gpuDetailEntry{
				Key:       fmt.Sprintf("card:%d:unknown", card.Index),
				CardLabel: cardLabel,
				VRAMText:  vram,
				UserText:  "未识别",
				Container: "—",
				Process:   "—",
				Detail:    fmt.Sprintf("%s · 显存 %s · 未检测到对应的占卡进程", cardLabel, vram),
				Kind:      "unknown",
			})
			continue
		}
		ls := card.LeaseState
		if ls == "" {
			ls = node.GPULeaseState
		}
		cardIsUnknown := card.State == "unknown" || node.GPUProcessIncomplete || node.GPUFreshness == "stale" || len(unmapped) > 0 || ls == "unknown" || ls == "stale" || ls == "unchecked"
		if cardIsUnknown {
			if !onlyOccupied {
				vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
				reason := desktopCardUnknownReason(node, card)
				if len(unmapped) > 0 && card.UnknownReason == "" && !node.GPUProcessIncomplete {
					reason = "存在未归属进程"
				}
				entries = append(entries, gpuDetailEntry{
					Key:       fmt.Sprintf("card:%d:status_unknown", card.Index),
					CardLabel: cardLabel,
					VRAMText:  vram,
					UserText:  "状态未知",
					Container: "—",
					Process:   reason,
					Detail:    fmt.Sprintf("%s · 状态未知（%s） · 显存 %s", cardLabel, reason, vram),
					Kind:      "unknown",
				})
			}
			continue
		}
		if !onlyOccupied {
			vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
			entries = append(entries, gpuDetailEntry{
				Key:       fmt.Sprintf("card:%d:free", card.Index),
				CardLabel: cardLabel,
				VRAMText:  vram,
				UserText:  "空闲",
				Container: "—",
				Process:   "—",
				Detail:    fmt.Sprintf("%s · 空闲 · 显存 %s", cardLabel, vram),
				Kind:      "free",
			})
		}
	}

	// Fallback if Cards was empty (e.g. legacy mock status) or processes had no card index.
	if len(node.GPUCards) == 0 {
		for _, p := range node.GPUProcesses {
			label := formatCardIndices(p.Cards)
			entries = append(entries, gpuDetailEntry{
				Key:       fmt.Sprintf("unmapped:%s:pid:%d", label, p.PID),
				CardLabel: label,
				VRAMText:  formatMiBHuman(p.UsedMiB),
				UserText:  gpuProcessDisplayUser(p),
				Container: gpuProcessDisplayContainer(p),
				Process:   shortProcessCommand(p.Command, p.PID),
				Detail:    formatProcessDetail(label, p),
				Kind:      "occupied",
			})
		}
	} else {
		for _, p := range unmapped {
			label := formatCardIndices(p.Cards)
			entries = append(entries, gpuDetailEntry{
				Key:       fmt.Sprintf("unmapped:%s:pid:%d", label, p.PID),
				CardLabel: label,
				VRAMText:  formatMiBHuman(p.UsedMiB),
				UserText:  gpuProcessDisplayUser(p),
				Container: gpuProcessDisplayContainer(p),
				Process:   shortProcessCommand(p.Command, p.PID),
				Detail:    formatProcessDetail(label, p),
				Kind:      "occupied",
			})
		}
	}
	return entries
}
