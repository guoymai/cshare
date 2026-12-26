package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cshare/internal/proto"
)

// newFollowerFor wires a follower master to an existing leader base URL.
func newFollowerFor(t *testing.T, leaderURL, leaderToken string, worker bool) *Server {
	t.Helper()
	cfg := Config{DataDir: t.TempDir(), Worker: worker, Slots: 4, WorkDir: t.TempDir()}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.elect = &election{
		id:             "follower-bbb",
		selfURL:        "http://10.0.0.2:7979",
		name:           "follower",
		startedAt:      time.Now(),
		role:           RoleFollower,
		leaderID:       "leader-aaa",
		leaderName:     "leader-host",
		leaderURL:      leaderURL,
		leaderToken:    leaderToken,
		leaderSeen:     time.Now(),
		token:          cfg.Token,
		advertiseToken: true,
		logf:           func(string, ...any) {},
		peers:          map[string]*peerInfo{},
	}
	return s
}

func TestFollowerProxiesStateAndOverridesLocal(t *testing.T) {
	leader, err := New(Config{DataDir: t.TempDir(), Worker: false, Token: "leadtok"})
	if err != nil {
		t.Fatal(err)
	}
	leader.store.RegisterNode(proto.Node{ID: "leader-node", Name: "leader-host", OS: "darwin", Arch: "arm64", Pool: "darwin-arm64", Cores: 8, Slots: 8})
	lsrv := httptest.NewServer(leader.Handler())
	defer lsrv.Close()

	follower := newFollowerFor(t, lsrv.URL, "leadtok", true)

	// Register the follower's embedded node through the proxy.
	node := proto.Node{ID: follower.local.nodeID, Name: "follower-host", OS: "darwin", Arch: "arm64", Pool: "darwin-arm64", Cores: 4, Slots: 4}
	rec := doReq(t, follower, "POST", "/api/agent/register", "127.0.0.1:5555", node)
	if rec.Code != http.StatusOK {
		t.Fatalf("register via follower: %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := leader.store.GetNode(follower.local.nodeID); !ok {
		t.Fatal("node was not registered on leader")
	}

	// State via follower contains cluster-wide nodes but follower's own local view.
	rec = doReq(t, follower, "GET", "/api/state", "127.0.0.1:5555", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("follower state: %d %s", rec.Code, rec.Body.String())
	}
	var st proto.StateView
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Nodes) != 2 {
		t.Fatalf("want 2 cluster nodes, got %+v", st.Nodes)
	}
	// Cluster role is reported from this machine's point of view, not copied
	// from the leader's state.
	if c := st.Cluster; c == nil || c.Role != RoleFollower || c.LeaderID != "leader-aaa" ||
		c.LeaderName != "leader-host" || c.LeaderURL != lsrv.URL || c.NodeID != "follower-bbb" {
		t.Fatalf("follower cluster view wrong: %+v", c)
	}
	l := st.Local
	if l == nil || l.NodeID != follower.local.nodeID || l.MaxSlots != 4 || l.EnabledSlots != 4 || !l.Editable || l.NodeName != "follower-host" || !l.Online {
		t.Fatalf("follower local view wrong: %+v", l)
	}
	// Remote observer sees follower's dashboard state with editable=false.
	rec = doReq(t, follower, "GET", "/api/state", "192.0.2.10:5555", nil)
	var stRemote proto.StateView
	if err := json.Unmarshal(rec.Body.Bytes(), &stRemote); err != nil {
		t.Fatal(err)
	}
	if stRemote.Local == nil || stRemote.Local.Editable {
		t.Fatalf("remote state should not be editable: %+v", stRemote.Local)
	}

	// Job submission is proxied to the leader.
	rec = doReq(t, follower, "POST", "/api/jobs", "127.0.0.1:5555", map[string]any{
		"name":  "via-follower",
		"tasks": []map[string]any{{"cmd": "echo hi"}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("job via follower: %d %s", rec.Code, rec.Body.String())
	}
	lst := leader.store.State()
	if len(lst.Jobs) != 1 || lst.Jobs[0].Name != "via-follower" {
		t.Fatalf("job not created on leader: %+v", lst.Jobs)
	}

	// Local resource update on follower pushes the cap to the leader.
	rec = doReq(t, follower, "POST", "/api/local/resources", "127.0.0.1:5555", map[string]any{
		"units": []bool{true, false, false, false},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("local resources via follower: %d %s", rec.Code, rec.Body.String())
	}
	var lv proto.LocalView
	if err := json.Unmarshal(rec.Body.Bytes(), &lv); err != nil {
		t.Fatal(err)
	}
	if lv.EnabledSlots != 1 || lv.MaxSlots != 4 || lv.NodeName != "follower-host" {
		t.Fatalf("local update response: %+v", lv)
	}
	lst = leader.store.State()
	found := false
	for _, n := range lst.Nodes {
		if n.ID == follower.local.nodeID {
			found = true
			if n.Slots != 1 {
				t.Fatalf("leader should cap follower node at 1 slot, got %d", n.Slots)
			}
		}
	}
	if !found {
		t.Fatal("follower node missing in leader state")
	}
	if lst.Stats.TotalSlots != 1+8 {
		t.Fatalf("leader total slots = %d, want 9", lst.Stats.TotalSlots)
	}
}

func TestFollowerWithoutLeaderReturns503(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	s.elect = &election{
		id: "cand", selfURL: "http://10.0.0.3:7979", name: "cand", startedAt: time.Now(),
		role: RoleCandidate, logf: func(string, ...any) {}, peers: map[string]*peerInfo{},
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/state"},
		{"POST", "/api/jobs"},
		{"POST", "/api/agent/register"},
	} {
		rec := doReq(t, s, tc.method, tc.path, "127.0.0.1:5555", map[string]any{"cmd": "echo x"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s while electing: want 503, got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestFollowerProxyUsesLeaderTokenAndUnreachable502(t *testing.T) {
	leader, err := New(Config{DataDir: t.TempDir(), Worker: false, Token: "leadtok"})
	if err != nil {
		t.Fatal(err)
	}
	lsrv := httptest.NewServer(leader.Handler())
	url := lsrv.URL
	lsrv.Close() // unreachable now

	follower := newFollowerFor(t, url, "leadtok", false)
	rec := doReq(t, follower, "GET", "/api/state", "127.0.0.1:5555", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unreachable leader state: want 502, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, follower, "POST", "/api/jobs", "127.0.0.1:5555", map[string]any{"tasks": []map[string]any{{"cmd": "echo x"}}})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unreachable leader proxy: want 502, got %d %s", rec.Code, rec.Body.String())
	}
}
