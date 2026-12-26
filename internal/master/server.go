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
	"strings"
	"time"

	"cshare/internal/agent"
	"cshare/internal/discovery"
	"cshare/internal/proto"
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
	DiscoverPort  int    // UDP port for discovery (0 = discovery.DefaultUDPPort)
}

// Server is the scheduler + HTTP API + dashboard.
type Server struct {
	cfg   Config
	store *Store
	mux   *http.ServeMux
	logf  func(string, ...any)
	srv   *http.Server
	local *localCtrl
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
	s := &Server{cfg: cfg, store: st, mux: http.NewServeMux(), logf: cfg.Logf}
	if cfg.Worker {
		s.local = newLocalCtrl(cfg.DataDir, cfg.WorkDir, cfg.Slots, st, cfg.Logf)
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
	m.HandleFunc("GET /api/state", s.auth(s.handleState))

	m.HandleFunc("POST /api/agent/register", s.auth(s.handleRegister))
	m.HandleFunc("POST /api/agent/heartbeat", s.auth(s.handleHeartbeat))
	m.HandleFunc("POST /api/agent/pull", s.auth(s.handlePull))

	m.HandleFunc("POST /api/task/{id}/result", s.auth(s.handleResult))
	m.HandleFunc("POST /api/task/{id}/artifact", s.auth(s.handleArtifactPut))
	m.HandleFunc("GET /api/task/{id}/artifact", s.auth(s.handleArtifactGet))
	m.HandleFunc("GET /api/task/{id}", s.auth(s.handleTaskGet))

	m.HandleFunc("POST /api/jobs", s.auth(s.handleJobCreate))
	m.HandleFunc("GET /api/jobs/{id}", s.auth(s.handleJobGet))
	m.HandleFunc("POST /api/jobs/{id}/cancel", s.auth(s.handleJobCancel))

	m.HandleFunc("POST /api/bundles", s.auth(s.handleBundlePut))
	m.HandleFunc("GET /api/bundles/{id}", s.auth(s.handleBundleGet))

	m.HandleFunc("POST /api/local/resources", s.auth(s.handleLocalResources))
}

// Run listens and serves until ctx is canceled.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s.srv = &http.Server{Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}

	if s.cfg.Discover {
		go s.serveDiscovery(ctx, port)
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

// serveDiscovery answers LAN UDP discovery probes so agents and the CLI can
// find this master without any manual address/token configuration.
func (s *Server) serveDiscovery(ctx context.Context, httpPort int) {
	dport := s.cfg.DiscoverPort
	if dport <= 0 {
		dport = discovery.DefaultUDPPort
	}
	host, _ := os.Hostname()
	ann := discovery.Announce{
		Magic:   discovery.Magic,
		Name:    host,
		URL:     fmt.Sprintf("http://127.0.0.1:%d", httpPort),
		Version: proto.Version,
	}
	if ips := localIPv4s(); len(ips) > 0 {
		ann.URL = fmt.Sprintf("http://%s:%d", ips[0], httpPort)
	}
	if s.cfg.DiscoverToken {
		ann.Token = s.cfg.Token
	}
	if err := discovery.Serve(ctx, dport, ann, s.logf); err != nil && ctx.Err() == nil {
		s.logf("UDP 自动发现不可用（UDP %d）: %v；HTTP 服务照常运行", dport, err)
	}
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
		s.logf("本机已同时作为工作节点加入集群（master --worker）")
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
		dport := s.cfg.DiscoverPort
		if dport <= 0 {
			dport = discovery.DefaultUDPPort
		}
		note := ""
		switch {
		case s.cfg.Token == "":
			note = "，无需口令"
		case s.cfg.DiscoverToken:
			note = "，应答携带集群口令"
		case !s.cfg.DiscoverToken:
			note = "，应答不含口令（agent 需显式 --token）"
		}
		s.logf("自动发现: 已开启（UDP %d%s）— 局域网内直接运行 cshare agent 即可自动加入", dport, note)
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
	st.Local = s.localView(r)
	writeJSON(w, http.StatusOK, st)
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
	if !s.store.Heartbeat(hb) {
		writeErr(w, http.StatusNotFound, "unknown node; please re-register")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePull(w http.ResponseWriter, r *http.Request) {
	var req proto.PullReq
	if err := readJSON(r, 1<<20, &req); err != nil || req.NodeID == "" {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if t := s.store.Pull(req.NodeID); t != nil {
		writeJSON(w, http.StatusOK, proto.PullResp{Task: t})
		return
	}
	timer := time.NewTimer(pullHold)
	defer timer.Stop()
	for {
		ch := s.store.notifyCh()
		if t := s.store.Pull(req.NodeID); t != nil {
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
		s.logf("任务结束: %s → %s (%dms) %s", id, res.Status, res.DurationMS, res.Error)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleArtifactPut(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxArtifactBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(data) > MaxArtifactBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "artifacts too large")
		return
	}
	if err := s.store.SaveArtifact(id, data); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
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
	jobID, taskIDs, err := s.store.CreateJob(name, req.Tasks)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("新任务 %s 「%s」: %d 个子任务, 池=%s", jobID, name, len(taskIDs), req.Tasks[0].Pool)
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
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxBundleBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(data) > MaxBundleBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "bundle too large")
		return
	}
	resp, err := s.store.SaveBundle(data)
	if err != nil {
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
