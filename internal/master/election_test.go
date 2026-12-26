package master

import (
	"testing"
	"time"

	"cshare/internal/discovery"
)

func testElection(id, selfURL, token string, start time.Time) *election {
	return &election{
		id:             id,
		selfURL:        selfURL,
		name:           "host-" + id,
		startedAt:      start,
		role:           RoleCandidate,
		token:          token,
		advertiseToken: true,
		logf:           func(string, ...any) {},
		peers:          map[string]*peerInfo{},
	}
}

func TestElectionSingleMasterBecomesLeaderAfterGrace(t *testing.T) {
	start := time.Now()
	e := testElection("aaa", "http://10.0.0.1:7979", "secret", start)

	e.step(nil, start)
	if e.currentRole() != RoleCandidate {
		t.Fatalf("before grace should stay candidate, got %s", e.currentRole())
	}
	// Before grace it must not claim leadership even though no peers answered.
	e.step(nil, start.Add(electionStartupGrace/2))
	if e.currentRole() == RoleLeader {
		t.Fatal("must not become leader during startup grace")
	}
	e.step(nil, start.Add(electionStartupGrace+time.Millisecond))
	if e.currentRole() != RoleLeader {
		t.Fatalf("single master should become leader after grace, got %s", e.currentRole())
	}
	ann := e.announce()
	if ann.Role != RoleLeader || ann.URL != e.selfURL || ann.Token != "secret" || ann.ID != "aaa" || ann.SelfURL != e.selfURL {
		t.Fatalf("unexpected leader announce: %+v", ann)
	}
}

func TestElectionSimultaneousStartPicksSmallestID(t *testing.T) {
	start := time.Now()
	a := testElection("aaa", "http://10.0.0.1:7979", "", start)
	b := testElection("bbb", "http://10.0.0.2:7979", "", start)
	now := start.Add(electionStartupGrace + time.Millisecond)

	// Both see each other's candidate announces (neither has claimed yet).
	a.step([]discovery.Announce{b.announce()}, now)
	b.step([]discovery.Announce{a.announce()}, now)
	if a.currentRole() != RoleLeader {
		t.Fatalf("smallest id should claim leadership, got %s", a.currentRole())
	}
	if b.currentRole() == RoleLeader {
		t.Fatal("larger id must not claim leadership when a smaller peer is alive")
	}

	// Next round B hears A's leader announce and follows.
	annA := a.announce()
	b.step([]discovery.Announce{annA}, now.Add(time.Second))
	if b.currentRole() != RoleFollower {
		t.Fatalf("b should follow leader, got %s", b.currentRole())
	}
	url, _, ok := b.target()
	if !ok || url != "http://10.0.0.1:7979" {
		t.Fatalf("b target = %q ok=%v, want leader A", url, ok)
	}
	annB := b.announce()
	if annB.Role != RoleFollower || annB.URL != "http://10.0.0.1:7979" || annB.SelfURL != "http://10.0.0.2:7979" {
		t.Fatalf("follower announce should point clients at leader while keeping self URL: %+v", annB)
	}
	// A remains leader when it sees B's follower announce.
	a.step([]discovery.Announce{annB}, now.Add(time.Second))
	if a.currentRole() != RoleLeader {
		t.Fatalf("leader must stay leader, got %s", a.currentRole())
	}
}

func TestElectionExistingLeaderNotPreempted(t *testing.T) {
	start := time.Now()
	b := testElection("bbb", "http://10.0.0.2:7979", "", start.Add(-time.Hour))
	now := start
	b.step(nil, now) // already past grace, no peers -> leader
	if b.currentRole() != RoleLeader {
		t.Fatalf("b should be leader, got %s", b.currentRole())
	}

	// A (smaller id) starts later and hears B's leader announce.
	a := testElection("aaa", "http://10.0.0.1:7979", "", start)
	a.step([]discovery.Announce{b.announce()}, now.Add(100*time.Millisecond))
	if a.currentRole() != RoleFollower {
		t.Fatalf("new master must follow existing leader, got %s", a.currentRole())
	}
	if url, _, _ := a.target(); url != "http://10.0.0.2:7979" {
		t.Fatalf("follow target = %q", url)
	}
	// B keeps leadership even though A has a smaller id.
	b.step([]discovery.Announce{a.announce()}, now.Add(200*time.Millisecond))
	if b.currentRole() != RoleLeader {
		t.Fatalf("existing leader must not be preempted, got %s", b.currentRole())
	}
}

func TestElectionFailoverAfterLeaderSilence(t *testing.T) {
	start := time.Now()
	// C is the leader (already established).
	c := testElection("ccc", "http://10.0.0.3:7979", "", start.Add(-time.Hour))
	c.step(nil, start)
	if c.currentRole() != RoleLeader {
		t.Fatalf("c leader setup failed: %s", c.currentRole())
	}
	a := testElection("aaa", "http://10.0.0.1:7979", "", start.Add(-time.Hour))
	b := testElection("bbb", "http://10.0.0.2:7979", "", start.Add(-time.Hour))
	annC := c.announce()

	t0 := start.Add(time.Second)
	a.step([]discovery.Announce{annC}, t0)
	b.step([]discovery.Announce{annC}, t0)
	if a.currentRole() != RoleFollower || b.currentRole() != RoleFollower {
		t.Fatalf("a/b should follow C: %s %s", a.currentRole(), b.currentRole())
	}

	// C disappears. Shortly after, A/B still see each other (followers) but
	// the leader peer entry is stale and must not refresh leaderSeen.
	annB := b.announce()
	a.step([]discovery.Announce{annB}, t0.Add(1*time.Second))
	if a.currentRole() != RoleFollower {
		t.Fatalf("a should still wait for known leader within failover window, got %s", a.currentRole())
	}
	// After the failover window the smallest surviving id (A) takes over.
	a.step([]discovery.Announce{annB}, t0.Add(leaderFailoverAfter+500*time.Millisecond))
	if a.currentRole() != RoleLeader {
		t.Fatalf("A should win election after leader silence, got %s", a.currentRole())
	}
	if ann := a.announce(); ann.Role != RoleLeader || ann.URL != "http://10.0.0.1:7979" {
		t.Fatalf("new leader announce = %+v", ann)
	}

	// B sees A's leader announce and follows the new leader.
	annA := a.announce()
	b.step([]discovery.Announce{annA}, t0.Add(leaderFailoverAfter+time.Second))
	if b.currentRole() != RoleFollower {
		t.Fatalf("B should follow new leader A, got %s", b.currentRole())
	}
	if url, _, _ := b.target(); url != "http://10.0.0.1:7979" {
		t.Fatalf("B follow target = %q", url)
	}
}

func TestElectionLowerLeaderHealsSplitBrain(t *testing.T) {
	start := time.Now()
	b := testElection("bbb", "http://10.0.0.2:7979", "", start.Add(-time.Hour))
	b.step(nil, start)
	if b.currentRole() != RoleLeader {
		t.Fatalf("b setup: %s", b.currentRole())
	}
	a := testElection("aaa", "http://10.0.0.1:7979", "", start.Add(-time.Hour))
	a.step(nil, start.Add(100*time.Millisecond))
	if a.currentRole() != RoleLeader {
		t.Fatalf("a setup: %s", a.currentRole())
	}

	// Both leaders see each other: larger id steps down to follower.
	annA := a.announce()
	b.step([]discovery.Announce{annA}, start.Add(time.Second))
	if b.currentRole() != RoleFollower {
		t.Fatalf("B (larger id) should step down, got %s", b.currentRole())
	}
	if url, _, _ := b.target(); url != "http://10.0.0.1:7979" {
		t.Fatalf("B follow target = %q", url)
	}
	a.step([]discovery.Announce{b.announce()}, start.Add(time.Second))
	if a.currentRole() != RoleLeader {
		t.Fatalf("A (smaller id) should remain leader, got %s", a.currentRole())
	}
}
