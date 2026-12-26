package master

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"cshare/internal/discovery"
	"cshare/internal/hostname"
	"cshare/internal/proto"
)

// Role values announced by every master instance.
const (
	RoleLeader    = "leader"
	RoleFollower  = "follower"
	RoleCandidate = "candidate"
)

// Tunable election timings (variables so tests can shorten them).
var (
	electionRoundTimeout = 500 * time.Millisecond
	electionPause        = 200 * time.Millisecond
	electionStartupGrace = 1200 * time.Millisecond
	leaderFailoverAfter  = 2500 * time.Millisecond
	peerAliveFor         = 1600 * time.Millisecond
	peerStaleAfter       = 4000 * time.Millisecond
)

type peerInfo struct {
	Ann      discovery.Announce
	LastSeen time.Time
}

// election tracks this master's view of the cluster's leader. Every machine
// runs a master; all masters exchange UDP discovery announces and agree on a
// single leader:
//   - an existing leader is always followed (no preemption when new machines join);
//   - when no leader has been heard for leaderFailoverAfter, the live master
//     with the smallest instance id claims leadership;
//   - if two leaders meet (partition healing), the one with the larger id steps down.
type election struct {
	mu sync.RWMutex

	id        string
	selfURL   string
	name      string
	startedAt time.Time

	role        string
	leaderID    string
	leaderName  string
	leaderURL   string
	leaderToken string
	leaderSeen  time.Time

	token          string
	advertiseToken bool
	logf           func(string, ...any)
	peers          map[string]*peerInfo
}

func newElectionID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "m" + time.Now().Format("150405.000000")
	}
	return hex.EncodeToString(b)
}

func newElection(selfURL, token string, advertiseToken bool, logf func(string, ...any)) *election {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	host := hostname.Friendly()
	if host == "" {
		host = "master"
	}
	return &election{
		id:             newElectionID(),
		selfURL:        selfURL,
		name:           host,
		startedAt:      time.Now(),
		role:           RoleCandidate,
		token:          token,
		advertiseToken: advertiseToken,
		logf:           logf,
		peers:          map[string]*peerInfo{},
	}
}

// forceLeader makes this master a standalone leader (used when LAN discovery
// / election is disabled with --discover=false).
func (e *election) forceLeader() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.role = RoleLeader
	e.leaderID = e.id
	e.leaderName = e.name
	e.leaderURL = e.selfURL
	e.leaderToken = e.token
	e.leaderSeen = time.Now()
}

// announce builds the discovery reply reflecting the current role. Clients
// (agents/CLI) are sent to the leader URL; peers use ID/SelfURL/Role.
func (e *election) announce() discovery.Announce {
	e.mu.RLock()
	defer e.mu.RUnlock()
	url := e.selfURL
	tok := e.token
	if e.role != RoleLeader && e.leaderURL != "" {
		url = e.leaderURL
		tok = e.leaderToken
	}
	if !e.advertiseToken {
		tok = ""
	}
	return discovery.Announce{
		Magic:   discovery.Magic,
		Name:    e.name,
		URL:     url,
		Version: proto.Version,
		Token:   tok,
		ID:      e.id,
		SelfURL: e.selfURL,
		Role:    e.role,
	}
}

func (e *election) currentRole() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.role
}

// target returns the leader's URL/token when this master is a follower that
// knows a leader. ok is false when this master itself is the leader or an
// election is still in progress.
func (e *election) target() (url, token string, ok bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.role == RoleLeader || e.leaderURL == "" {
		return "", "", false
	}
	return e.leaderURL, e.leaderToken, true
}

// step applies one round of peer announces. now is injectable for tests.
func (e *election) step(anns []discovery.Announce, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()

	fresh := make(map[string]bool, len(anns))
	for _, a := range anns {
		if a.ID == "" || a.ID == e.id {
			continue
		}
		self := a.SelfURL
		if self == "" {
			self = a.URL
		}
		a.SelfURL = self
		p := e.peers[a.ID]
		if p == nil {
			p = &peerInfo{}
			e.peers[a.ID] = p
		}
		p.Ann = a
		p.LastSeen = now
		fresh[a.ID] = true
	}
	for id, p := range e.peers {
		if now.Sub(p.LastSeen) > peerStaleAfter {
			delete(e.peers, id)
		}
	}

	// A peer counts as alive only if it answered within the last couple of
	// rounds; stale entries stay in the table briefly for diagnostics but must
	// not keep a dead leader "alive" or win an election.
	alive := func(p *peerInfo) bool { return now.Sub(p.LastSeen) <= peerAliveFor }

	// Canonical heard leader: only a leader that actually answered in this round
	// counts (a cached reply from a dead leader must not keep refreshing the
	// failover timer). If several claim leadership, the smallest id wins.
	var best *peerInfo
	for _, p := range e.peers {
		if !alive(p) || !fresh[p.Ann.ID] || p.Ann.Role != RoleLeader {
			continue
		}
		if best == nil || p.Ann.ID < best.Ann.ID {
			best = p
		}
	}

	if e.role == RoleLeader {
		if best != nil && best.Ann.ID < e.id {
			e.becomeFollowerLocked(best, now)
			e.logf("发现更优先的 leader %s，本机转为 follower（本机调度已停用，改由 leader 统一调度）", best.Ann.ID)
			return
		}
		e.leaderSeen = now
		return
	}

	if best != nil {
		url := best.Ann.URL
		if url == "" {
			url = best.Ann.SelfURL
		}
		token := best.Ann.Token
		if token == "" {
			// Leader may require a token that was not advertised; try ours.
			token = e.token
		}
		prevID := e.leaderID
		e.role = RoleFollower
		e.leaderID = best.Ann.ID
		e.leaderName = best.Ann.Name
		e.leaderURL = url
		e.leaderToken = token
		e.leaderSeen = now
		if prevID != best.Ann.ID {
			e.logf("已加入集群：leader = %s（节点 %s，v%s）", url, best.Ann.Name, best.Ann.Version)
		}
		return
	}

	// No leader heard this round.
	if e.leaderID != "" && now.Sub(e.leaderSeen) <= leaderFailoverAfter {
		// Keep following the known leader while it is briefly unheard (e.g. UDP loss).
		return
	}
	if e.leaderID != "" {
		e.logf("leader %s 失联（超过 %s 未响应），开始重新选举", e.leaderID, leaderFailoverAfter.Round(time.Millisecond))
	}
	if e.leaderID == "" && now.Sub(e.startedAt) < electionStartupGrace {
		// Startup grace: let peers starting at the same time be discovered first.
		e.role = RoleCandidate
		e.leaderURL = ""
		return
	}

	minID := e.id
	for id, p := range e.peers {
		if alive(p) && id < minID {
			minID = id
		}
	}
	if minID == e.id {
		wasFollower := e.leaderID != ""
		e.role = RoleLeader
		e.leaderID = e.id
		e.leaderName = e.name
		e.leaderURL = e.selfURL
		e.leaderToken = e.token
		e.leaderSeen = now
		if wasFollower {
			e.logf("已当选新 leader（%s）：本机开始统一调度整个集群", e.id)
		} else {
			e.logf("已当选集群 leader（%s）：统一调度局域网内其他 master 的本机算力", e.id)
		}
		return
	}
	if e.leaderID != "" {
		e.logf("等待 %s 当选 leader…", minID)
	}
	e.leaderID = ""
	e.leaderName = ""
	e.leaderURL = ""
	e.leaderToken = ""
	e.role = RoleCandidate
}

func (e *election) becomeFollowerLocked(best *peerInfo, now time.Time) {
	url := best.Ann.URL
	if url == "" {
		url = best.Ann.SelfURL
	}
	token := best.Ann.Token
	if token == "" {
		token = e.token
	}
	e.role = RoleFollower
	e.leaderID = best.Ann.ID
	e.leaderName = best.Ann.Name
	e.leaderURL = url
	e.leaderToken = token
	e.leaderSeen = now
}

// status returns this master's current view of the cluster for the API.
func (e *election) status() proto.ClusterView {
	e.mu.RLock()
	defer e.mu.RUnlock()
	peers := 0
	for _, p := range e.peers {
		if time.Since(p.LastSeen) <= peerStaleAfter {
			peers++
		}
	}
	return proto.ClusterView{
		Role:       e.role,
		NodeID:     e.id,
		LeaderID:   e.leaderID,
		LeaderName: e.leaderName,
		LeaderURL:  e.leaderURL,
		Peers:      peers,
	}
}

// snapshot is a small helper for logs/banner and tests.
func (e *election) snapshot() (role, leaderID, leaderURL string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.role, e.leaderID, e.leaderURL
}

// runElectionLoop probes peers periodically and updates the elected role.
func (s *Server) runElectionLoop(ctx context.Context) {
	for {
		var anns []discovery.Announce
		if s.cfg.peerDiscover != nil {
			anns = s.cfg.peerDiscover(ctx, electionRoundTimeout)
		} else {
			anns = discovery.DiscoverAll(ctx, s.discoveryPort(), electionRoundTimeout)
		}
		if ctx.Err() != nil {
			return
		}
		s.elect.step(anns, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(electionPause):
		}
	}
}
