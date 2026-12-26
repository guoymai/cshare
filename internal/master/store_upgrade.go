package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"cshare/internal/proto"
)

// MaxUpgradeBinaryBytes caps a single platform binary published for upgrade.
const MaxUpgradeBinaryBytes = 256 << 20

var upgradeIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
var upgradePlatformRe = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

// nodeUpgrade tracks the self-upgrade state of one node on the leader.
type nodeUpgrade struct {
	Cmd         proto.UpgradeCmd
	State       string
	Progress    int
	Error       string
	RequestedAt int64
	UpdatedAt   int64
}

func (s *Store) upgradesDir() string { return filepath.Join(s.dataDir, "upgrades") }

func (s *Store) upgradeBinPath(version, goos, goarch string) string {
	return filepath.Join(s.upgradesDir(), version, "cshare-"+goos+"-"+goarch)
}

func (s *Store) upgradeManifestPath() string {
	return filepath.Join(s.upgradesDir(), "current.json")
}

func validateUpgradeManifest(m *proto.UpgradeManifest) error {
	m.Version = strings.TrimSpace(m.Version)
	m.Commit = strings.TrimSpace(m.Commit)
	m.BuildTime = strings.TrimSpace(m.BuildTime)
	if !upgradeIDRe.MatchString(m.Version) {
		return fmt.Errorf("版本号不合法: %q", m.Version)
	}
	if len(m.Files) == 0 {
		return errors.New("manifest 未包含任何平台文件")
	}
	seen := map[string]bool{}
	for i := range m.Files {
		f := &m.Files[i]
		f.OS = strings.ToLower(strings.TrimSpace(f.OS))
		f.Arch = strings.ToLower(strings.TrimSpace(f.Arch))
		f.SHA256 = strings.ToLower(strings.TrimSpace(f.SHA256))
		f.Name = strings.TrimSpace(f.Name)
		if !upgradePlatformRe.MatchString(f.OS) || !upgradePlatformRe.MatchString(f.Arch) {
			return fmt.Errorf("平台不合法: %s/%s", f.OS, f.Arch)
		}
		if len(f.SHA256) != 64 {
			return fmt.Errorf("%s-%s 的 sha256 不合法", f.OS, f.Arch)
		}
		if _, err := hex.DecodeString(f.SHA256); err != nil {
			return fmt.Errorf("%s-%s 的 sha256 不合法", f.OS, f.Arch)
		}
		if f.Size < 0 {
			return fmt.Errorf("%s-%s 的大小不合法", f.OS, f.Arch)
		}
		key := f.OS + "-" + f.Arch
		if seen[key] {
			return fmt.Errorf("manifest 中 %s 重复", key)
		}
		seen[key] = true
	}
	return nil
}

// PublishUpgradeManifest validates and stores the upgrade manifest on the
// leader (persisted under <data>/upgrades/current.json).
func (s *Store) PublishUpgradeManifest(m proto.UpgradeManifest) (proto.UpgradeManifest, error) {
	if err := validateUpgradeManifest(&m); err != nil {
		return proto.UpgradeManifest{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.upgrade
	s.upgrade = &m
	// A new version invalidates per-node progress of older versions.
	if old == nil || old.Version != m.Version {
		s.upgrades = map[string]*nodeUpgrade{}
	}
	if err := s.saveUpgradeManifestLocked(); err != nil {
		return proto.UpgradeManifest{}, err
	}
	return m, nil
}

func (s *Store) saveUpgradeManifestLocked() error {
	if s.upgrade == nil {
		return nil
	}
	dir := s.upgradesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.upgrade, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.upgradeManifestPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.upgradeManifestPath())
}

// SaveUpgradeBinary streams a platform binary into the leader's cache after
// checking its sha256 against the published manifest.
func (s *Store) SaveUpgradeBinary(version, goos, goarch string, r io.Reader) (int64, error) {
	version = strings.TrimSpace(version)
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))
	s.mu.Lock()
	m := s.upgrade
	if m == nil || m.Version != version {
		cur := ""
		if m != nil {
			cur = m.Version
		}
		s.mu.Unlock()
		return 0, fmt.Errorf("升级 manifest 尚未发布或版本不匹配（当前 %q，收到 %q）", cur, version)
	}
	var want *proto.UpgradeFile
	for i := range m.Files {
		if m.Files[i].OS == goos && m.Files[i].Arch == goarch {
			want = &m.Files[i]
			break
		}
	}
	if want == nil {
		s.mu.Unlock()
		return 0, fmt.Errorf("manifest 中没有 %s-%s 的升级包", goos, goarch)
	}
	expected := want.SHA256
	s.mu.Unlock()

	dir := filepath.Join(s.upgradesDir(), version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, "upload-*.tmp")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r, MaxUpgradeBinaryBytes+1))
	if err != nil {
		cleanup()
		return 0, err
	}
	if n == 0 {
		cleanup()
		return 0, errors.New("升级包为空")
	}
	if n > MaxUpgradeBinaryBytes {
		cleanup()
		return 0, fmt.Errorf("%w: 升级包超过 %d MB", ErrTooLarge, MaxUpgradeBinaryBytes>>20)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != expected {
		cleanup()
		return 0, fmt.Errorf("sha256 不匹配（期望 %s，实际 %s）", expected, got)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	dst := s.upgradeBinPath(version, goos, goarch)
	if _, err := os.Stat(dst); err == nil {
		_ = os.Remove(dst)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	return n, nil
}

// UpgradeBinaryPath returns the cached binary path if it exists.
func (s *Store) UpgradeBinaryPath(version, goos, goarch string) (string, error) {
	version = strings.TrimSpace(version)
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))
	if !upgradeIDRe.MatchString(version) || !upgradePlatformRe.MatchString(goos) || !upgradePlatformRe.MatchString(goarch) {
		return "", ErrNotFound
	}
	p := s.upgradeBinPath(version, goos, goarch)
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return "", ErrNotFound
	}
	return p, nil
}

// upgradeInfoLocked builds the dashboard/CLI summary. Caller holds mu.
func (s *Store) upgradeInfoLocked() *proto.UpgradeInfo {
	if s.upgrade == nil {
		return nil
	}
	ui := &proto.UpgradeInfo{Version: s.upgrade.Version, Commit: s.upgrade.Commit, BuildTime: s.upgrade.BuildTime}
	for _, f := range s.upgrade.Files {
		if st, err := os.Stat(s.upgradeBinPath(s.upgrade.Version, f.OS, f.Arch)); err == nil && !st.IsDir() {
			ui.Binaries = append(ui.Binaries, f.OS+"-"+f.Arch)
		}
	}
	sort.Strings(ui.Binaries)
	return ui
}

// UpgradeInfo returns the published upgrade summary (nil if nothing published).
func (s *Store) UpgradeInfo() *proto.UpgradeInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upgradeInfoLocked()
}

// StartUpgrade selects nodes and queues a self-upgrade command for each.
func (s *Store) StartUpgrade(req proto.UpgradeStartReq) (proto.UpgradeStartResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upgrade == nil {
		return proto.UpgradeStartResp{}, errors.New("尚未发布升级包，请先运行 cshare upgrade --from-dir <dist 目录>")
	}
	m := s.upgrade
	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = m.Version
	}
	if version != m.Version {
		return proto.UpgradeStartResp{}, fmt.Errorf("只能升级到已发布版本 v%s（收到 v%s）", m.Version, version)
	}
	files := map[string]proto.UpgradeFile{}
	for _, f := range m.Files {
		files[f.OS+"-"+f.Arch] = f
	}
	resp := proto.UpgradeStartResp{Version: version}
	now := proto.NowMS()
	want := map[string]bool{}
	for _, n := range req.Nodes {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	pool := strings.TrimSpace(req.Pool)
	ids := make([]string, 0, len(s.nodes))
	for id := range s.nodes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := s.nodes[ids[i]], s.nodes[ids[j]]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
	for _, id := range ids {
		n := s.nodes[id]
		name := n.Name
		if name == "" {
			name = n.ID
		}
		if len(want) > 0 && !want[n.ID] && !want[n.Name] {
			continue
		}
		if pool != "" && !poolMatch(pool, n) {
			continue
		}
		skip := func(reason string) {
			resp.Skipped = append(resp.Skipped, proto.UpgradeSkip{NodeID: n.ID, Name: name, Reason: reason})
		}
		if now-n.LastSeen > NodeOnlineWindowMS {
			skip("离线")
			continue
		}
		key := n.OS + "-" + n.Arch
		f, ok := files[key]
		if !ok {
			skip("升级包未包含该平台 " + key)
			continue
		}
		if _, err := s.UpgradeBinaryPath(version, n.OS, n.Arch); err != nil {
			skip("leader 尚未缓存该平台升级包 " + key)
			continue
		}
		if n.Version == version && !req.Force {
			skip("已是最新版本 v" + version)
			continue
		}
		// Never offer a downgrade implicitly: a new leader may still have an
		// older published manifest until the next `cshare upgrade` publishes.
		if proto.CompareVersions(n.Version, version) > 0 && !req.Force {
			skip("节点版本 v" + n.Version + " 已高于已发布版本 v" + version + "（降级需 --force）")
			continue
		}
		prev := s.upgrades[id]
		if prev != nil && prev.Cmd.Version == version && isActiveUpgradeState(prev.State) && !req.Force {
			skip("正在升级中")
			continue
		}
		// Timestamp-based attempts stay monotonic across master restarts and
		// always increase on retries, so agents can reliably tell them apart.
		attempt := int(now)
		if prev != nil && attempt <= prev.Cmd.Attempt {
			attempt = prev.Cmd.Attempt + 1
		}
		cmd := proto.UpgradeCmd{
			Version: version,
			Attempt: attempt,
			SHA256:  f.SHA256,
			Size:    f.Size,
			URL:     fmt.Sprintf("/api/upgrades/%s/%s/%s/bin", url.PathEscape(version), n.OS, n.Arch),
		}
		s.upgrades[id] = &nodeUpgrade{Cmd: cmd, State: proto.UpgradePending, RequestedAt: now, UpdatedAt: now}
		resp.Targets = append(resp.Targets, proto.UpgradeTarget{NodeID: n.ID, Name: name, From: n.Version, To: version})
	}
	s.broadcastLocked()
	return resp, nil
}

func isActiveUpgradeState(st string) bool {
	switch st {
	case proto.UpgradeDownloading, proto.UpgradeVerifying, proto.UpgradeWaiting, proto.UpgradeApplying:
		return true
	}
	return false
}

func (s *Store) logfUpgrade(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

// upgradeHeartbeatLocked folds an agent's progress report into the stored
// upgrade state and decides whether the command should be (re)sent. Caller holds mu.
// selfUpgradeMaxWaitMS bounds how long the leader waits for other target
// nodes before upgrading itself, so a vanished peer cannot block the leader.
const selfUpgradeMaxWaitMS = 60_000

// selfUpgradeReadyLocked reports whether the leader's own node may be told to
// upgrade: all other nodes targeted in the same round are done or failed, or
// the round has been waiting longer than selfUpgradeMaxWaitMS.
func (s *Store) selfUpgradeReadyLocked(selfID string, cur *nodeUpgrade, now int64) bool {
	if now-cur.RequestedAt >= selfUpgradeMaxWaitMS {
		return true
	}
	for id, other := range s.upgrades {
		if id == selfID || other.Cmd.Version != cur.Cmd.Version {
			continue
		}
		if other.State != proto.UpgradeDone && other.State != proto.UpgradeFailed {
			return false
		}
	}
	return true
}

func (s *Store) upgradeHeartbeatLocked(n *proto.Node, hb proto.Heartbeat) *proto.UpgradeCmd {
	st, ok := s.upgrades[n.ID]
	if !ok {
		return nil
	}
	now := proto.NowMS()
	if hb.Upgrade != nil && hb.Upgrade.Version == st.Cmd.Version && hb.Upgrade.Attempt == st.Cmd.Attempt {
		if st.State != proto.UpgradeDone {
			prev := st.State
			st.State = hb.Upgrade.State
			st.Progress = hb.Upgrade.Progress
			st.Error = hb.Upgrade.Error
			st.UpdatedAt = now
			if st.State != prev {
				switch st.State {
				case proto.UpgradeFailed:
					s.logfUpgrade("升级失败: 节点 %s → v%s: %s", n.Name, st.Cmd.Version, st.Error)
				case proto.UpgradeWaiting:
					s.logfUpgrade("升级等待空闲: 节点 %s 已下载 v%s，等待运行中的任务结束", n.Name, st.Cmd.Version)
				case proto.UpgradeApplying:
					s.logfUpgrade("升级重启中: 节点 %s → v%s", n.Name, st.Cmd.Version)
				}
			}
		}
	}
	if n.Version == st.Cmd.Version {
		if st.State != proto.UpgradeDone {
			s.markUpgradeDoneLocked(n, st)
		}
		return nil
	}
	// The leader's own node upgrades last: its restart empties the leader's
	// in-memory upgrade table and may move leadership, so every other node in
	// this round must have finished (or failed, or the wait timed out) first.
	if n.ID == s.selfNodeID && st.State == proto.UpgradePending && !s.selfUpgradeReadyLocked(n.ID, st, now) {
		return nil
	}
	switch st.State {
	case proto.UpgradeFailed, proto.UpgradeDone:
		return nil
	}
	active := hb.Upgrade != nil && hb.Upgrade.Version == st.Cmd.Version && hb.Upgrade.Attempt == st.Cmd.Attempt && isActiveUpgradeState(hb.Upgrade.State)
	if active {
		return nil
	}
	// The node is not actively upgrading (missed the previous response or
	// restarted): resend the command; the agent dedupes by attempt.
	cmd := st.Cmd
	return &cmd
}

func (s *Store) markUpgradeDoneLocked(n *proto.Node, st *nodeUpgrade) {
	st.State = proto.UpgradeDone
	st.Progress = 100
	st.Error = ""
	st.UpdatedAt = proto.NowMS()
	s.logfUpgrade("升级完成: 节点 %s 已运行 v%s", n.Name, st.Cmd.Version)
}
