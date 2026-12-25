//go:build windows

package desktop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type configurationEditor struct {
	app          *application
	window       *walk.Dialog
	entriesView  *walk.TableView
	sectionTitle *walk.Label
	formScroll   *walk.ScrollView

	// Section panels inside formScroll (only one visible at a time)
	daemonPanel  *walk.Composite
	hostsPanel   *walk.Composite
	skillsPanel  *walk.Composite
	bastionPanel *walk.Composite
	hostPanel    *walk.Composite

	// Daemon controls
	daemonPort       *walk.LineEdit
	daemonAuditLog   *walk.LineEdit
	daemonTimeout    *walk.LineEdit
	daemonHeartbeat  *walk.LineEdit
	daemonGPUPoll    *walk.LineEdit
	daemonRemoteAuth *walk.CheckBox
	daemonNoBastion  *walk.Label

	// Hosts allowlist controls
	hostsAllowedText *walk.TextEdit

	// Skills controls
	skillsEnabled        *walk.CheckBox
	skillsBundled        *walk.CheckBox
	skillsCoreText       *walk.TextEdit
	skillsCoreLayers     *walk.LineEdit
	skillsCoreCategories *walk.LineEdit
	skillsListMode       *walk.ComboBox
	skillsSourcesHint    *walk.Label
	skillsDirsText       *walk.TextEdit
	skillsTTL            *walk.LineEdit
	skillsCacheScope     *walk.ComboBox
	skillsPageSize       *walk.LineEdit

	// Bastion controls
	bastionHost           *walk.LineEdit
	bastionPort           *walk.LineEdit
	bastionUser           *walk.LineEdit
	bastionAuth           *walk.ComboBox
	bastionKey            *walk.LineEdit
	bastionPassword       *walk.LineEdit
	bastionShowPassword   *walk.CheckBox
	bastionKnownHosts     *walk.LineEdit
	bastionKeepalive      *walk.LineEdit
	bastionKeepaliveCount *walk.LineEdit

	// Host controls
	hostVia              *walk.ComboBox
	hostBastionRow       *walk.Composite
	hostBastion          *walk.ComboBox
	hostAccess           *walk.ComboBox
	hostUser             *walk.LineEdit
	hostAddressRow       *walk.Composite
	hostAddress          *walk.LineEdit
	hostPort             *walk.LineEdit
	hostAuthRow          *walk.Composite
	hostAuth             *walk.ComboBox
	hostKeyRow           *walk.Composite
	hostKey              *walk.LineEdit
	hostCertRow          *walk.Composite
	hostCert             *walk.LineEdit
	hostPasswordRow      *walk.Composite
	hostPassword         *walk.LineEdit
	hostShowPassword     *walk.CheckBox
	hostKnownHostsRow    *walk.Composite
	hostKnownHosts       *walk.LineEdit
	hostNodeRow          *walk.Composite
	hostNode             *walk.LineEdit
	hostContainerRow     *walk.Composite
	hostContainer        *walk.LineEdit
	hostContainerUserRow *walk.Composite
	hostContainerUser    *walk.LineEdit
	hostDefaultCWD       *walk.LineEdit
	hostViaHint          *walk.Label

	testButton *walk.PushButton
	testStatus *walk.Label
	testMu     sync.Mutex
	testing    bool
	testCancel context.CancelFunc
	testGen    uint64
	closed     atomic.Bool

	draft           configDraft
	entries         []configEntry
	entriesModel    rows
	activeSelection configEntry
	bastionChoices  []string
	loading         bool
	dirty           bool
}

var (
	viaChoices        = []string{"bastion", "hop", "direct"}
	authChoices       = []string{"key", "password"}
	accessChoices     = []string{accessLabelReadOnly, accessLabelFull}
	cacheScopeChoices = []string{"private", "public"}
	listModeChoices   = []string{"auto", "core", "all"}
	hintGray          = walk.RGB(108, 117, 125)
	hintAmber         = walk.RGB(154, 103, 0)
	statusOK          = walk.RGB(21, 128, 61)
	statusFail        = walk.RGB(185, 28, 28)
)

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
	editor := configurationEditor{app: a, draft: draft, loading: true}
	if err := editor.build(); err != nil {
		a.report("打开配置编辑", err)
		return
	}
	editor.loading = false
	editor.loadEntries(configEntry{section: "daemon"})
	editor.window.Closing().Attach(func(cancel *bool, _ walk.CloseReason) {
		if !editor.allowClose() {
			*cancel = true
			return
		}
		editor.closed.Store(true)
		editor.cancelActiveTest()
	})
	editor.window.Run()
	editor.closed.Store(true)
	editor.cancelActiveTest()
}

func (e *configurationEditor) markDirty() {
	if !e.loading {
		e.dirty = true
	}
}

func (e *configurationEditor) textRow(label, hint string, assign **walk.LineEdit) Widget {
	return Composite{
		Layout: HBox{MarginsZero: true},
		Children: []Widget{
			Label{Text: label, MinSize: Size{Width: 128}, MaxSize: Size{Width: 128}},
			LineEdit{AssignTo: assign, MinSize: Size{Width: 210}, OnTextChanged: e.markDirty},
			Label{Text: hint, TextColor: hintGray},
		},
	}
}

func (e *configurationEditor) pathRow(label, hint string, assign **walk.LineEdit) Widget {
	return Composite{
		Layout: HBox{MarginsZero: true},
		Children: []Widget{
			Label{Text: label, MinSize: Size{Width: 128}, MaxSize: Size{Width: 128}},
			LineEdit{AssignTo: assign, MinSize: Size{Width: 180}, OnTextChanged: e.markDirty},
			PushButton{Text: "浏览…", MaxSize: Size{Width: 64}, OnClicked: func() { e.pickFile(*assign) }},
			Label{Text: hint, TextColor: hintGray},
		},
	}
}

func (e *configurationEditor) secretRow(label, hint string, assign **walk.LineEdit, showAssign **walk.CheckBox) Widget {
	return Composite{
		Layout: HBox{MarginsZero: true},
		Children: []Widget{
			Label{Text: label, MinSize: Size{Width: 128}, MaxSize: Size{Width: 128}},
			LineEdit{AssignTo: assign, PasswordMode: true, MinSize: Size{Width: 180}, OnTextChanged: e.markDirty},
			CheckBox{
				AssignTo: showAssign,
				Text:     "显示",
				OnCheckedChanged: func() {
					if *assign != nil && *showAssign != nil {
						(*assign).SetPasswordMode(!(*showAssign).Checked())
					}
				},
			},
			Label{Text: hint, TextColor: hintGray},
		},
	}
}

func wrapRow(assign **walk.Composite, child Widget) Widget {
	return Composite{
		AssignTo: assign,
		Layout:   VBox{MarginsZero: true, SpacingZero: true},
		Children: []Widget{child},
	}
}

func (e *configurationEditor) comboRow(label, hint string, model []string, assign **walk.ComboBox, onChange func()) Widget {
	return Composite{
		Layout: HBox{MarginsZero: true},
		Children: []Widget{
			Label{Text: label, MinSize: Size{Width: 128}, MaxSize: Size{Width: 128}},
			ComboBox{
				AssignTo: assign,
				Model:    model,
				MinSize:  Size{Width: 180},
				MaxSize:  Size{Width: 220},
				OnCurrentIndexChanged: func() {
					if e.loading {
						return
					}
					e.dirty = true
					if onChange != nil {
						onChange()
					}
				},
			},
			Label{Text: hint, TextColor: hintGray},
		},
	}
}

func (e *configurationEditor) build() error {
	return (Dialog{
		AssignTo: &e.window, Title: "配置编辑", Size: Size{Width: 940, Height: 640},
		MinSize: Size{Width: 760, Height: 500}, Layout: VBox{},
		Children: []Widget{
			HSplitter{Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true}, MinSize: Size{Width: 230}, MaxSize: Size{Width: 280}, Children: []Widget{
					TableView{AssignTo: &e.entriesView, Model: &e.entriesModel,
						Columns:               []TableViewColumn{{Title: "配置项", Width: 220}},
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
					Label{AssignTo: &e.sectionTitle, Font: Font{PointSize: 10, Bold: true}},
					ScrollView{
						AssignTo:        &e.formScroll,
						HorizontalFixed: true,
						Layout:          VBox{Margins: Margins{Left: 4, Top: 4, Right: 8, Bottom: 4}},
						Children: []Widget{
							// 1. Daemon panel
							Composite{AssignTo: &e.daemonPanel, Visible: false, Layout: VBox{MarginsZero: true}, Children: []Widget{
								e.textRow("监听端口", "仅绑定 127.0.0.1，默认 8765；改后需重启服务", &e.daemonPort),
								e.pathRow("审计日志", "留空不记录；填路径则写 JSONL（不含密码）", &e.daemonAuditLog),
								e.textRow("目标机建连超时(秒)", "默认 20", &e.daemonTimeout),
								e.textRow("心跳间隔(秒)", "默认 60，0 关闭", &e.daemonHeartbeat),
								e.textRow("卡状态刷新间隔(秒)", "默认 300（5 分钟），0 关闭，保存后立即生效", &e.daemonGPUPoll),
								CheckBox{AssignTo: &e.daemonRemoteAuth, Text: "远程认证模式（允许通过 MCP authenticate_bastion 提交一次性动态码）", OnCheckedChanged: e.markDirty},
								Label{
									AssignTo:  &e.daemonNoBastion,
									Visible:   false,
									TextColor: hintAmber,
									Text:      "当前没有跳板机：所有节点都必须是 direct。点击左下「新增跳板机」添加。",
								},
								VSpacer{},
							}},
							// 2. Hosts allowlist panel
							Composite{AssignTo: &e.hostsPanel, Visible: false, Layout: VBox{MarginsZero: true}, Children: []Widget{
								Label{Text: "每行填写一个允许访问的节点名或 fnmatch 通配符（如 lab*）。留空表示全部拒绝，填写 * 表示全部放行。"},
								Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
									PushButton{Text: "全部放行 (*)", OnClicked: func() {
										_ = e.hostsAllowedText.SetText("*")
										e.markDirty()
									}},
									PushButton{Text: "清空（全部拒绝）", OnClicked: func() {
										_ = e.hostsAllowedText.SetText("")
										e.markDirty()
									}},
									HSpacer{},
								}},
								TextEdit{
									AssignTo:      &e.hostsAllowedText,
									VScroll:       true,
									MinSize:       Size{Height: 240},
									OnTextChanged: e.markDirty,
								},
								VSpacer{},
							}},
							// 3. Skills panel (human-facing tiering & sources first; cache/pagination under advanced)
							Composite{AssignTo: &e.skillsPanel, Visible: false, Layout: VBox{MarginsZero: true}, Children: []Widget{
								CheckBox{AssignTo: &e.skillsEnabled, Text: "启用 Skills（通过 MCP 对外提供 Skills）", OnCheckedChanged: e.markDirty},
								CheckBox{AssignTo: &e.skillsBundled, Text: "显示内置 Skills（如 remote-linux-mcp）", OnCheckedChanged: e.markDirty},
								Label{Text: "常用核心 Skills（core，每行一个技能名；首屏直接展示，其余按需经 find_skills 检索）"},
								TextEdit{
									AssignTo:      &e.skillsCoreText,
									VScroll:       true,
									MinSize:       Size{Height: 72},
									MaxSize:       Size{Height: 110},
									OnTextChanged: e.markDirty,
								},
								e.textRow("核心职责层", "逗号分隔，如 infra, methodology（命中即展开首屏）", &e.skillsCoreLayers),
								e.textRow("核心类目", "逗号分隔，如 deploy, inference（命中即展开首屏）", &e.skillsCoreCategories),
								e.comboRow("列表展示模式", "auto=配了核心规则时首屏仅列核心；core=仅核心；all=全量列出", listModeChoices, &e.skillsListMode, nil),
								Label{AssignTo: &e.skillsSourcesHint, Text: " ", TextColor: hintGray, EllipsisMode: EllipsisEnd},
								Label{Text: "兼容外部目录 dirs（每行一个目录路径；精选只读源请在「原始 TOML」配 [[skills.sources]]）"},
								TextEdit{
									AssignTo:      &e.skillsDirsText,
									VScroll:       true,
									MinSize:       Size{Height: 68},
									MaxSize:       Size{Height: 100},
									OnTextChanged: e.markDirty,
								},
								Label{Text: "高级缓存设置", TextColor: hintGray},
								e.textRow("缓存有效期(毫秒)", "默认 300000", &e.skillsTTL),
								e.comboRow("缓存范围", "private 或 public，默认 private", cacheScopeChoices, &e.skillsCacheScope, nil),
								e.textRow("分页大小", "默认 50", &e.skillsPageSize),
								VSpacer{},
							}},
							// 4. Bastion panel
							Composite{AssignTo: &e.bastionPanel, Visible: false, Layout: VBox{MarginsZero: true}, Children: []Widget{
								e.textRow("地址", "跳板机域名或 IP", &e.bastionHost),
								e.textRow("端口", "默认 22", &e.bastionPort),
								e.textRow("用户名", "跳板机登录用户名", &e.bastionUser),
								e.comboRow("认证方式", "key=先试密钥再走验证码；password=只走密码+验证码", authChoices, &e.bastionAuth, nil),
								e.pathRow("私钥路径", "留空用默认密钥对 (~/.ssh/id_*)", &e.bastionKey),
								e.secretRow("密码", "可选：自动回答密码提示，验证码仍需输入", &e.bastionPassword, &e.bastionShowPassword),
								e.pathRow("主机密钥记录", "可选：known_hosts 文件路径", &e.bastionKnownHosts),
								e.textRow("保活间隔(秒)", "默认 15，0 关闭；跳板机与目标机共用", &e.bastionKeepalive),
								e.textRow("保活失败次数", "连续无响应判定断线次数，默认 8", &e.bastionKeepaliveCount),
								Label{
									TextColor: hintGray,
									Text:      "有多台跳板机时，每个 bastion / hop 节点都必须在「所属跳板机」中选择走哪一台。",
								},
								VSpacer{},
							}},
							// 5. Host panel
							Composite{AssignTo: &e.hostPanel, Visible: false, Layout: VBox{MarginsZero: true}, Children: []Widget{
								e.comboRow("路由方式", "bastion=经跳板机隧道；hop=跳板机代 ssh 免密；direct=本机直连", viaChoices, &e.hostVia, e.onHostViaChanged),
								Composite{
									AssignTo: &e.hostBastionRow,
									Layout:   HBox{MarginsZero: true},
									Children: []Widget{
										Label{Text: "所属跳板机", MinSize: Size{Width: 128}, MaxSize: Size{Width: 128}},
										ComboBox{
											AssignTo: &e.hostBastion,
											MinSize:  Size{Width: 180},
											MaxSize:  Size{Width: 220},
											OnCurrentIndexChanged: func() {
												if e.loading {
													return
												}
												e.dirty = true
												e.updateHostViaLayout()
											},
										},
										Label{Text: "多台跳板机时必选，仅一台可留空", TextColor: hintGray},
									},
								},
								Label{AssignTo: &e.hostViaHint, TextColor: hintAmber, MinSize: Size{Height: 36}},
								e.comboRow("AI 权限", "仅查看允许读文件和搜索；执行与写入需完整权限", accessChoices, &e.hostAccess, nil),
								e.textRow("用户名", "目标机登录用户名", &e.hostUser),
								wrapRow(&e.hostAddressRow, e.textRow("地址", "direct 必填；bastion 无法解析节点名时填 IP/域名", &e.hostAddress)),
								e.textRow("端口", "SSH 端口（direct/bastion 默认 22；hop 为 ssh -p）", &e.hostPort),
								wrapRow(&e.hostAuthRow, e.comboRow("认证方式", "direct/bastion 认证方式（key=密钥，password=密码）", authChoices, &e.hostAuth, e.updateHostViaLayout)),
								wrapRow(&e.hostKeyRow, e.pathRow("私钥路径", "留空回退到所属跳板机 key 或默认密钥对", &e.hostKey)),
								wrapRow(&e.hostCertRow, e.pathRow("用户证书", "可选：CA 签发的 *-cert.pub", &e.hostCert)),
								wrapRow(&e.hostPasswordRow, e.secretRow("密码", "auth=password 时使用；留空则连接时弹窗输入", &e.hostPassword, &e.hostShowPassword)),
								wrapRow(&e.hostKnownHostsRow, e.pathRow("主机密钥记录", "可选：known_hosts 文件，密码节点建议配置", &e.hostKnownHosts)),
								wrapRow(&e.hostNodeRow, e.textRow("跳板机 ssh 目标", "hop 专用：留空则等于节点名", &e.hostNode)),
								wrapRow(&e.hostContainerRow, e.textRow("容器名", "hop 专用：设了就在 docker 容器内执行", &e.hostContainer)),
								wrapRow(&e.hostContainerUserRow, e.textRow("容器内用户", "hop 专用：docker exec -u（与登录用户独立）", &e.hostContainerUser)),
								e.textRow("默认工作目录", "远端 Linux 路径（容器节点为容器内路径）", &e.hostDefaultCWD),
								VSpacer{},
							}},
						},
					},
				}},
			}},
			Label{AssignTo: &e.testStatus, MinSize: Size{Height: 18}, TextColor: hintGray},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				PushButton{Text: "编辑原始 TOML…", OnClicked: e.editRaw},
				Label{Text: "保存会重写 config.toml（注释不保留，旧版备份为 config.toml.bak）", TextColor: hintGray},
				HSpacer{},
				PushButton{AssignTo: &e.testButton, Text: "测试此节点", Visible: false, OnClicked: e.testCurrent},
				PushButton{Text: "保存并应用", OnClicked: e.save},
				PushButton{Text: "关闭", OnClicked: func() { e.window.Cancel() }},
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
		items = append(items, []string{e.draft.entryLabel(entry)})
		if entry == want {
			pick = i
		}
	}
	e.entriesModel.set(items)
	_ = e.entriesView.SetCurrentIndex(pick)
	e.showEntry(e.entries[pick])
}

func (e *configurationEditor) selectEntry() {
	if e.loading {
		return
	}
	i := e.entriesView.CurrentIndex()
	if i < 0 || i >= len(e.entries) || e.entries[i] == e.activeSelection {
		return
	}
	if !e.commitActive() {
		e.loading = true
		for idx, entry := range e.entries {
			if entry == e.activeSelection {
				_ = e.entriesView.SetCurrentIndex(idx)
				break
			}
		}
		e.loading = false
		return
	}
	e.loading = true
	defer func() { e.loading = false }()
	// Refresh labels in case a host's via changed.
	items := make([][]string, 0, len(e.entries))
	for _, entry := range e.entries {
		items = append(items, []string{e.draft.entryLabel(entry)})
	}
	e.entriesModel.set(items)
	_ = e.entriesView.SetCurrentIndex(i)
	e.showEntry(e.entries[i])
}

func selectCombo(cb *walk.ComboBox, choices []string, value string) {
	for i, c := range choices {
		if c == value {
			_ = cb.SetCurrentIndex(i)
			return
		}
	}
	_ = cb.SetCurrentIndex(0)
}

func toCRLF(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
}

func (e *configurationEditor) showEntry(entry configEntry) {
	e.activeSelection = entry
	e.formScroll.SetSuspended(true)
	defer e.formScroll.SetSuspended(false)

	e.daemonPanel.SetVisible(entry.section == "daemon")
	e.hostsPanel.SetVisible(entry.section == "hosts")
	e.skillsPanel.SetVisible(entry.section == "skills")
	e.bastionPanel.SetVisible(entry.section == "bastion")
	e.hostPanel.SetVisible(entry.section == "host")

	data := e.draft.fields(entry)
	switch entry.section {
	case "daemon":
		_ = e.sectionTitle.SetText("服务 [daemon]（端口等改动需重启服务）")
		_ = e.daemonPort.SetText(configFieldValue(data["port"]))
		_ = e.daemonAuditLog.SetText(configFieldValue(data["audit_log"]))
		_ = e.daemonTimeout.SetText(configFieldValue(data["connect_timeout"]))
		_ = e.daemonHeartbeat.SetText(configFieldValue(data["heartbeat_interval"]))
		_ = e.daemonGPUPoll.SetText(configFieldValue(data["gpu_poll_interval"]))
		e.daemonRemoteAuth.SetChecked(e.draft.boolField(entry, "remote_auth", false))
		e.daemonNoBastion.SetVisible(len(e.draft.bastionNames()) == 0)

	case "hosts":
		_ = e.sectionTitle.SetText("白名单 [hosts]")
		_ = e.hostsAllowedText.SetText(toCRLF(e.draft.allowedLines()))

	case "skills":
		_ = e.sectionTitle.SetText("Skills [skills]")
		e.skillsEnabled.SetChecked(e.draft.boolField(entry, "enabled", true))
		e.skillsBundled.SetChecked(e.draft.boolField(entry, "include_bundled", true))
		_ = e.skillsCoreText.SetText(toCRLF(linesFromStringSlice(data["core"])))
		_ = e.skillsCoreLayers.SetText(strings.Join(parseLinesList(linesFromStringSlice(data["core_layers"])), ", "))
		_ = e.skillsCoreCategories.SetText(strings.Join(parseLinesList(linesFromStringSlice(data["core_categories"])), ", "))
		listMode := configFieldValue(data["list_mode"])
		if listMode == "" {
			listMode = "auto"
		}
		selectCombo(e.skillsListMode, listModeChoices, listMode)
		srcCount := 0
		if rawSources, ok := data["sources"].([]any); ok {
			srcCount = len(rawSources)
		}
		coreCount := len(parseLinesList(linesFromStringSlice(data["core"])))
		coreLayersCount := len(parseLinesList(linesFromStringSlice(data["core_layers"])))
		coreCatsCount := len(parseLinesList(linesFromStringSlice(data["core_categories"])))
		_ = e.skillsSourcesHint.SetText(fmt.Sprintf("当前分层预览：核心技能 %d 个 · 核心层 %d 个 · 核心类目 %d 个 · [[skills.sources]] 来源 %d 个（保存时保留全部 sources）", coreCount, coreLayersCount, coreCatsCount, srcCount))
		_ = e.skillsDirsText.SetText(toCRLF(linesFromStringSlice(data["dirs"])))
		_ = e.skillsTTL.SetText(configFieldValue(data["ttl_ms"]))
		scope := configFieldValue(data["cache_scope"])
		if scope == "" {
			scope = "private"
		}
		selectCombo(e.skillsCacheScope, cacheScopeChoices, scope)
		_ = e.skillsPageSize.SetText(configFieldValue(data["page_size"]))

	case "bastion":
		_ = e.sectionTitle.SetText(fmt.Sprintf("跳板机：%s（改动需重启服务）", entry.name))
		_ = e.bastionHost.SetText(configFieldValue(data["host"]))
		_ = e.bastionPort.SetText(configFieldValue(data["port"]))
		_ = e.bastionUser.SetText(configFieldValue(data["user"]))
		auth := configFieldValue(data["auth"])
		if auth == "" {
			auth = "key"
		}
		selectCombo(e.bastionAuth, authChoices, auth)
		_ = e.bastionKey.SetText(configFieldValue(data["key"]))
		e.bastionShowPassword.SetChecked(false)
		e.bastionPassword.SetPasswordMode(true)
		_ = e.bastionPassword.SetText(configFieldValue(data["password"]))
		_ = e.bastionKnownHosts.SetText(configFieldValue(data["known_hosts"]))
		_ = e.bastionKeepalive.SetText(configFieldValue(data["keepalive_interval"]))
		_ = e.bastionKeepaliveCount.SetText(configFieldValue(data["keepalive_count_max"]))

	case "host":
		_ = e.sectionTitle.SetText("节点：" + entry.name)
		via := configFieldValue(data["via"])
		if via == "" {
			via = "bastion"
		}
		selectCombo(e.hostVia, viaChoices, via)

		names := e.draft.bastionNames()
		e.bastionChoices = append([]string{""}, names...)
		selectedBastion := configFieldValue(data["bastion"])
		if selectedBastion != "" {
			found := false
			for _, name := range e.bastionChoices {
				if name == selectedBastion {
					found = true
					break
				}
			}
			if !found {
				e.bastionChoices = append(e.bastionChoices, selectedBastion)
			}
		}
		_ = e.hostBastion.SetModel(e.bastionChoices)
		selectCombo(e.hostBastion, e.bastionChoices, selectedBastion)

		accessLabel := accessValueToLabel(configFieldValue(data["access"]))
		if accessLabel == "" {
			accessLabel = accessLabelFull
		}
		selectCombo(e.hostAccess, accessChoices, accessLabel)

		_ = e.hostUser.SetText(configFieldValue(data["user"]))
		_ = e.hostAddress.SetText(configFieldValue(data["address"]))
		_ = e.hostPort.SetText(configFieldValue(data["port"]))
		auth := configFieldValue(data["auth"])
		if auth == "" {
			auth = "key"
		}
		selectCombo(e.hostAuth, authChoices, auth)
		_ = e.hostKey.SetText(configFieldValue(data["key"]))
		_ = e.hostCert.SetText(configFieldValue(data["cert"]))
		e.hostShowPassword.SetChecked(false)
		e.hostPassword.SetPasswordMode(true)
		_ = e.hostPassword.SetText(configFieldValue(data["password"]))
		_ = e.hostKnownHosts.SetText(configFieldValue(data["known_hosts"]))
		_ = e.hostNode.SetText(configFieldValue(data["node"]))
		_ = e.hostContainer.SetText(configFieldValue(data["container"]))
		_ = e.hostContainerUser.SetText(configFieldValue(data["container_user"]))
		_ = e.hostDefaultCWD.SetText(configFieldValue(data["default_cwd"]))
		e.updateHostViaLayout()
	}
	e.updateTestButton()
}

func (e *configurationEditor) updateTestButton() {
	if e.testButton == nil {
		return
	}
	e.testMu.Lock()
	busy := e.testing
	e.testMu.Unlock()
	if busy {
		_ = e.testButton.SetText("取消测试")
		e.testButton.SetVisible(true)
		return
	}
	switch e.activeSelection.section {
	case "host":
		_ = e.testButton.SetText("测试此节点")
		e.testButton.SetVisible(true)
	case "bastion":
		_ = e.testButton.SetText("测试此跳板机")
		e.testButton.SetVisible(true)
	default:
		e.testButton.SetVisible(false)
	}
}

func (e *configurationEditor) setTestStatus(text string, color walk.Color) {
	if e.testStatus == nil {
		return
	}
	e.testStatus.SetTextColor(color)
	_ = e.testStatus.SetText(text)
}

func (e *configurationEditor) cancelActiveTest() {
	e.testMu.Lock()
	cancel := e.testCancel
	e.testMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *configurationEditor) testCurrent() {
	e.testMu.Lock()
	if e.testing {
		cancel := e.testCancel
		e.testMu.Unlock()
		if cancel != nil {
			cancel()
		}
		e.setTestStatus("正在取消连接测试…", hintAmber)
		return
	}
	e.testMu.Unlock()

	entry := e.activeSelection
	if entry.section != "host" && entry.section != "bastion" {
		return
	}
	if !e.commitActive() {
		return
	}
	rawTOML, err := e.draft.serialize()
	if err != nil {
		e.report("校验配置", err)
		return
	}
	targetLabel := "节点 " + entry.name
	if entry.section == "bastion" {
		targetLabel = "跳板机 " + entry.name
	}
	testCtx, cancel := context.WithCancel(e.app.ctx)
	e.testMu.Lock()
	e.testing = true
	e.testCancel = cancel
	e.testGen++
	gen := e.testGen
	e.testMu.Unlock()

	e.updateTestButton()
	e.setTestStatus("正在测试 "+targetLabel+" …", hintAmber)

	go func() {
		defer cancel()
		msg, testErr := e.app.backend.TestDraftConnection(testCtx, rawTOML, entry.section, entry.name, e.promptInDialog)
		if e.closed.Load() {
			return
		}
		e.window.Synchronize(func() {
			if e.closed.Load() {
				return
			}
			e.testMu.Lock()
			if e.testGen == gen {
				e.testing = false
				e.testCancel = nil
			}
			e.testMu.Unlock()
			e.updateTestButton()

			if testErr != nil {
				if errors.Is(testErr, context.Canceled) || errors.Is(testErr, ErrPromptCanceled) {
					e.setTestStatus("已取消测试 "+targetLabel, hintGray)
					return
				}
				firstLine := strings.SplitN(strings.TrimSpace(testErr.Error()), "\n", 2)[0]
				e.setTestStatus("测试失败（"+targetLabel+"）："+firstLine, statusFail)
				e.app.log("配置测试 " + targetLabel + " 失败: " + testErr.Error())
				walk.MsgBox(e.window, "测试连接失败："+targetLabel, testErr.Error(), walk.MsgBoxOK|walk.MsgBoxIconError)
				return
			}
			firstLine := strings.SplitN(strings.TrimSpace(msg), "\n", 2)[0]
			e.setTestStatus("测试通过（"+targetLabel+"）："+firstLine, statusOK)
			e.app.log("配置测试 " + targetLabel + ": " + msg)
			walk.MsgBox(e.window, "测试连接成功："+targetLabel, msg, walk.MsgBoxOK|walk.MsgBoxIconInformation)
		})
	}()
}

func (e *configurationEditor) promptInDialog(ctx context.Context, prompt string, echo bool) (string, error) {
	if e.closed.Load() {
		return "", ErrPromptCanceled
	}
	type reply struct {
		value string
		err   error
	}
	answer := make(chan reply, 1)
	var finish sync.Once
	send := func(val string, err error) {
		finish.Do(func() {
			answer <- reply{value: val, err: err}
		})
	}
	var dlgMu sync.Mutex
	var dlg *walk.Dialog

	e.window.Synchronize(func() {
		if e.closed.Load() || ctx.Err() != nil {
			send("", ErrPromptCanceled)
			return
		}
		var input *walk.LineEdit
		var okBtn, cancelBtn *walk.PushButton
		var entered string
		var localDlg *walk.Dialog
		err := (Dialog{
			AssignTo:      &localDlg,
			Title:         "连接认证",
			MinSize:       Size{Width: 420},
			Layout:        VBox{},
			DefaultButton: &okBtn,
			CancelButton:  &cancelBtn,
			Children: []Widget{
				Label{Text: prompt},
				LineEdit{AssignTo: &input, PasswordMode: !echo},
				Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
					HSpacer{},
					PushButton{AssignTo: &okBtn, Text: "确定", OnClicked: func() {
						entered = input.Text()
						localDlg.Accept()
					}},
					PushButton{AssignTo: &cancelBtn, Text: "取消", OnClicked: func() { localDlg.Cancel() }},
				}},
			},
		}).Create(e.window)
		if err != nil {
			send("", err)
			return
		}
		dlgMu.Lock()
		dlg = localDlg
		dlgMu.Unlock()
		if ctx.Err() != nil {
			localDlg.Cancel()
			send("", ctx.Err())
			return
		}
		res := localDlg.Run()
		dlgMu.Lock()
		dlg = nil
		dlgMu.Unlock()
		if res == walk.DlgCmdOK {
			send(entered, nil)
		} else {
			send("", ErrPromptCanceled)
		}
	})

	select {
	case resp := <-answer:
		return resp.value, resp.err
	case <-ctx.Done():
		if !e.closed.Load() {
			e.window.Synchronize(func() {
				dlgMu.Lock()
				d := dlg
				dlgMu.Unlock()
				if d != nil {
					d.Cancel()
				}
			})
		}
		return "", ctx.Err()
	}
}

func (e *configurationEditor) currentChoice(cb *walk.ComboBox, choices []string, fallback string) string {
	idx := cb.CurrentIndex()
	if idx >= 0 && idx < len(choices) {
		return choices[idx]
	}
	return fallback
}

func (e *configurationEditor) onHostViaChanged() {
	via := e.currentChoice(e.hostVia, viaChoices, "bastion")
	if e.hostAddress != nil && e.hostNode != nil {
		curAddr := e.hostAddress.Text()
		curNode := e.hostNode.Text()
		nextAddr, nextNode := syncHostEndpointForVia(via, curAddr, curNode)
		if nextAddr != curAddr {
			_ = e.hostAddress.SetText(nextAddr)
		}
		if nextNode != curNode {
			_ = e.hostNode.SetText(nextNode)
		}
	}
	e.updateHostViaLayout()
}

func (e *configurationEditor) updateHostViaLayout() {
	via := e.currentChoice(e.hostVia, viaChoices, "bastion")
	bastion := e.currentChoice(e.hostBastion, e.bastionChoices, "")
	auth := e.currentChoice(e.hostAuth, authChoices, "key")
	isHop := via == "hop"
	isPassword := auth == "password"

	if !e.loading && e.formScroll != nil {
		e.formScroll.SetSuspended(true)
		defer e.formScroll.SetSuspended(false)
	}
	e.hostBastionRow.SetVisible(via != "direct")
	e.hostAddressRow.SetVisible(!isHop)
	e.hostAuthRow.SetVisible(!isHop)
	e.hostKeyRow.SetVisible(!isHop && !isPassword)
	e.hostCertRow.SetVisible(!isHop && !isPassword)
	e.hostPasswordRow.SetVisible(!isHop && isPassword)
	e.hostKnownHostsRow.SetVisible(!isHop)
	e.hostNodeRow.SetVisible(isHop)
	e.hostContainerRow.SetVisible(isHop)
	e.hostContainerUserRow.SetVisible(isHop)

	hint := viaHintText(via, bastion, len(e.draft.bastionNames()))
	if isHop && (auth == "password" || strings.TrimSpace(e.hostPassword.Text()) != "") {
		hint += "\r\n⚠ 当前配置带有 password 认证/密码，在 hop 模式下不会生效；如需密码登录请改选 bastion。"
	}
	_ = e.hostViaHint.SetText(hint)
}

func (e *configurationEditor) setParsedField(fields map[string]any, field configField, raw string) error {
	val, err := parseConfigValue(field, raw)
	if err != nil {
		return fmt.Errorf("%s: %w", field.label, err)
	}
	if val == nil {
		delete(fields, field.key)
	} else {
		fields[field.key] = val
	}
	return nil
}

func (e *configurationEditor) commitActive() bool {
	entry := e.activeSelection
	if entry.section == "" {
		return true
	}
	data := e.draft.fields(entry)
	var err error
	switch entry.section {
	case "daemon":
		if e.daemonRemoteAuth.Checked() {
			data["remote_auth"] = true
		} else {
			delete(data, "remote_auth")
		}
		for _, item := range []struct {
			field configField
			val   string
		}{
			{configField{"port", "监听端口", "integer"}, e.daemonPort.Text()},
			{configField{"audit_log", "审计日志", "path"}, e.daemonAuditLog.Text()},
			{configField{"connect_timeout", "目标机建连超时", "number"}, e.daemonTimeout.Text()},
			{configField{"heartbeat_interval", "心跳间隔", "number"}, e.daemonHeartbeat.Text()},
			{configField{"gpu_poll_interval", "卡状态刷新间隔", "number"}, e.daemonGPUPoll.Text()},
		} {
			if err = e.setParsedField(data, item.field, item.val); err != nil {
				break
			}
		}

	case "hosts":
		e.draft.setAllowedLines(e.hostsAllowedText.Text())

	case "skills":
		data["enabled"] = e.skillsEnabled.Checked()
		data["include_bundled"] = e.skillsBundled.Checked()
		e.draft.setStringListField(entry, "core", e.skillsCoreText.Text())
		e.draft.setStringListField(entry, "core_layers", strings.NewReplacer(",", "\n", "，", "\n", ";", "\n").Replace(e.skillsCoreLayers.Text()))
		e.draft.setStringListField(entry, "core_categories", strings.NewReplacer(",", "\n", "，", "\n", ";", "\n").Replace(e.skillsCoreCategories.Text()))
		listMode := e.currentChoice(e.skillsListMode, listModeChoices, "auto")
		if listMode == "auto" {
			delete(data, "list_mode")
		} else {
			data["list_mode"] = listMode
		}
		e.draft.setStringListField(entry, "dirs", e.skillsDirsText.Text())
		scope := e.currentChoice(e.skillsCacheScope, cacheScopeChoices, "private")
		data["cache_scope"] = scope
		for _, item := range []struct {
			field configField
			val   string
		}{
			{configField{"ttl_ms", "缓存有效期", "integer"}, e.skillsTTL.Text()},
			{configField{"page_size", "分页大小", "integer"}, e.skillsPageSize.Text()},
		} {
			if err = e.setParsedField(data, item.field, item.val); err != nil {
				break
			}
		}

	case "bastion":
		auth := e.currentChoice(e.bastionAuth, authChoices, "key")
		if auth == "key" {
			delete(data, "auth")
		} else {
			data["auth"] = auth
		}
		for _, item := range []struct {
			field configField
			val   string
		}{
			{configField{"host", "地址", "text"}, e.bastionHost.Text()},
			{configField{"port", "端口", "integer"}, e.bastionPort.Text()},
			{configField{"user", "用户名", "text"}, e.bastionUser.Text()},
			{configField{"key", "私钥路径", "path"}, e.bastionKey.Text()},
			{configField{"password", "密码", "secret"}, e.bastionPassword.Text()},
			{configField{"known_hosts", "主机密钥记录", "path"}, e.bastionKnownHosts.Text()},
			{configField{"keepalive_interval", "保活间隔", "number"}, e.bastionKeepalive.Text()},
			{configField{"keepalive_count_max", "保活失败次数", "integer"}, e.bastionKeepaliveCount.Text()},
		} {
			if err = e.setParsedField(data, item.field, item.val); err != nil {
				break
			}
		}

	case "host":
		via := e.currentChoice(e.hostVia, viaChoices, "bastion")
		if via == "bastion" {
			delete(data, "via")
		} else {
			data["via"] = via
		}
		bastion := e.currentChoice(e.hostBastion, e.bastionChoices, "")
		if via == "direct" || bastion == "" {
			delete(data, "bastion")
		} else {
			data["bastion"] = bastion
		}
		accessLabel := e.currentChoice(e.hostAccess, accessChoices, accessLabelFull)
		var accessVal string
		accessVal, err = accessLabelToValue(accessLabel)
		if err == nil {
			data["access"] = accessVal
		}
		if err == nil {
			var fieldsToCommit []struct {
				field configField
				val   string
			}
			fieldsToCommit = append(fieldsToCommit,
				struct {
					field configField
					val   string
				}{configField{"user", "用户名", "text"}, e.hostUser.Text()},
				struct {
					field configField
					val   string
				}{configField{"port", "端口", "integer"}, e.hostPort.Text()},
				struct {
					field configField
					val   string
				}{configField{"default_cwd", "默认工作目录", "text"}, e.hostDefaultCWD.Text()},
			)
			if via == "hop" {
				delete(data, "address")
				delete(data, "auth")
				delete(data, "key")
				delete(data, "cert")
				delete(data, "password")
				delete(data, "known_hosts")
				fieldsToCommit = append(fieldsToCommit,
					struct {
						field configField
						val   string
					}{configField{"node", "跳板机 ssh 目标", "text"}, e.hostNode.Text()},
					struct {
						field configField
						val   string
					}{configField{"container", "容器名", "text"}, e.hostContainer.Text()},
					struct {
						field configField
						val   string
					}{configField{"container_user", "容器内用户", "text"}, e.hostContainerUser.Text()},
				)
			} else {
				delete(data, "node")
				delete(data, "container")
				delete(data, "container_user")
				auth := e.currentChoice(e.hostAuth, authChoices, "key")
				if auth == "key" {
					delete(data, "auth")
					delete(data, "password")
					fieldsToCommit = append(fieldsToCommit,
						struct {
							field configField
							val   string
						}{configField{"key", "私钥路径", "path"}, e.hostKey.Text()},
						struct {
							field configField
							val   string
						}{configField{"cert", "用户证书", "path"}, e.hostCert.Text()},
					)
				} else {
					data["auth"] = auth
					delete(data, "key")
					delete(data, "cert")
					fieldsToCommit = append(fieldsToCommit,
						struct {
							field configField
							val   string
						}{configField{"password", "密码", "secret"}, e.hostPassword.Text()},
					)
				}
				fieldsToCommit = append(fieldsToCommit,
					struct {
						field configField
						val   string
					}{configField{"address", "地址", "text"}, e.hostAddress.Text()},
					struct {
						field configField
						val   string
					}{configField{"known_hosts", "主机密钥记录", "path"}, e.hostKnownHosts.Text()},
				)
			}
			for _, item := range fieldsToCommit {
				if err = e.setParsedField(data, item.field, item.val); err != nil {
					break
				}
			}
		}
	}
	if err != nil {
		e.report("输入有误", err)
		return false
	}
	return true
}

func (e *configurationEditor) pickFile(target *walk.LineEdit) {
	if target == nil {
		return
	}
	dialog := walk.FileDialog{Title: "选择文件", FilePath: target.Text()}
	accepted, err := dialog.ShowOpen(e.window)
	if err != nil {
		e.report("选择文件", err)
	} else if accepted {
		_ = target.SetText(dialog.FilePath)
	}
}

func (e *configurationEditor) add(section string, copyCurrent bool) {
	if !e.commitActive() {
		return
	}
	var source configEntry
	prefix := "node"
	if section == "bastion" {
		if len(e.draft.bastionNames()) == 0 {
			prefix = "default"
		} else {
			prefix = "bastion"
		}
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
	if before.name == "" || !e.commitActive() {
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
	if !e.commitActive() {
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
	e.loadEntries(e.activeSelection)
	walk.MsgBox(e.window, "配置已保存", message, walk.MsgBoxOK|walk.MsgBoxIconInformation)
}

func (e *configurationEditor) editRaw() {
	if !e.commitActive() {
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
			TextEdit{AssignTo: &input, Text: toCRLF(initial), VScroll: true, HScroll: true},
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
