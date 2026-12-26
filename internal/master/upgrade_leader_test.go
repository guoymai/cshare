package master

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"cshare/internal/proto"
)

func TestLeaderSelfUpgradeWaitsForOtherTargets(t *testing.T) {
	setup := func(t *testing.T, waitMS int64) (*Server, string, string) {
		t.Helper()
		s, err := New(Config{DataDir: t.TempDir(), Worker: false})
		if err != nil {
			t.Fatal(err)
		}
		s.store.selfNodeID = "leader-1"
		reg := func(node proto.Node) {
			rec := doReq(t, s, "POST", "/api/agent/register", "127.0.0.1:1", node)
			if rec.Code != http.StatusOK {
				t.Fatalf("register %s: %d %s", node.Name, rec.Code, rec.Body.String())
			}
		}
		reg(proto.Node{ID: "leader-1", Name: "leader-box", OS: "darwin", Arch: "arm64", Version: "0.7.0"})
		reg(proto.Node{ID: "peer-1", Name: "peer-box", OS: "darwin", Arch: "arm64", Version: "0.7.0"})

		bin := bytes.Repeat([]byte("bin-"), 64)
		manifest := proto.UpgradeManifest{
			Version: "0.9.0", Commit: "abc123", BuildTime: "2026-12-27T00:00:00Z",
			Files: []proto.UpgradeFile{{OS: "darwin", Arch: "arm64", SHA256: shaHex(bin), Size: int64(len(bin)), Name: "cshare-darwin-arm64"}},
		}
		if rec := doReq(t, s, "PUT", "/api/upgrades/manifest", "127.0.0.1:1", manifest); rec.Code != http.StatusOK {
			t.Fatalf("publish manifest: %d %s", rec.Code, rec.Body.String())
		}
		if rec := doRaw(t, s, "PUT", "/api/upgrades/0.9.0/darwin/arm64/bin", bin); rec.Code != http.StatusOK {
			t.Fatalf("upload bin: %d %s", rec.Code, rec.Body.String())
		}
		rec := doReq(t, s, "POST", "/api/upgrade/start", "127.0.0.1:1", proto.UpgradeStartReq{})
		if rec.Code != http.StatusOK {
			t.Fatalf("start upgrade: %d %s", rec.Code, rec.Body.String())
		}
		if waitMS > 0 {
			s.store.mu.Lock()
			for _, st := range s.store.upgrades {
				st.RequestedAt -= waitMS
			}
			s.store.mu.Unlock()
		}
		return s, "leader-1", "peer-1"
	}
	hbCmd := func(t *testing.T, s *Server, nodeID string) *proto.UpgradeCmd {
		t.Helper()
		rec := doReq(t, s, "POST", "/api/agent/heartbeat", "127.0.0.1:1", proto.Heartbeat{ID: nodeID})
		if rec.Code != http.StatusOK {
			t.Fatalf("heartbeat %s: %d %s", nodeID, rec.Code, rec.Body.String())
		}
		var resp proto.HeartbeatResp
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Upgrade
	}

	s, leader, peer := setup(t, 0)
	// While the peer is still pending, the leader must not upgrade itself.
	if cmd := hbCmd(t, s, leader); cmd != nil {
		t.Fatalf("leader got upgrade cmd before peer finished: %+v", cmd)
	}
	if cmd := hbCmd(t, s, peer); cmd == nil || cmd.Version != "0.9.0" {
		t.Fatalf("peer should get upgrade cmd: %+v", cmd)
	}
	// Peer finishes: re-registers with the new version.
	if rec := doReq(t, s, "POST", "/api/agent/register", "127.0.0.1:1", proto.Node{ID: peer, Name: "peer-box", OS: "darwin", Arch: "arm64", Version: "0.9.0"}); rec.Code != http.StatusOK {
		t.Fatalf("re-register peer: %d %s", rec.Code, rec.Body.String())
	}
	cmd := hbCmd(t, s, leader)
	if cmd == nil || cmd.Version != "0.9.0" {
		t.Fatalf("leader should get upgrade cmd after peer finished: %+v", cmd)
	}

	// A peer that never reports back must not block the leader forever.
	s2, leader2, _ := setup(t, selfUpgradeMaxWaitMS+1000)
	if cmd := hbCmd(t, s2, leader2); cmd == nil || cmd.Version != "0.9.0" {
		t.Fatalf("leader should get upgrade cmd after wait timeout: %+v", cmd)
	}
}
