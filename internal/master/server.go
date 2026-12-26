package master

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cshare/internal/agent"
	"cshare/internal/discovery"
	"cshare/internal/proto"
	"cshare/internal/toolchain"
)

//go:embed web/dashboard.html
var dashboardHTML []byte

const pullHold = 25 * time.Second

// Config configures the master server.
type Config struct {
	Listen        string
	Token         string
	DataDir       string
	Logf          func(format string, args ...any)
	Worker        bool   // also run a local agent inside the master process
	AgentName     string // name for the embedded local agent
	Slots         int    // max slots for the embedded local agent (0 = NumCPU, all cores)
	WorkDir       string // work dir for the embedded local agent
	Discover      bool   // answer LAN UDP discovery probes (zero-config agent join)
	DiscoverToken bool   // include the cluster token in discovery replies
	DiscoverPort  int    // UDP port for discovery (0 = discovery.Port())

	// peerDiscover overrides LAN peer probing (tests only).
	peerDiscover func(ctx context.Context, timeout time.Duration) []discovery.Announce
}

// Server is the scheduler + HTTP API + dashboard.
type Server struct {
	cfg            Config
	store          *Store
	mux            *http.ServeMux
	logf           func(string, ...any)
	srv            *http.Server
	local          *localCtrl
	logs           *logBuffer
	elect          *election
	proxyTransport *http.Transport
}

// DefaultDataDir returns ~/.cshare/master.
func DefaultDataDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cshare", "master")
	}
	return "./cshare-data"
}

// New creates a master server (does not listen yet).
func New(cfg Config) (*Server, error) {
	if cfg.Listen == "" {
		cfg.Listen = ":7979"
	}
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir()
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	st, err := NewStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	baseLogf := cfg.Logf
	s := &Server{cfg: cfg, store: st, mux: http.NewServeMux(),
		logs:           newLogBuffer(2000),
		proxyTransport: &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 60 * time.Second}}
	// Tee every master / embedded-agent log line into the in-memory ring so the
	// dashboard log panel can show and clear it.
	s.logf = func(format string, args ...any) {
		s.logs.add(fmt.Sprintf(format, args...))
		baseLogf(format, args...)
	}
	st.logf = s.logf
	if cfg.Worker {
		s.local = newLocalCtrl(cfg.DataDir, cfg.WorkDir, cfg.Slots, st, s.logf)
		st.selfNodeID = s.local.nodeID
	}
	s.routes()
	return s, nil
}

// Handler exposes the HTTP handler (useful for tests).
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /{$}", s.handleIndex)
	m.HandleFunc("GET /api/health", s.handleHealth)
	m.HandleFunc("GET /api/state", s.auth(s.handleStateRole))
	m.HandleFunc("GET /api/logs", s.auth(s.cluster(s.handleLogs)))
	m.HandleFunc("DELETE /api/logs", s.auth(s.cluster(s.handleLogsClear)))
	m.HandleFunc("POST /api/local/resources", s.auth(s.handleLocalResources))
	m.HandleFunc("POST /api/nodes/{id}/slots", s.auth(s.cluster(s.handleNodeSlots)))
	m.HandleFunc("POST /api/nodes/{id}/env/install", s.auth(s.cluster(s.handleEnvInstall)))

	m.HandleFunc("PUT /api/upgrades/manifest", s.auth(s.cluster(s.handleUpgradeManifestPut)))
	m.HandleFunc("GET /api/upgrades/latest", s.auth(s.cluster(s.handleUpgradeLatest)))
	m.HandleFunc("PUT /api/upgrades/{version}/{os}/{arch}/bin", s.auth(s.cluster(s.handleUpgradeBinPut)))
	m.HandleFunc("GET /api/upgrades/{version}/{os}/{arch}/bin", s.auth(s.cluster(s.handleUpgradeBinGet)))
	m.HandleFunc("POST /api/upgrade/start", s.auth(s.cluster(s.handleUpgradeStart)))

	// Everything below runs on the elected leader; followers reverse-proxy.
	m.HandleFunc("POST /api/agent/register", s.auth(s.cluster(s.handleRegister)))
	m.HandleFunc("POST /api/agent/heartbeat", s.auth(s.cluster(s.handleHeartbeat)))
	m.HandleFunc("POST /api/agent/pull", s.auth(s.cluster(s.handlePull)))

	m.HandleFunc("POST /api/task/{id}/result", s.auth(s.cluster(s.handleResult)))
	m.HandleFunc("POST /api/task/{id}/artifact", s.auth(s.cluster(s.handleArtifactPut)))
	m.HandleFunc("GET /api/task/{id}/artifact", s.auth(s.cluster(s.handleArtifactGet)))
	m.HandleFunc("GET /api/task/{id}", s.auth(s.cluster(s.handleTaskGet)))

	m.HandleFunc("POST /api/jobs", s.auth(s.cluster(s.handleJobCreate)))
	m.HandleFunc("GET /api/jobs/{id}", s.auth(s.cluster(s.handleJobGet)))
	m.HandleFunc("POST /api/jobs/{id}/cancel", s.auth(s.cluster(s.handleJobCancel)))

	m.HandleFunc("POST /api/bundles", s.auth(s.cluster(s.handleBundlePut)))
	m.HandleFunc("GET /api/bundles/{id}", s.auth(s.cluster(s.handleBundleGet)))
}

// listenWithRetry binds the listen address, retrying briefly when the previous
// process (self-upgrade restart) has not released the port yet.
func listenWithRetry(ctx context.Context, addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, nil
	}
	for i := 0; i < 40 && isAddrInUse(err); i++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			return ln, nil
		}
	}
	return nil, err
}

func isAddrInUse(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "address already in use") || strings.Contains(msg, "only one usage of each socket address")
}

// Run listens and serves until ctx is canceled.
func (s *Server) Run(ctx context.Context) error {
	ln, err := listenWithRetry(ctx, s.cfg.Listen)
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s.srv = &http.Server{Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	s.elect = newElection(selfURLFor(s.cfg.Listen, port), s.cfg.Token, s.cfg.DiscoverToken, s.logf)

	if s.cfg.Discover {
		go s.serveDiscovery(ctx)
		go s.runElectionLoop(ctx)
	} else {
		s.elect.forceLeader()
		s.logf("独立模式（--discover=false）：本机直接作为集群 leader，不做局域网选举")
	}

	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.store.Reap()
			}
		}
	}()

	if s.cfg.Worker {
		slots := s.cfg.Slots
		nodeID := ""
		if s.local != nil {
			slots = s.local.max
			nodeID = s.local.nodeID
		}
		wc := agent.Config{
			Master:  fmt.Sprintf("http://127.0.0.1:%d", port),
			Token:   s.cfg.Token,
			Name:    s.cfg.AgentName,
			Slots:   slots,
			NodeID:  nodeID,
			WorkDir: s.cfg.WorkDir,
			Logf:    s.logf,
		}
		go func() {
			if err := agent.Run(ctx, wc); err != nil && ctx.Err() == nil {
				s.logf("本机 worker 已退出: %v", err)
			}
		}()
	}

	go s.syncLocalLimitLoop(ctx)

	s.printBanner(port)

	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// serveDiscovery answers LAN UDP discovery probes so agents, the CLI and peer
// masters can find each other without manual configuration. The reply is built
// on every probe from the current election role.
func (s *Server) serveDiscovery(ctx context.Context) {
	dport := s.discoveryPort()
	if err := discovery.ServeFunc(ctx, dport, s.elect.announce, s.logf); err != nil && ctx.Err() == nil {
		s.logf("UDP 自动发现不可用（UDP %d）: %v；HTTP 服务照常运行", dport, err)
	}
}

func (s *Server) discoveryPort() int {
	if s.cfg.DiscoverPort > 0 {
		return s.cfg.DiscoverPort
	}
	return discovery.Port()
}

// selfURLFor builds this master's reachable URL from the listen address.
func selfURLFor(listen string, port int) string {
	host, _, err := net.SplitHostPort(listen)
	if err == nil {
		h := strings.Trim(host, "[]")
		if h != "" {
			if ip := net.ParseIP(h); ip != nil {
				if ip.IsLoopback() {
					return fmt.Sprintf("http://127.0.0.1:%d", port)
				}
				if !ip.IsUnspecified() {
					return fmt.Sprintf("http://%s:%d", h, port)
				}
			}
		}
	}
	if ips := localIPv4s(); len(ips) > 0 {
		return fmt.Sprintf("http://%s:%d", ips[0], port)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func (s *Server) printBanner(port int) {
	s.logf("cshare master %s 已启动，数据目录 %s", proto.Version, s.cfg.DataDir)
	for _, ip := range localIPv4s() {
		u := fmt.Sprintf("http://%s:%d", ip, port)
		if s.cfg.Token != "" {
			u += "/?token=" + s.cfg.Token
		}
		s.logf("看板: %s", u)
	}
	s.logf("本机看板: http://127.0.0.1:%d   监听: %s", port, s.cfg.Listen)
	if s.cfg.Token == "" {
		s.logf("开放模式: 未设置 --token，局域网内任何设备都能发现并自动加入（加 --token <口令> 可开启校验）")
	}
	if s.cfg.Worker {
		s.logf("本机已同时作为工作节点加入算力池（master --worker）")
		if s.local != nil {
			units, max := s.local.snapshot()
			enabled := 0
			for _, u := range units {
				if u {
					enabled++
				}
			}
			s.logf("本机算力: 已启用 %d/%d 个槽位（默认全部参与，可在控制台勾选调整）", enabled, max)
		}
	}
	if s.cfg.Discover {
		dport := s.discoveryPort()
		note := ""
		switch {
		case s.cfg.Token == "":
			note = "，无需口令"
		case s.cfg.DiscoverToken:
			note = "，应答携带集群口令"
		case !s.cfg.DiscoverToken:
			note = "，应答不含口令（agent 需显式 --token）"
		}
		s.logf("自动发现/选举: 已开启（UDP %d%s）— 每台机器都运行 master 即可；自动选出一个 leader 统一调度，其余 master 自动把本机算力接入 leader", dport, note)
	} else {
		s.logf("自动发现: 已关闭（--discover=false）")
	}
}

func localIPv4s() []string {
	var out []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, ip4.String())
		}
	}
	return out
}

// --- middleware & helpers ----------------------------------------------------

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	if s.cfg.Token == "" {
		return h
	}
	want := []byte(s.cfg.Token)
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-CShare-Token")
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			writeErr(w, http.StatusUnauthorized, "bad token")
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(r *http.Request, limit int64, v any) error {
	lr := io.LimitReader(r.Body, limit+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return errors.New("request body too large")
	}
	return json.Unmarshal(data, v)
}

// --- handlers -----------------------------------------------------------------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(dashboardHTML)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, proto.HealthResp{OK: true, Version: proto.Version})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	st := s.store.State()
	st.Local = s.buildLocalView(st.Nodes, r != nil && isLocalRequest(r))
	st.Cluster = s.clusterView()
	writeJSON(w, http.StatusOK, st)
}

// submitterFromRequest derives a fallback submitter (the requester's IP) for
// clients that do not send a user@host label.
func submitterFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host == "" {
		host = r.RemoteAddr
	}
	if host == "" {
		return "unknown"
	}
	return host
}

// logDispatch records which node a task was handed out to.
func (s *Server) logDispatch(t *proto.Task) {
	label := strings.TrimSpace(t.Label)
	if label == "" {
		label = t.Cmd
	}
	label = strings.Join(strings.Fields(label), " ")
	if r := []rune(label); len(r) > 70 {
		label = string(r[:70]) + "…"
	}
	s.logf("任务发出: %s → 节点 %s  %s", t.ID, t.NodeName, label)
}

type logsResp struct {
	Entries  []LogEntry `json:"entries"`
	Seq      int64      `json:"seq"`
	Gen      int64      `json:"gen"`
	Capacity int        `json:"capacity"`
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	entries, seq, gen := s.logs.snapshot(after)
	writeJSON(w, http.StatusOK, logsResp{Entries: entries, Seq: seq, Gen: gen, Capacity: s.logs.capacity()})
}

func (s *Server) handleLogsClear(w http.ResponseWriter, r *http.Request) {
	s.logs.clear()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var n proto.Node
	if err := readJSON(r, 1<<20, &n); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	n = s.store.RegisterNode(n)
	s.logf("节点注册: %s (%s %s, %s, %d 核, %d 槽)", n.Name, n.OS, n.Arch, n.Pool, n.Cores, n.Slots)
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var hb proto.Heartbeat
	if err := readJSON(r, 1<<20, &hb); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	installs, upgrade, ok := s.store.Heartbeat(hb)
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown node; please re-register")
		return
	}
	writeJSON(w, http.StatusOK, proto.HeartbeatResp{OK: true, Installs: installs, Upgrade: upgrade})
}

// handleEnvInstall queues a toolchain installation for a node. The agent
// receives the request in its next heartbeat, downloads and configures the
// tool under its workdir/tools directory, and reports progress back.
func (s *Server) handleEnvInstall(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	var req struct {
		Toolchain string `json:"toolchain"`
	}
	if err := readJSON(r, 4<<10, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Toolchain = strings.TrimSpace(req.Toolchain)
	n, ok := s.store.GetNode(nodeID)
	if !ok {
		writeErr(w, http.StatusNotFound, "节点不存在")
		return
	}
	if !toolchain.AutoInstallSupported(req.Toolchain, n.OS, n.Arch) {
		writeErr(w, http.StatusBadRequest, "该节点暂不支持自动安装此工具链")
		return
	}
	if err := s.store.QueueEnvInstall(nodeID, req.Toolchain); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, http.StatusNotFound, "节点不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("节点 %s（%s）环境配置已排队: %s", n.Name, n.Pool, req.Toolchain)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node_id": nodeID, "toolchain": req.Toolchain})
}

func (s *Server) handlePull(w http.ResponseWriter, r *http.Request) {
	var req proto.PullReq
	if err := readJSON(r, 1<<20, &req); err != nil || req.NodeID == "" {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if t := s.store.Pull(req.NodeID); t != nil {
		s.logDispatch(t)
		writeJSON(w, http.StatusOK, proto.PullResp{Task: t})
		return
	}
	timer := time.NewTimer(pullHold)
	defer timer.Stop()
	for {
		ch := s.store.notifyCh()
		if t := s.store.Pull(req.NodeID); t != nil {
			s.logDispatch(t)
			writeJSON(w, http.StatusOK, proto.PullResp{Task: t})
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) handleResult(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var res proto.TaskResult
	if err := readJSON(r, MaxResultBytes, &res); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.CompleteTask(id, res); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if res.Status != proto.StatusDone {
		if t, ok := s.store.GetTask(id); ok && t.Status == proto.StatusPending {
			// Re-queued for an automatic retry: not finished yet; the store
			// already logged the retry decision.
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		node := res.NodeID
		if t, ok := s.store.GetTask(id); ok && t.NodeName != "" {
			node = t.NodeName
		}
		s.logf("任务结束: %s → %s (%dms) 节点 %s  %s", id, res.Status, res.DurationMS, node, res.Error)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleArtifactPut(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.SaveArtifactReader(id, r.Body); err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeErr(w, http.StatusNotFound, "task not found")
		case errors.Is(err, ErrTooLarge):
			writeErr(w, http.StatusRequestEntityTooLarge, "artifacts too large")
		default:
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleArtifactGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := s.store.ArtifactPath(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "artifact not found")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-artifacts.zip"`, id))
	http.ServeFile(w, r, p)
}

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	t, ok := s.store.GetTask(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleJobCreate(w http.ResponseWriter, r *http.Request) {
	var req proto.CreateJobReq
	if err := readJSON(r, 4<<20, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for i := range req.Tasks {
		if strings.TrimSpace(req.Tasks[i].Cmd) == "" {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("task %d: empty cmd", i))
			return
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.Tasks[0].Cmd)
		if len(name) > 60 {
			name = name[:60] + "…"
		}
	}
	submittedBy := strings.TrimSpace(req.SubmittedBy)
	if len(submittedBy) > 80 {
		submittedBy = submittedBy[:80] + "…"
	}
	if submittedBy == "" {
		submittedBy = submitterFromRequest(r)
	}
	jobID, taskIDs, err := s.store.CreateJob(name, submittedBy, req.Tasks)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("新任务 %s 「%s」: %d 个子任务, 池=%s, 发起=%s", jobID, name, len(taskIDs), req.Tasks[0].Pool, submittedBy)
	writeJSON(w, http.StatusCreated, proto.CreateJobResp{JobID: jobID, TaskIDs: taskIDs})
}

func (s *Server) handleJobGet(w http.ResponseWriter, r *http.Request) {
	view, ok := s.store.GetJob(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	n, ok := s.store.CancelJob(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"canceled": n})
}

func (s *Server) handleBundlePut(w http.ResponseWriter, r *http.Request) {
	resp, err := s.store.SaveBundleFromReader(r.Body)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "bundle too large")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("收到代码包 bundle %s (%.1f KB)", resp.ID, float64(resp.Size)/1024)
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleBundleGet(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.BundlePath(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "bundle not found")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFile(w, r, p)
}
