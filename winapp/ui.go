package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"

	"cshare/internal/proto"
	"cshare/internal/toolchain"
)

const (
	tabOverview = iota
	tabNodes
	tabJobs
	tabEnv
	tabSettings
	tabLogs
)

var (
	colTitle   = walk.RGB(22, 74, 140)
	colPrimary = walk.RGB(24, 104, 188)
	colText    = walk.RGB(34, 40, 48)
	colGray    = walk.RGB(108, 116, 128)
	colGreen   = walk.RGB(22, 140, 76)
	colOrange  = walk.RGB(196, 112, 16)
	colRed     = walk.RGB(198, 50, 50)
)

const nodeOnlineWindowMS = 30_000

func mg(l, t, r, b int) Margins { return Margins{Left: l, Top: t, Right: r, Bottom: b} }

// tableModel is a simple string-grid walk.TableModel with optional per-cell colors.
type tableModel struct {
	walk.TableModelBase
	rows   [][]interface{}
	colors [][]walk.Color
}

func (m *tableModel) RowCount() int { return len(m.rows) }

func (m *tableModel) Value(row, col int) interface{} {
	if row < 0 || row >= len(m.rows) || col < 0 || col >= len(m.rows[row]) {
		return ""
	}
	return m.rows[row][col]
}

func (m *tableModel) StyleCell(style *walk.CellStyle) {
	row, col := style.Row(), style.Col()
	if row >= 0 && row < len(m.colors) && col >= 0 && col < len(m.colors[row]) {
		if c := m.colors[row][col]; c != 0 {
			style.TextColor = c
		}
	}
}

func (m *tableModel) setRows(rows [][]interface{}, colors [][]walk.Color) {
	m.rows = rows
	m.colors = colors
	m.PublishRowsReset()
}

// App holds the control panel state.
type App struct {
	mw   *walk.MainWindow
	tabs *walk.TabWidget

	cfgMu sync.Mutex
	cfg   Config

	// 最近一次解析出的 master 端点（免密自动加入时由局域网发现得到）
	epMu sync.Mutex
	ep   endpoint

	proc ProcManager

	// header
	lblStatus *walk.Label
	lblSub    *walk.Label
	lblInfo   *walk.Label
	btnToggle *walk.PushButton
	btnDash   *walk.PushButton
	btnLog    *walk.PushButton

	// overview
	statLabels   [6]*walk.Label
	lblSvcRole   *walk.Label
	lblSvcTarget *walk.Label
	lblSvcProc   *walk.Label
	lblOwnNode   *walk.Label
	lblUpgrade   *walk.Label

	// tables
	nodesModel *tableModel
	jobsModel  *tableModel
	envModel   *tableModel
	tvNodes    *walk.TableView
	tvJobs     *walk.TableView
	tvEnv      *walk.TableView
	envNodeIDs []string
	nodeIDs    []string

	// environment (toolchains)
	btnEnvInstall *walk.PushButton
	lblEnvHint    *walk.Label
	envBusy       atomic.Bool

	// node upgrade
	btnNodeUpgrade *walk.PushButton
	lblNodeHint    *walk.Label
	nodeBusy       atomic.Bool

	// settings
	rbAgent     *walk.RadioButton
	rbMaster    *walk.RadioButton
	leMaster    *walk.LineEdit
	leListen    *walk.LineEdit
	leToken     *walk.LineEdit
	leName      *walk.LineEdit
	leSlots     *walk.LineEdit
	cbWorker    *walk.CheckBox
	btnApply    *walk.PushButton
	lblFormHint *walk.Label

	// logs
	lblLogPath *walk.Label
	logView    *walk.TextEdit
	logSig     string

	// tray
	notify        *walk.NotifyIcon
	trayToggle    *walk.Action
	trayHintShown bool

	// runtime UI state
	state    *proto.StateView
	stateErr error
	exitMsg  string

	quitting   atomic.Bool
	refreshing atomic.Bool
	stopCh     chan struct{}
	stopOnce   sync.Once
}

func (a *App) getConfig() Config {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.cfg
}

func (a *App) setConfig(c Config) {
	a.cfgMu.Lock()
	a.cfg = c
	a.cfgMu.Unlock()
}

func (a *App) getEndpoint() endpoint {
	a.epMu.Lock()
	defer a.epMu.Unlock()
	return a.ep
}

func (a *App) setEndpoint(ep endpoint) {
	a.epMu.Lock()
	a.ep = ep
	a.epMu.Unlock()
}

func (a *App) createWindow() error {
	a.nodesModel = &tableModel{}
	a.jobsModel = &tableModel{}
	a.envModel = &tableModel{}

	baseFont := Font{Family: "Microsoft YaHei UI", PointSize: 9}
	titleFont := Font{Family: "Microsoft YaHei UI", PointSize: 16, Bold: true}
	statusFont := Font{Family: "Microsoft YaHei UI", PointSize: 11, Bold: true}
	statFont := Font{Family: "Microsoft YaHei UI", PointSize: 18, Bold: true}
	monoFont := Font{Family: "Consolas", PointSize: 9}

	statCard := func(title string, lbl **walk.Label) GroupBox {
		return GroupBox{
			Title:         title,
			StretchFactor: 1,
			MinSize:       Size{Width: 120, Height: 78},
			Layout:        VBox{Alignment: AlignHNearVNear, Margins: mg(12, 6, 12, 8), Spacing: 0},
			Children: []Widget{
				Label{AssignTo: lbl, Text: "—", Font: statFont, TextColor: colPrimary},
			},
		}
	}

	fieldRow := func(label string, field Widget) Composite {
		return Composite{
			Layout: HBox{MarginsZero: true, Spacing: 10},
			Children: []Widget{
				Label{
					Text:          label,
					MinSize:       Size{Width: 96, Height: 26},
					Alignment:     AlignHFarVCenter,
					TextAlignment: AlignFar,
					TextColor:     colText,
				},
				field,
			},
		}
	}

	header := Composite{
		Background: SolidColorBrush{Color: walk.RGB(255, 255, 255)},
		MinSize:    Size{Height: 68},
		Layout:     HBox{Margins: mg(16, 10, 16, 10), Spacing: 8},
		Children: []Widget{
			Composite{
				Layout: VBox{MarginsZero: true, Spacing: 3},
				Children: []Widget{
					Label{Text: appTitle, Font: titleFont, TextColor: colTitle},
					Label{Text: "局域网 CPU 算力共享 · 工作节点与调度中心管理", TextColor: colGray},
				},
			},
			HSpacer{},
			Composite{
				Layout: VBox{MarginsZero: true, Spacing: 3},
				Children: []Widget{
					Label{AssignTo: &a.lblStatus, Text: "● 未启动", Font: statusFont, TextColor: colGray, TextAlignment: AlignFar},
					Label{AssignTo: &a.lblSub, Text: "免密自动发现并加入", TextColor: colGray, TextAlignment: AlignFar},
				},
			},
		},
	}

	actionBar := Composite{
		Alignment: AlignHNearVNear, Layout: HBox{Margins: mg(14, 10, 14, 6), Spacing: 8},
		Children: []Widget{
			PushButton{AssignTo: &a.btnToggle, Text: "启动服务", MinSize: Size{Width: 104, Height: 32}, OnClicked: a.onToggleService},
			PushButton{AssignTo: &a.btnDash, Text: "打开 Web 看板", MinSize: Size{Width: 128, Height: 32}, OnClicked: a.onOpenDashboard},
			PushButton{AssignTo: &a.btnLog, Text: "查看日志", MinSize: Size{Width: 96, Height: 32}, OnClicked: a.onOpenLogFile},
			HSpacer{},
			Label{AssignTo: &a.lblInfo, Text: "", TextColor: colGray, Alignment: AlignHFarVCenter, TextAlignment: AlignFar},
		},
	}

	tabs := TabWidget{
		AssignTo:      &a.tabs,
		StretchFactor: 1,
		Pages: []TabPage{
			{
				Title:  "概览",
				Layout: VBox{Alignment: AlignHNearVNear, Margins: mg(12, 12, 12, 12), Spacing: 10},
				Children: []Widget{
					Composite{
						Alignment: AlignHNearVNear,
						MinSize:   Size{Width: 860},
						Layout:    HBox{MarginsZero: true, Spacing: 10},
						Children: []Widget{
							statCard("在线节点", &a.statLabels[0]),
							statCard("总槽位", &a.statLabels[1]),
							statCard("运行中", &a.statLabels[2]),
							statCard("排队中", &a.statLabels[3]),
							statCard("已完成", &a.statLabels[4]),
							statCard("失败", &a.statLabels[5]),
						},
					},
					GroupBox{
						Title:   "本机服务",
						MinSize: Size{Width: 860},
						Layout:  VBox{Alignment: AlignHNearVNear, Margins: mg(12, 10, 12, 10), Spacing: 7},
						Children: []Widget{
							Label{AssignTo: &a.lblSvcRole, Text: "角色：—", TextColor: colText},
							Label{AssignTo: &a.lblSvcTarget, Text: "目标：—", TextColor: colText},
							Label{AssignTo: &a.lblSvcProc, Text: "进程：未启动", TextColor: colText},
							Label{AssignTo: &a.lblOwnNode, Text: "本机节点：—", TextColor: colText},
							Label{AssignTo: &a.lblUpgrade, Text: "已发布升级包：—", TextColor: colText},
						},
					},
					GroupBox{
						Title:   "使用提示",
						MinSize: Size{Width: 860},
						Layout:  VBox{Alignment: AlignHNearVNear, Margins: mg(12, 10, 12, 10), Spacing: 4},
						Children: []Widget{
							Label{Text: "1. 默认「自动加入集群」（免密）：本机运行 master，与局域网内其他 cshare master 自动发现并选举 leader；被选为 leader 时统一调度，否则自动作为 follower 接入 leader 并贡献本机算力，无需任何配置。", TextColor: colGray},
							Label{Text: "2. 在「设置」可切换为纯工作节点（Agent，不参与选举、不提供看板）或调整口令/监听地址；口令留空 = 免密开放模式，填写口令则发现应答携带口令供自动认证。", TextColor: colGray},
							Label{Text: "3. 「打开 Web 看板」打开本机 http://127.0.0.1:7979/ 全局看板（follower 自动代理到 leader），可查看节点负载、任务进度并勾选本机参与调度的 CPU 核心。", TextColor: colGray},
							Label{Text: "4. 「环境」页查看各节点探测到的构建工具链（C/C++、Go、Node.js、Python、Rust、Git）与便携环境包缓存；缺少 C/C++ 编译器的 Windows 节点可一键安装 zig 编译器（自带 clang 与标准库，无需 Visual Studio）。", TextColor: colGray},
							Label{Text: "5. 「节点」页显示各节点版本号；集群发布升级包（cshare upgrade --from-dir dist）后选中落后节点点「升级所选节点」，节点自动下载校验、等待任务结束后原地替换重启（Windows 由面板自动拉起新服务）。", TextColor: colGray},
							Label{Text: "6. 关闭窗口时面板最小化到系统托盘，服务继续在后台运行；在托盘菜单选择「退出」才会停止服务。", TextColor: colGray},
						},
					},
					VSpacer{},
				},
			},
			{
				Title:  "节点",
				Layout: VBox{Alignment: AlignHNearVNear, Margins: mg(12, 12, 12, 12), Spacing: 8},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							Label{Text: "集群节点（来自 master /api/state，每 2 秒自动刷新）", TextColor: colGray, StretchFactor: 1, Alignment: AlignHNearVCenter},
							PushButton{AssignTo: &a.btnNodeUpgrade, Text: "升级所选节点", MinSize: Size{Width: 150, Height: 30}, MaxSize: Size{Width: 150, Height: 30}, OnClicked: a.onUpgradeNode},
						},
					},
					TableView{
						AssignTo:                 &a.tvNodes,
						StretchFactor:            1,
						AlternatingRowBG:         true,
						ColumnsSizable:           true,
						LastColumnStretched:      true,
						NotSortableByHeaderClick: true,
						Model:                    a.nodesModel,
						CellStyler:               a.nodesModel,
						Columns: []TableViewColumn{
							{Title: "节点名称", Width: 190},
							{Title: "状态", Width: 78},
							{Title: "版本", Width: 90},
							{Title: "升级", Width: 180},
							{Title: "池", Width: 130},
							{Title: "槽位（运行/总）", Width: 115},
							{Title: "CPU", Width: 64},
							{Title: "内存（已用/总）", Width: 145},
							{Title: "核数", Width: 55},
							{Title: "最后心跳", Width: 100},
						},
					},
					Label{Text: "自升级：发布升级包后，选中节点点右上角「升级所选节点」。节点在下一心跳收到指令，下载并校验 sha256，等待当前任务结束后原地替换重启（Windows 面板会自动拉起新服务），进度见列表。", TextColor: colGray},
					Label{AssignTo: &a.lblNodeHint, Text: "", TextColor: colGray},
				},
			},
			{
				Title:  "任务",
				Layout: VBox{Alignment: AlignHNearVNear, Margins: mg(12, 12, 12, 12), Spacing: 8},
				Children: []Widget{
					Label{Text: "任务批次（来自 master /api/state，每 2 秒自动刷新）", TextColor: colGray},
					TableView{
						AssignTo:                 &a.tvJobs,
						StretchFactor:            1,
						AlternatingRowBG:         true,
						ColumnsSizable:           true,
						LastColumnStretched:      true,
						NotSortableByHeaderClick: true,
						Model:                    a.jobsModel,
						CellStyler:               a.jobsModel,
						Columns: []TableViewColumn{
							{Title: "批次 ID", Width: 130},
							{Title: "名称", Width: 290},
							{Title: "发起人", Width: 170},
							{Title: "状态", Width: 90},
							{Title: "进度（完成/总数）", Width: 130},
							{Title: "运行", Width: 56},
							{Title: "排队", Width: 56},
							{Title: "失败", Width: 56},
							{Title: "创建时间", Width: 150},
						},
					},
				},
			},
			{
				Title:  "环境",
				Layout: VBox{Alignment: AlignHNearVNear, Margins: mg(12, 12, 12, 12), Spacing: 8},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							Label{Text: "各节点构建工具链探测（来自 master /api/state，每 2 秒自动刷新）", TextColor: colGray, StretchFactor: 1, Alignment: AlignHNearVCenter},
							PushButton{AssignTo: &a.btnEnvInstall, Text: "为所选节点安装 C/C++ 编译器", MinSize: Size{Width: 230, Height: 30}, MaxSize: Size{Width: 230, Height: 30}, OnClicked: a.onInstallCCompiler},
						},
					},
					TableView{
						AssignTo:                 &a.tvEnv,
						StretchFactor:            1,
						AlternatingRowBG:         true,
						ColumnsSizable:           true,
						LastColumnStretched:      true,
						NotSortableByHeaderClick: true,
						Model:                    a.envModel,
						CellStyler:               a.envModel,
						Columns: []TableViewColumn{
							{Title: "节点名称", Width: 190},
							{Title: "状态", Width: 64},
							{Title: "C/C++", Width: 165},
							{Title: "Go", Width: 120},
							{Title: "Node.js", Width: 105},
							{Title: "Python", Width: 120},
							{Title: "Rust", Width: 110},
							{Title: "Git", Width: 100},
							{Title: "便携环境", Width: 225},
							{Title: "环境任务", Width: 240},
						},
					},
					Label{Text: "缺少 C/C++ 编译器的节点（典型：没装 Visual Studio / MSVC / gcc / clang 的 Windows 机器）选中后点右上角按钮一键安装：master 在节点下一次心跳下发，节点后台下载 zig（约 75MB，自带 clang 与标准库）并自动配置到任务 PATH（cc / gcc / clang），无需重启或 sudo。", TextColor: colGray},
					Label{AssignTo: &a.lblEnvHint, Text: "", TextColor: colGray},
					VSpacer{},
				},
			},
			{
				Title:  "设置",
				Layout: VBox{Alignment: AlignHNearVNear, Margins: mg(12, 12, 12, 12), Spacing: 10},
				Children: []Widget{
					GroupBox{
						Title:   "运行角色",
						MinSize: Size{Width: 860},
						Layout:  VBox{Alignment: AlignHNearVNear, Margins: mg(12, 10, 12, 10), Spacing: 6},
						Children: []Widget{
							RadioButton{AssignTo: &a.rbMaster, Text: "自动加入集群（Master，推荐/默认）：本机运行 master，自动选举或跟随 leader 并贡献算力，提供本机看板（免密）", OnClicked: a.onRoleChanged},
							RadioButton{AssignTo: &a.rbAgent, Text: "纯工作节点（Agent）：不参与选举、不提供看板，免密自动发现并加入 leader 贡献算力", OnClicked: a.onRoleChanged},
						},
					},
					GroupBox{
						Title:   "连接与节点",
						MinSize: Size{Width: 860},
						Layout:  VBox{Alignment: AlignHNearVNear, Margins: mg(12, 10, 12, 10), Spacing: 8},
						Children: []Widget{
							fieldRow("Master 地址", LineEdit{AssignTo: &a.leMaster, CueBanner: "留空 = 自动发现并加入（免密）；也可手动填写 http://192.168.1.20:7979", StretchFactor: 1}),
							fieldRow("监听地址", LineEdit{AssignTo: &a.leListen, CueBanner: ":7979（仅调度中心使用）", StretchFactor: 1}),
							fieldRow("口令 Token", LineEdit{AssignTo: &a.leToken, CueBanner: "留空 = 免密（自动采用 master 发现应答中的口令）；仅需强制校验时填写", StretchFactor: 1}),
							fieldRow("节点名称", LineEdit{AssignTo: &a.leName, CueBanner: "留空默认使用本机主机名", StretchFactor: 1}),
							fieldRow("并发槽位", LineEdit{AssignTo: &a.leSlots, CueBanner: "留空 = 自动（调度中心 = 全部核心，工作节点 = 核数-1）；等于核数即全核参与", StretchFactor: 1}),
							CheckBox{AssignTo: &a.cbWorker, Text: "本机同时作为工作节点加入调度（Master 模式默认开启，勾选对应 --worker）"},
							Label{Text: "自动加入模式：默认以 Master 运行并通过局域网 UDP 7978 自动发现/选举/跟随 leader（免密开放模式，口令留空即不校验）；纯 Agent 模式不填 Master 地址时同样会自动发现 leader 并采用发现应答中的口令完成自动认证。", TextColor: colGray},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 12},
						Children: []Widget{
							PushButton{AssignTo: &a.btnApply, Text: "保存并应用", MinSize: Size{Width: 120, Height: 32}, MaxSize: Size{Width: 120, Height: 32}, OnClicked: a.onSaveAndApply},
							Label{AssignTo: &a.lblFormHint, Text: "", StretchFactor: 1, Alignment: AlignHNearVCenter, TextColor: colGray},
						},
					},
					Label{Text: "保存后配置写入 ~/.cshare/app.json（与 macOS 菜单栏应用共用同一份配置格式）；若服务正在运行会自动重启使其生效。", TextColor: colGray},
					VSpacer{},
				},
			},
			{
				Title:  "日志",
				Layout: VBox{Alignment: AlignHNearVNear, Margins: mg(12, 12, 12, 12), Spacing: 8},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							Label{AssignTo: &a.lblLogPath, Text: "日志：—", TextColor: colGray, StretchFactor: 1, Alignment: AlignHNearVCenter},
							PushButton{Text: "刷新", MinSize: Size{Width: 72, Height: 28}, OnClicked: func() { a.refreshLog(true) }},
							PushButton{Text: "用记事本打开", MinSize: Size{Width: 110, Height: 28}, OnClicked: a.onOpenLogFile},
						},
					},
					TextEdit{
						AssignTo:      &a.logView,
						StretchFactor: 1,
						ReadOnly:      true,
						VScroll:       true,
						HScroll:       true,
						Font:          monoFont,
						TextColor:     colText,
					},
				},
			},
		},
	}

	icon := walk.IconApplication()
	mwDecl := MainWindow{
		AssignTo: &a.mw,
		Title:    appTitle,
		Icon:     icon,
		Font:     baseFont,
		Size:     Size{Width: 1060, Height: 730},
		MinSize:  Size{Width: 920, Height: 640},
		Layout:   VBox{MarginsZero: true, Spacing: 0},
		Children: []Widget{header, actionBar, tabs},
	}
	if err := mwDecl.Create(); err != nil {
		return err
	}

	a.proc.onExit = func(code int, expected bool) {
		if expected || a.quitting.Load() {
			return
		}
		a.mw.Synchronize(func() {
			// Windows self-upgrade: the CLI replaced cshare-cli.exe and wrote
			// "<exe>.upgrade" before exiting; relaunch with the new binary.
			if a.maybeRestartAfterUpgrade() {
				return
			}
			a.exitMsg = fmt.Sprintf("服务进程已退出（退出码 %d），详情请查看「日志」", code)
			a.updateHeader()
			a.refreshAsync()
		})
	}

	a.mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if a.quitting.Load() {
			return
		}
		*canceled = true
		a.hideToTray()
	})

	a.setupTray()
	return nil
}

// tvNodes/tvJobs are declared here to keep the struct literal above readable.
// (They are filled in by the builder via reflection-free AssignTo.)
func (a *App) setupTray() {
	ni, err := walk.NewNotifyIcon(a.mw)
	if err != nil {
		return
	}
	a.notify = ni
	if icon := walk.IconApplication(); icon != nil {
		_ = ni.SetIcon(icon)
	}
	_ = ni.SetToolTip(appTitle)

	menu := ni.ContextMenu()
	add := func(text string, fn func()) *walk.Action {
		act := walk.NewAction()
		_ = act.SetText(text)
		act.Triggered().Attach(fn)
		_ = menu.Actions().Add(act)
		return act
	}
	add("显示管理面板", a.showWindow)
	add("打开 Web 看板", a.onOpenDashboard)
	add("查看日志", a.onOpenLogFile)
	_ = menu.Actions().Add(walk.NewSeparatorAction())
	a.trayToggle = add("启动服务", a.onToggleService)
	_ = menu.Actions().Add(walk.NewSeparatorAction())
	add("退出", a.quit)

	ni.MouseUp().Attach(func(x, y int, button walk.MouseButton) {
		if button == walk.LeftButton {
			a.showWindow()
		}
	})
	_ = ni.SetVisible(true)
}

func (a *App) showWindow() {
	a.mw.Show()
	_ = a.mw.Activate()
}

func (a *App) hideToTray() {
	a.mw.Hide()
	if !a.trayHintShown {
		a.trayHintShown = true
		if a.notify != nil {
			_ = a.notify.ShowInfo(appTitle, "管理面板已最小化到系统托盘，服务继续在后台运行。点击托盘图标可重新打开。")
		}
	}
}

func (a *App) quit() {
	a.quitting.Store(true)
	a.stopOnce.Do(func() { close(a.stopCh) })
	a.proc.Stop()
	if a.notify != nil {
		_ = a.notify.SetVisible(false)
		a.notify.Dispose()
		a.notify = nil
	}
	_ = a.mw.Close()
}

// --- config <-> form ---------------------------------------------------------

func (a *App) loadConfigToForm() {
	cfg := a.getConfig()
	if cfg.Mode == modeMaster {
		a.rbMaster.SetChecked(true)
	} else {
		a.rbAgent.SetChecked(true)
	}
	_ = a.leMaster.SetText(cfg.Master)
	_ = a.leToken.SetText(cfg.Token)
	_ = a.leName.SetText(cfg.Name)
	if cfg.Slots > 0 {
		_ = a.leSlots.SetText(strconv.Itoa(cfg.Slots))
	} else {
		_ = a.leSlots.SetText("")
	}
	_ = a.leListen.SetText(cfg.Listen)
	a.cbWorker.SetChecked(!cfg.NoWorker)
	a.updateSettingsEnabled()
}

func (a *App) updateSettingsEnabled() {
	isMaster := a.rbMaster.Checked()
	a.leMaster.SetEnabled(!isMaster)
	a.leListen.SetEnabled(isMaster)
	a.cbWorker.SetEnabled(isMaster)
}

func (a *App) onRoleChanged() {
	a.updateSettingsEnabled()
	if a.rbMaster.Checked() {
		a.setFormHint("自动加入集群模式：本机运行 master 并参与局域网选举（Leader 统一调度 / Follower 自动接入），口令留空 = 免密开放模式。", colGray)
	} else {
		a.setFormHint("纯工作节点模式：Master 地址留空 = 免密自动发现并加入 leader；也可手动填写地址与口令。", colGray)
	}
}

func (a *App) setFormHint(msg string, color walk.Color) {
	_ = a.lblFormHint.SetText(msg)
	a.lblFormHint.SetTextColor(color)
}

func (a *App) readForm() (Config, error) {
	cur := a.getConfig()
	mode := modeAgent
	if a.rbMaster.Checked() {
		mode = modeMaster
	}
	master, err := normalizeMaster(a.leMaster.Text())
	if err != nil {
		return Config{}, fmt.Errorf("Master 地址无效：%v", err)
	}
	// 工作节点允许 Master 为空：即免密自动发现并加入模式。
	listen := cur.Listen
	if mode == modeMaster {
		listen, err = normalizeListen(a.leListen.Text())
		if err != nil {
			return Config{}, fmt.Errorf("监听地址无效：%v", err)
		}
	} else if l, err := normalizeListen(a.leListen.Text()); err == nil {
		listen = l
	}
	slots := 0
	if s := strings.TrimSpace(a.leSlots.Text()); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return Config{}, errors.New("并发槽位需为 0 或正整数（留空 = 自动：调度中心全部核心，工作节点核数-1）")
		}
		slots = n
	}
	name := strings.TrimSpace(a.leName.Text())
	if name == "" {
		name = defaultNodeName()
	}
	cfg := Config{
		Mode:     mode,
		Master:   master,
		Token:    strings.TrimSpace(a.leToken.Text()),
		Name:     name,
		Slots:    slots,
		Listen:   listen,
		NoWorker: !a.cbWorker.Checked(),
	}
	return normalizeConfig(cfg), nil
}

func (a *App) onSaveAndApply() {
	cfg, err := a.readForm()
	if err != nil {
		a.setFormHint(err.Error(), colRed)
		return
	}
	if err := saveConfig(cfg); err != nil {
		a.setFormHint("保存配置失败："+err.Error(), colRed)
		return
	}
	a.setConfig(cfg)
	a.setEndpoint(endpoint{})
	a.loadConfigToForm()

	if a.proc.Running() {
		a.proc.Stop()
	}
	a.exitMsg = ""
	a.startService()
	a.setFormHint("已保存并应用，服务已启动。可在「概览」查看运行状态。", colGreen)
	a.tabs.SetCurrentIndex(tabOverview)
}

// --- actions -----------------------------------------------------------------

func (a *App) onToggleService() {
	if a.proc.Running() {
		a.proc.Stop()
		a.exitMsg = ""
		a.updateHeader()
		a.refreshAsync()
		a.refreshLog(false)
		return
	}
	a.startService()
}

func (a *App) startService() {
	cfg := a.getConfig()
	a.exitMsg = ""
	if err := a.proc.Start(cliPath(), serviceLogPath(cfg.Mode), cfg.serviceArgs()); err != nil {
		a.exitMsg = err.Error()
		a.updateHeader()
		walk.MsgBox(a.mw, appTitle, err.Error(), walk.MsgBoxIconError)
		return
	}
	a.updateHeader()
	a.refreshAsync()
	a.refreshLog(true)
}

// upgradeMarkerPath is the flag file a CLI under CSHARE_PANEL=1 writes after
// swapping its own exe during a self-upgrade.
func (a *App) upgradeMarkerPath() string {
	return cliPath() + ".upgrade"
}

// maybeRestartAfterUpgrade relaunches the service when the CLI left an upgrade
// marker. Must be called on the UI thread. Returns true when an upgrade restart
// was handled (or is still waiting for the old process to exit).
func (a *App) maybeRestartAfterUpgrade() bool {
	if a.quitting.Load() {
		return false
	}
	marker := a.upgradeMarkerPath()
	data, err := os.ReadFile(marker)
	if err != nil {
		return false
	}
	if a.proc.Running() {
		// Marker written but old process has not exited yet; onExit will fire.
		return true
	}
	ver := strings.TrimSpace(string(data))
	_ = os.Remove(marker)
	a.exitMsg = ""
	a.startService()
	msg := "cshare 服务已自动升级并重新启动。"
	if ver != "" {
		msg = "cshare 服务已自动升级到 v" + strings.TrimPrefix(ver, "v") + " 并重新启动。"
	}
	a.setNodeHint("节点升级完成："+msg, colGreen)
	if a.notify != nil {
		_ = a.notify.ShowInfo(appTitle, msg)
	}
	// Log the upgrade restart in the service log for visibility.
	cfg := a.getConfig()
	if f, ferr := os.OpenFile(serviceLogPath(cfg.Mode), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); ferr == nil {
		_, _ = fmt.Fprintf(f, "%s 管理面板：检测到自升级标记，已用新版本重新启动 cshare 服务\n", time.Now().Format("2006-01-02 15:04:05"))
		_ = f.Close()
	}
	return true
}

func (a *App) onOpenDashboard() {
	cfg := a.getConfig()
	if cfg.Mode == modeMaster {
		a.openEndpoint(endpoint{URL: "http://127.0.0.1:" + listenPort(cfg.Listen), Token: cfg.Token})
		return
	}
	ep := a.getEndpoint()
	if cfg.Master != "" {
		tok := cfg.Token
		if tok == "" && ep.URL == cfg.Master {
			tok = ep.Token // 自动认证得到的口令
		}
		a.openEndpoint(endpoint{URL: cfg.Master, Token: tok})
		return
	}
	if ep.URL != "" {
		a.openEndpoint(ep)
		return
	}
	// 免密自动加入：还没解析到 master 时现场做一次局域网发现
	go func() {
		ep, err := resolveEndpoint(cfg)
		if a.quitting.Load() {
			return
		}
		if err == nil && ep.URL != "" {
			a.setEndpoint(ep)
			a.mw.Synchronize(func() { a.openEndpoint(ep) })
			a.refreshAsync()
			return
		}
		msg := "未发现局域网内的调度中心，请确认对方已启动 cshare master（自动发现 UDP 7978）后重试。"
		if err != nil {
			msg += "\n\n" + err.Error()
		}
		a.mw.Synchronize(func() { walk.MsgBox(a.mw, appTitle, msg, walk.MsgBoxIconWarning) })
	}()
}

func (a *App) openEndpoint(ep endpoint) {
	if ep.URL == "" {
		return
	}
	u := ep.URL + "/"
	if ep.Token != "" {
		u += "?token=" + url.QueryEscape(ep.Token)
	}
	if err := openURL(u); err != nil {
		walk.MsgBox(a.mw, appTitle, "无法打开浏览器："+err.Error(), walk.MsgBoxIconError)
	}
}

func (a *App) onOpenLogFile() {
	path := serviceLogPath(a.getConfig().Mode)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if _, err := os.Stat(path); err != nil {
		_ = os.WriteFile(path, []byte("（暂无日志：服务尚未启动）\n"), 0o644)
	}
	cmd := exec.Command("notepad.exe", path)
	if err := cmd.Start(); err != nil {
		walk.MsgBox(a.mw, appTitle, "无法打开日志文件："+err.Error(), walk.MsgBoxIconError)
	}
}

func openURL(u string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	return cmd.Start()
}

// --- polling & rendering -----------------------------------------------------

func (a *App) startPoller() {
	go func() {
		a.refreshAsync()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-a.stopCh:
				return
			case <-t.C:
				a.refreshAsync()
			}
		}
	}()
}

func (a *App) refreshAsync() {
	if !a.refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.refreshing.Store(false)
		cfg := a.getConfig()
		var (
			st  *proto.StateView
			err error
			ep  endpoint
		)
		switch {
		case !a.proc.Running():
			err = errors.New("服务未启动")
			ep = a.getEndpoint()
		case cfg.Mode == modeMaster:
			ep = endpoint{URL: "http://127.0.0.1:" + listenPort(cfg.Listen), Token: cfg.Token}
			st, err = fetchState(ep.URL, ep.Token)
		default:
			rp, rerr := resolveEndpoint(cfg)
			if rerr != nil || rp.URL == "" {
				err = rerr
				if err == nil {
					err = errors.New("未在局域网发现 cshare master（UDP 7978）")
				}
				ep = endpoint{Auto: cfg.Master == ""}
			} else {
				ep = rp
				st, err = fetchState(ep.URL, ep.Token)
			}
		}
		if a.quitting.Load() {
			return
		}
		a.setEndpoint(ep)
		a.mw.Synchronize(func() {
			if a.quitting.Load() {
				return
			}
			a.state = st
			a.stateErr = err
			a.applyState()
		})
	}()
}

func (a *App) applyState() {
	cfg := a.getConfig()
	st := a.state

	if st != nil {
		s := st.Stats
		_ = a.statLabels[0].SetText(fmt.Sprintf("%d / %d", s.OnlineNodes, s.Nodes))
		_ = a.statLabels[1].SetText(strconv.Itoa(s.TotalSlots))
		_ = a.statLabels[2].SetText(strconv.Itoa(s.Running))
		_ = a.statLabels[3].SetText(strconv.Itoa(s.Pending))
		_ = a.statLabels[4].SetText(strconv.Itoa(s.Done))
		_ = a.statLabels[5].SetText(strconv.Itoa(s.Failed))
		a.statLabels[5].SetTextColor(colorIf(s.Failed > 0, colRed, colPrimary))
		a.statLabels[2].SetTextColor(colorIf(s.Running > 0, colGreen, colPrimary))
	} else {
		for _, lbl := range a.statLabels {
			_ = lbl.SetText("—")
			lbl.SetTextColor(colPrimary)
		}
	}

	a.updateHeader()
	a.updateServiceDetails(cfg, st)
	a.updateTables(cfg, st)
	a.refreshLog(false)
}

func colorIf(cond bool, ifTrue, ifFalse walk.Color) walk.Color {
	if cond {
		return ifTrue
	}
	return ifFalse
}

func (a *App) updateHeader() {
	cfg := a.getConfig()
	running := a.proc.Running()
	ep := a.getEndpoint()
	autoMode := cfg.autoJoin()
	var text, sub string
	var color walk.Color

	switch {
	case !running:
		text, color = "● 已停止", colGray
		if a.exitMsg != "" {
			sub, color = a.exitMsg, colRed
		} else {
			sub = fmt.Sprintf("%s · %s", cfg.roleLabel(), formatDuration(cfg))
		}
	case cfg.Mode == modeMaster:
		if a.stateErr != nil {
			text, sub, color = "● 自动加入中，等待调度中心就绪…", a.stateErr.Error(), colOrange
		} else {
			authTxt := "免密开放模式"
			if cfg.Token != "" {
				authTxt = "口令校验"
			}
			var cv *proto.ClusterView
			if a.state != nil {
				cv = a.state.Cluster
			}
			switch {
			case cv != nil && cv.Role == "leader":
				text, color = "● 集群 Leader · 统一调度中", colGreen
				sub = fmt.Sprintf("127.0.0.1:%s · %s · 在线节点 %d · 总槽位 %d · 对等 master %d", listenPort(cfg.Listen), authTxt, a.state.Stats.OnlineNodes, a.state.Stats.TotalSlots, cv.Peers)
			case cv != nil && cv.Role == "follower":
				text, color = "● 已自动加入集群 · Follower", colGreen
				leader := cv.LeaderName
				if leader == "" {
					leader = cv.LeaderURL
				} else if cv.LeaderURL != "" {
					leader += "（" + cv.LeaderURL + "）"
				}
				sub = fmt.Sprintf("Leader：%s · 在线节点 %d · 总槽位 %d", leader, a.state.Stats.OnlineNodes, a.state.Stats.TotalSlots)
			case cv != nil && cv.Role == "candidate":
				text, sub, color = "● 集群选举中…", "正在局域网内选举 leader", colOrange
			default:
				text, color = "● 调度中心运行中 · 自动加入集群", colGreen
				sub = fmt.Sprintf("127.0.0.1:%s · %s", listenPort(cfg.Listen), authTxt)
				if a.state != nil {
					sub = fmt.Sprintf("127.0.0.1:%s · %s · 在线节点 %d · 总槽位 %d", listenPort(cfg.Listen), authTxt, a.state.Stats.OnlineNodes, a.state.Stats.TotalSlots)
				}
			}
		}
	case ep.URL == "":
		text, color = "● 自动发现中，等待局域网调度中心…", colOrange
		if a.stateErr != nil {
			sub = a.stateErr.Error()
		} else {
			sub = "免密自动加入 · UDP 7978"
		}
	case a.stateErr != nil:
		text, sub, color = "● 已发现 Master，等待状态就绪…", a.stateErr.Error(), colOrange
	default:
		if n := a.findOwnNode(cfg, a.state); n != nil && a.isOnline(n, a.state) {
			text, color = "● 运行中 · 已在线", colGreen
			sub = fmt.Sprintf("%s · 槽位 %d/%d · CPU %.0f%%", ep.URL, n.Running, n.Slots, n.CPUUsage)
		} else {
			text, sub, color = "● 已连接 Master，等待注册…", ep.URL, colOrange
		}
	}

	_ = a.lblStatus.SetText(text)
	a.lblStatus.SetTextColor(color)
	_ = a.lblSub.SetText(sub)

	if running {
		_ = a.btnToggle.SetText("停止服务")
	} else {
		_ = a.btnToggle.SetText("启动服务")
	}
	a.btnDash.SetEnabled(running)

	switch {
	case cfg.Mode == modeMaster:
		_ = a.lblInfo.SetText("本机 Web 看板：http://127.0.0.1:" + listenPort(cfg.Listen) + "/（全局视图，自动代理到 Leader）")
	case autoMode && ep.URL != "" && ep.Token != "":
		_ = a.lblInfo.SetText("已自动发现 Master：" + ep.URL + "（免密自动认证）")
	case autoMode && ep.URL != "":
		_ = a.lblInfo.SetText("已自动发现 Master：" + ep.URL + "（开放模式）")
	case cfg.Master != "" && ep.Token != "" && cfg.Token == "":
		_ = a.lblInfo.SetText("目标 Master：" + cfg.Master + "（自动认证）")
	case cfg.Master != "":
		_ = a.lblInfo.SetText("目标 Master：" + cfg.Master)
	default:
		_ = a.lblInfo.SetText("免密自动加入 · 正在局域网发现 Master（UDP 7978）")
	}

	if a.notify != nil {
		_ = a.notify.SetToolTip(appTitle + " · " + strings.TrimPrefix(text, "● "))
	}
	if a.trayToggle != nil {
		if running {
			_ = a.trayToggle.SetText("停止服务")
		} else {
			_ = a.trayToggle.SetText("启动服务")
		}
	}
}

func (a *App) updateServiceDetails(cfg Config, st *proto.StateView) {
	ep := a.getEndpoint()
	if cfg.Mode == modeMaster {
		worker := "已开启"
		if cfg.NoWorker {
			worker = "已关闭"
		}
		authTxt := "免密开放模式（节点自动发现并加入）"
		if cfg.Token != "" {
			authTxt = "口令校验（发现应答携带口令，节点可自动认证）"
		}
		roleTxt := "自动加入集群（Master）"
		if st != nil && st.Cluster != nil {
			cv := st.Cluster
			switch cv.Role {
			case "leader":
				roleTxt = "自动加入集群（Master）· 当前 Leader，统一调度"
			case "follower":
				leader := cv.LeaderName
				if leader == "" {
					leader = "leader"
				}
				if cv.LeaderURL != "" {
					leader += "（" + cv.LeaderURL + "）"
				}
				roleTxt = "自动加入集群（Master）· 当前 Follower → " + leader
			case "candidate":
				roleTxt = "自动加入集群（Master）· 正在选举 leader…"
			}
		}
		_ = a.lblSvcRole.SetText("角色：" + roleTxt)
		_ = a.lblSvcTarget.SetText(fmt.Sprintf("监听：%s · 本机 worker：%s · %s", cfg.Listen, worker, authTxt))
	} else {
		_ = a.lblSvcRole.SetText("角色：" + cfg.roleLabel())
		switch {
		case cfg.autoJoin() && ep.URL != "":
			authTxt := "开放模式"
			if ep.Token != "" {
				authTxt = "免密自动认证"
			}
			_ = a.lblSvcTarget.SetText(fmt.Sprintf("Master：%s（局域网自动发现 · %s）", ep.URL, authTxt))
		case cfg.autoJoin():
			_ = a.lblSvcTarget.SetText("Master：自动发现中（UDP 7978，免密自动加入）")
		case ep.Token != "" && cfg.Token == "":
			_ = a.lblSvcTarget.SetText("目标 Master：" + cfg.Master + "（已自动获取口令完成认证）")
		case cfg.Token == "":
			_ = a.lblSvcTarget.SetText("目标 Master：" + cfg.Master + "（免密，未设置口令）")
		default:
			_ = a.lblSvcTarget.SetText("目标 Master：" + cfg.Master)
		}
	}
	switch {
	case a.proc.Running():
		_ = a.lblSvcProc.SetText("进程：运行中 · 节点名 " + cfg.Name)
	case a.exitMsg != "":
		_ = a.lblSvcProc.SetText("进程：未运行（" + a.exitMsg + "）")
	default:
		_ = a.lblSvcProc.SetText("进程：未启动 · 节点名 " + cfg.Name)
	}

	switch {
	case st == nil:
		msg := "本机节点：—"
		if a.stateErr != nil {
			msg += "（" + a.stateErr.Error() + "）"
		}
		_ = a.lblOwnNode.SetText(msg)
	case cfg.Mode == modeMaster && cfg.NoWorker:
		_ = a.lblOwnNode.SetText("本机节点：未参与（--worker=false）")
	default:
		n := a.findOwnNode(cfg, st)
		if n == nil {
			_ = a.lblOwnNode.SetText("本机节点：尚未注册（节点名 " + cfg.Name + "）")
		} else {
			stateTxt := "在线"
			if !a.isOnline(n, st) {
				stateTxt = "离线"
			}
			_ = a.lblOwnNode.SetText(fmt.Sprintf("本机节点：%s · %s · %s · 槽位 %d/%d · CPU %.0f%% · 内存 %s / %s · 版本 %s",
				n.Name, stateTxt, n.Pool, n.Running, n.Slots, n.CPUUsage, fmtBytes(n.MemUsed), fmtBytes(n.MemTotal), formatVersion(n.Version)))
		}
	}

	if a.lblUpgrade != nil {
		switch {
		case st == nil:
			_ = a.lblUpgrade.SetText("已发布升级包：—")
			a.lblUpgrade.SetTextColor(colGray)
		case st.Upgrade != nil && st.Upgrade.Version != "":
			bins := "尚未缓存平台二进制"
			if len(st.Upgrade.Binaries) > 0 {
				bins = "已缓存 " + strings.Join(st.Upgrade.Binaries, ", ")
			}
			upgradable := 0
			for i := range st.Nodes {
				n := &st.Nodes[i]
				if n.Version != "" &&
					strings.TrimPrefix(n.Version, "v") != strings.TrimPrefix(st.Upgrade.Version, "v") &&
					a.isOnline(n, st) && hasUpgradeBinary(st.Upgrade, n.OS, n.Arch) {
					upgradable++
				}
			}
			_ = a.lblUpgrade.SetText(fmt.Sprintf("已发布升级包：%s · %s · 可升级在线节点 %d 台（在「节点」页选中后点「升级所选节点」）",
				formatVersion(st.Upgrade.Version), bins, upgradable))
			a.lblUpgrade.SetTextColor(colText)
		default:
			_ = a.lblUpgrade.SetText("已发布升级包：未发布（在任意机器执行 cshare upgrade --from-dir dist 发布后，可在「节点」页一键升级节点）")
			a.lblUpgrade.SetTextColor(colGray)
		}
	}
}

func (a *App) findOwnNode(cfg Config, st *proto.StateView) *proto.Node {
	if st == nil {
		return nil
	}
	for i := range st.Nodes {
		if st.Nodes[i].Name == cfg.Name {
			return &st.Nodes[i]
		}
	}
	return nil
}

func (a *App) isOnline(n *proto.Node, st *proto.StateView) bool {
	now := int64(0)
	if st != nil {
		now = st.Now
	}
	if now == 0 {
		now = proto.NowMS()
	}
	return now-n.LastSeen <= nodeOnlineWindowMS
}

func (a *App) updateTables(cfg Config, st *proto.StateView) {
	if st == nil {
		a.nodesModel.setRows(nil, nil)
		a.jobsModel.setRows(nil, nil)
		a.envModel.setRows(nil, nil)
		a.envNodeIDs = nil
		a.nodeIDs = nil
		return
	}

	nodeRows := make([][]interface{}, 0, len(st.Nodes))
	nodeColors := make([][]walk.Color, 0, len(st.Nodes))
	nodeIDs := make([]string, 0, len(st.Nodes))
	for i := range st.Nodes {
		n := &st.Nodes[i]
		online := a.isOnline(n, st)
		name := n.Name
		if n.Name == cfg.Name {
			name += "（本机）"
		}
		stateTxt, stateCol := "○ 离线", colGray
		if online {
			stateTxt, stateCol = "● 在线", colGreen
		}
		upTxt, upCol := nodeUpgradeCell(n, st, online)
		row := []interface{}{
			name,
			stateTxt,
			formatVersion(n.Version),
			upTxt,
			n.Pool,
			fmt.Sprintf("%d / %d", n.Running, n.Slots),
			fmt.Sprintf("%.0f%%", n.CPUUsage),
			fmt.Sprintf("%s / %s", fmtBytes(n.MemUsed), fmtBytes(n.MemTotal)),
			n.Cores,
			relTime(st.Now, n.LastSeen),
		}
		colors := make([]walk.Color, len(row))
		colors[0] = colText
		colors[1] = stateCol
		colors[2] = colText
		colors[3] = upCol
		nodeRows = append(nodeRows, row)
		nodeColors = append(nodeColors, colors)
		nodeIDs = append(nodeIDs, n.ID)
	}
	a.nodeIDs = nodeIDs
	a.nodesModel.setRows(nodeRows, nodeColors)

	jobs := make([]proto.Job, len(st.Jobs))
	copy(jobs, st.Jobs)
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].CreatedAt > jobs[j].CreatedAt })

	jobRows := make([][]interface{}, 0, len(jobs))
	jobColors := make([][]walk.Color, 0, len(jobs))
	for _, j := range jobs {
		statusTxt, statusCol := jobStatus(j.Status)
		by := j.SubmittedBy
		if by == "" {
			by = "—"
		}
		row := []interface{}{
			j.ID,
			j.Name,
			by,
			statusTxt,
			fmt.Sprintf("%d / %d", j.Done, j.Total),
			j.Running,
			j.Pending,
			j.Failed,
			fmtTime(j.CreatedAt),
		}
		colors := make([]walk.Color, len(row))
		colors[3] = statusCol
		jobRows = append(jobRows, row)
		jobColors = append(jobColors, colors)
	}
	a.jobsModel.setRows(jobRows, jobColors)
	a.updateEnvTable(cfg, st)
}

// envToolchainCols is the fixed column order for the Environment tab; IDs come
// from internal/toolchain (catalog order: c, go, node, python, rust, git).
var envToolchainCols = []struct {
	ID    string
	Title string
}{
	{toolchain.C, "C/C++"},
	{toolchain.Go, "Go"},
	{toolchain.Node, "Node.js"},
	{toolchain.Python, "Python"},
	{toolchain.Rust, "Rust"},
	{toolchain.Git, "Git"},
}

func (a *App) updateEnvTable(cfg Config, st *proto.StateView) {
	rows := make([][]interface{}, 0, len(st.Nodes))
	colors := make([][]walk.Color, 0, len(st.Nodes))
	ids := make([]string, 0, len(st.Nodes))
	for i := range st.Nodes {
		n := &st.Nodes[i]
		online := a.isOnline(n, st)
		name := n.Name
		if n.Name == cfg.Name {
			name += "（本机）"
		}
		stateTxt, stateCol := "○ 离线", colGray
		if online {
			stateTxt, stateCol = "● 在线", colGreen
		}
		byID := make(map[string]*proto.Toolchain, len(n.Toolchains))
		for j := range n.Toolchains {
			byID[n.Toolchains[j].ID] = &n.Toolchains[j]
		}
		row := []interface{}{name, stateTxt}
		col := []walk.Color{colText, stateCol}
		for _, tc := range envToolchainCols {
			txt, c := toolchainCell(byID[tc.ID])
			row = append(row, txt)
			col = append(col, c)
		}
		pkgTxt, pkgCol := envPackagesCell(n)
		row = append(row, pkgTxt)
		col = append(col, pkgCol)
		taskTxt, taskCol := envTaskText(n)
		row = append(row, taskTxt)
		col = append(col, taskCol)
		rows = append(rows, row)
		colors = append(colors, col)
		ids = append(ids, n.ID)
	}
	a.envNodeIDs = ids
	a.envModel.setRows(rows, colors)
}

func toolchainCell(tc *proto.Toolchain) (string, walk.Color) {
	if tc == nil {
		return "未上报", colGray
	}
	switch {
	case tc.Installing:
		if tc.Progress > 0 {
			return fmt.Sprintf("安装中 %d%%", tc.Progress), colOrange
		}
		return "安装中…", colOrange
	case tc.Installed:
		v := shortVersion(tc.Version)
		if v == "" {
			v = "已安装"
		}
		if tc.Managed {
			v += " (cshare)"
		}
		return "✓ " + v, colGreen
	case tc.Error != "":
		return "安装失败", colRed
	case tc.Installable:
		return "未安装（可安装）", colOrange
	default:
		return "未安装", colGray
	}
}

func formatVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "—"
	}
	if strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}

func shortText(v string, max int) string {
	v = strings.TrimSpace(v)
	r := []rune(v)
	if max > 1 && len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return v
}

func upgradeStateLabel(state string) string {
	switch state {
	case proto.UpgradePending:
		return "待升级"
	case proto.UpgradeDownloading:
		return "下载中"
	case proto.UpgradeVerifying:
		return "校验中"
	case proto.UpgradeWaiting:
		return "等待任务结束"
	case proto.UpgradeApplying:
		return "重启中"
	case proto.UpgradeDone:
		return "已升级"
	case proto.UpgradeFailed:
		return "失败"
	default:
		return state
	}
}

func hasUpgradeBinary(info *proto.UpgradeInfo, osName, arch string) bool {
	if info == nil {
		return false
	}
	key := osName + "-" + arch
	for _, b := range info.Binaries {
		if b == key {
			return true
		}
	}
	return false
}

func nodeUpgradeCell(n *proto.Node, st *proto.StateView, online bool) (string, walk.Color) {
	if n.Upgrade != nil && n.Upgrade.State != "" {
		u := n.Upgrade
		ver := formatVersion(u.Version)
		switch u.State {
		case proto.UpgradeDone:
			// Master keeps the last "done" status per node id; only trust it
			// when the node actually reports the upgraded version.
			if n.Version != "" && strings.TrimPrefix(n.Version, "v") == strings.TrimPrefix(u.Version, "v") {
				return "✓ 已升级 " + ver, colGreen
			}
		case proto.UpgradeFailed:
			msg := "升级失败"
			if u.Error != "" {
				msg += "：" + shortText(u.Error, 30)
			}
			return msg, colRed
		default:
			txt := upgradeStateLabel(u.State) + " " + ver
			if u.State == proto.UpgradeDownloading && u.Progress > 0 {
				txt += fmt.Sprintf(" %d%%", u.Progress)
			}
			return txt, colOrange
		}
	}
	if st == nil || st.Upgrade == nil || st.Upgrade.Version == "" {
		return "—", colGray
	}
	target := formatVersion(st.Upgrade.Version)
	if strings.TrimPrefix(n.Version, "v") == strings.TrimPrefix(st.Upgrade.Version, "v") && n.Version != "" {
		return "已是最新", colGray
	}
	if !hasUpgradeBinary(st.Upgrade, n.OS, n.Arch) {
		return "无此平台升级包", colGray
	}
	if online {
		return "可升级 → " + target, colOrange
	}
	return "可升级 → " + target + "（离线）", colGray
}

func envPackagesCell(n *proto.Node) (string, walk.Color) {
	if len(n.Envs) == 0 {
		return "—", colGray
	}
	for _, e := range n.Envs {
		if e.Installing {
			if e.Progress > 0 {
				return fmt.Sprintf("下载中 %s %s（%d%%）", e.ID, e.Version, e.Progress), colOrange
			}
			return fmt.Sprintf("下载中 %s %s…", e.ID, e.Version), colOrange
		}
	}
	for _, e := range n.Envs {
		if e.Error != "" && !e.Installed {
			return fmt.Sprintf("失败 %s：%s", e.ID, shortText(e.Error, 22)), colRed
		}
	}
	parts := make([]string, 0, len(n.Envs))
	for _, e := range n.Envs {
		if e.Installed {
			parts = append(parts, e.ID+" "+e.Version)
		}
	}
	if len(parts) == 0 {
		return "—", colGray
	}
	return shortText(strings.Join(parts, " · "), 34), colGreen
}

func envTaskText(n *proto.Node) (string, walk.Color) {
	for i := range n.Toolchains {
		tc := &n.Toolchains[i]
		if tc.Installing {
			if tc.Progress > 0 {
				return fmt.Sprintf("正在安装 %s（%d%%）", tc.Name, tc.Progress), colOrange
			}
			return "正在安装 " + tc.Name + "…", colOrange
		}
	}
	for i := range n.Toolchains {
		tc := &n.Toolchains[i]
		if tc.Error != "" && !tc.Installed {
			return "失败：" + tc.Error, colRed
		}
	}
	if len(n.EnvPending) > 0 {
		return "排队等待节点接收：" + strings.Join(n.EnvPending, ", "), colOrange
	}
	return "—", colGray
}

func shortVersion(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.IndexAny(v, "\r\n"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	r := []rune(v)
	if len(r) > 26 {
		return string(r[:25]) + "…"
	}
	return v
}

func (a *App) setEnvHint(msg string, color walk.Color) {
	if a.lblEnvHint == nil {
		return
	}
	_ = a.lblEnvHint.SetText(msg)
	a.lblEnvHint.SetTextColor(color)
}

func (a *App) setNodeHint(msg string, color walk.Color) {
	if a.lblNodeHint == nil {
		return
	}
	_ = a.lblNodeHint.SetText(msg)
	a.lblNodeHint.SetTextColor(color)
}

func (a *App) onUpgradeNode() {
	if !a.nodeBusy.CompareAndSwap(false, true) {
		return
	}
	fail := func(msg string, c walk.Color) {
		a.nodeBusy.Store(false)
		a.setNodeHint(msg, c)
	}
	idx := -1
	if a.tvNodes != nil {
		idx = a.tvNodes.CurrentIndex()
	}
	if idx < 0 || idx >= len(a.nodeIDs) {
		fail("请先在节点列表中选择一个节点。", colOrange)
		return
	}
	if a.state == nil {
		fail("暂未获取到集群状态，请稍后再试。", colOrange)
		return
	}
	var node *proto.Node
	for i := range a.state.Nodes {
		if a.state.Nodes[i].ID == a.nodeIDs[idx] {
			node = &a.state.Nodes[i]
			break
		}
	}
	if node == nil {
		fail("节点已不在集群列表中，请刷新后重试。", colOrange)
		return
	}
	nodeID, nodeName := node.ID, node.Name
	if a.state.Upgrade == nil || a.state.Upgrade.Version == "" {
		fail("尚未发布升级包：请先在一台机器执行 cshare upgrade --from-dir dist 发布版本。", colOrange)
		return
	}
	if node.Version != "" && strings.TrimPrefix(node.Version, "v") == strings.TrimPrefix(a.state.Upgrade.Version, "v") {
		fail("节点「"+nodeName+"」已是最新版本（"+formatVersion(node.Version)+"），无需升级。", colGreen)
		return
	}
	if node.Upgrade != nil && node.Upgrade.State != "" && node.Upgrade.State != proto.UpgradeDone && node.Upgrade.State != proto.UpgradeFailed {
		fail("节点「"+nodeName+"」正在升级（"+upgradeStateLabel(node.Upgrade.State)+"），请等待完成。", colOrange)
		return
	}
	if node.Upgrade != nil && node.Upgrade.State == proto.UpgradeDone &&
		node.Version != "" && strings.TrimPrefix(node.Version, "v") == strings.TrimPrefix(node.Upgrade.Version, "v") {
		fail("节点「"+nodeName+"」已是最新版本（"+formatVersion(node.Version)+"），无需升级。", colGreen)
		return
	}
	if !hasUpgradeBinary(a.state.Upgrade, node.OS, node.Arch) {
		fail("leader 尚未缓存 "+node.OS+"-"+node.Arch+" 平台的升级包，无法升级该节点。", colRed)
		return
	}
	cfg := a.getConfig()
	ep := a.getEndpoint()
	if cfg.Mode == modeMaster {
		ep = endpoint{URL: "http://127.0.0.1:" + listenPort(cfg.Listen), Token: cfg.Token}
	}
	if ep.URL == "" {
		fail("尚未发现 master，无法下发升级请求。", colRed)
		return
	}
	a.setNodeHint("正在向节点「"+nodeName+"」下发升级请求…", colGray)
	if a.btnNodeUpgrade != nil {
		a.btnNodeUpgrade.SetEnabled(false)
	}
	go func() {
		resp, err := startUpgrade(ep.URL, ep.Token, nodeID, false)
		if a.quitting.Load() {
			return
		}
		a.mw.Synchronize(func() {
			a.nodeBusy.Store(false)
			if a.btnNodeUpgrade != nil {
				a.btnNodeUpgrade.SetEnabled(true)
			}
			switch {
			case err != nil:
				a.setNodeHint("下发升级失败："+err.Error(), colRed)
			case resp != nil && len(resp.Targets) > 0:
				t := resp.Targets[0]
				a.setNodeHint(fmt.Sprintf("已向节点「%s」下发升级请求：%s → %s。节点将在下一心跳下载、校验 sha256，等待当前任务结束后重启替换（Windows 面板自动拉起新服务）。",
					t.Name, formatVersion(t.From), formatVersion(t.To)), colGreen)
			case resp != nil && len(resp.Skipped) > 0:
				sk := resp.Skipped[0]
				a.setNodeHint("未升级节点「"+sk.Name+"」："+sk.Reason, colOrange)
			default:
				a.setNodeHint("已提交升级请求，等待节点响应。", colGreen)
			}
			a.refreshAsync()
		})
	}()
}

func (a *App) onInstallCCompiler() {
	if !a.envBusy.CompareAndSwap(false, true) {
		return
	}
	fail := func(msg string, c walk.Color) {
		a.envBusy.Store(false)
		a.setEnvHint(msg, c)
	}
	idx := -1
	if a.tvEnv != nil {
		idx = a.tvEnv.CurrentIndex()
	}
	if idx < 0 || idx >= len(a.envNodeIDs) {
		fail("请先在列表中选择一个节点。", colOrange)
		return
	}
	if a.state == nil {
		fail("暂未获取到集群状态，请稍后再试。", colOrange)
		return
	}
	var node *proto.Node
	for i := range a.state.Nodes {
		if a.state.Nodes[i].ID == a.envNodeIDs[idx] {
			node = &a.state.Nodes[i]
			break
		}
	}
	if node == nil {
		fail("节点已不在集群列表中，请刷新后重试。", colOrange)
		return
	}
	nodeID, nodeName := node.ID, node.Name
	for i := range node.Toolchains {
		tc := &node.Toolchains[i]
		if tc.ID == toolchain.C {
			if tc.Installed {
				fail("节点「"+nodeName+"」已检测到 C/C++ 编译器，无需安装。", colGreen)
				return
			}
			if tc.Installing {
				fail("节点「"+nodeName+"」正在安装 "+tc.Name+"，请等待完成。", colOrange)
				return
			}
		}
	}
	if node.OS == "" || node.Arch == "" || !toolchain.AutoInstallSupported(toolchain.C, node.OS, node.Arch) {
		plat := node.OS + "/" + node.Arch
		if node.OS == "" || node.Arch == "" {
			plat = "未知平台"
		}
		fail("节点「"+nodeName+"」（"+plat+"）暂不支持自动安装 C/C++ 编译器。", colRed)
		return
	}
	cfg := a.getConfig()
	ep := a.getEndpoint()
	if cfg.Mode == modeMaster {
		ep = endpoint{URL: "http://127.0.0.1:" + listenPort(cfg.Listen), Token: cfg.Token}
	}
	if ep.URL == "" {
		fail("尚未发现 master，无法下发安装请求。", colRed)
		return
	}
	a.setEnvHint("正在向节点「"+nodeName+"」下发安装请求…", colGray)
	if a.btnEnvInstall != nil {
		a.btnEnvInstall.SetEnabled(false)
	}
	go func() {
		err := installToolchain(ep.URL, ep.Token, nodeID, toolchain.C)
		if a.quitting.Load() {
			return
		}
		a.mw.Synchronize(func() {
			a.envBusy.Store(false)
			if a.btnEnvInstall != nil {
				a.btnEnvInstall.SetEnabled(true)
			}
			if err != nil {
				a.setEnvHint("下发安装失败："+err.Error(), colRed)
			} else {
				a.setEnvHint("已向节点「"+nodeName+"」下发 C/C++ 编译器安装请求：节点接收后会在后台下载 zig（约 75MB）并自动配置，进度见列表。", colGreen)
			}
			a.refreshAsync()
		})
	}()
}

func jobStatus(s string) (string, walk.Color) {
	switch s {
	case "running":
		return "运行中", colPrimary
	case "done":
		return "已完成", colGreen
	case "failed":
		return "失败", colRed
	case "canceled":
		return "已取消", colGray
	default:
		return s, colText
	}
}

// --- log viewer --------------------------------------------------------------

func (a *App) refreshLog(force bool) {
	cfg := a.getConfig()
	path := serviceLogPath(cfg.Mode)
	sig := path + "|missing"
	if fi, err := os.Stat(path); err == nil {
		sig = fmt.Sprintf("%s|%d|%d", path, fi.Size(), fi.ModTime().UnixNano())
	}
	if !force && sig == a.logSig {
		return
	}
	a.logSig = sig
	_ = a.lblLogPath.SetText("日志文件：" + path)

	text := tailFile(path, 240, 96*1024)
	if strings.TrimSpace(text) == "" {
		if _, err := os.Stat(path); err != nil {
			text = "（暂无日志：服务尚未启动）"
		} else {
			text = "（日志为空）"
		}
	}
	// 原生 EDIT 控件只认 CRLF，纯 LF 会把多行挤成一行。
	text = strings.ReplaceAll(text, "\n", "\r\n")
	_ = a.logView.SetText(text)
}

func tailFile(path string, maxLines int, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	size := fi.Size()
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && int64(len(buf)) == 0 {
		return ""
	}
	if start > 0 {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	s := strings.ToValidUTF8(string(buf), "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

// --- formatting helpers ------------------------------------------------------

func fmtBytes(b uint64) string {
	const (
		kb = 1 << 10
		mb = 1 << 20
		gb = 1 << 30
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.0f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.0f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func fmtTime(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	return time.UnixMilli(ms).Format("01-02 15:04:05")
}

func relTime(now, ts int64) string {
	if ts <= 0 {
		return "—"
	}
	if now <= 0 {
		now = proto.NowMS()
	}
	d := now - ts
	switch {
	case d < 5000:
		return "刚刚"
	case d < 60_000:
		return fmt.Sprintf("%d 秒前", d/1000)
	default:
		return time.UnixMilli(ts).Format("15:04:05")
	}
}
