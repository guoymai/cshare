package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"cshare/internal/proto"
)

// upgradeMarker is written to <workdir>/upgrade/pending.json before the binary
// on disk is replaced. The upgraded process reads it on startup: once it has
// successfully registered with the master (proving the new binary works), it
// deletes the old binary backup and all temporary files.
type upgradeMarker struct {
	FromVersion string   `json:"from_version"`
	ToVersion   string   `json:"to_version"`
	Exe         string   `json:"exe"`
	New         string   `json:"new,omitempty"`
	Backup      string   `json:"backup,omitempty"`
	Helper      string   `json:"helper,omitempty"`
	Args        []string `json:"args,omitempty"`
	Cwd         string   `json:"cwd,omitempty"`
	PID         int      `json:"pid,omitempty"`
	StartedAt   int64    `json:"started_at"`
}

func (a *agent) upgradeDir() string        { return filepath.Join(a.cfg.WorkDir, "upgrade") }
func (a *agent) upgradeMarkerPath() string { return filepath.Join(a.upgradeDir(), "pending.json") }

func writeUpgradeMarker(path string, mk upgradeMarker) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(mk, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func shortHash(s string) string {
	if len(s) > 12 {
		return s[:12] + "…"
	}
	return s
}

func (a *agent) setUpStatus(st *proto.UpgradeStatus) {
	a.upMu.Lock()
	a.upStatus = st
	a.upMu.Unlock()
}

func (a *agent) currentUpgradeStatus() *proto.UpgradeStatus {
	a.upMu.Lock()
	defer a.upMu.Unlock()
	if a.upStatus == nil {
		return nil
	}
	cp := *a.upStatus
	return &cp
}

// maybeStartUpgrade launches the self-upgrade worker for cmd. Called from the
// heartbeat loop with the latest command delivered by the leader. Commands are
// idempotent: the same attempt is started at most once, a larger attempt
// (explicit retry from the master) starts over.
func (a *agent) maybeStartUpgrade(ctx context.Context, cmd proto.UpgradeCmd) {
	if cmd.Version == "" || cmd.SHA256 == "" || cmd.URL == "" {
		return
	}
	if cmd.Version == proto.Version {
		return
	}
	a.upMu.Lock()
	if cmd.Attempt < a.upAttempt {
		a.upMu.Unlock()
		return
	}
	if cmd.Attempt == a.upAttempt && a.upAttempt != 0 {
		// This attempt is already running, finished or failed: wait for a new
		// attempt (retry) from the master.
		a.upMu.Unlock()
		return
	}
	prev := a.upAttempt
	a.upAttempt = cmd.Attempt
	a.upgrading.Store(true)
	a.upStatus = &proto.UpgradeStatus{Version: cmd.Version, Attempt: cmd.Attempt, State: proto.UpgradeDownloading, Progress: 5}
	a.upMu.Unlock()
	if prev == 0 {
		a.logf("收到升级指令: v%s → v%s（尝试 #%d）", proto.Version, cmd.Version, cmd.Attempt)
	} else {
		a.logf("重试升级: v%s → v%s（尝试 #%d）", proto.Version, cmd.Version, cmd.Attempt)
	}
	go a.runUpgrade(ctx, cmd)
}

func (a *agent) runUpgrade(ctx context.Context, cmd proto.UpgradeCmd) {
	defer a.upgrading.Store(false)
	fail := func(msg string) {
		a.setUpStatus(&proto.UpgradeStatus{
			Version: cmd.Version, Attempt: cmd.Attempt, State: proto.UpgradeFailed, Error: msg,
		})
		a.logf("升级失败 v%s: %s", cmd.Version, msg)
	}
	if err := os.MkdirAll(a.upgradeDir(), 0o755); err != nil {
		fail("准备升级目录失败: " + err.Error())
		return
	}
	newPath := filepath.Join(a.upgradeDir(), "cshare.new")
	if runtime.GOOS == "windows" {
		newPath += ".exe"
	}
	_ = os.Remove(newPath)

	dlCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	_, err := a.cli.getToFile(dlCtx, cmd.URL, 10*time.Minute, newPath)
	cancel()
	if err != nil {
		fail("下载失败: " + err.Error())
		return
	}

	a.setUpStatus(&proto.UpgradeStatus{
		Version: cmd.Version, Attempt: cmd.Attempt, State: proto.UpgradeVerifying, Progress: 90,
	})
	got, err := fileSHA256(newPath)
	if err != nil {
		_ = os.Remove(newPath)
		fail("校验失败: " + err.Error())
		return
	}
	want := strings.ToLower(strings.TrimSpace(cmd.SHA256))
	if got != want {
		_ = os.Remove(newPath)
		fail(fmt.Sprintf("sha256 不匹配（期望 %s，实际 %s）", shortHash(want), shortHash(got)))
		return
	}
	a.logf("升级包已下载并校验通过: v%s", cmd.Version)

	a.setUpStatus(&proto.UpgradeStatus{
		Version: cmd.Version, Attempt: cmd.Attempt, State: proto.UpgradeWaiting, Progress: 92,
	})
	for a.running.Load() > 0 {
		select {
		case <-ctx.Done():
			fail("等待任务结束时被取消")
			return
		case <-time.After(500 * time.Millisecond):
		}
	}

	a.setUpStatus(&proto.UpgradeStatus{
		Version: cmd.Version, Attempt: cmd.Attempt, State: proto.UpgradeApplying, Progress: 96,
	})
	exe, err := os.Executable()
	if err != nil {
		fail("定位自身程序失败: " + err.Error())
		return
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	mk := upgradeMarker{
		FromVersion: proto.Version,
		ToVersion:   cmd.Version,
		Exe:         exe,
		New:         newPath,
		StartedAt:   proto.NowMS(),
	}
	a.logf("应用升级: 替换 %s（v%s → v%s）", exe, proto.Version, cmd.Version)
	if err := applyUpgrade(exe, newPath, mk); err != nil {
		fail("应用升级失败: " + err.Error())
		return
	}
	// Only reached on Windows, where applyUpgrade moved the files into place
	// and arranged for the new binary to be started; the old process must exit
	// so the panel can relaunch (or the .bak is no longer locked).
	a.logf("升级已应用，退出旧进程并由 v%s 接管", cmd.Version)
	os.Exit(0)
}

// cleanupAfterUpgrade runs once per process after a successful registration.
// When the marker says we were upgraded to the running version, the old
// binary backup and temporary files are deleted.
func (a *agent) cleanupAfterUpgrade() {
	path := a.upgradeMarkerPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var mk upgradeMarker
	if err := json.Unmarshal(data, &mk); err != nil {
		return
	}
	if mk.ToVersion != proto.Version {
		a.logf("发现未完成的升级记录（v%s → v%s，当前运行 v%s），保留旧版本备份 %s",
			mk.FromVersion, mk.ToVersion, proto.Version, mk.Backup)
		return
	}
	var failed string
	for _, p := range []string{mk.Backup, mk.New, mk.Helper} {
		if p == "" || p == path {
			continue
		}
		var rerr error
		for i := 0; i < 20; i++ {
			rerr = os.Remove(p)
			if rerr == nil || errors.Is(rerr, os.ErrNotExist) {
				rerr = nil
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if rerr != nil {
			failed = fmt.Sprintf("%s: %v", p, rerr)
			break
		}
	}
	if failed != "" {
		a.logf("升级成功: v%s → v%s，但旧版本备份暂未删除（%s），将在下次启动重试",
			mk.FromVersion, proto.Version, failed)
		return
	}
	_ = os.Remove(path)
	a.logf("升级成功: v%s → v%s，已清理旧版本备份", mk.FromVersion, proto.Version)
}
