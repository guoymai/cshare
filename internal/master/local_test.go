package master

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"cshare/internal/proto"
)

func doReq(t *testing.T, s *Server, method, path, remote string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = remote
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func getState(t *testing.T, s *Server, remote string) proto.StateView {
	t.Helper()
	rec := doReq(t, s, "GET", "/api/state", remote, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("state: status %d body %s", rec.Code, rec.Body.String())
	}
	var st proto.StateView
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestLocalResourcesDefaultAll(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{DataDir: dir, Worker: true, Slots: 4, WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	st := getState(t, s, "127.0.0.1:5555")
	if st.Local == nil {
		t.Fatal("expected local view")
	}
	l := st.Local
	if l.MaxSlots != 4 || l.EnabledSlots != 4 || len(l.Units) != 4 {
		t.Fatalf("default should enable all 4 units, got max=%d enabled=%d units=%v", l.MaxSlots, l.EnabledSlots, l.Units)
	}
	for i, u := range l.Units {
		if !u {
			t.Fatalf("unit %d should default to enabled", i)
		}
	}
	if !l.Editable {
		t.Fatal("loopback request should be editable")
	}
	if got := getState(t, s, "192.0.2.10:5555"); got.Local == nil || got.Local.Editable {
		t.Fatalf("remote request must not be editable: %+v", got.Local)
	}
}

func TestLocalResourcesUpdateLimitAndPersist(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	s, err := New(Config{DataDir: dir, Worker: true, Slots: 4, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	nodeID := s.local.nodeID

	// Remote requests may not change local resources.
	rec := doReq(t, s, "POST", "/api/local/resources", "192.0.2.10:5555", map[string]any{"units": []bool{true, false, true, false}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("remote update: want 403, got %d", rec.Code)
	}
	// Wrong number of units is rejected.
	rec = doReq(t, s, "POST", "/api/local/resources", "127.0.0.1:5555", map[string]any{"units": []bool{true, false}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad units length: want 400, got %d", rec.Code)
	}

	// Local update enables 2 of 4.
	rec = doReq(t, s, "POST", "/api/local/resources", "127.0.0.1:5555", map[string]any{"units": []bool{true, false, true, false}})
	if rec.Code != http.StatusOK {
		t.Fatalf("local update: status %d body %s", rec.Code, rec.Body.String())
	}
	var lv proto.LocalView
	if err := json.Unmarshal(rec.Body.Bytes(), &lv); err != nil {
		t.Fatal(err)
	}
	if lv.EnabledSlots != 2 || lv.MaxSlots != 4 {
		t.Fatalf("want enabled 2/4, got %d/%d", lv.EnabledSlots, lv.MaxSlots)
	}

	// Register the embedded node and check the scheduler caps concurrent pulls at 2.
	s.store.RegisterNode(proto.Node{ID: nodeID, Name: "test", OS: "darwin", Arch: "arm64", Cores: 4, Slots: 4})
	_, _, err = s.store.CreateJob("cap", "", []proto.TaskSpec{{Cmd: "echo 1"}, {Cmd: "echo 2"}, {Cmd: "echo 3"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.store.Pull(nodeID) == nil || s.store.Pull(nodeID) == nil {
		t.Fatal("first two pulls should succeed")
	}
	if task := s.store.Pull(nodeID); task != nil {
		t.Fatalf("third pull should be blocked by limit 2, got %s", task.ID)
	}
	st := getState(t, s, "127.0.0.1:5555")
	if len(st.Nodes) != 1 || st.Nodes[0].Slots != 2 || st.Stats.TotalSlots != 2 {
		t.Fatalf("state should expose 2 enabled slots, nodes=%+v stats=%+v", st.Nodes, st.Stats)
	}

	// A fresh server on the same data dir restores the persisted selection.
	s2, err := New(Config{DataDir: dir, Worker: true, Slots: 4, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	l2 := getState(t, s2, "127.0.0.1:5555").Local
	if l2 == nil || l2.EnabledSlots != 2 || l2.Units[1] || !l2.Units[2] {
		t.Fatalf("persisted selection not restored: %+v", l2)
	}
}

func TestLocalResourcesDisabledWorker(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	if st := getState(t, s, "127.0.0.1:5555"); st.Local != nil {
		t.Fatalf("worker=false should not expose local resources: %+v", st.Local)
	}
	rec := doReq(t, s, "POST", "/api/local/resources", "127.0.0.1:5555", map[string]any{"units": []bool{true}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("worker=false update: want 404, got %d", rec.Code)
	}
}
