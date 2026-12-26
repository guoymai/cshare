// cshare Windows 管理面板
//
// 常驻系统托盘，提供图形化的节点与调度中心管理：
//   - 设置工作节点（Agent）或调度中心（Master）参数并保存到 ~/.cshare/app.json
//   - 启动/停止内置 cshare-cli.exe 服务进程（随面板退出自动结束，不留孤儿进程）
//   - 展示集群统计、节点列表、任务批次与实时日志
//   - 一键打开 master 的 Web 看板（自动带上 token）
package main

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
)

var (
	user32                  = syscall.NewLazyDLL("user32.dll")
	procFindWindowW         = user32.NewProc("FindWindowW")
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procIsIconic            = user32.NewProc("IsIconic")
)

const swRestore = 9

var singleInstanceHandle uintptr

// acquireSingleInstance returns false when another panel is already running;
// in that case the existing window is brought to the foreground.
func acquireSingleInstance() bool {
	name, _ := syscall.UTF16PtrFromString(`Local\cshare-control-panel-single-instance`)
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return true
	}
	if errno, ok := err.(syscall.Errno); ok && errno == 183 { // ERROR_ALREADY_EXISTS
		_ = syscall.CloseHandle(syscall.Handle(h))
		title, _ := syscall.UTF16PtrFromString(appTitle)
		if hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(title))); hwnd != 0 {
			if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
				procShowWindow.Call(hwnd, swRestore)
			} else {
				procShowWindow.Call(hwnd, 5) // SW_SHOW
			}
			procSetForegroundWindow.Call(hwnd)
		}
		return false
	}
	singleInstanceHandle = h
	return true
}

func main() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !acquireSingleInstance() {
		return
	}

	cfg := loadConfig()
	if _, err := os.Stat(configPath()); os.IsNotExist(err) {
		// 首次启动：落一份默认配置（工作节点 · 免密自动发现并加入）
		_ = saveConfig(cfg)
	}
	app := &App{cfg: cfg, stopCh: make(chan struct{})}
	if err := app.createWindow(); err != nil {
		walk.MsgBox(nil, appTitle, "启动管理面板失败："+err.Error(), walk.MsgBoxIconError)
		os.Exit(1)
	}
	app.loadConfigToForm()
	app.updateHeader()
	app.startPoller()

	// 免密自动加入：零配置即可启动，默认作为工作节点自动发现局域网 master。
	app.tabs.SetCurrentIndex(tabOverview)
	app.startService()
	app.mw.Run()

	app.quitting.Store(true)
	app.proc.Stop()
}
