package master

import (
	"encoding/json"
	"net/http"
	"testing"

	"cshare/internal/proto"
)

func TestNodeEnvsStoredInState(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	win := proto.Node{
		ID: "win-1", Name: "win-host", OS: "windows", Arch: "amd64", Pool: "windows-amd64",
		Cores: 12, Slots: 12,
	}
	rec := doReq(t, s, "POST", "/api/agent/register", "192.0.2.10:1", win)
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}

	hb := proto.Heartbeat{
		ID: "win-1", Slots: 12,
		Envs: []proto.EnvInfo{
			{Key: "node-22.12.0", ID: "node", Version: "22.12.0", Installed: true, Progress: 100},
			{Key: "python-3.12.16", ID: "python", Version: "3.12.16", Installing: true, Progress: 42},
		},
	}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "192.0.2.10:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	st := getState(t, s, "127.0.0.1:1")
	if len(st.Nodes) != 1 || len(st.Nodes[0].Envs) != 2 {
		t.Fatalf("envs not stored: %+v", st.Nodes)
	}
	n := st.Nodes[0].Envs[0]
	if n.Key != "node-22.12.0" || !n.Installed || n.Progress != 100 {
		t.Fatalf("unexpected env[0]: %+v", n)
	}
	if p := st.Nodes[0].Envs[1]; p.Key != "python-3.12.16" || !p.Installing || p.Progress != 42 {
		t.Fatalf("unexpected env[1]: %+v", p)
	}

	// Re-registration from an older/dumber report must not drop env info.
	rec = doReq(t, s, "POST", "/api/agent/register", "192.0.2.10:1", win)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-register: %d %s", rec.Code, rec.Body.String())
	}
	st = getState(t, s, "127.0.0.1:1")
	if len(st.Nodes[0].Envs) != 2 {
		t.Fatalf("re-register dropped envs: %+v", st.Nodes[0].Envs)
	}
}

func TestTaskSpecPkgsRoundTrip(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	req := proto.CreateJobReq{
		Name: "env-demo",
		Tasks: []proto.TaskSpec{{
			Pool: "any", Cmd: "node -v && python3 -V", Pkgs: []string{"node@22", "python@3.12"},
		}},
	}
	rec := doReq(t, s, "POST", "/api/jobs", "127.0.0.1:1", req)
	if rec.Code/100 != 2 {
		t.Fatalf("create job: %d %s", rec.Code, rec.Body.String())
	}
	var resp proto.CreateJobResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.TaskIDs) != 1 {
		t.Fatalf("task ids: %v", resp.TaskIDs)
	}
	rec = doReq(t, s, "GET", "/api/jobs/"+resp.JobID, "127.0.0.1:1", nil)
	var view proto.JobView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Tasks) != 1 || len(view.Tasks[0].Pkgs) != 2 || view.Tasks[0].Pkgs[0] != "node@22" {
		t.Fatalf("pkgs lost: %+v", view.Tasks)
	}
}
