// Package agent implements the worker that runs on every machine.
package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"

	"cshare/internal/discovery"
	"cshare/internal/hostname"
	"cshare/internal/proto"
)

// Config configures an agent.
type Config struct {
	Master  string // e.g. http://192.168.1.10:7979
	Token   string
	Name    string // display name; defaults to hostname
	Slots   int    // concurrent slots; 0 = NumCPU-1
	NodeID  string // optional fixed node id (embedded worker); empty = load/create in WorkDir
	WorkDir string // where bundles/scratch live; default ~/.cshare/agent
	Logf    func(format string, args ...any)
}

type agent struct {
	cfg       Config
	slots     int
	cores     int
	host      string
	nodeID    string
	cli       *client
	bundleDir string
	bundles   *bundleManager
	tc        *tcManager
	envs      *envManager
	running   atomic.Int64
	cpuPct    atomic.Uint64

	// self-upgrade state (see upgrade.go)
	upgrading atomic.Bool
	upMu      sync.Mutex
	upAttempt int
	upStatus  *proto.UpgradeStatus
	upOnce    sync.Once
}

// Run blocks until ctx is canceled.
func Run(ctx context.Context, cfg Config) error {
	cfg.Master = strings.TrimRight(strings.TrimSpace(cfg.Master), "/")
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if err := resolveMaster(ctx, &cfg); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if cfg.Master == "" {
		return errors.New("agent: 未发现可用的 master")
	}
	if !strings.HasPrefix(cfg.Master, "http://") && !strings.HasPrefix(cfg.Master, "https://") {
		cfg.Master = "http://" + cfg.Master
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = defaultWorkDir()
	}
	bundleDir := filepath.Join(cfg.WorkDir, "bundles")
	for _, d := range []string{cfg.WorkDir, bundleDir, filepath.Join(cfg.WorkDir, "runs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	host := hostname.Friendly()
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = host
	}
	if name == "" {
		name = "node"
	}
	cfg.Name = name

	cores := runtime.NumCPU()
	if cores < 1 {
		cores = 1
	}
	slots := cfg.Slots
	if slots <= 0 {
		slots = cores - 1
	}
	if slots < 1 {
		slots = 1
	}

	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = loadOrCreateNodeID(cfg.WorkDir)
	}
	a := &agent{
		cfg:       cfg,
		slots:     slots,
		cores:     cores,
		host:      host,
		nodeID:    nodeID,
		cli:       newClient(cfg.Master, cfg.Token),
		bundleDir: bundleDir,
		bundles:   newBundleManager(bundleDir, newClient(cfg.Master, cfg.Token)),
		tc:        newTCManager(cfg.WorkDir, cfg.Logf),
		envs:      newEnvManager(cfg.WorkDir, cfg.Logf),
	}
	a.tc.refresh()

	if err := a.registerLoop(ctx); err != nil {
		return nil // ctx canceled while waiting for master
	}
	a.logf("工作节点 %s 就绪（%s/%s，%d 核，%d 并发槽）", a.cfg.Name, runtime.GOOS, runtime.GOARCH, cores, slots)
	go a.metricsLoop(ctx)
	go a.tc.worker(ctx)
	go a.tc.refreshLoop(ctx)
	for i := 0; i < slots; i++ {
		go a.worker(ctx)
	}
	<-ctx.Done()
	return nil
}

// resolveMaster fills cfg.Master / cfg.Token automatically:
//   - Master empty: loop LAN discovery until a master answers, then adopt its
//     URL and token (an explicitly provided token wins).
//   - Master set, Token empty: brief discovery to adopt the announced token
//     when the announced master matches.
func resolveMaster(ctx context.Context, cfg *Config) error {
	if cfg.Master != "" {
		if cfg.Token == "" {
			if ann, err := discovery.Discover(ctx, 500*time.Millisecond); err == nil && ann != nil && sameMasterURL(ann.URL, cfg.Master) {
				cfg.Token = ann.Token
				if cfg.Token != "" {
					cfg.Logf("已从局域网发现应答获取集群口令（%s）", cfg.Master)
				}
			}
		}
		return nil
	}
	cfg.Logf("未指定 --master，正在局域网内自动发现 cshare master（UDP %d）…", discovery.Port())
	for {
		ann, err := discovery.Discover(ctx, 1500*time.Millisecond)
		if err == nil && ann != nil {
			cfg.Master = strings.TrimRight(ann.URL, "/")
			if cfg.Token == "" {
				cfg.Token = ann.Token
			}
			name := ann.Name
			if name == "" {
				name = cfg.Master
			}
			cfg.Logf("自动发现 master: %s（%s，v%s）", cfg.Master, name, ann.Version)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cfg.Logf("暂未发现 master（%v），2 秒后重试…", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func sameMasterURL(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimRight(strings.TrimSpace(s), "/")
		if s != "" && !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
			s = "http://" + s
		}
		return s
	}
	na, nb := norm(a), norm(b)
	if na == nb {
		return true
	}
	ua, ea := url.Parse(na)
	ub, eb := url.Parse(nb)
	if ea != nil || eb != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) &&
		strings.TrimRight(ua.Path, "/") == strings.TrimRight(ub.Path, "/")
}

func (a *agent) logf(format string, args ...any) { a.cfg.Logf(format, args...) }

func (a *agent) registerLoop(ctx context.Context) error {
	for {
		total, used := collectMem()
		node := proto.Node{
			ID:         a.nodeID,
			Name:       a.cfg.Name,
			OS:         runtime.GOOS,
			Arch:       runtime.GOARCH,
			Pool:       runtime.GOOS + "-" + runtime.GOARCH,
			Hostname:   a.host,
			Cores:      a.cores,
			Slots:      a.slots,
			MemTotal:   total,
			MemUsed:    used,
			WorkDir:    a.cfg.WorkDir,
			Version:    proto.Version,
			Toolchains: a.tc.snapshot(),
			Envs:       a.envs.list(),
		}
		var out proto.Node
		_, err := a.cli.doJSON(ctx, "POST", "/api/agent/register", node, &out, 10*time.Second)
		if err == nil {
			a.logf("已接入 master %s：%s（%s，%d 核，%d 槽）v%s", a.cfg.Master, a.cfg.Name, runtime.GOOS+"-"+runtime.GOARCH, a.cores, a.slots, proto.Version)
			// A successful registration is the proof that a freshly upgraded
			// binary works: remove the old binary backup and temp files.
			a.upOnce.Do(func() { go a.cleanupAfterUpgrade() })
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logf("连接 master 失败: %v（2 秒后重试）", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (a *agent) metricsLoop(ctx context.Context) {
	// CPU percent sampler (gopsutil needs consecutive calls to compute a delta).
	go func() {
		t := time.NewTicker(1 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if p, err := cpu.Percent(0, false); err == nil && len(p) > 0 {
					a.cpuPct.Store(math.Float64bits(p[0]))
				}
			}
		}
	}()

	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			total, used := collectMem()
			hb := proto.Heartbeat{
				ID:         a.nodeID,
				Running:    int(a.running.Load()),
				Slots:      a.slots,
				CPUUsage:   math.Float64frombits(a.cpuPct.Load()),
				Load1:      collectLoad(),
				MemTotal:   total,
				MemUsed:    used,
				Toolchains: a.tc.snapshot(),
				Envs:       a.envs.list(),
				Upgrade:    a.currentUpgradeStatus(),
			}
			var hresp proto.HeartbeatResp
			_, err := a.cli.doJSON(ctx, "POST", "/api/agent/heartbeat", hb, &hresp, 8*time.Second)
			if err == nil {
				for _, id := range hresp.Installs {
					a.tc.enqueue(id)
				}
				if hresp.Upgrade != nil {
					a.maybeStartUpgrade(ctx, *hresp.Upgrade)
				}
			}
			if err != nil {
				var se *statusError
				if errors.As(err, &se) && se.Code == 404 {
					// master restarted and forgot us: register again
					_ = a.registerLoop(ctx)
				}
				// network errors: just retry next tick
			}
		}
	}
}

func (a *agent) pullOnce(ctx context.Context) (*proto.Task, error) {
	var out proto.PullResp
	_, err := a.cli.doJSON(ctx, "POST", "/api/agent/pull", proto.PullReq{NodeID: a.nodeID}, &out, 40*time.Second)
	if err != nil {
		return nil, err
	}
	return out.Task, nil
}

func (a *agent) worker(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		// While an upgrade is downloading or waiting for an idle moment, stop
		// pulling new tasks so the node can drain and restart quickly.
		if a.upgrading.Load() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		task, err := a.pullOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var se *statusError
			if errors.As(err, &se) && se.Code == 404 {
				_ = a.registerLoop(ctx)
				continue
			}
			a.logf("拉取任务失败: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(1 * time.Second):
			}
			continue
		}
		if task == nil {
			continue // long-poll timeout, ask again
		}
		a.running.Add(1)
		a.executeTask(ctx, task)
		a.running.Add(-1)
	}
}

func (a *agent) executeTask(ctx context.Context, task *proto.Task) {
	label := task.Label
	if label == "" {
		label = task.Cmd
	}
	a.logf("▶ 开始 %s  [%s]  %s", task.ID, a.cfg.Name, truncateOneLine(label, 90))

	tsec := task.TimeoutSec
	if tsec <= 0 {
		tsec = 600
	}

	fail := func(msg string) {
		a.reportResult(ctx, task.ID, proto.TaskResult{
			NodeID: a.nodeID, Status: proto.StatusFailed, ExitCode: -1, Error: msg,
		})
		a.logf("✘ 失败 %s  节点 %s: %s", task.ID, a.cfg.Name, msg)
	}

	// Resolve code bundle; every task then works in its own writable copy
	// (runs/<task-id>) so concurrent tasks never see each other's outputs.
	src := ""
	if task.BundleID != "" {
		bctx, bcancel := context.WithTimeout(ctx, 3*time.Minute)
		dir, err := a.bundles.ensure(bctx, task.BundleID)
		bcancel()
		if err != nil {
			fail("bundle " + task.BundleID + ": " + err.Error())
			return
		}
		src = dir
	}
	root := filepath.Join(a.cfg.WorkDir, "runs", task.ID)
	_ = os.RemoveAll(root)
	if err := os.MkdirAll(root, 0o755); err != nil {
		fail("prepare workspace: " + err.Error())
		return
	}
	defer os.RemoveAll(root)
	if src != "" {
		if err := copyTree(src, root); err != nil {
			fail("prepare workspace: " + err.Error())
			return
		}
	}
	cwd := root
	if d := strings.TrimSpace(task.Dir); d != "" && d != "." {
		rel := filepath.Clean(filepath.FromSlash(d))
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			fail("invalid dir: " + task.Dir)
			return
		}
		cwd = filepath.Join(root, rel)
		if !withinDir(root, cwd) {
			fail("dir escapes bundle: " + task.Dir)
			return
		}
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		fail("working directory not found: " + cwd)
		return
	}

	// Portable environments (node / python / zig) are installed on first use
	// and cached under <workdir>/envs; downloading does not count against the
	// task timeout.
	prepend, perr := a.prepareEnvs(ctx, task)
	if perr != nil {
		fail(perr.Error())
		return
	}

	tctx, cancel := context.WithTimeout(ctx, time.Duration(tsec)*time.Second)
	defer cancel()

	shell, shellArgs := shellCommand(task.Cmd)
	cmd := exec.CommandContext(tctx, shell, shellArgs...)
	cmd.Dir = cwd
	cmd.Env = buildEnv(cwd, root, a.tc.binDir, prepend, task, a.cfg.Name, a.slots)
	setProcAttr(cmd)
	cmd.Cancel = func() error { return killTree(cmd) }
	cmd.WaitDelay = 3 * time.Second
	outBuf := &limitedBuffer{limit: 1 << 20}
	errBuf := &limitedBuffer{limit: 1 << 20}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start).Milliseconds()

	res := proto.TaskResult{NodeID: a.nodeID, DurationMS: dur}
	status := proto.StatusDone
	exitCode := 0
	switch {
	case err == nil:
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		status = proto.StatusTimeout
		exitCode = -1
		res.Error = fmt.Sprintf("timeout after %ds", tsec)
	case ctx.Err() != nil:
		// Agent itself is shutting down: don't report, master will re-queue.
		a.logf("■ 中断 %s（agent 正在退出）", task.ID)
		return
	default:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
			res.Error = err.Error()
		}
		status = proto.StatusFailed
	}
	res.Status = status
	res.ExitCode = exitCode
	res.Stdout = outBuf.String()
	res.Stderr = errBuf.String()

	if len(task.Artifacts) > 0 && status != proto.StatusTimeout {
		tmpDir := filepath.Join(a.cfg.WorkDir, "tmp")
		zipPath, files, zipSize, aerr := packArtifacts(cwd, task.Artifacts, tmpDir)
		if zipPath != "" {
			defer os.Remove(zipPath)
		}
		if aerr != nil {
			appendErr(&res, "artifacts: "+aerr.Error())
		} else if len(files) > 0 {
			if uerr := a.uploadArtifact(ctx, task.ID, zipPath, zipSize); uerr != nil {
				appendErr(&res, "artifact upload: "+uerr.Error())
			} else {
				res.Artifact = files
				res.ArtifactBytes = zipSize
			}
		}
	}

	a.reportResult(ctx, task.ID, res)
	if status == proto.StatusDone {
		a.logf("✔ 完成 %s (%s, exit 0)  节点 %s  [%s]", task.ID, fmtDurMS(dur), a.cfg.Name, truncateOneLine(label, 60))
	} else {
		a.logf("✘ %s %s (%s, exit %d)  节点 %s  %s", status, task.ID, fmtDurMS(dur), exitCode, a.cfg.Name, truncateOneLine(firstLine(res.Stderr), 120))
	}
}

func appendErr(res *proto.TaskResult, msg string) {
	if res.Error == "" {
		res.Error = msg
	} else {
		res.Error += "; " + msg
	}
}

// prepareEnvs ensures every portable environment requested by the task is
// installed locally and returns the PATH directories to prepend.
func (a *agent) prepareEnvs(ctx context.Context, task *proto.Task) ([]string, error) {
	var dirs []string
	for _, spec := range task.Pkgs {
		ds, err := a.envs.ensure(ctx, spec)
		if err != nil {
			return nil, fmt.Errorf("便携环境 %s: %w", spec, err)
		}
		dirs = append(dirs, ds...)
	}
	return dirs, nil
}

func (a *agent) reportResult(ctx context.Context, taskID string, res proto.TaskResult) {
	var lastErr error
	for i := 0; i < 4; i++ {
		_, err := a.cli.doJSON(ctx, "POST", "/api/task/"+taskID+"/result", res, nil, 30*time.Second)
		if err == nil {
			return
		}
		lastErr = err
		var se *statusError
		if errors.As(err, &se) && (se.Code == 404 || se.Code == 409) {
			return // stale result, nothing to do
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(1<<i) * time.Second):
		}
	}
	a.logf("结果上报失败 %s: %v", taskID, lastErr)
}

func (a *agent) uploadArtifact(ctx context.Context, taskID, zipPath string, size int64) error {
	f, err := os.Open(zipPath)
	if err != nil {
		return err
	}
	defer f.Close()
	ctx2, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := a.cli.newReq(ctx2, "POST", "/api/task/"+taskID+"/artifact", f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/zip")
	resp, err := a.cli.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := readAllLimited(resp.Body, 4096)
		return &statusError{Code: resp.StatusCode, Msg: strings.TrimSpace(string(b))}
	}
	return nil
}

// --- platform helpers ---------------------------------------------------------

func shellCommand(line string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd.exe", []string{"/C", line}
	}
	return "/bin/sh", []string{"-c", line}
}

func buildEnv(cwd, bundleRoot, toolsBin string, prepend []string, task *proto.Task, nodeName string, slots int) []string {
	env := os.Environ()
	// cshare's toolchain shims go first, then portable env packages keep their
	// requested priority (prepend[0] wins), then the machine's original PATH.
	if toolsBin != "" {
		env = prependPath(env, toolsBin)
	}
	for i := len(prepend) - 1; i >= 0; i-- {
		if prepend[i] != "" {
			env = prependPath(env, prepend[i])
		}
	}
	if extra := toolExtraDirs(); len(extra) > 0 {
		env = appendPath(env, extra...)
	}
	extra := map[string]string{
		"CSHARE_TASK_ID":    task.ID,
		"CSHARE_JOB_ID":     task.JobID,
		"CSHARE_INDEX":      strconv.Itoa(task.Index),
		"CSHARE_NODE":       nodeName,
		"CSHARE_SLOTS":      strconv.Itoa(slots),
		"CSHARE_CWD":        cwd,
		"CSHARE_BUNDLE_DIR": bundleRoot,
		"CSHARE_OS":         runtime.GOOS,
		"CSHARE_ARCH":       runtime.GOARCH,
	}
	for k, v := range task.Env {
		extra[k] = v
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// prependPath puts dir at the front of PATH so cshare-managed tools (e.g. a
// bootstrapped zig/cc shim) take effect for every task while keeping the
// machine's existing PATH intact.
func prependPath(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	old := ""
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "PATH") {
			if old == "" {
				old = v
			}
			continue
		}
		out = append(out, kv)
	}
	np := dir
	if old != "" {
		np = dir + string(os.PathListSeparator) + old
	}
	return append(out, "PATH="+np)
}

// appendPath appends dirs to the end of PATH (only if present) so tools in
// Homebrew / ~/.cargo/bin etc. remain reachable from tasks.
func appendPath(env []string, dirs ...string) []string {
	if len(dirs) == 0 {
		return env
	}
	sep := string(os.PathListSeparator)
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "PATH") {
			if v != "" {
				out = append(out, "PATH="+v+sep+strings.Join(dirs, sep))
			} else {
				out = append(out, "PATH="+strings.Join(dirs, sep))
			}
		} else {
			out = append(out, kv)
		}
	}
	return out
}

func collectMem() (total, used uint64) {
	if vm, err := mem.VirtualMemory(); err == nil && vm != nil {
		return vm.Total, vm.Used
	}
	return 0, 0
}

func collectLoad() float64 {
	if avg, err := load.Avg(); err == nil && avg != nil {
		return avg.Load1
	}
	return 0
}

func truncateOneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func fmtDurMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}
