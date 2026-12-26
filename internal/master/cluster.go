package master

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"cshare/internal/proto"
)

// isLeader reports whether this master currently owns cluster scheduling.
// A server created directly (tests, before Run) behaves as leader.
func (s *Server) isLeader() bool {
	if s.elect == nil {
		return true
	}
	return s.elect.currentRole() == RoleLeader
}

func (s *Server) electedTarget() (target, token string, ok bool) {
	if s.elect == nil {
		return "", "", false
	}
	return s.elect.target()
}

// clusterView describes this machine's role in the master election. Before
// Run (no election yet) the server behaves as a standalone leader.
func (s *Server) clusterView() *proto.ClusterView {
	if s.elect == nil {
		return &proto.ClusterView{Role: RoleLeader}
	}
	v := s.elect.status()
	return &v
}

// cluster wraps a handler that must execute on the leader: it runs locally
// when this master is the leader, and is reverse-proxied to the leader when
// this master is a follower. During an election it answers 503 so clients and
// agents retry shortly.
func (s *Server) cluster(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.isLeader() {
			h(w, r)
			return
		}
		if target, token, ok := s.electedTarget(); ok {
			s.proxyToLeader(w, r, target, token)
			return
		}
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusServiceUnavailable, "集群正在选举 leader，请稍后重试")
	}
}

// proxyToLeader forwards the request (including long-polls and large bundle
// uploads/downloads) to the current leader, replacing the auth token with the
// leader's token.
func (s *Server) proxyToLeader(w http.ResponseWriter, r *http.Request, target, token string) {
	u, err := url.Parse(strings.TrimRight(target, "/"))
	if err != nil || u.Host == "" {
		writeErr(w, http.StatusBadGateway, "leader 地址无效: "+target)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = u.Host
		if token != "" {
			req.Header.Set("X-CShare-Token", token)
		} else {
			req.Header.Del("X-CShare-Token")
		}
	}
	proxy.Transport = s.proxyTransport
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
		s.logf("转发到 leader %s 失败: %v", target, err)
		writeErr(rw, http.StatusBadGateway, "连接 leader 失败: "+err.Error())
	}
	proxy.ServeHTTP(w, r)
}

func (s *Server) leaderHTTPClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: s.proxyTransport}
}

// fetchLeaderState reads GET /api/state from the leader.
func (s *Server) fetchLeaderState(ctx context.Context, target, token string) (*proto.StateView, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(target, "/")+"/api/state", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-CShare-Token", token)
	}
	resp, err := s.leaderHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("leader HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var st proto.StateView
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// handleStateRole returns the cluster-wide state. A follower proxies the
// leader's state and replaces the `local` section with this machine's own
// resource controls, so every machine's dashboard shows the whole cluster
// while only allowing changes to its own compute units.
func (s *Server) handleStateRole(w http.ResponseWriter, r *http.Request) {
	if s.isLeader() {
		s.handleState(w, r)
		return
	}
	target, token, ok := s.electedTarget()
	if !ok {
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusServiceUnavailable, "集群正在选举 leader，请稍后重试")
		return
	}
	st, err := s.fetchLeaderState(r.Context(), target, token)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "读取 leader 状态失败: "+err.Error())
		return
	}
	st.Local = s.buildLocalView(st.Nodes, r != nil && isLocalRequest(r))
	st.Cluster = s.clusterView()
	writeJSON(w, http.StatusOK, st)
}

// pushLocalLimit sends this machine's enabled slot count to the leader so the
// leader's scheduler caps the embedded worker accordingly.
func (s *Server) pushLocalLimit(ctx context.Context) error {
	if s.local == nil {
		return nil
	}
	target, token, ok := s.electedTarget()
	if !ok {
		return nil
	}
	units, _ := s.local.snapshot()
	enabled := 0
	for _, u := range units {
		if u {
			enabled++
		}
	}
	body, _ := json.Marshal(map[string]int{"limit": enabled})
	ctx2, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx2, "POST", strings.TrimRight(target, "/")+"/api/nodes/"+url.PathEscape(s.local.nodeID)+"/slots", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-CShare-Token", token)
	}
	resp, err := s.leaderHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("leader HTTP %d", resp.StatusCode)
	}
	return nil
}

// handleNodeSlots lets a follower's master tell the leader how many of that
// node's slots are currently enabled in its local dashboard.
func (s *Server) handleNodeSlots(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Limit *int `json:"limit"`
	}
	if err := readJSON(r, 64<<10, &req); err != nil || req.Limit == nil {
		writeErr(w, http.StatusBadRequest, "需要 {\"limit\": N}")
		return
	}
	if *req.Limit < 0 {
		writeErr(w, http.StatusBadRequest, "limit 必须 >= 0")
		return
	}
	if s.store.SetSlotLimit(id, *req.Limit) {
		name := id
		if n, ok := s.store.GetNode(id); ok && n.Name != "" {
			name = n.Name
		}
		s.logf("节点 %s 算力槽位上限已更新为 %d（%s）", name, *req.Limit, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node_id": id, "limit": *req.Limit})
}

// syncLocalLimitLoop keeps the leader's slot cap for this machine in sync while
// this master is a follower (covers leader failover and registration races).
func (s *Server) syncLocalLimitLoop(ctx context.Context) {
	if s.local == nil {
		return
	}
	t := time.NewTicker(1 * time.Second)
	defer t.Stop()
	lastErr := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.isLeader() {
				lastErr = ""
				continue
			}
			if _, _, ok := s.electedTarget(); !ok {
				continue
			}
			if err := s.pushLocalLimit(ctx); err != nil {
				if msg := err.Error(); msg != lastErr {
					lastErr = msg
					s.logf("同步本机算力上限到 leader 失败: %v（会自动重试）", err)
				}
			} else {
				lastErr = ""
			}
		}
	}
}
