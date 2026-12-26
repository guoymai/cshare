//go:build !windows

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// applyUpgrade swaps the running binary and re-executes it in place (same PID,
// same arguments and environment), so supervisors such as the macOS menu bar
// app keep tracking the process. It only returns on error.
func applyUpgrade(exe, newPath string, mk upgradeMarker) error {
	dir := filepath.Dir(newPath)
	bak := filepath.Join(dir, "cshare.bak"+filepath.Ext(exe))
	_ = os.Remove(bak)
	mk.Backup = bak
	if err := writeUpgradeMarker(filepath.Join(dir, "pending.json"), mk); err != nil {
		return fmt.Errorf("写入升级标记失败: %w", err)
	}
	// Keep a copy of the running binary for manual rollback.
	if err := copyFile(exe, bak, 0o755); err != nil {
		return fmt.Errorf("备份旧版本失败: %w", err)
	}
	// Place the new binary next to the target and atomically rename over it:
	// the directory entry is replaced while the old inode keeps running.
	tmp := exe + ".upgrade.tmp"
	if err := copyFile(newPath, tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("写入新版本失败: %w", err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换二进制失败: %w", err)
	}
	resignAppBundle(exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		return fmt.Errorf("重新启动失败: %w", err)
	}
	return nil
}

// resignAppBundle re-signs the enclosing .app ad-hoc on macOS after its
// embedded cshare binary was replaced (an invalid signature blocks arm64).
func resignAppBundle(exe string) {
	if runtime.GOOS != "darwin" {
		return
	}
	p := filepath.ToSlash(exe)
	i := strings.Index(p, ".app/Contents/")
	if i < 0 {
		return
	}
	app := p[:i+len(".app")]
	_ = exec.Command("codesign", "--force", "--deep", "--sign", "-", app).Run()
}
