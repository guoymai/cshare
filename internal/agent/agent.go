// Package agent implements the worker that runs on every machine.
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"

	"cshare/internal/proto"
)

// Config configures an agent.
type Config struct {
	Master  string // e.g. http://192.168.1.10:7979
	Token   string
	Name    string // display name; defaults to hostname
	Slots   int    // concurrent slots; 0 = NumCPU-1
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
	running   atomic.Int64
	cpuPct    atomic.Uint64
}

// Run blocks until ctx is canceled.
func Run(ctx context.Context, cfg Config) error {
	cfg.Master = strings.TrimRight(strings.TrimSpace(cfg.Master), "/")
	if cfg.Master == "" {
		return errors.New("agent: --master is required (e.g. http://192.168.1.10:7979)")
	}
	if !strings.HasPrefix(cfg.Master, "http://") && !strings.HasPrefix(cfg.Master, "https://") {
		cfg.Master = "http://" + cfg.Master
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = defaultWorkDir()
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	bundleDir := filepath.Join(cfg.WorkDir, "bundles")
	for _, d := range []string{cfg.WorkDir, bundleDir, filepath.Join(cfg.WorkDir, "runs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	host, _ := os.Hostname()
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

	a := &agent{
		cfg:       cfg,
		slots:     slots,
		cores:     cores,
		host:      host,
		nodeID:    loadOrCreateNodeID(cfg.WorkDir),
		cli:       newClient(cfg.Master, cfg.Token),
		bundleDir: bundleDir,
		bundles:   newBundleManager(bundleDir, newClient(cfg.Master, cfg.Token)),
	}

	if err := a.registerLoop(ctx); err != nil {
		return nil // ctx canceled while waiting for master
	}
	a.logf("工作节点 %s 就绪（%s/%s，%d 核，%d 并发槽）", a.cfg.Name, runtime.GOOS, runtime.GOARCH, cores, slots)
	go a.metricsLoop(ctx)
	for i := 0; i < slots; i++ {
		go a.worker(ctx)
	}
	<-ctx.Done()
	return nil
}

func (a *agent) logf(format string, args ...any) { a.cfg.Logf(format, args...) }

func (a *agent) registerLoop(ctx context.Context) error {
	for {
		total, used := collectMem()
		node := proto.Node{
			ID:       a.nodeID,
			Name:     a.cfg.Name,
			OS:       runtime.GOOS,
			Arch:     runtime.GOARCH,
			Pool:     runtime.GOOS + "-" + runtime.GOARCH,
			Hostname: a.host,
			Cores:    a.cores,
			Slots:    a.slots,
			MemTotal: total,
			MemUsed:  used,
			WorkDir:  a.cfg.WorkDir,
			Version:  proto.Version,
		}
		var out proto.Node
		_, err := a.cli.doJSON(ctx, "POST", "/api/agent/register", node, &out, 10*time.Second)
		if err == nil {
			a.logf("已接入 master %s：%s（%s，%d 核，%d 槽）", a.cfg.Master, a.cfg.Name, runtime.GOOS+"-"+runtime.GOARCH, a.cores, a.slots)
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
				ID:       a.nodeID,
				Running:  int(a.running.Load()),
				Slots:    a.slots,
				CPUUsage: math.Float64frombits(a.cpuPct.Load()),
				Load1:    collectLoad(),
				MemTotal: total,
				MemUsed:  used,
			}
			_, err := a.cli.doJSON(ctx, "POST", "/api/agent/heartbeat", hb, nil, 8*time.Second)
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
	tctx, cancel := context.WithTimeout(ctx, time.Duration(tsec)*time.Second)
	defer cancel()

	fail := func(msg string) {
		a.reportResult(ctx, task.ID, proto.TaskResult{
			NodeID: a.nodeID, Status: proto.StatusFailed, ExitCode: -1, Error: msg,
		})
		a.logf("✘ 失败 %s: %s", task.ID, msg)
	}

	// Resolve code bundle; every task then works in its own writable copy
	// (runs/<task-id>) so concurrent tasks never see each other's outputs.
	src := ""
	if task.BundleID != "" {
		dir, err := a.bundles.ensure(tctx, task.BundleID)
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

	shell, shellArgs := shellCommand(task.Cmd)
	cmd := exec.CommandContext(tctx, shell, shellArgs...)
	cmd.Dir = cwd
	cmd.Env = buildEnv(cwd, root, task, a.cfg.Name, a.slots)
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
		zipData, files, aerr := packArtifacts(cwd, task.Artifacts)
		if aerr != nil {
			appendErr(&res, "artifacts: "+aerr.Error())
		} else if len(files) > 0 {
			if uerr := a.uploadArtifact(ctx, task.ID, zipData); uerr != nil {
				appendErr(&res, "artifact upload: "+uerr.Error())
			} else {
				res.Artifact = files
				res.ArtifactBytes = int64(len(zipData))
			}
		}
	}

	a.reportResult(ctx, task.ID, res)
	if status == proto.StatusDone {
		a.logf("✔ 完成 %s (%s, exit 0)  [%s]", task.ID, fmtDurMS(dur), truncateOneLine(label, 60))
	} else {
		a.logf("✘ %s %s (%s, exit %d)  %s", status, task.ID, fmtDurMS(dur), exitCode, truncateOneLine(firstLine(res.Stderr), 120))
	}
}

func appendErr(res *proto.TaskResult, msg string) {
	if res.Error == "" {
		res.Error = msg
	} else {
		res.Error += "; " + msg
	}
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

func (a *agent) uploadArtifact(ctx context.Context, taskID string, data []byte) error {
	ctx2, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := a.cli.newReq(ctx2, "POST", "/api/task/"+taskID+"/artifact", bytes.NewReader(data))
	if err != nil {
		return err
	}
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

func buildEnv(cwd, bundleRoot string, task *proto.Task, nodeName string, slots int) []string {
	env := os.Environ()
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
