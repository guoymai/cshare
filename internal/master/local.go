package master

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"cshare/internal/agent"
	"cshare/internal/proto"
)

// localCtrl holds the dashboard-configurable compute resources of the local
// machine (the embedded worker). Each unit represents one CPU slot that can be
// checked/unchecked from the console; by default every unit participates.
type localCtrl struct {
	nodeID string
	max    int
	path   string
	store  *Store
	logf   func(string, ...any)

	mu    sync.Mutex
	units []bool
}

type localFile struct {
	Units     []bool `json:"units"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

func newLocalCtrl(dataDir, workDir string, slots int, st *Store, logf func(string, ...any)) *localCtrl {
	max := slots
	if max <= 0 {
		max = runtime.NumCPU()
	}
	if max < 1 {
		max = 1
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	c := &localCtrl{
		nodeID: agent.LoadOrCreateNodeID(workDir),
		max:    max,
		path:   filepath.Join(dataDir, "local_resources.json"),
		store:  st,
		logf:   logf,
	}
	var loaded []bool
	if data, err := os.ReadFile(c.path); err == nil {
		var lf localFile
		if json.Unmarshal(data, &lf) == nil {
			loaded = lf.Units
		}
	}
	c.units = normalizeUnits(loaded, max)
	st.SetSlotLimit(c.nodeID, c.enabledLocked())
	return c
}

// normalizeUnits adapts a stored selection to the current machine size:
// missing entries default to true (all resources participate).
func normalizeUnits(loaded []bool, n int) []bool {
	out := make([]bool, n)
	for i := range out {
		if i < len(loaded) {
			out[i] = loaded[i]
		} else {
			out[i] = true
		}
	}
	return out
}

func (c *localCtrl) enabledLocked() int {
	n := 0
	for _, u := range c.units {
		if u {
			n++
		}
	}
	return n
}

func (c *localCtrl) snapshot() (units []bool, max int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]bool(nil), c.units...), c.max
}

// update validates, persists and applies a new resource selection.
func (c *localCtrl) update(units []bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(units) != c.max {
		return fmt.Errorf("需要 %d 个算力勾选项，收到 %d 个", c.max, len(units))
	}
	next := append([]bool(nil), units...)
	if err := c.saveLocked(next); err != nil {
		return fmt.Errorf("保存本机算力配置失败: %w", err)
	}
	c.units = next
	enabled := c.enabledLocked()
	c.store.SetSlotLimit(c.nodeID, enabled)
	c.logf("本机算力已更新（控制台）: 启用 %d/%d 槽位", enabled, c.max)
	return nil
}

func (c *localCtrl) saveLocked(units []bool) error {
	b, err := json.MarshalIndent(localFile{Units: units, UpdatedAt: proto.NowMS()}, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

// localView builds the LocalView for this machine using the given cluster node
// list for its live stats (pool, running, online).
func (s *Server) buildLocalView(nodes []proto.Node, editable bool) *proto.LocalView {
	c := s.local
	if c == nil {
		return nil
	}
	units, max := c.snapshot()
	v := &proto.LocalView{
		NodeID:   c.nodeID,
		MaxSlots: max,
		Units:    units,
		Editable: editable,
	}
	for _, u := range units {
		if u {
			v.EnabledSlots++
		}
	}
	for _, n := range nodes {
		if n.ID != c.nodeID {
			continue
		}
		v.NodeName = n.Name
		v.Pool = n.Pool
		v.Cores = n.Cores
		v.Running = n.Running
		v.Online = proto.NowMS()-n.LastSeen <= NodeOnlineWindowMS
		break
	}
	return v
}

// localView builds the LocalView exposed in /api/state for this request.
func (s *Server) localView(r *http.Request) *proto.LocalView {
	if s.local == nil {
		return nil
	}
	st := s.store.State()
	return s.buildLocalView(st.Nodes, r != nil && isLocalRequest(r))
}

func (s *Server) handleLocalResources(w http.ResponseWriter, r *http.Request) {
	if s.local == nil {
		writeErr(w, http.StatusNotFound, "本机未作为工作节点运行（master --worker=false）")
		return
	}
	if !isLocalRequest(r) {
		writeErr(w, http.StatusForbidden, "仅本机控制台可修改算力资源")
		return
	}
	var req struct {
		Units []bool `json:"units"`
	}
	if err := readJSON(r, 64<<10, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.local.update(req.Units); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.isLeader() {
		writeJSON(w, http.StatusOK, s.localView(r))
		return
	}
	// Follower: push the new cap to the leader immediately, then respond with
	// the merged cluster node stats if the leader is reachable.
	_ = s.pushLocalLimit(r.Context())
	var nodes []proto.Node
	if target, token, ok := s.electedTarget(); ok {
		if st, err := s.fetchLeaderState(r.Context(), target, token); err == nil {
			nodes = st.Nodes
		}
	}
	writeJSON(w, http.StatusOK, s.buildLocalView(nodes, r != nil && isLocalRequest(r)))
}

// isLocalRequest reports whether the HTTP request originates from this machine
// (loopback or one of the local interface addresses).
func isLocalRequest(r *http.Request) bool {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var aip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				aip = v.IP
			case *net.IPAddr:
				aip = v.IP
			}
			if aip != nil && aip.Equal(ip) {
				return true
			}
		}
	}
	return false
}
