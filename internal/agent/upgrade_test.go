package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cshare/internal/proto"
)

func TestCleanupAfterUpgradeDeletesBackupOnSuccess(t *testing.T) {
	dir := t.TempDir()
	var logged []string
	a := &agent{cfg: Config{
		WorkDir: dir,
		Logf:    func(format string, args ...any) { logged = append(logged, format) },
	}}
	if err := os.MkdirAll(a.upgradeDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(a.upgradeDir(), "cshare.bak")
	newPath := filepath.Join(a.upgradeDir(), "cshare.new")
	helper := filepath.Join(a.upgradeDir(), "helper.exe")
	for _, p := range []string{bak, newPath, helper} {
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mk := upgradeMarker{
		FromVersion: "0.7.0",
		ToVersion:   proto.Version,
		Exe:         "/tmp/cshare",
		New:         newPath,
		Backup:      bak,
		Helper:      helper,
		StartedAt:   time.Now().UnixMilli(),
	}
	if err := writeUpgradeMarker(a.upgradeMarkerPath(), mk); err != nil {
		t.Fatal(err)
	}
	a.cleanupAfterUpgrade()
	for _, p := range []string{bak, newPath, helper, a.upgradeMarkerPath()} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed after a successful upgrade (err=%v)", p, err)
		}
	}
	if len(logged) == 0 || !strings.Contains(logged[0], "已清理旧版本备份") {
		t.Fatalf("expected cleanup log, got %v", logged)
	}
}

func TestCleanupAfterUpgradeKeepsBackupForOtherVersion(t *testing.T) {
	dir := t.TempDir()
	a := &agent{cfg: Config{WorkDir: dir, Logf: func(string, ...any) {}}}
	if err := os.MkdirAll(a.upgradeDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(a.upgradeDir(), "cshare.bak")
	if err := os.WriteFile(bak, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The marker targets a different version than the one running now (e.g.
	// the new binary failed to start and the old one was restored): keep the
	// backup for recovery.
	mk := upgradeMarker{FromVersion: "0.7.0", ToVersion: "9.9.9", Backup: bak}
	if err := writeUpgradeMarker(a.upgradeMarkerPath(), mk); err != nil {
		t.Fatal(err)
	}
	a.cleanupAfterUpgrade()
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("backup must be kept when versions do not match: %v", err)
	}
	if _, err := os.Stat(a.upgradeMarkerPath()); err != nil {
		t.Fatalf("marker must be kept for a later retry: %v", err)
	}
}

func TestMaybeStartUpgradeIgnoresStaleAttempts(t *testing.T) {
	dir := t.TempDir()
	a := &agent{cfg: Config{WorkDir: dir, Logf: func(string, ...any) {}}}
	a.upAttempt = 500
	a.upStatus = &proto.UpgradeStatus{Version: "0.8.1", Attempt: 500, State: proto.UpgradeFailed, Error: "boom"}

	// Older attempt: ignored.
	a.maybeStartUpgrade(nil, proto.UpgradeCmd{Version: "0.8.1", Attempt: 400, SHA256: strings.Repeat("a", 64), URL: "/x"})
	// Same attempt after failure: ignored until the master issues a new one.
	a.maybeStartUpgrade(nil, proto.UpgradeCmd{Version: "0.8.1", Attempt: 500, SHA256: strings.Repeat("a", 64), URL: "/x"})
	if a.upgrading.Load() {
		t.Fatal("stale/same-attempt command must not start a new upgrade")
	}
	if st := a.currentUpgradeStatus(); st == nil || st.Error != "boom" {
		t.Fatalf("status should stay failed: %+v", st)
	}
	// Command for the version already running is ignored.
	a.upAttempt = 0
	a.maybeStartUpgrade(nil, proto.UpgradeCmd{Version: proto.Version, Attempt: 999, SHA256: strings.Repeat("a", 64), URL: "/x"})
	if a.upgrading.Load() {
		t.Fatal("command targeting the running version must be ignored")
	}
}
