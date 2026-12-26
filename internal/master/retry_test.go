package master

import (
	"testing"

	"cshare/internal/proto"
)

func newRetryTestStore(t *testing.T) (*Server, string, string) {
	t.Helper()
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a := s.store.RegisterNode(proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2})
	b := s.store.RegisterNode(proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 2})
	return s, a.ID, b.ID
}

func ageNodeDead(s *Server, id string) {
	s.store.mu.Lock()
	if n, ok := s.store.nodes[id]; ok {
		n.LastSeen = proto.NowMS() - NodeDeadWindowMS - 5000
	}
	s.store.mu.Unlock()
}

func TestFailedTaskRetriesOnAnotherNode(t *testing.T) {
	s, a, b := newRetryTestStore(t)
	jobID, ids, err := s.store.CreateJob("retry-me", "", []proto.TaskSpec{{Cmd: "false", Pool: "any", Retries: 1}})
	if err != nil {
		t.Fatal(err)
	}
	tid := ids[0]

	tk := s.store.Pull(a)
	if tk == nil || tk.ID != tid {
		t.Fatalf("node a did not get the task: %+v", tk)
	}
	if err := s.store.CompleteTask(tid, proto.TaskResult{NodeID: a, Status: proto.StatusFailed, ExitCode: 1, Stderr: "boom"}); err != nil {
		t.Fatal(err)
	}

	// The failure is not terminal: the task is pending again with attempts kept.
	got, _ := s.store.GetTask(tid)
	if got.Status != proto.StatusPending || got.NodeID != "" || got.StartedAt != 0 {
		t.Fatalf("after failed attempt: status=%s node=%q started=%d", got.Status, got.NodeID, got.StartedAt)
	}
	if got.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", got.Attempts)
	}
	if len(got.FailedNodes) != 1 || got.FailedNodes[0] != a {
		t.Fatalf("failed nodes = %v, want [%s]", got.FailedNodes, a)
	}
	view, _ := s.store.GetJob(jobID)
	if view.Job.Status != "running" || view.Job.Pending != 1 || view.Job.Failed != 0 {
		t.Fatalf("job during retry: %+v", view.Job)
	}

	// While another node has a free slot, the failed node must not take it again.
	if p := s.store.Pull(a); p != nil {
		t.Fatalf("node a grabbed its failed task again while node b was ready: %+v", p)
	}
	p := s.store.Pull(b)
	if p == nil || p.ID != tid {
		t.Fatalf("node b did not get the retried task: %+v", p)
	}
	if p.Attempts != 2 {
		t.Fatalf("attempts on retry = %d, want 2", p.Attempts)
	}
	if err := s.store.CompleteTask(tid, proto.TaskResult{NodeID: b, Status: proto.StatusDone}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.store.GetTask(tid)
	if got.Status != proto.StatusDone {
		t.Fatalf("final status = %s, want done", got.Status)
	}
	view, _ = s.store.GetJob(jobID)
	if view.Job.Status != "done" || view.Job.Done != 1 || view.Job.Failed != 0 {
		t.Fatalf("job after retry success: %+v", view.Job)
	}
	logs := decodeLogs(t, s, "")
	if !hasLogContaining(logs.Entries, "任务重试:", tid, "1/2", "node-a") {
		b := make([]string, 0, len(logs.Entries))
		for _, e := range logs.Entries {
			b = append(b, e.Text)
		}
		t.Fatalf("missing retry log entry, got %v", b)
	}
}

func TestRetryExhaustedOnSingleNode(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a := s.store.RegisterNode(proto.Node{Name: "solo", OS: "darwin", Arch: "arm64", Slots: 2})
	jobID, ids, err := s.store.CreateJob("solo", "", []proto.TaskSpec{{Cmd: "false", Pool: "any", Retries: 1}})
	if err != nil {
		t.Fatal(err)
	}
	tid := ids[0]

	if p := s.store.Pull(a.ID); p == nil || p.Attempts != 1 {
		t.Fatalf("first pull: %+v", p)
	}
	if err := s.store.CompleteTask(tid, proto.TaskResult{NodeID: a.ID, Status: proto.StatusFailed, ExitCode: 2, Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	// No other node is ready, so the same node is allowed to retry.
	p := s.store.Pull(a.ID)
	if p == nil || p.ID != tid || p.Attempts != 2 {
		t.Fatalf("second pull on solo node: %+v", p)
	}
	if err := s.store.CompleteTask(tid, proto.TaskResult{NodeID: a.ID, Status: proto.StatusFailed, ExitCode: 2, Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.store.GetTask(tid)
	if got.Status != proto.StatusFailed || got.Error != "boom" || got.ExitCode != 2 {
		t.Fatalf("exhausted task: status=%s error=%q exit=%d", got.Status, got.Error, got.ExitCode)
	}
	if p := s.store.Pull(a.ID); p != nil {
		t.Fatalf("exhausted task was pulled again: %+v", p)
	}
	view, _ := s.store.GetJob(jobID)
	if view.Job.Status != "failed" || view.Job.Failed != 1 {
		t.Fatalf("job after exhausted retries: %+v", view.Job)
	}
}

func TestTimeoutIsRetriedAndRetriesClamped(t *testing.T) {
	s, a, b := newRetryTestStore(t)
	_, ids, err := s.store.CreateJob("t", "", []proto.TaskSpec{
		{Cmd: "sleep 99", Pool: "any", Retries: 1},
		{Cmd: "x", Pool: "any", Retries: -3},
		{Cmd: "y", Pool: "any", Retries: 999},
	})
	if err != nil {
		t.Fatal(err)
	}
	tid := ids[0]

	if p := s.store.Pull(a); p == nil || p.ID != tid {
		t.Fatalf("pull: %+v", p)
	}
	if err := s.store.CompleteTask(tid, proto.TaskResult{NodeID: a, Status: proto.StatusTimeout, ExitCode: -1, Error: "timeout after 1s"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.store.GetTask(tid)
	if got.Status != proto.StatusPending {
		t.Fatalf("timed-out task with retries left: status=%s", got.Status)
	}
	p := s.store.Pull(b)
	if p == nil || p.ID != tid || p.Attempts != 2 {
		t.Fatalf("retry after timeout on another node: %+v", p)
	}
	// Retries are clamped: negative -> 0, huge -> maxTaskRetries.
	t2, _ := s.store.GetTask(ids[1])
	if t2.Retries != 0 {
		t.Fatalf("negative retries not clamped: %d", t2.Retries)
	}
	t3, _ := s.store.GetTask(ids[2])
	if t3.Retries != maxTaskRetries {
		t.Fatalf("huge retries not clamped: %d", t3.Retries)
	}
}

func TestLostNodeRequeueHonorsRetries(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a := s.store.RegisterNode(proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2})
	_, ids, err := s.store.CreateJob("lost", "", []proto.TaskSpec{{Cmd: "sleep 1", Pool: "any", Retries: 2}})
	if err != nil {
		t.Fatal(err)
	}
	tid := ids[0]

	// 1st attempt: node dies, re-queued.
	if p := s.store.Pull(a.ID); p == nil || p.Attempts != 1 {
		t.Fatalf("pull 1: %+v", p)
	}
	ageNodeDead(s, a.ID)
	s.store.Reap()
	got, _ := s.store.GetTask(tid)
	if got.Status != proto.StatusPending {
		t.Fatalf("after death 1: status=%s", got.Status)
	}
	// Node returns and runs the 2nd attempt; dies again, still re-queued because Retries=2.
	s.store.RegisterNode(proto.Node{ID: a.ID, Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2})
	if p := s.store.Pull(a.ID); p == nil || p.Attempts != 2 {
		t.Fatalf("pull 2: %+v", p)
	}
	ageNodeDead(s, a.ID)
	s.store.Reap()
	got, _ = s.store.GetTask(tid)
	if got.Status != proto.StatusPending {
		t.Fatalf("after death 2: status=%s", got.Status)
	}
	// 3rd attempt uses the last retry budget; another death makes it lost.
	s.store.RegisterNode(proto.Node{ID: a.ID, Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2})
	if p := s.store.Pull(a.ID); p == nil || p.Attempts != 3 {
		t.Fatalf("pull 3: %+v", p)
	}
	ageNodeDead(s, a.ID)
	s.store.Reap()
	got, _ = s.store.GetTask(tid)
	if got.Status != proto.StatusLost {
		t.Fatalf("after death 3: status=%s, want lost", got.Status)
	}
}

func TestDefaultRetriesStillRequeueOnceOnLostNode(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a := s.store.RegisterNode(proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2})
	_, ids, err := s.store.CreateJob("lost0", "", []proto.TaskSpec{{Cmd: "sleep 1", Pool: "any"}})
	if err != nil {
		t.Fatal(err)
	}
	tid := ids[0]
	if p := s.store.Pull(a.ID); p == nil {
		t.Fatal("pull 1 failed")
	}
	ageNodeDead(s, a.ID)
	s.store.Reap()
	got, _ := s.store.GetTask(tid)
	if got.Status != proto.StatusPending {
		t.Fatalf("default lost requeue: status=%s, want pending", got.Status)
	}
	// Second death with Retries=0 gives up.
	s.store.RegisterNode(proto.Node{ID: a.ID, Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2})
	if p := s.store.Pull(a.ID); p == nil || p.Attempts != 2 {
		t.Fatalf("pull 2: %+v", p)
	}
	ageNodeDead(s, a.ID)
	s.store.Reap()
	got, _ = s.store.GetTask(tid)
	if got.Status != proto.StatusLost {
		t.Fatalf("second death default: status=%s, want lost", got.Status)
	}
}
