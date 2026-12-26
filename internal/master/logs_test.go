package master

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"cshare/internal/proto"
)

func decodeLogs(t *testing.T, s *Server, after string) logsResp {
	t.Helper()
	path := "/api/logs"
	if after != "" {
		path += "?after=" + after
	}
	rec := doReq(t, s, "GET", path, "127.0.0.1:5555", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	var out logsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func hasLogContaining(entries []LogEntry, subs ...string) bool {
	for _, e := range entries {
		ok := true
		for _, sub := range subs {
			if !strings.Contains(e.Text, sub) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func TestLogsTaskNodeNameAndClear(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	node := proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Hostname: "node-a"}
	rec := doReq(t, s, "POST", "/api/agent/register", "127.0.0.1:5555", node)
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var reg proto.Node
	if err := json.Unmarshal(rec.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}

	rec = doReq(t, s, "POST", "/api/jobs", "127.0.0.1:5555", proto.CreateJobReq{
		Name:  "bench-log-test",
		Tasks: []proto.TaskSpec{{Cmd: "echo hello", Label: "echo hello"}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job: %d %s", rec.Code, rec.Body.String())
	}
	var created proto.CreateJobResp
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	taskID := created.TaskIDs[0]

	rec = doReq(t, s, "POST", "/api/agent/pull", "127.0.0.1:5555", proto.PullReq{NodeID: reg.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("pull: %d %s", rec.Code, rec.Body.String())
	}

	logs := decodeLogs(t, s, "")
	if !hasLogContaining(logs.Entries, "任务发出:", taskID, "节点 node-a") {
		t.Fatalf("dispatch log should name the node, got %+v", logs.Entries)
	}

	// Failed result log also names the node that ran the task.
	rec = doReq(t, s, "POST", "/api/task/"+taskID+"/result", "127.0.0.1:5555", proto.TaskResult{
		NodeID: reg.ID, Status: proto.StatusFailed, ExitCode: 1, Error: "boom",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("result: %d %s", rec.Code, rec.Body.String())
	}
	logs = decodeLogs(t, s, "")
	if !hasLogContaining(logs.Entries, "任务结束:", taskID, "节点 node-a", "boom") {
		t.Fatalf("result log should name the node, got %+v", logs.Entries)
	}

	// Incremental fetch only returns newer entries.
	oldSeq := logs.Entries[len(logs.Entries)/2].Seq
	inc := decodeLogs(t, s, strconv.FormatInt(oldSeq, 10))
	for _, e := range inc.Entries {
		if e.Seq <= oldSeq {
			t.Fatalf("after=%d returned stale entry %+v", oldSeq, e)
		}
	}

	// Clear empties records and bumps gen; seq stays monotonic.
	rec = doReq(t, s, "DELETE", "/api/logs", "127.0.0.1:5555", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body.String())
	}
	cleared := decodeLogs(t, s, "")
	if len(cleared.Entries) != 0 {
		t.Fatalf("after clear, entries should be empty, got %+v", cleared.Entries)
	}
	if cleared.Gen != logs.Gen+1 {
		t.Fatalf("gen should bump after clear: %d -> %d", logs.Gen, cleared.Gen)
	}
	if cleared.Seq < logs.Seq {
		t.Fatalf("seq should not go backwards: %d -> %d", logs.Seq, cleared.Seq)
	}
}

func TestNodeSlotsLogOnlyOnChange(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, s, "POST", "/api/agent/register", "127.0.0.1:5555", proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var n proto.Node
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		rec = doReq(t, s, "POST", "/api/nodes/"+n.ID+"/slots", "127.0.0.1:5555", map[string]int{"limit": 3})
		if rec.Code != http.StatusOK {
			t.Fatalf("slots: %d %s", rec.Code, rec.Body.String())
		}
	}
	logs := decodeLogs(t, s, "")
	count := 0
	for _, e := range logs.Entries {
		if strings.Contains(e.Text, "算力槽位上限已更新") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("repeated identical slot limit should log once, got %d: %+v", count, logs.Entries)
	}
	// A real change is logged with the node name.
	doReq(t, s, "POST", "/api/nodes/"+n.ID+"/slots", "127.0.0.1:5555", map[string]int{"limit": 2})
	logs = decodeLogs(t, s, "")
	if !hasLogContaining(logs.Entries, "算力槽位上限已更新为 2", "node-b") {
		t.Fatalf("limit change should be logged with node name: %+v", logs.Entries)
	}
}

func TestJobSubmitterRecorded(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, s, "POST", "/api/jobs", "127.0.0.1:5555", proto.CreateJobReq{
		Name: "from-cli", SubmittedBy: "alice@macmini",
		Tasks: []proto.TaskSpec{{Cmd: "echo hi", Label: "echo hi"}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job: %d %s", rec.Code, rec.Body.String())
	}
	// No submitted_by (older CLI): fall back to the requester IP.
	rec = doReq(t, s, "POST", "/api/jobs", "192.168.31.173:5555", proto.CreateJobReq{
		Name: "from-old-cli", Tasks: []proto.TaskSpec{{Cmd: "echo hi"}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job 2: %d %s", rec.Code, rec.Body.String())
	}

	st := getState(t, s, "127.0.0.1:5555")
	byName := map[string]proto.Job{}
	for _, j := range st.Jobs {
		byName[j.Name] = j
	}
	if got := byName["from-cli"].SubmittedBy; got != "alice@macmini" {
		t.Fatalf("job submitter = %q, want alice@macmini", got)
	}
	if got := byName["from-old-cli"].SubmittedBy; got != "192.168.31.173" {
		t.Fatalf("fallback submitter = %q, want requester IP", got)
	}
	for _, task := range st.Tasks {
		if task.JobName == "from-cli" && task.SubmittedBy != "alice@macmini" {
			t.Fatalf("task submitter = %q, want alice@macmini", task.SubmittedBy)
		}
		if task.JobName == "from-old-cli" && task.SubmittedBy != "192.168.31.173" {
			t.Fatalf("task fallback submitter = %q", task.SubmittedBy)
		}
	}
	logs := decodeLogs(t, s, "")
	if !hasLogContaining(logs.Entries, "新任务", "from-cli", "发起=alice@macmini") {
		t.Fatalf("job creation log should include submitter: %+v", logs.Entries)
	}
}
