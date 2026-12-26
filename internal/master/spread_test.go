package master

import (
	"testing"

	"cshare/internal/proto"
)

func newSpreadTest(t *testing.T, nodes ...proto.Node) (*Server, []string) {
	t.Helper()
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, s.store.RegisterNode(n).ID)
	}
	return s, ids
}

func createItems(t *testing.T, s *Server, n int, pool string) string {
	t.Helper()
	specs := make([]proto.TaskSpec, n)
	for i := range specs {
		specs[i] = proto.TaskSpec{Cmd: "echo x", Pool: pool}
	}
	jobID, _, err := s.store.CreateJob("spread", "", specs)
	if err != nil {
		t.Fatal(err)
	}
	return jobID
}

// Two idle nodes with equal capacity must each get half of a queued batch,
// whichever node happens to poll first.
func TestTasksSpreadAcrossIdleNodes(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2},
		proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 2},
	)
	createItems(t, s, 4, "any")

	got := map[string]int{}
	for i := 0; i < 8; i++ {
		for _, id := range ids {
			if p := s.store.Pull(id); p != nil {
				got[p.NodeID]++
			}
		}
	}
	if got[ids[0]] != 2 || got[ids[1]] != 2 {
		t.Fatalf("tasks not spread: node-a=%d node-b=%d (want 2/2)", got[ids[0]], got[ids[1]])
	}
}

// When the larger-capacity node polls first it must defer to the smaller idle
// node, then take the rest of the batch up to its own slot count.
func TestSpreadProportionalToSlots(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 1},
		proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 3},
	)
	createItems(t, s, 4, "any")

	if p := s.store.Pull(ids[1]); p != nil {
		t.Fatalf("node-b should defer to idle node-a first, got %s", p.ID)
	}
	gotA, gotB := 0, 0
	for i := 0; i < 10; i++ {
		if p := s.store.Pull(ids[0]); p != nil {
			gotA++
		}
		if p := s.store.Pull(ids[1]); p != nil {
			gotB++
		}
	}
	if gotA != 1 || gotB != 3 {
		t.Fatalf("spread not proportional: node-a=%d node-b=%d (want 1/3)", gotA, gotB)
	}
}

// A single online node still takes everything.
func TestSpreadSingleNodeTakesAll(t *testing.T) {
	s, ids := newSpreadTest(t, proto.Node{Name: "solo", OS: "darwin", Arch: "arm64", Slots: 4})
	createItems(t, s, 3, "any")
	n := 0
	for i := 0; i < 3; i++ {
		if p := s.store.Pull(ids[0]); p != nil {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("solo node pulled %d tasks, want 3", n)
	}
}

// Pool filtering still wins over spreading: a non-matching node gets nothing,
// and the matching node is not deferred to a non-matching one.
func TestSpreadRespectsPool(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-mac", OS: "darwin", Arch: "arm64", Slots: 4},
		proto.Node{Name: "node-win", OS: "windows", Arch: "amd64", Slots: 4},
	)
	createItems(t, s, 1, "windows-amd64")
	if p := s.store.Pull(ids[0]); p != nil {
		t.Fatalf("darwin node got a windows-amd64 task: %s", p.ID)
	}
	if p := s.store.Pull(ids[1]); p == nil {
		t.Fatal("windows node did not get its matching task")
	}

	createItems(t, s, 1, "darwin-arm64")
	if p := s.store.Pull(ids[1]); p != nil {
		t.Fatalf("windows node got a darwin-arm64 task: %s", p.ID)
	}
	if p := s.store.Pull(ids[0]); p == nil {
		t.Fatal("darwin node did not get its matching task")
	}
}

// An online node that has been silent past preferFreshMS is not a preferred
// target (e.g. its agent hung); others must not stall waiting for it.
func TestSpreadIgnoresStaleNode(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2},
		proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 2},
	)
	s.store.mu.Lock()
	s.store.nodes[ids[0]].LastSeen = proto.NowMS() - preferFreshMS - 5000
	s.store.mu.Unlock()
	createItems(t, s, 1, "any")
	if p := s.store.Pull(ids[1]); p == nil {
		t.Fatal("node-b deferred to a stale node instead of taking the task")
	}
}

// A node that is self-upgrading stops pulling; others must not defer to it.
func TestSpreadIgnoresUpgradingNode(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 2},
		proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 2},
	)
	s.store.mu.Lock()
	s.store.upgrades[ids[0]] = &nodeUpgrade{Cmd: proto.UpgradeCmd{Version: "9.9.9"}, State: proto.UpgradeWaiting}
	s.store.mu.Unlock()
	createItems(t, s, 1, "any")
	if p := s.store.Pull(ids[1]); p == nil {
		t.Fatal("node-b deferred to an upgrading node instead of taking the task")
	}
}

// When the least-loaded node's slots are all busy, the task goes elsewhere.
func TestSpreadSkipsBusyNode(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 1},
		proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 1},
	)
	createItems(t, s, 2, "any")
	p1 := s.store.Pull(ids[0])
	if p1 == nil {
		t.Fatal("node-a did not get the first task")
	}
	// node-a is now full; node-b must take the second task.
	p2 := s.store.Pull(ids[1])
	if p2 == nil || p2.ID == p1.ID {
		t.Fatalf("node-b did not get the second task: %+v", p2)
	}
	if p := s.store.Pull(ids[0]); p != nil {
		t.Fatalf("full node-a got another task: %s", p.ID)
	}
	if p := s.store.Pull(ids[1]); p != nil {
		t.Fatalf("full node-b got another task: %s", p.ID)
	}
}

// After a node's task completes it becomes eligible for the next queued task
// again (no permanent starvation).
func TestSpreadReusesNodeAfterCompletion(t *testing.T) {
	s, ids := newSpreadTest(t,
		proto.Node{Name: "node-a", OS: "darwin", Arch: "arm64", Slots: 1},
		proto.Node{Name: "node-b", OS: "darwin", Arch: "arm64", Slots: 1},
	)
	createItems(t, s, 2, "any")
	p1 := s.store.Pull(ids[0])
	if p1 == nil {
		t.Fatal("node-a did not get the first task")
	}
	if p2 := s.store.Pull(ids[1]); p2 == nil {
		t.Fatal("node-b did not get the second task")
	}
	// node-a finishes and becomes free again while node-b stays busy.
	if err := s.store.CompleteTask(p1.ID, proto.TaskResult{NodeID: ids[0], Status: proto.StatusDone}); err != nil {
		t.Fatal(err)
	}
	createItems(t, s, 1, "any")
	if p3 := s.store.Pull(ids[0]); p3 == nil {
		t.Fatal("node-a never got a task again after completing one")
	}
	if p4 := s.store.Pull(ids[1]); p4 != nil {
		t.Fatalf("busy node-b got another task: %s", p4.ID)
	}
}
