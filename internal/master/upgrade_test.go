package master

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cshare/internal/proto"
)

func doRaw(t *testing.T, s *Server, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "127.0.0.1:1"
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestUpgradePublishDispatchAndFinish(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	// Nothing published yet.
	if st := getState(t, s, "127.0.0.1:1"); st.Upgrade != nil {
		t.Fatalf("upgrade should be nil before publish: %+v", st.Upgrade)
	}
	rec := doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("start before publish should fail: %d %s", rec.Code, rec.Body.String())
	}

	// Register two nodes on different platforms (old version).
	reg := func(node proto.Node) proto.Node {
		rec := doReq(t, s, "POST", "/api/agent/register", "127.0.0.1:1", node)
		if rec.Code != http.StatusOK {
			t.Fatalf("register %s: %d %s", node.Name, rec.Code, rec.Body.String())
		}
		var out proto.Node
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	mac := reg(proto.Node{ID: "mac-1", Name: "mac-mini", OS: "darwin", Arch: "arm64", Pool: "darwin-arm64", Version: "0.7.0"})
	win := reg(proto.Node{ID: "win-1", Name: "win-box", OS: "windows", Arch: "amd64", Pool: "windows-amd64", Version: "0.7.0"})
	lin := reg(proto.Node{ID: "lin-1", Name: "linux-box", OS: "linux", Arch: "arm64", Pool: "linux-arm64", Version: "0.7.0"})

	macBin := bytes.Repeat([]byte("mac-binary-"), 100)
	winBin := bytes.Repeat([]byte("win-binary-"), 100)
	manifest := proto.UpgradeManifest{
		Version: "0.8.0", Commit: "abc123", BuildTime: "2026-12-27T00:00:00Z",
		Files: []proto.UpgradeFile{
			{OS: "darwin", Arch: "arm64", SHA256: shaHex(macBin), Size: int64(len(macBin)), Name: "cshare-darwin-arm64"},
			{OS: "windows", Arch: "amd64", SHA256: shaHex(winBin), Size: int64(len(winBin)), Name: "cshare-windows-amd64.exe"},
		},
	}
	rec = doReq(t, s, "PUT", "/api/upgrades/manifest", "127.0.0.1:1", manifest)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish manifest: %d %s", rec.Code, rec.Body.String())
	}

	// Wrong sha256 is rejected, correct one accepted.
	rec = doRaw(t, s, "PUT", "/api/upgrades/0.8.0/darwin/arm64/bin", []byte("tampered"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "sha256") {
		t.Fatalf("tampered binary should fail sha check: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRaw(t, s, "PUT", "/api/upgrades/0.8.0/darwin/arm64/bin", macBin)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload mac binary: %d %s", rec.Code, rec.Body.String())
	}
	rec = doRaw(t, s, "PUT", "/api/upgrades/0.8.0/windows/amd64/bin", winBin)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload win binary: %d %s", rec.Code, rec.Body.String())
	}
	// Traceability: cached binary downloads back byte-for-byte.
	rec = doRaw(t, s, "GET", "/api/upgrades/0.8.0/darwin/arm64/bin", nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), macBin) {
		t.Fatalf("download mac binary: %d len=%d", rec.Code, rec.Body.Len())
	}

	st := getState(t, s, "127.0.0.1:1")
	if st.Upgrade == nil || st.Upgrade.Version != "0.8.0" || len(st.Upgrade.Binaries) != 2 {
		t.Fatalf("state upgrade info = %+v", st.Upgrade)
	}

	// Start: both online supported nodes targeted; linux has no binary.
	rec = doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{})
	if rec.Code != http.StatusOK {
		t.Fatalf("start upgrade: %d %s", rec.Code, rec.Body.String())
	}
	var started proto.UpgradeStartResp
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if len(started.Targets) != 2 {
		t.Fatalf("targets = %+v", started.Targets)
	}
	if len(started.Skipped) != 1 || started.Skipped[0].Name != "linux-box" || !strings.Contains(started.Skipped[0].Reason, "升级包未包含") {
		t.Fatalf("skipped = %+v", started.Skipped)
	}

	// State exposes pending upgrade per node.
	st = getState(t, s, "127.0.0.1:1")
	for _, n := range st.Nodes {
		if n.ID == mac.ID {
			if n.Upgrade == nil || n.Upgrade.State != proto.UpgradePending || n.Upgrade.Version != "0.8.0" {
				t.Fatalf("mac upgrade state = %+v", n.Upgrade)
			}
		}
		if n.ID == lin.ID && n.Upgrade != nil {
			t.Fatalf("linux node should not have an upgrade: %+v", n.Upgrade)
		}
	}

	// Heartbeat delivers the upgrade command once, then stops while active.
	hb := proto.Heartbeat{ID: mac.ID, Running: 0}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "127.0.0.1:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	var hresp proto.HeartbeatResp
	if err := json.Unmarshal(rec.Body.Bytes(), &hresp); err != nil {
		t.Fatal(err)
	}
	if hresp.Upgrade == nil || hresp.Upgrade.Version != "0.8.0" || hresp.Upgrade.SHA256 != shaHex(macBin) {
		t.Fatalf("heartbeat upgrade cmd = %+v", hresp.Upgrade)
	}
	if hresp.Upgrade.URL != "/api/upgrades/0.8.0/darwin/arm64/bin" {
		t.Fatalf("upgrade URL = %q", hresp.Upgrade.URL)
	}
	firstAttempt := hresp.Upgrade.Attempt

	// Agent reports downloading this attempt: command must not be resent.
	hb.Upgrade = &proto.UpgradeStatus{Version: "0.8.0", Attempt: firstAttempt, State: proto.UpgradeDownloading}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "127.0.0.1:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat active: %d", rec.Code)
	}
	hresp = proto.HeartbeatResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &hresp)
	if hresp.Upgrade != nil {
		t.Fatalf("should not resend while downloading: %+v", hresp.Upgrade)
	}
	st = getState(t, s, "127.0.0.1:1")
	for _, n := range st.Nodes {
		if n.ID == mac.ID && (n.Upgrade == nil || n.Upgrade.State != proto.UpgradeDownloading) {
			t.Fatalf("state should show downloading: %+v", n.Upgrade)
		}
	}

	// Failure is recorded and not retried until the user asks again.
	hb.Upgrade = &proto.UpgradeStatus{Version: "0.8.0", Attempt: firstAttempt, State: proto.UpgradeFailed, Error: "disk full"}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "127.0.0.1:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat failed: %d", rec.Code)
	}
	hresp = proto.HeartbeatResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &hresp)
	if hresp.Upgrade != nil {
		t.Fatalf("failed attempt must not be resent: %+v", hresp.Upgrade)
	}
	if logs := decodeLogs(t, s, ""); !hasLogContaining(logs.Entries, "升级失败", "mac-mini", "disk full") {
		t.Fatalf("failure should be logged: %+v", logs.Entries)
	}

	// Retry: new attempt number greater than the failed one, same platform only.
	rec = doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{Nodes: []string{"mac-mini"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("retry start: %d %s", rec.Code, rec.Body.String())
	}
	started = proto.UpgradeStartResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	if len(started.Targets) != 1 || started.Targets[0].Name != "mac-mini" {
		t.Fatalf("retry targets = %+v", started.Targets)
	}
	hb.Upgrade = nil
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "127.0.0.1:1", hb)
	hresp = proto.HeartbeatResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &hresp)
	if hresp.Upgrade == nil || hresp.Upgrade.Attempt <= firstAttempt {
		t.Fatalf("retry should carry a larger attempt: got %+v (first %d)", hresp.Upgrade, firstAttempt)
	}

	// Node comes back running the new version: upgrade marked done + logged.
	mac.Version = "0.8.0"
	reg(mac)
	st = getState(t, s, "127.0.0.1:1")
	for _, n := range st.Nodes {
		if n.ID == mac.ID {
			if n.Version != "0.8.0" || n.Upgrade == nil || n.Upgrade.State != proto.UpgradeDone {
				t.Fatalf("upgraded node state = version %q upgrade %+v", n.Version, n.Upgrade)
			}
		}
	}
	if logs := decodeLogs(t, s, ""); !hasLogContaining(logs.Entries, "升级完成", "mac-mini", "0.8.0") {
		t.Fatalf("completion should be logged: %+v", logs.Entries)
	}

	// Already latest: skipped on next start.
	rec = doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{Nodes: []string{"mac-mini"}})
	started = proto.UpgradeStartResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	if len(started.Targets) != 0 || len(started.Skipped) != 1 || !strings.Contains(started.Skipped[0].Reason, "已是最新版本") {
		t.Fatalf("latest node should be skipped: %+v", started)
	}

	// Force re-targets it even at the same version.
	rec = doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{Nodes: []string{"mac-mini"}, Force: true})
	started = proto.UpgradeStartResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	if len(started.Targets) != 1 {
		t.Fatalf("force should target node again: %+v", started)
	}
	_ = win
}

func TestStartUpgradeSkipsDowngradeUnlessForced(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	reg := func(name, ver string) {
		rec := doReq(t, s, "POST", "/api/agent/register", "127.0.0.1:1", proto.Node{ID: name, Name: name, OS: "darwin", Arch: "arm64", Version: ver})
		if rec.Code != http.StatusOK {
			t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
		}
	}
	reg("node-new", "0.9.0")
	reg("node-old", "0.7.0")
	bin := []byte("bin")
	manifest := proto.UpgradeManifest{
		Version: "0.8.5", Commit: "abc", BuildTime: "t",
		Files: []proto.UpgradeFile{{OS: "darwin", Arch: "arm64", SHA256: shaHex(bin), Size: int64(len(bin)), Name: "cshare-darwin-arm64"}},
	}
	if rec := doReq(t, s, "PUT", "/api/upgrades/manifest", "127.0.0.1:1", manifest); rec.Code != http.StatusOK {
		t.Fatalf("manifest: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRaw(t, s, "PUT", "/api/upgrades/0.8.5/darwin/arm64/bin", bin); rec.Code != http.StatusOK {
		t.Fatalf("bin: %d %s", rec.Code, rec.Body.String())
	}
	rec := doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{})
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	var resp proto.UpgradeStartResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Targets) != 1 || resp.Targets[0].Name != "node-old" {
		t.Fatalf("targets = %+v, want only node-old", resp.Targets)
	}
	if len(resp.Skipped) != 1 || resp.Skipped[0].Name != "node-new" || !strings.Contains(resp.Skipped[0].Reason, "已高于已发布版本") {
		t.Fatalf("skipped = %+v, want node-new downgrade skip", resp.Skipped)
	}

	// --force explicitly overrides the downgrade guard for the named node.
	rec = doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{Nodes: []string{"node-new"}, Force: true})
	if rec.Code != http.StatusOK {
		t.Fatalf("forced start: %d %s", rec.Code, rec.Body.String())
	}
	var forced proto.UpgradeStartResp
	if err := json.Unmarshal(rec.Body.Bytes(), &forced); err != nil {
		t.Fatal(err)
	}
	if len(forced.Targets) != 1 || forced.Targets[0].Name != "node-new" || forced.Targets[0].To != "0.8.5" {
		t.Fatalf("forced targets = %+v, want node-new -> 0.8.5", forced.Targets)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.8.4", "0.8.3", 1},
		{"0.8.4", "0.8.4", 0},
		{"v0.9.0", "0.8.9", 1},
		{"1.0", "0.99.99", 1},
		{"0.8.4", "", 1},
		{"", "0.1.0", -1},
		{"", "", 0},
		{"0.9.0-beta", "0.9.0", -1},
	}
	for _, c := range cases {
		if got := proto.CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
