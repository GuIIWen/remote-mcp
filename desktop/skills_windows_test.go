//go:build windows

package desktop

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

func TestSkillNameColumnWidth(t *testing.T) {
	if got := skillNameColumnWidth(0); got != skillNameMinColWidth {
		t.Fatalf("width(0) = %d, want %d", got, skillNameMinColWidth)
	}
	if got := skillNameColumnWidth(300); got != skillNameMinColWidth {
		t.Fatalf("width(300) = %d, want %d", got, skillNameMinColWidth)
	}
	// 360 - 112 (hierarchy) - 54 (origin) - 24 (padding) = 170
	if got := skillNameColumnWidth(360); got != 170 {
		t.Fatalf("width(360) = %d, want 170", got)
	}
	// 460 - 112 - 54 - 24 = 270
	if got := skillNameColumnWidth(460); got != 270 {
		t.Fatalf("width(460) = %d, want 270", got)
	}
}

func TestCenteredDialogRect(t *testing.T) {
	work := walk.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1040}
	owner := walk.Rectangle{X: 200, Y: 100, Width: 800, Height: 600}
	size := walk.Size{Width: 960, Height: 640}

	got := centeredDialogRect(owner, size, work, true)
	want := walk.Rectangle{X: 120, Y: 80, Width: 960, Height: 640}
	if got != want {
		t.Fatalf("center on owner = %+v, want %+v", got, want)
	}

	got = centeredDialogRect(walk.Rectangle{}, size, work, false)
	want = walk.Rectangle{X: 480, Y: 200, Width: 960, Height: 640}
	if got != want {
		t.Fatalf("center on work area = %+v, want %+v", got, want)
	}

	smallWork := walk.Rectangle{X: 0, Y: 0, Width: 800, Height: 600}
	got = centeredDialogRect(owner, size, smallWork, true)
	want = walk.Rectangle{X: 0, Y: 0, Width: 800, Height: 600}
	if got != want {
		t.Fatalf("clamp to small work area = %+v, want %+v", got, want)
	}
}

func TestSkillEditorBuildAllowsResizeAndFreeSplitter(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	deactivate, err := activateCommonControls()
	if err != nil {
		t.Fatalf("activateCommonControls() failed: %v", err)
	}
	defer deactivate()

	editor := &skillEditor{app: &application{}, loading: true}
	if err := editor.build(); err != nil {
		t.Fatalf("skillEditor.build() failed: %v", err)
	}
	defer editor.dialog.Dispose()

	enableMinMaxButtons(editor.dialog)

	style := uint32(win.GetWindowLong(editor.dialog.Handle(), win.GWL_STYLE))
	for _, tc := range []struct {
		name string
		bit  uint32
	}{
		{"WS_THICKFRAME", win.WS_THICKFRAME},
		{"WS_MINIMIZEBOX", win.WS_MINIMIZEBOX},
		{"WS_MAXIMIZEBOX", win.WS_MAXIMIZEBOX},
	} {
		if style&tc.bit == 0 {
			t.Fatalf("dialog missing style bit %s (style=0x%x)", tc.name, style)
		}
	}

	// Populate dynamic labels with very long strings before checking min track size.
	longURI := "skill://" + strings.Repeat("very-long-skill-name-", 8) + "/SKILL.md"
	longFiles := []string{
		"references/extremely-long-reference-document-one.md",
		"references/extremely-long-reference-document-two.md",
		"references/extremely-long-reference-document-three.md",
		"scripts/deploy-production-cluster-with-verbose-name.py",
		"scripts/verify-checksums-and-benchmark-throughput.sh",
		"examples/configuration-matrix-for-multi-node-run.yaml",
		"examples/troubleshooting-guide-for-network-timeout.md",
		"assets/architecture-diagram-exported-high-resolution.svg",
		"assets/extra-overflow-file.txt",
	}
	_ = editor.titleLbl.SetText("Skill：" + strings.Repeat("long-title-", 8))
	_ = editor.metaLbl.SetText("来源：外部目录   |   URI：" + longURI + "   |   共 10 个文件")
	_ = editor.filesLbl.SetText(formatSupportingFiles(longFiles))

	// Every label except the two fixed 88px form labels must use EllipsisEnd so it can shrink horizontally.
	var checkContainer func(c walk.Container)
	var splitter *walk.Splitter
	checkContainer = func(c walk.Container) {
		children := c.Children()
		for i := 0; i < children.Len(); i++ {
			w := children.At(i)
			if sp, ok := w.(*walk.Splitter); ok {
				splitter = sp
			}
			if lbl, ok := w.(*walk.Label); ok {
				text := lbl.Text()
				if text != "名称 (name)" && text != "描述" {
					if lbl.EllipsisMode() != walk.EllipsisEnd {
						t.Fatalf("label %q has EllipsisMode=%v, want EllipsisEnd", text, lbl.EllipsisMode())
					}
				}
			}
			if sub, ok := w.(walk.Container); ok {
				checkContainer(sub)
			}
		}
	}
	checkContainer(editor.dialog)

	if splitter == nil || splitter.Children().Len() < 3 {
		t.Fatalf("expected HSplitter with 2 panes + handle, got %v", splitter)
	}
	leftPane := splitter.Children().At(0)
	if leftPane.MaxSize().Width != 0 {
		t.Fatalf("left pane MaxSize.Width = %d, want 0 (unbounded)", leftPane.MaxSize().Width)
	}

	// Ensure WM_GETMINMAXINFO does not inflate past MinSize (760x480 at 96 DPI) despite long text.
	editor.dialog.Show()
	editor.positionInitialBounds()

	minWant := editor.dialog.SizeFrom96DPI(walk.Size{Width: 760, Height: 480})
	var mmi win.MINMAXINFO
	win.SendMessage(editor.dialog.Handle(), win.WM_GETMINMAXINFO, 0, uintptr(unsafe.Pointer(&mmi)))
	t.Logf("DPI=%d PtMinTrackSize=%dx%d minWant=%dx%d", editor.dialog.DPI(), mmi.PtMinTrackSize.X, mmi.PtMinTrackSize.Y, minWant.Width, minWant.Height)
	if int(mmi.PtMinTrackSize.X) <= 0 || int(mmi.PtMinTrackSize.X) > minWant.Width {
		t.Fatalf("PtMinTrackSize.X = %d, want in (0, %d]", mmi.PtMinTrackSize.X, minWant.Width)
	}
	if int(mmi.PtMinTrackSize.Y) <= 0 || int(mmi.PtMinTrackSize.Y) > minWant.Height {
		t.Fatalf("PtMinTrackSize.Y = %d, want in (0, %d]", mmi.PtMinTrackSize.Y, minWant.Height)
	}

	// Verify initial bounds reflect default 960x640 (clamped to current monitor work area).
	bounds := editor.dialog.BoundsPixels()
	wantDefault := editor.dialog.SizeFrom96DPI(walk.Size{Width: skillDialogDefaultWidth, Height: skillDialogDefaultHeight})
	var mi win.MONITORINFO
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	if hMon := win.MonitorFromWindow(editor.dialog.Handle(), win.MONITOR_DEFAULTTONEAREST); hMon != 0 && win.GetMonitorInfo(hMon, &mi) {
		workW := int(mi.RcWork.Right - mi.RcWork.Left)
		workH := int(mi.RcWork.Bottom - mi.RcWork.Top)
		if wantDefault.Width > workW {
			wantDefault.Width = workW
		}
		if wantDefault.Height > workH {
			wantDefault.Height = workH
		}
	}
	if bounds.Width != wantDefault.Width || bounds.Height != wantDefault.Height {
		t.Fatalf("initial dialog size = %dx%d, want %dx%d", bounds.Width, bounds.Height, wantDefault.Width, wantDefault.Height)
	}
}

func TestSkillOriginReadOnlyLabels(t *testing.T) {
	if got := skillOriginLabel("external", true); got != "外部只读" {
		t.Fatalf("external readonly label = %q, want 外部只读", got)
	}
	if got := skillOriginLabel("external", false); got != "外部目录" {
		t.Fatalf("external writable label = %q, want 外部目录", got)
	}
	if got := skillOriginLabel("local", true); got != "本地只读" {
		t.Fatalf("local readonly label = %q, want 本地只读", got)
	}
	if got := skillOriginLabel("local", false); got != "本地新增" {
		t.Fatalf("local writable label = %q, want 本地新增", got)
	}
	if got := skillOriginLabel("bundled", true); got != "内置只读" {
		t.Fatalf("bundled label = %q, want 内置只读", got)
	}
	if got := skillOriginBadge("external", true); got != "外只读" {
		t.Fatalf("external readonly badge = %q, want 外只读", got)
	}
}

func TestSkillHierarchySortFilterAndMetaLine(t *testing.T) {
	items := []Skill{
		{ID: "skill://eval/aider-benchmark/SKILL.md", Name: "aider-benchmark", Layer: "benchmark", Category: "eval", Version: "0.2.0", Domain: "dcu_skill", Origin: "external", ReadOnly: true},
		{ID: "skill://remote-linux-mcp/SKILL.md", Name: "remote-linux-mcp", Domain: "remote-mcp", Origin: "bundled", ReadOnly: true},
		{ID: "skill://inference/precision-triage/SKILL.md", Name: "precision-triage", Layer: "methodology", Category: "inference", Version: "0.1.8", Domain: "dcu_skill", Origin: "external", ReadOnly: true},
		{ID: "skill://deploy/node-setup/SKILL.md", Name: "node-setup", Layer: "infra", Category: "deploy", Version: "0.2.0", Domain: "dcu_skill", Origin: "external", ReadOnly: true},
		{ID: "skill://inference/dcu-serve-deploy/SKILL.md", Name: "dcu-serve-deploy", Layer: "infra", Category: "inference", Version: "0.1.0", Domain: "dcu_skill", Origin: "external", ReadOnly: true},
	}

	sorted := sortDesktopSkills(items)
	gotOrder := []string{sorted[0].Name, sorted[1].Name, sorted[2].Name, sorted[3].Name, sorted[4].Name}
	wantOrder := []string{"node-setup", "dcu-serve-deploy", "precision-triage", "aider-benchmark", "remote-linux-mcp"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("sorted order = %v, want %v", gotOrder, wantOrder)
		}
	}

	opts := buildSkillFilterOptions(sorted)
	keys := make([]string, len(opts))
	for i, o := range opts {
		keys[i] = o.key
	}
	wantKeys := []string{"all", "layer:infra", "layer:methodology", "layer:benchmark", "category:deploy", "category:inference", "category:eval", "unclassified"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("filter keys = %v, want %v", keys, wantKeys)
	}

	if got := filterDesktopSkills(sorted, "layer:infra"); len(got) != 2 || got[0].Name != "node-setup" || got[1].Name != "dcu-serve-deploy" {
		t.Fatalf("layer:infra filter = %+v", got)
	}
	if got := filterDesktopSkills(sorted, "category:inference"); len(got) != 2 {
		t.Fatalf("category:inference filter = %+v", got)
	}
	if got := filterDesktopSkills(sorted, "unclassified"); len(got) != 1 || got[0].Name != "remote-linux-mcp" {
		t.Fatalf("unclassified filter = %+v", got)
	}

	if got := skillHierarchyBadge("infra", "inference"); got != "infra/inference" {
		t.Fatalf("badge = %q", got)
	}
	if got := skillHierarchyBadge("", ""); got != "—" {
		t.Fatalf("empty badge = %q", got)
	}
	meta := formatSkillMetaLine(sorted[1])
	for _, want := range []string{"来源：外部只读", "层级：infra/inference", "版本：0.1.0", "领域：dcu_skill", "URI：skill://inference/dcu-serve-deploy/SKILL.md"} {
		if !strings.Contains(meta, want) {
			t.Fatalf("meta line missing %q: %s", want, meta)
		}
	}
}
