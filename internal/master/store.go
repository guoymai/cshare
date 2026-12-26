package master

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cshare/internal/proto"
)

const (
	DefaultTaskTimeoutSec = 600
	MaxBundleBytes        = 512 << 20
	MaxArtifactBytes      = 512 << 20
	MaxResultBytes        = 8 << 20 // request body limit for task results (stdout+stderr)
	NodeOnlineWindowMS    = 30_000
	NodeDeadWindowMS      = 60_000
	maxJobsKept           = 100
	maxJobsInState        = 60
	maxTasksInState       = 150
	maxTaskAttempts       = 2
	maxTaskRetries        = 20
	tailBytes             = 1200
)

// ErrNotFound is returned when a job/task/bundle does not exist.
var ErrNotFound = errors.New("not found")

// ErrTooLarge is returned when an uploaded bundle/artifact exceeds its limit.
var ErrTooLarge = errors.New("too large")

// Store holds all cluster state in memory. Bundles and artifacts live on disk.
type Store struct {
	mu         sync.Mutex
	nodes      map[string]*proto.Node
	slotLimit  map[string]int             // nodeID -> max concurrent tasks (dashboard-enabled slots)
	envPending map[string]map[string]bool // nodeID -> toolchain ids awaiting the agent
	upgrade    *proto.UpgradeManifest     // currently published upgrade (nil = none)
	upgrades   map[string]*nodeUpgrade    // nodeID -> self-upgrade progress
	logf       func(format string, args ...any)
	jobs       map[string]*proto.Job
	tasks      map[string]*proto.Task
	bundles    map[string]int64
	jobOrder   []string
	seq        int64
	notify     chan struct{}
	dataDir    string
	selfNodeID string // this master's own worker node (leader upgrades itself last)
}

// NewStore creates a store and its on-disk directories.
func NewStore(dataDir string) (*Store, error) {
	for _, d := range []string{filepath.Join(dataDir, "bundles"), filepath.Join(dataDir, "artifacts"), filepath.Join(dataDir, "upgrades")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	st := &Store{
		nodes:      map[string]*proto.Node{},
		slotLimit:  map[string]int{},
		envPending: map[string]map[string]bool{},
		upgrades:   map[string]*nodeUpgrade{},
		jobs:       map[string]*proto.Job{},
		tasks:      map[string]*proto.Task{},
		bundles:    map[string]int64{},
		notify:     make(chan struct{}),
		dataDir:    dataDir,
	}
	// A published upgrade manifest survives master restarts.
	if data, err := os.ReadFile(filepath.Join(dataDir, "upgrades", "current.json")); err == nil {
		var m proto.UpgradeManifest
		if json.Unmarshal(data, &m) == nil && validateUpgradeManifest(&m) == nil {
			st.upgrade = &m
		}
	}
	return st, nil
}

func randID(prefix string, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b)
}

func validID(id string, nbytes int) bool {
	if len(id) != nbytes*2 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return "…" + s[i:]
}

func normalizePool(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "" {
		return "any"
	}
	return p
}

func normalizeDir(d string) string {
	d = strings.ReplaceAll(d, "\\", "/")
	d = strings.TrimSpace(d)
	for strings.HasPrefix(d, "./") {
		d = d[2:]
	}
	d = strings.TrimPrefix(d, "/")
	d = strings.TrimRight(d, "/")
	return d
}

// poolMatch reports whether a task wanting pool `want` can run on node n.
// "" or "any" matches everything; "arm64"/"amd64" matches the arch on any OS;
// "darwin-arm64"/"windows-amd64" matches the exact os-arch pool.
func poolMatch(want string, n *proto.Node) bool {
	switch want {
	case "", "any":
		return true
	case n.Pool, n.Arch, n.OS:
		return true
	}
	return false
}

// --- notifications -------------------------------------------------------

// broadcastLocked wakes up every long-polling pull request. Caller holds mu.
func (s *Store) broadcastLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

// notifyCh returns the channel that will be closed on the next state change.
func (s *Store) notifyCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notify
}

// --- nodes ---------------------------------------------------------------

// RegisterNode adds or refreshes a node from an agent registration.
func (s *Store) RegisterNode(n proto.Node) proto.Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := proto.NowMS()
	if n.ID == "" {
		n.ID = randID("n-", 4)
	}
	if n.Name == "" {
		n.Name = n.Hostname
	}
	if n.Name == "" {
		n.Name = n.ID
	}
	if n.OS == "" {
		n.OS = "unknown"
	}
	if n.Arch == "" {
		n.Arch = "unknown"
	}
	if n.Pool == "" {
		n.Pool = n.OS + "-" + n.Arch
	}
	if n.Slots < 1 {
		n.Slots = 1
	}
	if n.Version == "" {
		n.Version = proto.Version
	}
	if old, ok := s.nodes[n.ID]; ok {
		n.FirstSeen = old.FirstSeen
		if n.FirstSeen == 0 {
			n.FirstSeen = now
		}
		// Older agents do not report toolchains; keep what we already know.
		if len(n.Toolchains) == 0 && len(old.Toolchains) > 0 {
			n.Toolchains = old.Toolchains
		}
		if len(n.Envs) == 0 && len(old.Envs) > 0 {
			n.Envs = old.Envs
		}
	} else {
		n.FirstSeen = now
	}
	n.LastSeen = now
	stored := n
	s.nodes[n.ID] = &stored
	// A node coming back with the target version has finished upgrading.
	if st, ok := s.upgrades[n.ID]; ok && n.Version == st.Cmd.Version && st.State != proto.UpgradeDone {
		s.markUpgradeDoneLocked(&stored, st)
	}
	s.broadcastLocked()
	return stored
}

// Heartbeat updates live metrics for a node. It also returns the toolchains
// this node has been asked to install (still pending), and clears pending
// entries once the agent reports the install started or finished. upgrade is
// the self-upgrade command the node should run, if any.
func (s *Store) Heartbeat(hb proto.Heartbeat) (installs []string, upgrade *proto.UpgradeCmd, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[hb.ID]
	if !ok {
		return nil, nil, false
	}
	n.Running = hb.Running
	if hb.Slots > 0 {
		n.Slots = hb.Slots
	}
	n.CPUUsage = hb.CPUUsage
	n.Load1 = hb.Load1
	if hb.MemTotal > 0 {
		n.MemTotal = hb.MemTotal
	}
	n.MemUsed = hb.MemUsed
	n.LastSeen = proto.NowMS()
	if len(hb.Toolchains) > 0 {
		n.Toolchains = append([]proto.Toolchain(nil), hb.Toolchains...)
	}
	if hb.Envs != nil {
		n.Envs = append([]proto.EnvInfo(nil), hb.Envs...)
	}
	pending := s.envPending[hb.ID]
	if len(pending) > 0 {
		for _, tc := range hb.Toolchains {
			// Clear only when the agent actually started (or, for a managed
			// tool, finished) the install. A pre-existing system compiler
			// reports Installed=true forever and must not swallow the request.
			if tc.Installing || (tc.Installed && tc.Managed) {
				delete(pending, tc.ID)
			}
		}
		if len(pending) == 0 {
			delete(s.envPending, hb.ID)
		} else {
			for id := range pending {
				installs = append(installs, id)
			}
			sort.Strings(installs)
		}
	}
	upgrade = s.upgradeHeartbeatLocked(n, hb)
	return installs, upgrade, true
}

// QueueEnvInstall asks a node to install and configure a toolchain. The
// request is delivered to the agent in its next heartbeat response and stays
// pending until the node reports progress.
func (s *Store) QueueEnvInstall(nodeID, tcID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.nodes[nodeID]; !ok {
		return ErrNotFound
	}
	if s.envPending[nodeID] == nil {
		s.envPending[nodeID] = map[string]bool{}
	}
	s.envPending[nodeID][tcID] = true
	s.broadcastLocked()
	return nil
}

// GetNode returns a copy of a registered node.
func (s *Store) GetNode(id string) (proto.Node, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return proto.Node{}, false
	}
	return *n, true
}

// SetSlotLimit caps how many tasks may run concurrently on a node. A negative
// limit removes the cap. Limits survive re-registration/heartbeats so the
// dashboard checkbox selection is authoritative until changed again. It
// reports whether the effective limit actually changed.
func (s *Store) SetSlotLimit(nodeID string, limit int) bool {
	if nodeID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit < 0 {
		if _, ok := s.slotLimit[nodeID]; !ok {
			return false
		}
		delete(s.slotLimit, nodeID)
	} else {
		if old, ok := s.slotLimit[nodeID]; ok && old == limit {
			return false
		}
		s.slotLimit[nodeID] = limit
	}
	s.broadcastLocked()
	return true
}

// effectiveSlotsLocked returns the node's enabled concurrency slots. Caller holds mu.
func (s *Store) effectiveSlotsLocked(n *proto.Node) int {
	if n == nil {
		return 0
	}
	eff := n.Slots
	if lim, ok := s.slotLimit[n.ID]; ok && lim < eff {
		eff = lim
	}
	if eff < 0 {
		eff = 0
	}
	return eff
}

// --- tasks & jobs ---------------------------------------------------------

// CreateJob enqueues a batch of tasks. submittedBy marks who emitted the job
// (user@host or requester IP). Returns the job id and task ids.
func (s *Store) CreateJob(name, submittedBy string, specs []proto.TaskSpec) (string, []string, error) {
	if len(specs) == 0 {
		return "", nil, errors.New("no tasks")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := proto.NowMS()
	jobID := randID("j-", 4)
	j := &proto.Job{
		ID:          jobID,
		Name:        name,
		SubmittedBy: submittedBy,
		CreatedAt:   now,
		Status:      "running",
		Total:       len(specs),
		Pending:     len(specs),
	}
	ids := make([]string, 0, len(specs))
	for i, sp := range specs {
		sp.Pool = normalizePool(sp.Pool)
		sp.Dir = normalizeDir(sp.Dir)
		if sp.TimeoutSec <= 0 {
			sp.TimeoutSec = DefaultTaskTimeoutSec
		}
		sp.Cmd = strings.TrimSpace(sp.Cmd)
		if sp.Retries < 0 {
			sp.Retries = 0
		}
		if sp.Retries > maxTaskRetries {
			sp.Retries = maxTaskRetries
		}
		s.seq++
		t := &proto.Task{
			ID:          randID("t-", 5),
			JobID:       jobID,
			JobName:     name,
			Index:       i,
			TaskSpec:    sp,
			Status:      proto.StatusPending,
			SubmittedBy: submittedBy,
			CreatedAt:   now,
			Seq:         s.seq,
		}
		s.tasks[t.ID] = t
		j.TaskIDs = append(j.TaskIDs, t.ID)
		ids = append(ids, t.ID)
	}
	s.jobs[jobID] = j
	s.jobOrder = append(s.jobOrder, jobID)
	s.broadcastLocked()
	s.pruneLocked()
	return jobID, ids, nil
}

func taskLess(a, b *proto.Task) bool {
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt < b.CreatedAt
	}
	return a.Seq < b.Seq
}

// failedOnNode reports whether this task was already tried on nodeID.
func failedOnNode(t *proto.Task, nodeID string) bool {
	for _, id := range t.FailedNodes {
		if id == nodeID {
			return true
		}
	}
	return false
}

// preferFreshMS is how recently another node must have heartbeated to be
// treated as a preferred (less loaded) target when spreading tasks.
const preferFreshMS = 10_000

// nodeOrderKey is the deterministic tie-break used when two idle nodes have the
// same utilization; exactly one node wins each race so tasks do not ping-pong.
func nodeOrderKey(n *proto.Node) string {
	return n.Name + "\x00" + n.ID
}

// shouldDeferLocked reports whether this pending task had better go to another
// idle node matching the pool. Pull is first-come-first-served, so without
// this one fast machine with many free slots can grab every queued task while
// the rest of the cluster sits idle. A node defers when another eligible node
// (online, free slot, not upgrading, and allowed to take this task) is less
// utilized (running/slots), or equally utilized with a smaller tie-break key.
func (s *Store) shouldDeferLocked(n *proto.Node, t *proto.Task, runningByNode map[string]int, now int64) bool {
	mySlots := s.effectiveSlotsLocked(n)
	if mySlots <= 0 {
		return false
	}
	myUtil := float64(runningByNode[n.ID]) / float64(mySlots)
	myKey := nodeOrderKey(n)
	for id, other := range s.nodes {
		if id == n.ID || now-other.LastSeen > preferFreshMS {
			continue
		}
		if !poolMatch(t.Pool, other) {
			continue
		}
		if u, ok := s.upgrades[id]; ok && u.State != proto.UpgradeDone && u.State != proto.UpgradeFailed {
			continue // being upgraded: its workers stopped pulling
		}
		os := s.effectiveSlotsLocked(other)
		if os <= 0 || runningByNode[id] >= os {
			continue
		}
		// A node that already failed this task is skipped when someone else can
		// take it, so it must not be treated as a preferred target either.
		if failedOnNode(t, id) && s.otherReadyNodeLocked(id, t.Pool, runningByNode) {
			continue
		}
		ou := float64(runningByNode[id]) / float64(os)
		if ou < myUtil-1e-9 || (ou <= myUtil+1e-9 && nodeOrderKey(other) < myKey) {
			return true
		}
	}
	return false
}

// otherReadyNodeLocked reports whether another online node matching pool has
// a free slot right now (so a retry can avoid the node that just failed).
func (s *Store) otherReadyNodeLocked(exclude, pool string, runningByNode map[string]int) bool {
	now := proto.NowMS()
	for id, n := range s.nodes {
		if id == exclude || now-n.LastSeen > NodeOnlineWindowMS {
			continue
		}
		if !poolMatch(pool, n) {
			continue
		}
		if runningByNode[id] < s.effectiveSlotsLocked(n) {
			return true
		}
	}
	return false
}

// Pull hands the next matching pending task to a node, or returns nil.
func (s *Store) Pull(nodeID string) *proto.Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[nodeID]
	if !ok {
		return nil
	}
	now := proto.NowMS()
	if now-n.LastSeen > NodeDeadWindowMS {
		return nil
	}
	runningByNode := map[string]int{}
	for _, t := range s.tasks {
		if t.Status == proto.StatusRunning {
			runningByNode[t.NodeID]++
		}
	}
	running := runningByNode[nodeID]
	var best *proto.Task
	for _, t := range s.tasks {
		if t.Status != proto.StatusPending || !poolMatch(t.Pool, n) {
			continue
		}
		// A task that already failed on this node is offered to another ready
		// node first; this node takes it again only when nobody else can.
		if failedOnNode(t, nodeID) && s.otherReadyNodeLocked(nodeID, t.Pool, runningByNode) {
			continue
		}
		// Spread queued work across all matching idle nodes instead of letting
		// one machine grab everything.
		if s.shouldDeferLocked(n, t, runningByNode, now) {
			continue
		}
		if best == nil || taskLess(t, best) {
			best = t
		}
	}
	if best == nil || running >= s.effectiveSlotsLocked(n) {
		return nil
	}
	best.Status = proto.StatusRunning
	best.NodeID = n.ID
	best.NodeName = n.Name
	best.StartedAt = now
	best.Attempts++
	best.Stdout, best.Stderr = "", ""
	best.StdoutTail, best.StderrTail = "", ""
	best.ExitCode, best.Error = 0, ""
	best.Artifact, best.ArtifactBytes = nil, 0
	_ = os.Remove(s.artifactPath(best.ID))
	// Load changed: wake other parked pullers so the next task goes to the
	// now-least-loaded node instead of waiting for their long-poll to expire.
	s.broadcastLocked()
	cp := *best
	return &cp
}

// CompleteTask records the result reported by an agent.
func (s *Store) CompleteTask(id string, res proto.TaskResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return ErrNotFound
	}
	if t.Status != proto.StatusRunning {
		return nil // already finished / canceled / re-queued: ignore stale report
	}
	if t.NodeID != res.NodeID {
		return errors.New("node mismatch")
	}
	switch res.Status {
	case proto.StatusDone, proto.StatusFailed, proto.StatusTimeout:
	default:
		res.Status = proto.StatusFailed
	}
	now := proto.NowMS()
	// Automatic retry: failed/timeout tasks with retries left go back to the
	// queue instead of becoming terminal. The node that failed is remembered
	// so the scheduler prefers handing the retry to a different node.
	if (res.Status == proto.StatusFailed || res.Status == proto.StatusTimeout) && t.Attempts <= t.Retries {
		nodeName := t.NodeName
		if nodeName == "" {
			nodeName = t.NodeID
		}
		if !failedOnNode(t, t.NodeID) {
			t.FailedNodes = append(t.FailedNodes, t.NodeID)
		}
		t.Status = proto.StatusPending
		t.NodeID, t.NodeName = "", ""
		t.StartedAt, t.FinishedAt = 0, 0
		t.ExitCode = res.ExitCode
		t.Error = res.Error
		t.Stdout, t.Stderr = res.Stdout, res.Stderr
		t.DurationMS = res.DurationMS
		t.Artifact, t.ArtifactBytes = nil, 0
		s.recountLocked(s.jobs[t.JobID])
		s.broadcastLocked()
		if s.logf != nil {
			msg := fmt.Sprintf("任务重试: %s 第 %d/%d 次尝试在节点 %s 失败（%s）→ 重新入队，优先分配给其他节点",
				id, t.Attempts, t.Retries+1, nodeName, res.Status)
			if res.Error != "" {
				msg += " — " + tailStr(res.Error, 160)
			}
			s.logf("%s", msg)
		}
		return nil
	}
	t.Status = res.Status
	t.ExitCode = res.ExitCode
	t.Stdout = res.Stdout
	t.Stderr = res.Stderr
	t.Error = res.Error
	t.DurationMS = res.DurationMS
	t.FinishedAt = now
	if len(res.Artifact) > 0 {
		t.Artifact = res.Artifact
	}
	if res.ArtifactBytes > 0 {
		t.ArtifactBytes = res.ArtifactBytes
	}
	s.recountLocked(s.jobs[t.JobID])
	s.broadcastLocked()
	return nil
}

// GetTask returns a full copy of a task including outputs.
func (s *Store) GetTask(id string) (proto.Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return proto.Task{}, false
	}
	return *t, true
}

// GetJob returns the job plus its tasks (without full outputs, tails only).
func (s *Store) GetJob(id string) (proto.JobView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return proto.JobView{}, false
	}
	view := proto.JobView{Job: *j}
	for _, tid := range j.TaskIDs {
		t := s.tasks[tid]
		if t == nil {
			continue
		}
		view.Tasks = append(view.Tasks, sanitizeTask(t))
	}
	sort.Slice(view.Tasks, func(a, b int) bool { return view.Tasks[a].Index < view.Tasks[b].Index })
	return view, true
}

// CancelJob cancels all still-pending tasks of a job. Running tasks finish normally.
func (s *Store) CancelJob(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return 0, false
	}
	now := proto.NowMS()
	n := 0
	for _, tid := range j.TaskIDs {
		t := s.tasks[tid]
		if t != nil && t.Status == proto.StatusPending {
			t.Status = proto.StatusCanceled
			t.FinishedAt = now
			n++
		}
	}
	if n > 0 {
		s.recountLocked(j)
		s.broadcastLocked()
	}
	return n, true
}

func (s *Store) recountLocked(j *proto.Job) {
	if j == nil {
		return
	}
	var pending, running, done, failed int
	for _, tid := range j.TaskIDs {
		t := s.tasks[tid]
		if t == nil {
			continue
		}
		switch t.Status {
		case proto.StatusPending:
			pending++
		case proto.StatusRunning:
			running++
		case proto.StatusDone:
			done++
		case proto.StatusCanceled:
			// ignored for failure counting
		default:
			failed++
		}
	}
	j.Pending, j.Running, j.Done, j.Failed = pending, running, done, failed
	if pending+running > 0 {
		j.Status = "running"
		j.FinishedAt = 0
		return
	}
	if j.FinishedAt == 0 {
		j.FinishedAt = proto.NowMS()
	}
	switch {
	case failed > 0:
		j.Status = "failed"
	case done == 0 && failed == 0:
		j.Status = "canceled"
	default:
		j.Status = "done"
	}
}

func sanitizeTask(t *proto.Task) proto.Task {
	cp := *t
	if len(cp.Stdout) > 0 {
		cp.StdoutTail = tailStr(cp.Stdout, tailBytes)
	}
	if len(cp.Stderr) > 0 {
		cp.StderrTail = tailStr(cp.Stderr, tailBytes)
	}
	cp.Stdout, cp.Stderr = "", ""
	return cp
}

// --- reaper ----------------------------------------------------------------

// Reap re-queues tasks from dead nodes and fails tasks way past their timeout.
func (s *Store) Reap() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := proto.NowMS()
	changed := false
	for id, t := range s.tasks {
		if t.Status != proto.StatusRunning {
			continue
		}
		timeoutMS := int64(t.TimeoutSec) * 1000
		if now-t.StartedAt > timeoutMS+120_000 {
			t.Status = proto.StatusFailed
			t.Error = "no result reported by agent after timeout+120s"
			t.FinishedAt = now
			s.recountLocked(s.jobs[t.JobID])
			changed = true
			continue
		}
		n := s.nodes[t.NodeID]
		if n != nil && now-n.LastSeen <= NodeDeadWindowMS {
			continue
		}
		// Node is gone. Re-queue while attempts remain (at least one retry,
		// plus any user-requested --retry budget), then give up.
		maxAttempts := 1 + t.Retries
		if maxAttempts < maxTaskAttempts {
			maxAttempts = maxTaskAttempts
		}
		if t.Attempts < maxAttempts {
			if t.NodeID != "" && !failedOnNode(t, t.NodeID) {
				t.FailedNodes = append(t.FailedNodes, t.NodeID)
			}
			t.Status = proto.StatusPending
			t.NodeID, t.NodeName = "", ""
			t.StartedAt = 0
			t.DurationMS = 0
			s.recountLocked(s.jobs[t.JobID])
			changed = true
		} else {
			t.Status = proto.StatusLost
			t.Error = "node lost during execution"
			t.FinishedAt = now
			s.recountLocked(s.jobs[t.JobID])
			changed = true
		}
		_ = id
	}
	if changed {
		s.broadcastLocked()
	}
}

func (s *Store) pruneLocked() {
	for len(s.jobOrder) > maxJobsKept {
		id := s.jobOrder[0]
		j := s.jobs[id]
		if j == nil {
			s.jobOrder = s.jobOrder[1:]
			continue
		}
		if j.Status == "running" {
			// Don't drop an active job; try to find an older finished one further down.
			found := -1
			for i := 1; i < len(s.jobOrder); i++ {
				if jj := s.jobs[s.jobOrder[i]]; jj != nil && jj.Status != "running" {
					found = i
					break
				}
			}
			if found < 0 {
				return
			}
			j = s.jobs[s.jobOrder[found]]
			id = s.jobOrder[found]
			s.jobOrder = append(s.jobOrder[:found], s.jobOrder[found+1:]...)
		} else {
			s.jobOrder = s.jobOrder[1:]
		}
		for _, tid := range j.TaskIDs {
			delete(s.tasks, tid)
			_ = os.Remove(s.artifactPath(tid))
		}
		delete(s.jobs, id)
	}
}

// --- state for dashboard / CLI --------------------------------------------

// State returns a snapshot for the dashboard.
func (s *Store) State() proto.StateView {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := proto.NowMS()
	v := proto.StateView{Now: now, Version: proto.Version}

	nodes := make([]proto.Node, 0, len(s.nodes))
	for _, n := range s.nodes {
		cp := *n
		cp.Slots = s.effectiveSlotsLocked(n)
		if len(n.Toolchains) > 0 {
			cp.Toolchains = append([]proto.Toolchain(nil), n.Toolchains...)
		}
		if len(n.Envs) > 0 {
			cp.Envs = append([]proto.EnvInfo(nil), n.Envs...)
		}
		if st, ok := s.upgrades[n.ID]; ok {
			cp.Upgrade = &proto.UpgradeStatus{
				Version: st.Cmd.Version, Attempt: st.Cmd.Attempt,
				State: st.State, Progress: st.Progress, Error: st.Error,
			}
		}
		if pending := s.envPending[n.ID]; len(pending) > 0 {
			cp.EnvPending = make([]string, 0, len(pending))
			for id := range pending {
				cp.EnvPending = append(cp.EnvPending, id)
			}
			sort.Strings(cp.EnvPending)
		} else {
			cp.EnvPending = nil
		}
		nodes = append(nodes, cp)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Name != nodes[j].Name {
			return nodes[i].Name < nodes[j].Name
		}
		return nodes[i].ID < nodes[j].ID
	})
	v.Nodes = nodes
	v.Upgrade = s.upgradeInfoLocked()

	jobs := make([]proto.Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, *j)
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].CreatedAt != jobs[j].CreatedAt {
			return jobs[i].CreatedAt > jobs[j].CreatedAt
		}
		return jobs[i].ID > jobs[j].ID
	})
	if len(jobs) > maxJobsInState {
		jobs = jobs[:maxJobsInState]
	}
	v.Jobs = jobs

	tasks := make([]*proto.Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].CreatedAt != tasks[j].CreatedAt {
			return tasks[i].CreatedAt > tasks[j].CreatedAt
		}
		return tasks[i].Seq > tasks[j].Seq
	})
	v.Tasks = make([]proto.Task, 0, maxTasksInState)
	for _, t := range tasks {
		if len(v.Tasks) >= maxTasksInState {
			break
		}
		v.Tasks = append(v.Tasks, sanitizeTask(t))
	}

	st := proto.Stats{Nodes: len(nodes), Jobs: len(s.jobs)}
	for i := range nodes {
		if now-nodes[i].LastSeen <= NodeOnlineWindowMS {
			st.OnlineNodes++
			st.TotalCores += nodes[i].Cores
			st.TotalSlots += nodes[i].Slots
		}
	}
	for _, t := range s.tasks {
		switch t.Status {
		case proto.StatusRunning:
			st.Running++
		case proto.StatusPending:
			st.Pending++
		case proto.StatusDone:
			st.Done++
		case proto.StatusFailed, proto.StatusTimeout, proto.StatusLost:
			st.Failed++
		}
	}
	for _, j := range s.jobs {
		if j.Status == "running" {
			st.ActiveJobs++
		}
	}
	v.Stats = st
	return v
}

// --- bundles & artifacts ----------------------------------------------------

// SaveBundleFromReader streams a tar.gz bundle to disk while hashing it, then
// stores it under its content-addressed id. Nothing is buffered in memory.
func (s *Store) SaveBundleFromReader(r io.Reader) (proto.BundleResp, error) {
	dir := filepath.Join(s.dataDir, "bundles")
	tmp, err := os.CreateTemp(dir, "bundle-*.tmp")
	if err != nil {
		return proto.BundleResp{}, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r, MaxBundleBytes+1))
	if err != nil {
		cleanup()
		return proto.BundleResp{}, err
	}
	if n == 0 {
		cleanup()
		return proto.BundleResp{}, errors.New("empty bundle")
	}
	if n > MaxBundleBytes {
		cleanup()
		return proto.BundleResp{}, fmt.Errorf("%w: bundle exceeds %d bytes", ErrTooLarge, MaxBundleBytes)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return proto.BundleResp{}, err
	}
	id := hex.EncodeToString(h.Sum(nil)[:6])
	p := filepath.Join(dir, id+".tgz")
	if _, err := os.Stat(p); err == nil {
		_ = os.Remove(tmpName) // already stored (content-addressed)
	} else {
		if err := os.Rename(tmpName, p); err != nil {
			_ = os.Remove(tmpName)
			return proto.BundleResp{}, err
		}
	}
	s.mu.Lock()
	s.bundles[id] = n
	s.mu.Unlock()
	return proto.BundleResp{ID: id, Size: n}, nil
}

// BundlePath validates and resolves a bundle id to a file path.
func (s *Store) BundlePath(id string) (string, error) {
	if !validID(id, 6) {
		return "", errors.New("bad bundle id")
	}
	p := filepath.Join(s.dataDir, "bundles", id+".tgz")
	if _, err := os.Stat(p); err != nil {
		return "", ErrNotFound
	}
	return p, nil
}

func (s *Store) artifactPath(taskID string) string {
	return filepath.Join(s.dataDir, "artifacts", taskID+".zip")
}

// SaveArtifactReader streams a task's zip artifact body to disk, enforcing
// MaxArtifactBytes without buffering it in memory. It returns the byte size.
func (s *Store) SaveArtifactReader(taskID string, r io.Reader) (int64, error) {
	s.mu.Lock()
	_, ok := s.tasks[taskID]
	if !ok {
		s.mu.Unlock()
		return 0, ErrNotFound
	}
	p := s.artifactPath(taskID)
	s.mu.Unlock()

	dir := filepath.Join(s.dataDir, "artifacts")
	tmp, err := os.CreateTemp(dir, "artifact-*.tmp")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	n, err := io.Copy(tmp, io.LimitReader(r, MaxArtifactBytes+1))
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return 0, err
	}
	if n > MaxArtifactBytes {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return 0, fmt.Errorf("%w: artifacts exceed %d bytes", ErrTooLarge, MaxArtifactBytes)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	// On Windows os.Rename fails when the target exists; remove it first.
	if _, err := os.Stat(p); err == nil {
		_ = os.Remove(p)
	}
	if err := os.Rename(tmpName, p); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	s.mu.Lock()
	if t, ok := s.tasks[taskID]; ok {
		t.ArtifactBytes = n
	}
	s.mu.Unlock()
	return n, nil
}

// ArtifactPath returns the on-disk path of a task's artifact zip.
func (s *Store) ArtifactPath(taskID string) (string, error) {
	if !strings.HasPrefix(taskID, "t-") || len(taskID) != 12 {
		return "", errors.New("bad task id")
	}
	p := s.artifactPath(taskID)
	if _, err := os.Stat(p); err != nil {
		return "", ErrNotFound
	}
	return p, nil
}
