// Package proto defines the wire types shared by master, agent and CLI.
package proto

import (
	"strconv"
	"strings"
	"time"
)

// Version is the cshare build version. These are vars (not consts) so release
// builds can stamp them via -ldflags "-X cshare/internal/proto.Version=...".
var (
	Version   = "0.8.6"
	Commit    = ""
	BuildTime = ""
)

// CompareVersions compares two dotted numeric versions ("0.8.4", "v1.2"),
// ignoring any "-prerelease" suffix (a prerelease sorts before its release).
// It returns -1 if a < b, 0 if equal and 1 if a > b. Empty versions sort lowest.
func CompareVersions(a, b string) int {
	parse := func(v string) (nums []int, pre bool) {
		v = strings.TrimSpace(v)
		v = strings.TrimPrefix(v, "v")
		if i := strings.IndexByte(v, '-'); i >= 0 {
			pre = true
			v = v[:i]
		}
		for _, part := range strings.Split(v, ".") {
			n, _ := strconv.Atoi(part)
			nums = append(nums, n)
		}
		return nums, pre
	}
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		if strings.TrimSpace(a) == strings.TrimSpace(b) {
			return 0
		}
		if strings.TrimSpace(a) == "" {
			return -1
		}
		return 1
	}
	an, apre := parse(a)
	bn, bpre := parse(b)
	for i := 0; i < len(an) || i < len(bn); i++ {
		var x, y int
		if i < len(an) {
			x = an[i]
		}
		if i < len(bn) {
			y = bn[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	if apre != bpre {
		if apre {
			return -1
		}
		return 1
	}
	return 0
}

// Upgrade states reported by agents (and derived states kept by the master).
const (
	UpgradePending     = "pending"     // known to the master, waiting for the agent to pick it up
	UpgradeDownloading = "downloading" // agent is downloading the new binary
	UpgradeVerifying   = "verifying"   // agent is verifying the sha256
	UpgradeWaiting     = "waiting"     // downloaded; waiting for running tasks to finish
	UpgradeApplying    = "applying"    // replacing the binary and restarting
	UpgradeDone        = "done"        // node reports the new version
	UpgradeFailed      = "failed"
)

// Task status values.
const (
	StatusPending  = "pending"
	StatusRunning  = "running"
	StatusDone     = "done"
	StatusFailed   = "failed"
	StatusTimeout  = "timeout"
	StatusCanceled = "canceled"
	StatusLost     = "lost"
)

// NowMS returns current unix time in milliseconds.
func NowMS() int64 { return time.Now().UnixMilli() }

// IsTerminal reports whether a task status is final.
func IsTerminal(status string) bool {
	switch status {
	case StatusDone, StatusFailed, StatusTimeout, StatusCanceled, StatusLost:
		return true
	}
	return false
}

// Toolchain reports the state of one development toolchain on a node.
type Toolchain struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Installed   bool   `json:"installed"`
	Version     string `json:"version,omitempty"`
	Path        string `json:"path,omitempty"`
	Managed     bool   `json:"managed,omitempty"`     // installed by cshare under <workdir>/tools
	Installable bool   `json:"installable,omitempty"` // cshare can download & configure it
	Installing  bool   `json:"installing,omitempty"`
	Progress    int    `json:"progress,omitempty"` // 0..100 while installing
	Error       string `json:"error,omitempty"`
}

// EnvInfo reports the state of one portable environment package on a node
// (e.g. node-22.12.0, python-3.12.16, zig-0.14.0-dev.2456).
type EnvInfo struct {
	Key        string `json:"key"` // unique package key, e.g. node-22.12.0
	ID         string `json:"id"`  // node / python / zig
	Version    string `json:"version"`
	Installed  bool   `json:"installed"`
	Installing bool   `json:"installing,omitempty"`
	Progress   int    `json:"progress,omitempty"` // 0..100 while installing
	Error      string `json:"error,omitempty"`
}

// Node describes one agent machine.
type Node struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	OS         string         `json:"os"`   // runtime.GOOS: darwin / windows / linux
	Arch       string         `json:"arch"` // runtime.GOARCH: amd64 / arm64
	Pool       string         `json:"pool"` // default "<os>-<arch>"
	Hostname   string         `json:"hostname"`
	Cores      int            `json:"cores"`
	Slots      int            `json:"slots"`
	Running    int            `json:"running"`
	CPUUsage   float64        `json:"cpu_usage"` // 0..100, whole machine
	Load1      float64        `json:"load1"`     // load average (unix only)
	MemTotal   uint64         `json:"mem_total"`
	MemUsed    uint64         `json:"mem_used"`
	WorkDir    string         `json:"workdir"`
	Version    string         `json:"version"`
	FirstSeen  int64          `json:"first_seen"`
	LastSeen   int64          `json:"last_seen"`
	Toolchains []Toolchain    `json:"toolchains,omitempty"`
	Envs       []EnvInfo      `json:"envs,omitempty"`        // portable environment packages cached on the node
	EnvPending []string       `json:"env_pending,omitempty"` // install requests waiting for the node
	Upgrade    *UpgradeStatus `json:"upgrade,omitempty"`     // current/last self-upgrade progress (master view)
}

// Heartbeat is posted by agents every few seconds.
type Heartbeat struct {
	ID         string         `json:"id"`
	Running    int            `json:"running"`
	Slots      int            `json:"slots"`
	CPUUsage   float64        `json:"cpu_usage"`
	Load1      float64        `json:"load1"`
	MemTotal   uint64         `json:"mem_total"`
	MemUsed    uint64         `json:"mem_used"`
	Toolchains []Toolchain    `json:"toolchains,omitempty"`
	Envs       []EnvInfo      `json:"envs,omitempty"`
	Upgrade    *UpgradeStatus `json:"upgrade,omitempty"` // self-upgrade progress reported by the agent
}

// HeartbeatResp is returned by POST /api/agent/heartbeat.
type HeartbeatResp struct {
	OK       bool        `json:"ok"`
	Installs []string    `json:"installs,omitempty"` // toolchain ids the node should install
	Upgrade  *UpgradeCmd `json:"upgrade,omitempty"`  // self-upgrade request for this node
}

// TaskSpec is the user-facing task definition sent to the master.
type TaskSpec struct {
	Pool       string            `json:"pool,omitempty"` // "", "any", arch (arm64/amd64), os, or os-arch
	Cmd        string            `json:"cmd"`            // shell command line
	Dir        string            `json:"dir,omitempty"`  // working dir relative to bundle root (or scratch)
	Env        map[string]string `json:"env,omitempty"`
	Pkgs       []string          `json:"pkgs,omitempty"`        // portable environments, e.g. "node@22", "python@3.12"
	TimeoutSec int               `json:"timeout_sec,omitempty"` // 0 = default (600s)
	BundleID   string            `json:"bundle_id,omitempty"`
	Artifacts  []string          `json:"artifacts,omitempty"` // globs relative to work dir, collected back to master
	Label      string            `json:"label,omitempty"`
	Retries    int               `json:"retries,omitempty"` // auto retries on failure (failed/timeout); each retry is re-queued and prefers another node
}

// Task is a scheduled task tracked by the master.
type Task struct {
	ID      string `json:"id"`
	JobID   string `json:"job_id"`
	JobName string `json:"job_name,omitempty"`
	Index   int    `json:"index"`
	Seq     int64  `json:"-"` // global creation order, used for scheduling order
	TaskSpec
	Status        string   `json:"status"`
	NodeID        string   `json:"node_id,omitempty"`
	NodeName      string   `json:"node_name,omitempty"`
	SubmittedBy   string   `json:"submitted_by,omitempty"` // who submitted this task (user@host or IP)
	Attempts      int      `json:"attempts,omitempty"`
	CreatedAt     int64    `json:"created_at"`
	StartedAt     int64    `json:"started_at,omitempty"`
	FinishedAt    int64    `json:"finished_at,omitempty"`
	ExitCode      int      `json:"exit_code"`
	Stdout        string   `json:"stdout,omitempty"`
	Stderr        string   `json:"stderr,omitempty"`
	Error         string   `json:"error,omitempty"`
	DurationMS    int64    `json:"duration_ms,omitempty"`
	Artifact      []string `json:"artifact_files,omitempty"`
	ArtifactBytes int64    `json:"artifact_bytes,omitempty"`
	StdoutTail    string   `json:"stdout_tail,omitempty"`
	StderrTail    string   `json:"stderr_tail,omitempty"`

	FailedNodes []string `json:"-"` // nodes this task already failed on; retries prefer a different node
}

// TaskResult is posted by an agent when a task finishes.
type TaskResult struct {
	NodeID        string   `json:"node_id"`
	Status        string   `json:"status"` // done | failed | timeout
	ExitCode      int      `json:"exit_code"`
	Stdout        string   `json:"stdout"`
	Stderr        string   `json:"stderr"`
	Error         string   `json:"error,omitempty"`
	DurationMS    int64    `json:"duration_ms"`
	Artifact      []string `json:"artifact_files,omitempty"`
	ArtifactBytes int64    `json:"artifact_bytes,omitempty"`
}

// Job is a batch of tasks submitted together.
type Job struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	SubmittedBy string `json:"submitted_by,omitempty"` // who submitted this job
	CreatedAt   int64  `json:"created_at"`
	FinishedAt  int64  `json:"finished_at,omitempty"`
	Status      string `json:"status"` // running | done | failed | canceled
	Total       int    `json:"total"`
	Pending     int    `json:"pending"`
	Running     int    `json:"running"`
	Done        int    `json:"done"`
	Failed      int    `json:"failed"`

	TaskIDs []string `json:"-"`
}

// CreateJobReq is the body of POST /api/jobs.
type CreateJobReq struct {
	Name        string     `json:"name"`
	SubmittedBy string     `json:"submitted_by,omitempty"`
	Tasks       []TaskSpec `json:"tasks"`
}

// CreateJobResp is returned by POST /api/jobs.
type CreateJobResp struct {
	JobID   string   `json:"job_id"`
	TaskIDs []string `json:"task_ids"`
}

// JobView is returned by GET /api/jobs/{id}.
type JobView struct {
	Job   Job    `json:"job"`
	Tasks []Task `json:"tasks"`
}

// Stats summarizes the cluster.
type Stats struct {
	Nodes       int `json:"nodes"`
	OnlineNodes int `json:"online_nodes"`
	TotalCores  int `json:"total_cores"`
	TotalSlots  int `json:"total_slots"`
	Running     int `json:"running"`
	Pending     int `json:"pending"`
	Done        int `json:"done"`
	Failed      int `json:"failed"`
	Jobs        int `json:"jobs"`
	ActiveJobs  int `json:"active_jobs"`
}

// LocalView describes the local machine's compute resources as configured
// from the dashboard (which CPU slots participate in the cluster).
type LocalView struct {
	NodeID       string `json:"node_id"`
	NodeName     string `json:"node_name"`
	Pool         string `json:"pool,omitempty"`
	Cores        int    `json:"cores"`
	MaxSlots     int    `json:"max_slots"`
	EnabledSlots int    `json:"enabled_slots"`
	Units        []bool `json:"units"` // len == MaxSlots; true = resource enabled
	Running      int    `json:"running"`
	Online       bool   `json:"online"`
	Editable     bool   `json:"editable"` // true when the request comes from this machine
}

// ClusterView describes this machine's view of the master election.
type ClusterView struct {
	Role       string `json:"role"` // leader / follower / candidate
	NodeID     string `json:"node_id"`
	LeaderID   string `json:"leader_id,omitempty"`
	LeaderURL  string `json:"leader_url,omitempty"`
	LeaderName string `json:"leader_name,omitempty"`
	Peers      int    `json:"peers"`
}

// StateView is the payload of GET /api/state (used by the dashboard).
type StateView struct {
	Now     int64        `json:"now"`
	Version string       `json:"version"`
	Nodes   []Node       `json:"nodes"`
	Jobs    []Job        `json:"jobs"`
	Tasks   []Task       `json:"tasks"`
	Stats   Stats        `json:"stats"`
	Local   *LocalView   `json:"local,omitempty"`
	Cluster *ClusterView `json:"cluster,omitempty"`
	Upgrade *UpgradeInfo `json:"upgrade,omitempty"`
}

// BundleResp is returned by POST /api/bundles.
type BundleResp struct {
	ID   string `json:"id"`
	Size int64  `json:"size"`
}

// HealthResp is returned by GET /api/health.
type HealthResp struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
}

// PullReq is the body of POST /api/agent/pull.
type PullReq struct {
	NodeID string `json:"node_id"`
}

// PullResp wraps a pulled task.
type PullResp struct {
	Task *Task `json:"task"`
}

// --- self-upgrade protocol ---------------------------------------------------

// UpgradeCmd tells an agent to download and install a published build. The URL
// is relative to the master base URL (the leader caches binaries for the LAN).
type UpgradeCmd struct {
	Version string `json:"version"`
	Attempt int    `json:"attempt"` // increases on retries; older attempts are ignored
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size,omitempty"`
	URL     string `json:"url"`
}

// UpgradeStatus reports a node's self-upgrade progress.
type UpgradeStatus struct {
	Version  string `json:"version,omitempty"`
	Attempt  int    `json:"attempt,omitempty"`
	State    string `json:"state"`
	Progress int    `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`
}

// UpgradeFile is one platform binary described by an upgrade manifest.
type UpgradeFile struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Name   string `json:"name,omitempty"` // file name in dist/ (informational)
}

// UpgradeManifest describes a published version and every platform binary
// needed to upgrade the cluster to it.
type UpgradeManifest struct {
	Version   string        `json:"version"`
	Commit    string        `json:"commit,omitempty"`
	BuildTime string        `json:"build_time,omitempty"`
	Files     []UpgradeFile `json:"files"`
}

// UpgradeInfo summarizes the upgrade published on the leader.
type UpgradeInfo struct {
	Version   string   `json:"version,omitempty"`
	Commit    string   `json:"commit,omitempty"`
	BuildTime string   `json:"build_time,omitempty"`
	Binaries  []string `json:"binaries,omitempty"` // "os-arch" binaries cached on the leader
}

// UpgradeStartReq asks the leader to upgrade matching nodes. Empty Nodes and
// Pool mean every online node.
type UpgradeStartReq struct {
	Version string   `json:"version,omitempty"`
	Nodes   []string `json:"nodes,omitempty"` // node ids or names
	Pool    string   `json:"pool,omitempty"`
	Force   bool     `json:"force,omitempty"`
}

// UpgradeTarget is one node selected for upgrade.
type UpgradeTarget struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// UpgradeSkip explains why a node was not selected.
type UpgradeSkip struct {
	NodeID string `json:"node_id,omitempty"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// UpgradeStartResp is returned by POST /api/upgrade/start.
type UpgradeStartResp struct {
	Version string          `json:"version"`
	Targets []UpgradeTarget `json:"targets"`
	Skipped []UpgradeSkip   `json:"skipped,omitempty"`
}
