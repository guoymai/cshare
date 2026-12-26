//go:build windows

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// applyUpgrade replaces the running binary on Windows. Windows allows renaming
// a running executable (but not overwriting or deleting it), so the old binary
// is moved aside, the new one renamed into place, and then:
//   - under the management panel (CSHARE_PANEL=1) the panel restarts the
//     service when it sees the "<exe>.upgrade" flag;
//   - standalone, a detached new process is started before this one exits.
func applyUpgrade(exe, newPath string, mk upgradeMarker) error {
	dir := filepath.Dir(newPath)
	bak := exe + ".bak"
	_ = os.Remove(bak)
	markerPath := filepath.Join(dir, "pending.json")
	mk.Backup = bak
	mk.PID = os.Getpid()
	mk.Args = os.Args
	if cwd, err := os.Getwd(); err == nil {
		mk.Cwd = cwd
	}
	if err := writeUpgradeMarker(markerPath, mk); err != nil {
		return fmt.Errorf("写入升级标记失败: %w", err)
	}
	if err := os.Rename(exe, bak); err != nil {
		return fmt.Errorf("备份旧版本失败: %w", err)
	}
	if err := os.Rename(newPath, exe); err != nil {
		// Put the old binary back so the node keeps working.
		if rerr := os.Rename(bak, exe); rerr == nil {
			_ = os.Remove(markerPath)
		}
		return fmt.Errorf("替换二进制失败: %w", err)
	}
	if os.Getenv("CSHARE_PANEL") != "" {
		if err := os.WriteFile(exe+".upgrade", []byte(mk.ToVersion), 0o644); err != nil {
			return fmt.Errorf("通知面板重启失败: %w", err)
		}
		return nil
	}
	args := os.Args
	if len(args) == 0 {
		args = []string{exe}
	}
	cmd := exec.Command(exe, args[1:]...)
	cmd.Args = args
	if mk.Cwd != "" {
		cmd.Dir = mk.Cwd
	}
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动新版本失败: %w", err)
	}
	return nil
}
