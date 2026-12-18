//go:build windows

package desktop

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

type gpuDetailEntry struct {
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
	visibleNodes  []Node
	detailEntries []gpuDetailEntry
	selectedAlias string

	nodeRefreshing bool
	cancelRefresh  context.CancelFunc
	lastStatusMsg  string
	closed         bool
}

func (a *application) openGPUUsage(focusAlias string) {
	if a.closing.Load() {
		return
	}
	if a.gpuUsage != nil && !a.gpuUsage.closed {
		w := a.gpuUsage
		if win.IsIconic(w.dialog.Handle()) {
			win.ShowWindow(w.dialog.Handle(), win.SW_RESTORE)
		}
		w.dialog.Show()
		_ = w.dialog.Activate()
		if focusAlias != "" {
			w.focusAlias(focusAlias)
		}
		w.triggerOpenRefresh()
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
	w.dialog.Closing().Attach(func(_ *bool, _ walk.CloseReason) {
		w.closed = true
		if w.cancelRefresh != nil {
			w.cancelRefresh()
			w.cancelRefresh = nil
		}
		if a.gpuUsage == w {
			a.gpuUsage = nil
		}
	})

	a.gpuUsage = w
	w.render(a.data)
	if focusAlias != "" {
		w.focusAlias(focusAlias)
	}
	w.dialog.Show()
	w.positionNearMain()
	_ = w.dialog.Activate()
	w.triggerOpenRefresh()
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

func (w *gpuUsageWindow) positionNearMain() {
	if w.dialog == nil || w.closed {
		return
	}
	_ = w.dialog.SetSize(walk.Size{Width: 940, Height: 640})
	if w.app == nil || w.app.window == nil || !w.app.window.Visible() || win.IsIconic(w.app.window.Handle()) {
		return
	}
	ownerBounds := w.app.window.BoundsPixels()
	curBounds := w.dialog.BoundsPixels()
	x := ownerBounds.X + (ownerBounds.Width-curBounds.Width)/2
	y := ownerBounds.Y + (ownerBounds.Height-curBounds.Height)/2
	if ownerBounds.X >= 0 && x < 0 {
		x = 24
	}
	if ownerBounds.Y >= 0 && y < 0 {
		y = 24
	}
	_ = w.dialog.SetBoundsPixels(walk.Rectangle{
		X:      x,
		Y:      y,
		Width:  curBounds.Width,
		Height: curBounds.Height,
	})
}

func (w *gpuUsageWindow) close() {
	if w == nil || w.closed || w.dialog == nil {
		return
	}
	w.closed = true
	if w.cancelRefresh != nil {
		w.cancelRefresh()
		w.cancelRefresh = nil
	}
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
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				Label{AssignTo: &w.overviewLbl, Font: Font{PointSize: 9, Bold: true}},
				HSpacer{},
				CheckBox{
					AssignTo: &w.onlyBusyNodes,
					Text:     "仅看有占用节点",
					OnCheckedChanged: func() {
						w.render(w.app.data)
					},
				},
				PushButton{
					AssignTo:  &w.refreshNodeBtn,
					Text:      "刷新选中节点",
					OnClicked: w.refreshSelectedNode,
				},
				PushButton{
					AssignTo: &w.refreshAllBtn,
					Text:     "刷新全部",
					OnClicked: func() {
						w.lastStatusMsg = ""
						w.app.refreshGPU()
					},
				},
			}},
			Label{AssignTo: &w.statusLbl, TextColor: walk.RGB(108, 117, 125)},
			VSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Label{Text: "节点占用汇总（点击节点查看下方各卡占用明细）"},
					TableView{
						AssignTo:            &w.summaryTable,
						Model:               &w.summaryRows,
						MinSize:             Size{Height: 165},
						LastColumnStretched: true,
						Columns: []TableViewColumn{
							{Title: "节点", Width: 130},
							{Title: "类型", Width: 56},
							{Title: "可用/总数", Width: 86, StyleCell: w.styleSummaryAvail},
							{Title: "更新时间", Width: 76},
							{Title: "占用用户汇总", Width: 360, StyleCell: w.styleSummaryUsers},
						},
						OnCurrentIndexChanged: w.onSummarySelectionChanged,
					},
				}},
				Composite{Layout: VBox{MarginsZero: true}, Children: []Widget{
					Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
						Label{AssignTo: &w.detailHeader, Text: "卡占用明细"},
						HSpacer{},
						CheckBox{
							AssignTo: &w.onlyBusyCards,
							Text:     "仅看占用卡",
							OnCheckedChanged: func() {
								w.renderDetail()
							},
						},
					}},
					TableView{
						AssignTo:            &w.detailTable,
						Model:               &w.detailRows,
						MinSize:             Size{Height: 185},
						LastColumnStretched: true,
						Columns: []TableViewColumn{
							{Title: "卡号", Width: 68},
							{Title: "显存占用", Width: 145},
							{Title: "占用用户", Width: 135, StyleCell: w.styleDetailUser},
							{Title: "容器", Width: 195},
							{Title: "进程 / PID", Width: 260},
						},
						OnCurrentIndexChanged: w.onDetailSelectionChanged,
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
	w.lastStatusMsg = ""
	w.app.refreshGPU()
}

func (w *gpuUsageWindow) finishAllRefresh(message string, err error) {
	if w == nil || w.closed {
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "正在刷新中") {
			w.lastStatusMsg = "后台正在刷新卡状态，完成后将自动更新"
		} else {
			w.lastStatusMsg = "刷新失败: " + err.Error()
		}
	} else if message != "" {
		w.lastStatusMsg = "已刷新: " + message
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
	w.lastStatusMsg = "正在刷新节点 " + alias + "…"
	ctx, cancel := context.WithCancel(w.app.ctx)
	w.cancelRefresh = cancel
	w.updateButtons()
	go func() {
		defer cancel()
		msg, err := w.app.backend.RefreshNodeGPU(ctx, alias)
		w.app.dispatch(func() {
			if w.closed {
				return
			}
			w.nodeRefreshing = false
			w.cancelRefresh = nil
			w.app.refresh()
			if err != nil {
				w.lastStatusMsg = "刷新 " + alias + " 失败: " + err.Error()
				w.app.log("刷新节点卡状态 " + alias + ": " + err.Error())
			} else {
				w.lastStatusMsg = "已刷新: " + msg
				w.app.log("刷新节点卡状态 " + alias + ": " + msg)
			}
			w.updateButtons()
		})
	}()
}

func (w *gpuUsageWindow) focusAlias(alias string) {
	if w.closed || alias == "" {
		return
	}
	target := resolveGPUFocusAlias(w.app.data.Nodes, alias)
	for i, n := range w.visibleNodes {
		if n.Alias == target {
			w.selectedAlias = n.Alias
			_ = w.summaryTable.SetCurrentIndex(i)
			w.renderDetail()
			return
		}
	}
	// If filtered out by "仅看有占用节点", clear the filter so the user sees the requested node.
	if w.onlyBusyNodes != nil && w.onlyBusyNodes.Checked() {
		w.onlyBusyNodes.SetChecked(false)
		w.render(w.app.data)
		for i, n := range w.visibleNodes {
			if n.Alias == target {
				w.selectedAlias = n.Alias
				_ = w.summaryTable.SetCurrentIndex(i)
				w.renderDetail()
				return
			}
		}
	}
}

func (w *gpuUsageWindow) currentSelectedAlias() string {
	if w.summaryTable == nil {
		return ""
	}
	idx := w.summaryTable.CurrentIndex()
	if idx >= 0 && idx < len(w.visibleNodes) {
		return w.visibleNodes[idx].Alias
	}
	return ""
}

func (w *gpuUsageWindow) render(status Status) {
	if w == nil || w.closed || w.summaryTable == nil {
		return
	}
	prevAlias := w.currentSelectedAlias()
	if prevAlias == "" {
		prevAlias = w.selectedAlias
	}
	onlyBusy := w.onlyBusyNodes != nil && w.onlyBusyNodes.Checked()
	allNodes := gpuSummaryNodes(status.Nodes, false)
	filtered := gpuSummaryNodes(status.Nodes, onlyBusy)
	w.visibleNodes = filtered

	_ = w.overviewLbl.SetText(formatGPUOverview(allNodes))

	tableRows := make([][]string, 0, len(filtered))
	for _, n := range filtered {
		vendor := gpuVendorLabel(n.GPUVendor)
		if vendor == "" {
			vendor = "—"
		}
		availText := "—"
		if n.GPUKnown && n.GPUTotal > 0 {
			availText = fmt.Sprintf("%d/%d", n.GPUAvailable, n.GPUTotal)
		}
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
		if onlyBusy && len(allNodes) > 0 {
			msg = "当前所有有卡节点均空闲"
		} else if status.State != "running" {
			msg = "服务未启动"
		}
		tableRows = append(tableRows, []string{msg, "", "", "", ""})
	}
	w.summaryRows.set(tableRows)

	selectedIdx := -1
	if len(filtered) > 0 {
		for i, n := range filtered {
			if n.Alias == prevAlias {
				selectedIdx = i
				break
			}
		}
		if selectedIdx < 0 {
			selectedIdx = 0
		}
		w.selectedAlias = filtered[selectedIdx].Alias
		_ = w.summaryTable.SetCurrentIndex(selectedIdx)
	} else {
		w.selectedAlias = ""
	}
	w.renderDetail()
	w.updateButtons()
}

func (w *gpuUsageWindow) onSummarySelectionChanged() {
	if w.closed {
		return
	}
	w.selectedAlias = w.currentSelectedAlias()
	w.renderDetail()
	w.updateButtons()
}

func (w *gpuUsageWindow) renderDetail() {
	if w == nil || w.closed || w.detailTable == nil {
		return
	}
	idx := w.summaryTable.CurrentIndex()
	if idx < 0 || idx >= len(w.visibleNodes) {
		w.detailEntries = nil
		_ = w.detailHeader.SetText("卡占用明细（请在上方选择一个节点）")
		w.detailRows.set([][]string{{"—", "—", "未选择节点", "—", "—"}})
		_ = w.cmdView.SetText("")
		return
	}
	node := w.visibleNodes[idx]
	header := fmt.Sprintf("明细：%s", node.Alias)
	if node.GPUKnown && node.GPUTotal > 0 {
		header += fmt.Sprintf(" · %s %d/%d 可用", gpuDetailPrefix(node.GPUVendor), node.GPUAvailable, node.GPUTotal)
	}
	if !node.GPUUpdatedAt.IsZero() {
		header += " · 更新 " + node.GPUUpdatedAt.Format("15:04:05")
	}
	if node.GPUError != "" && !node.GPUKnown {
		header += " · 获取失败"
	}
	_ = w.detailHeader.SetText(header)

	onlyBusy := w.onlyBusyCards != nil && w.onlyBusyCards.Checked()
	entries := gpuDetailRows(node, onlyBusy)
	w.detailEntries = entries

	prevDetailIdx := w.detailTable.CurrentIndex()
	rowsData := make([][]string, 0, len(entries))
	for _, e := range entries {
		rowsData = append(rowsData, []string{e.CardLabel, e.VRAMText, e.UserText, e.Container, e.Process})
	}
	if len(rowsData) == 0 {
		if node.GPUError != "" && !node.GPUKnown {
			rowsData = append(rowsData, []string{"—", "—", "获取失败", "—", node.GPUError})
		} else if onlyBusy {
			rowsData = append(rowsData, []string{"—", "—", "当前无占用卡", "—", "—"})
		} else {
			rowsData = append(rowsData, []string{"—", "—", "暂无卡明细", "—", "—"})
		}
	}
	w.detailRows.set(rowsData)
	if prevDetailIdx >= 0 && prevDetailIdx < len(entries) {
		_ = w.detailTable.SetCurrentIndex(prevDetailIdx)
	} else if len(entries) > 0 {
		_ = w.detailTable.SetCurrentIndex(0)
	}
	w.onDetailSelectionChanged()
}

func (w *gpuUsageWindow) onDetailSelectionChanged() {
	if w.closed || w.cmdView == nil {
		return
	}
	idx := w.detailTable.CurrentIndex()
	text := ""
	if idx >= 0 && idx < len(w.detailEntries) {
		text = w.detailEntries[idx].Detail
	}
	if w.cmdView.Text() != text {
		_ = w.cmdView.SetText(text)
	}
}

func (w *gpuUsageWindow) updateButtons() {
	if w == nil || w.closed {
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
	if w == nil || w.closed || w.statusLbl == nil || w.app == nil {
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
	if w.statusLbl.Text() != text {
		_ = w.statusLbl.SetText(text)
	}
}

func (w *gpuUsageWindow) styleSummaryAvail(style *walk.CellStyle) {
	row := style.Row()
	if row < 0 || row >= len(w.summaryRows.items) || len(w.summaryRows.items[row]) <= 2 {
		return
	}
	text := w.summaryRows.items[row][2]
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
	case strings.Contains(text, "未识别"):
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
			if !hasCards || (n.GPUAvailable >= n.GPUTotal && len(n.GPUProcesses) == 0) {
				continue
			}
		}
		out = append(out, n)
	}
	return out
}

func formatGPUOverview(nodes []Node) string {
	var totalNodes, busyNodes, totalCards, availCards int
	for _, n := range nodes {
		if !n.GPUKnown || n.GPUTotal <= 0 {
			continue
		}
		totalNodes++
		totalCards += n.GPUTotal
		availCards += n.GPUAvailable
		if n.GPUAvailable < n.GPUTotal || len(n.GPUProcesses) > 0 {
			busyNodes++
		}
	}
	if totalNodes == 0 {
		return "暂无已探测的有卡节点"
	}
	usedCards := totalCards - availCards
	if usedCards < 0 {
		usedCards = 0
	}
	return fmt.Sprintf("共 %d 个有卡节点 · 可用 %d/%d 卡 · 占用 %d 卡（%d 节点在用）", totalNodes, availCards, totalCards, usedCards, busyNodes)
}

func gpuProcessDisplayUser(p GPUProcess) string {
	if p.User != "" {
		return p.User
	}
	if p.Container != "" {
		return "容器:" + p.Container
	}
	if p.OSUser != "" {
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
	if p.User != "" && p.Container != "" {
		return fmt.Sprintf("%s (%s)", p.User, p.Container)
	}
	if p.User != "" && p.ContainerID != "" {
		return fmt.Sprintf("%s (容器 %s)", p.User, p.ContainerID)
	}
	return user
}

func gpuOccupancySummary(node Node) string {
	if !node.GPUKnown {
		if node.GPUError != "" {
			return "获取失败: " + node.GPUError
		}
		return "—"
	}
	if node.GPUTotal == 0 {
		return "无卡"
	}
	if len(node.GPUProcesses) == 0 {
		if node.GPUAvailable >= node.GPUTotal {
			return "空闲"
		}
		return fmt.Sprintf("占用 %d 卡（未识别进程）", node.GPUTotal-node.GPUAvailable)
	}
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
	parts := make([]string, 0, len(list))
	for _, g := range list {
		if len(g.cards) > 0 {
			parts = append(parts, fmt.Sprintf("%s · %d卡", g.label, len(g.cards)))
		} else {
			parts = append(parts, fmt.Sprintf("%s · %d进程", g.label, g.procs))
		}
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
				entries = append(entries, gpuDetailEntry{
					CardLabel: cardLabel,
					VRAMText:  vram,
					UserText:  gpuProcessDisplayUser(p),
					Container: gpuProcessDisplayContainer(p),
					Process:   shortProcessCommand(p.Command, p.PID),
					Detail:    formatProcessDetail(cardLabel, p),
					Kind:      "occupied",
				})
			}
			continue
		}
		if !card.Free {
			vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
			entries = append(entries, gpuDetailEntry{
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
		if !onlyOccupied {
			vram := formatVRAMUsage(card.UsedMiB, card.TotalMiB, card.UsedPct)
			entries = append(entries, gpuDetailEntry{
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
