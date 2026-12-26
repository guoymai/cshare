package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	createNoWindow               = 0x08000000
	jobObjectExtendedLimitInfo   = 9
	jobObjectLimitKillOnJobClose = 0x00002000
)

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW             = kernel32.NewProc("CreateMutexW")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32.NewProc("TerminateJobObject")
)

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectIOCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                jobObjectIOCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// createKillOnCloseJob returns a job handle that terminates every assigned
// process when the handle is closed (including when the panel crashes).
func createKillOnCloseJob() uintptr {
	h, _, _ := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return 0
	}
	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	r, _, _ := procSetInformationJobObject.Call(h, jobObjectExtendedLimitInfo, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if r == 0 {
		_ = windows.CloseHandle(windows.Handle(h))
		return 0
	}
	return h
}

func assignToJob(job uintptr, pid int) {
	if job == 0 {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	_, _, _ = procAssignProcessToJobObject.Call(job, uintptr(h))
}

// ProcManager runs cshare-cli.exe as a child process bound to a kill-on-close
// job object so no orphan worker is left behind when the panel exits.
type ProcManager struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	job      uintptr
	done     chan struct{}
	expected bool
	onExit   func(code int, expected bool)
}

func (m *ProcManager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cmd != nil
}

func (m *ProcManager) Start(cli, logPath string, args []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil {
		return errors.New("服务已在运行")
	}
	if _, err := os.Stat(cli); err != nil {
		return fmt.Errorf("缺少内置组件 %s，请重新安装 %s", filepath.Base(cli), appTitle)
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return fmt.Errorf("无法创建日志目录：%v", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("无法写入日志文件：%v", err)
	}
	stamp := time.Now().Format("2006-01-02 15:04:05")
	_, _ = fmt.Fprintf(logFile, "\n===== %s 启动 cshare %s =====\n", stamp, strings.Join(args, " "))

	cmd := exec.Command(cli, args...)
	cmd.Dir = filepath.Dir(cli)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	// CSHARE_PANEL tells the CLI's Windows self-upgrade to write "<exe>.upgrade"
	// instead of spawning its own replacement; the panel watches that flag and
	// relaunches the service with the new binary.
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if len(e) >= len("CSHARE_PANEL=") && strings.EqualFold(e[:len("CSHARE_PANEL=")], "CSHARE_PANEL=") {
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, "CSHARE_PANEL=1")
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("启动服务失败：%v", err)
	}

	job := createKillOnCloseJob()
	assignToJob(job, cmd.Process.Pid)

	done := make(chan struct{})
	m.cmd = cmd
	m.job = job
	m.done = done
	m.expected = false

	go func() {
		waitErr := cmd.Wait()
		_ = logFile.Close()
		code := 0
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		m.mu.Lock()
		expected := m.expected
		if m.cmd == cmd {
			if m.job != 0 {
				_ = windows.CloseHandle(windows.Handle(m.job))
				m.job = 0
			}
			m.cmd = nil
			close(done)
		}
		cb := m.onExit
		m.mu.Unlock()
		if cb != nil {
			cb(code, expected)
		}
	}()
	return nil
}

func (m *ProcManager) Stop() {
	m.mu.Lock()
	if m.cmd == nil {
		m.mu.Unlock()
		return
	}
	m.expected = true
	job := m.job
	proc := m.cmd.Process
	done := m.done
	if job != 0 {
		_, _, _ = procTerminateJobObject.Call(job, 1)
	} else if proc != nil {
		_ = proc.Kill()
	}
	m.mu.Unlock()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
	}
}

// cliPath locates the bundled cshare CLI next to the panel executable.
func cliPath() string {
	if p := strings.TrimSpace(os.Getenv("CSHARE_CLI")); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "cshare-cli.exe"
	}
	dir := filepath.Dir(exe)
	for _, name := range []string{"cshare-cli.exe", "cshare-windows-amd64.exe"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(dir, "cshare-cli.exe")
}
