package cli

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"cshare/internal/hostname"
	"cshare/internal/proto"
	"cshare/internal/toolchain"
)

// localSubmitter identifies the machine/user running `cshare run`, e.g.
// "ymguo@yms-Mac-mini".
func localSubmitter() string {
	host := hostname.Friendly()
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if i := strings.LastIndexAny(name, `\/`); i >= 0 {
		name = name[i+1:]
	}
	switch {
	case name != "" && host != "":
		return name + "@" + host
	case host != "":
		return host
	default:
		return name
	}
}

// CmdRun implements `cshare run`.
func CmdRun(ctx context.Context, args []string) error {
	flagArgs, trailing := splitArgs(args)
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	master := fs.String("master", "", "master 地址（默认 $CSHARE_MASTER；未设置时局域网自动发现，最后回退 http://127.0.0.1:7979）")
	token := fs.String("token", "", "集群 token（默认 $CSHARE_TOKEN；自动发现时采用发现应答中的口令）")
	pool := fs.String("pool", "any", "节点池: any | arm64 | amd64 | darwin-arm64 | windows-amd64 ...")
	syncDir := fs.String("sync", "", "把该目录打成代码包上传，节点从零开始构建")
	dir := fs.String("dir", "", "任务工作目录（相对代码包根目录）")
	timeout := fs.Int("timeout", 600, "单任务超时（秒）")
	retries := fs.Int("retry", 0, "任务失败（非 0 退出或超时）时自动重试次数；每次重试重新排队并优先分配给其他节点")
	collect := fs.String("collect", "", "把任务产物（--artifact 匹配的文件）解压到该本地目录")
	itemsFile := fs.String("items", "", "按行读取任务项，每行一个子任务；命令中 {item} 或 {} 会被替换")
	label := fs.String("label", "", "任务显示名（单任务时）")
	jobName := fs.String("name", "", "批次名称")
	wait := fs.Bool("wait", true, "等待任务结束（--wait=false 只提交）")
	quiet := fs.Bool("quiet", false, "安静模式：不打印每个任务的完成日志")
	var envs multiFlag
	var artifacts multiFlag
	fs.Var(&envs, "env", "环境变量 K=V（可重复）")
	fs.Var(&artifacts, "artifact", "执行后回收的文件通配符，相对工作目录（可重复），如 --artifact 'build/*.o'")
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printRunUsage()
			return nil
		}
		return fmt.Errorf("参数错误: %w", err)
	}

	cmdStr := strings.TrimSpace(strings.Join(trailing, " "))
	if cmdStr == "" {
		return errors.New("缺少命令。用法: cshare run [选项] -- <命令>")
	}
	envMap, envPkgs, err := splitEnvFlags(envs)
	if err != nil {
		return err
	}
	if *retries < 0 {
		return errors.New("--retry 不能为负数")
	}
	if *retries > 20 {
		*retries = 20
	}
	m, t := masterAndToken(*master, *token)
	c := newClient(m, t)

	// Validate connectivity / token early and warn if no node matches the pool.
	var st proto.StateView
	if err := c.doJSON(ctx, "GET", "/api/state", nil, &st, 10*time.Second); err != nil {
		return err
	}
	if n := countMatchingNodes(st, *pool); n == 0 {
		var pools []string
		seen := map[string]bool{}
		for _, nd := range st.Nodes {
			if !seen[nd.Pool] {
				seen[nd.Pool] = true
				pools = append(pools, nd.Pool)
			}
		}
		fmt.Printf("%s 当前没有在线节点匹配池 %q（在线池: %v）。任务会排队等待节点上线。\n", yellow("!"), *pool, pools)
	}

	// Upload code bundle if requested.
	bundleID := ""
	if *syncDir != "" {
		packPath, packSize, nfiles, err := packDir(*syncDir)
		if err != nil {
			return err
		}
		out, err := c.postFile(ctx, "/api/bundles", packPath, "application/gzip", 5*time.Minute)
		_ = os.Remove(packPath)
		if err != nil {
			return err
		}
		var br proto.BundleResp
		if err := json.Unmarshal(out, &br); err != nil {
			return err
		}
		bundleID = br.ID
		fmt.Printf("%s 代码包 %s（%d 个文件，压缩后 %s）\n", cyan("↑"), bold(br.ID), nfiles, humanBytes(int(packSize)))
	}

	// Read items (fan-out mode).
	var items []string
	if *itemsFile != "" {
		b, err := os.ReadFile(*itemsFile)
		if err != nil {
			return fmt.Errorf("读取 --items 失败: %w", err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			items = append(items, line)
		}
		if len(items) == 0 {
			return fmt.Errorf("--items 文件里没有有效条目: %s", *itemsFile)
		}
	}

	artList := []string(artifacts)
	if len(artList) == 0 {
		artList = nil
	}
	single := len(items) == 0
	specs := make([]proto.TaskSpec, 0, max(1, len(items)))
	if single {
		specs = append(specs, proto.TaskSpec{
			Pool: *pool, Cmd: cmdStr, Dir: *dir, TimeoutSec: *timeout, Env: envMap, Pkgs: envPkgs,
			BundleID: bundleID, Artifacts: artList, Label: *label, Retries: *retries,
		})
	} else {
		for _, it := range items {
			q := shellQuote(it)
			line := strings.ReplaceAll(cmdStr, "{item}", q)
			line = strings.ReplaceAll(line, "{}", q)
			lbl := it
			if *label != "" {
				lbl = *label + ": " + it
			}
			lbl = truncate(lbl, 80)
			specs = append(specs, proto.TaskSpec{
				Pool: *pool, Cmd: line, Dir: *dir, TimeoutSec: *timeout, Env: envMap, Pkgs: envPkgs,
				BundleID: bundleID, Artifacts: artList, Label: lbl, Retries: *retries,
			})
		}
	}

	shownName := strings.TrimSpace(*jobName)
	if shownName == "" {
		shownName = truncate(cmdStr, 60)
	}
	req := proto.CreateJobReq{Name: shownName, SubmittedBy: localSubmitter(), Tasks: specs}
	var resp proto.CreateJobResp
	startWall := time.Now()
	if err := c.doJSON(ctx, "POST", "/api/jobs", req, &resp, 60*time.Second); err != nil {
		return err
	}
	envNote := ""
	if len(envPkgs) > 0 {
		envNote = " · 环境 " + strings.Join(envPkgs, ", ")
	}
	retryNote := ""
	if *retries > 0 {
		retryNote = fmt.Sprintf(" · 失败自动重试 %d 次", *retries)
	}
	fmt.Printf("%s 已提交 %s「%s」 · %d 个子任务 · 池 %s%s%s\n", cyan("●"), bold(resp.JobID), shownName, len(resp.TaskIDs), *pool, envNote, retryNote)

	if !*wait {
		fmt.Println("已提交但不等待。查看: cshare status / cshare jobs ；取消: cshare cancel " + resp.JobID)
		return nil
	}

	// Artifacts are downloaded/extracted concurrently as tasks finish, so the
	// transfer overlaps with the remaining computation instead of adding a
	// serial tail after the last task.
	var collector *artifactCollector
	if *collect != "" {
		var err error
		collector, err = newArtifactCollector(ctx, c, *collect)
		if err != nil {
			return fmt.Errorf("收集产物失败: %w", err)
		}
	}
	finishCollector := func() (int, int, error) {
		if collector == nil {
			return 0, 0, nil
		}
		return collector.finish()
	}

	seen := map[string]bool{}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	var final proto.JobView
	for {
		var view proto.JobView
		if err := c.doJSON(ctx, "GET", "/api/jobs/"+resp.JobID, nil, &view, 15*time.Second); err != nil {
			_, _, _ = finishCollector()
			if ctx.Err() != nil {
				fmt.Printf("\n%s 已中断等待；任务仍在集群运行（%s）。查看: cshare jobs ，取消: cshare cancel %s\n", yellow("!"), resp.JobID, resp.JobID)
				return nil
			}
			return err
		}
		for i := range view.Tasks {
			tk := &view.Tasks[i]
			if seen[tk.ID] || !proto.IsTerminal(tk.Status) {
				continue
			}
			seen[tk.ID] = true
			if collector != nil {
				collector.enqueue(tk)
			}
			if !*quiet {
				printFinishedTask(tk)
			}
			// Single task: dump its full stdout (fetched separately) so
			// `cshare run -- <cmd>` behaves like running the command locally.
			if single && tk.Status == proto.StatusDone && !*quiet {
				var full proto.Task
				if err := c.doJSON(ctx, "GET", "/api/task/"+tk.ID, nil, &full, 15*time.Second); err == nil {
					if out := strings.TrimRight(full.Stdout, "\n"); out != "" {
						fmt.Println()
						fmt.Println(out)
					}
				}
			}
		}
		if view.Job.Status != "running" {
			final = view
			break
		}
		select {
		case <-ctx.Done():
			_, _, _ = finishCollector()
			fmt.Printf("\n%s 已中断等待；任务仍在集群运行（%s）。查看: cshare jobs ，取消: cshare cancel %s\n", yellow("!"), resp.JobID, resp.JobID)
			return nil
		case <-tick.C:
		}
	}

	wall := time.Since(startWall)
	done, failed := printSummary(&final, wall)

	if collector != nil {
		files, bytes, err := finishCollector()
		if err != nil {
			return fmt.Errorf("收集产物失败: %w", err)
		}
		if files > 0 {
			fmt.Printf("  %s   %d 个文件（%s）→ %s\n", bold("产物"), files, humanBytes(bytes), *collect)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d 个任务失败（%d 成功）", failed, done)
	}
	return nil
}

func printRunUsage() {
	fmt.Print(`用法: cshare run [选项] -- <命令>

把一条命令（或按 --items 切分的多条命令）提交到算力集群执行。

示例:
  cshare run -- uname -a
  cshare run --sync . --pool arm64 -- make -j8
  cshare run --sync . --pool darwin-arm64 --items c_files.txt \
      --artifact 'build/*.o' --collect ./build -- "cc -c -O2 {item} -o build/{item}.o"
  cshare run --sync . --items cases.txt --artifact 'out/*.log' --collect ./out \
      -- "./run_case.sh {item}"

选项:
  --master URL        master 地址（默认 $CSHARE_MASTER 或 http://127.0.0.1:7979）
  --token TOKEN       集群 token（默认 $CSHARE_TOKEN）
  --pool P            节点池: any(默认) | arm64 | amd64 | darwin-arm64 | windows-amd64 ...
  --sync DIR          打包 DIR 上传为代码包，节点解压后在其中执行
  --dir SUB           任务工作目录（相对代码包根目录）
  --items FILE        每行一个任务项，命令里的 {item} 或 {} 会被替换为该项
  --artifact GLOB     执行后回收工作目录中匹配的文件（可重复），配合 --collect 取回
  --collect DIR       把回收到的产物 zip 解压合并到本地 DIR
  --env K=V           附加环境变量（可重复）
  --env node@22       便携环境包（节点自动下载缓存，无需预装）：node / python@3.12 / zig
                      例: --env node@22 --env python@3.12 -- "node -v && python3 -V"
  --timeout SEC       单任务超时（默认 600）
  --retry N           任务失败（非 0 退出或超时）时自动重试 N 次；每次重试重新排队并优先分配给其他节点
  --name NAME         批次显示名
  --label LABEL       任务显示名
  --wait=false        只提交不等待
  --quiet             不打印每个任务的完成日志
`)
}

func splitArgs(args []string) (flags []string, trailing []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// splitEnvFlags separates `--env` values into environment variables (K=V)
// and portable environment packages (node@22 / python@3.12 / zig …).
func splitEnvFlags(items []string) (map[string]string, []string, error) {
	var vars map[string]string
	var pkgs []string
	for _, it := range items {
		if i := strings.IndexByte(it, '='); i > 0 {
			if vars == nil {
				vars = map[string]string{}
			}
			vars[it[:i]] = it[i+1:]
			continue
		}
		if _, _, err := toolchain.ParseEnvSpec(it); err != nil {
			return nil, nil, fmt.Errorf("--env %q: %w（环境变量请写成 K=V）", it, err)
		}
		pkgs = append(pkgs, strings.TrimSpace(it))
	}
	return vars, pkgs, nil
}

func countMatchingNodes(st proto.StateView, pool string) int {
	n := 0
	now := proto.NowMS()
	for _, nd := range st.Nodes {
		if now-nd.LastSeen <= 30000 && poolMatchClient(pool, nd) {
			n++
		}
	}
	return n
}

func poolMatchClient(want string, n proto.Node) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	switch want {
	case "", "any":
		return true
	case n.Pool, n.Arch, n.OS:
		return true
	}
	return false
}

func shellQuote(s string) string {
	if runtime.GOOS == "windows" {
		if s == "" {
			return `""`
		}
		if !strings.ContainsAny(s, " \t\"&|<>^%()") {
			return s
		}
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\"'`$&|;<>()*?[]{}!~\\#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func printFinishedTask(t *proto.Task) {
	dur := fmtDurMS(t.DurationMS)
	label := t.Label
	if label == "" {
		label = t.Cmd
	}
	label = truncate(label, 64)
	switch t.Status {
	case proto.StatusDone:
		fmt.Printf("  %s %-3d %-8s %8s  %-14s %s\n", green("✔"), t.Index, "done", dur, t.NodeName, label)
	case proto.StatusCanceled:
		fmt.Printf("  %s %-3d %-8s %8s  %-14s %s\n", dim("–"), t.Index, "canceled", dur, t.NodeName, label)
	default:
		fmt.Printf("  %s %-3d %s %8s  %-14s %s\n", red("✘"), t.Index, red(t.Status), dur, t.NodeName, label)
		if t.Status == proto.StatusTimeout && t.Error != "" {
			fmt.Printf("      %s\n", dim(truncate(t.Error, 120)))
		}
		tail := t.StderrTail
		if strings.TrimSpace(tail) == "" {
			tail = t.StdoutTail
		}
		if strings.TrimSpace(tail) != "" {
			printTail(tail, 12)
		}
	}
}

func printTail(s string, maxLines int) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	for _, ln := range lines {
		ln = strings.TrimRight(ln, "\r")
		r := []rune(ln)
		if len(r) > 220 {
			ln = string(r[:220]) + "…"
		}
		fmt.Printf("      │ %s\n", ln)
	}
}

func printSummary(view *proto.JobView, wall time.Duration) (done, failed int) {
	j := view.Job
	canceled := 0
	nodeCount := map[string]int{}
	nodeDur := map[string]int64{}
	var nodeOrder []string
	var sumDur int64
	for _, t := range view.Tasks {
		if t.Status == proto.StatusPending || t.Status == proto.StatusRunning {
			continue
		}
		switch t.Status {
		case proto.StatusDone:
			done++
		case proto.StatusCanceled:
			canceled++
		default:
			failed++
		}
		sumDur += t.DurationMS
		if t.NodeName != "" {
			if nodeCount[t.NodeName] == 0 {
				nodeOrder = append(nodeOrder, t.NodeName)
			}
			nodeCount[t.NodeName]++
			nodeDur[t.NodeName] += t.DurationMS
		}
	}
	fmt.Println()
	fmt.Println(bold("──────── 汇总 ────────"))
	fmt.Printf("  批次   %s  %s\n", bold(j.ID), j.Name)
	res := green(fmt.Sprintf("%d 完成", done))
	if failed > 0 {
		res += " · " + red(fmt.Sprintf("%d 失败", failed))
	}
	if canceled > 0 {
		res += " · " + fmt.Sprintf("%d 取消", canceled)
	}
	fmt.Printf("  结果   %s · 共 %d\n", res, j.Total)
	wallMS := wall.Milliseconds()
	if wallMS < 1 {
		wallMS = 1
	}
	if len(view.Tasks) >= 2 {
		par := float64(sumDur) / float64(wallMS)
		fmt.Printf("  耗时   墙钟 %s · 累计任务耗时 %s · 平均并行度 %.1f×\n", fmtDurMS(wallMS), fmtDurMS(sumDur), par)
	} else {
		fmt.Printf("  耗时   墙钟 %s\n", fmtDurMS(wallMS))
	}
	if len(nodeOrder) > 0 {
		var parts []string
		for _, n := range nodeOrder {
			avg := nodeDur[n] / int64(nodeCount[n])
			parts = append(parts, fmt.Sprintf("%s %d 个（均 %s）", n, nodeCount[n], fmtDurMS(avg)))
		}
		fmt.Printf("  节点   %s\n", strings.Join(parts, " · "))
	}
	return done, failed
}

// --- bundle packing -----------------------------------------------------------

var bundleExcludes = map[string]bool{
	".git": true, ".hg": true, ".svn": true, ".idea": true, ".vscode": true, ".cshare": true,
	"node_modules": true, ".venv": true, "venv": true, "__pycache__": true, ".DS_Store": true,
}

const maxBundleLocal = 500 << 20

// packDir tars+gzips a directory (with excludes) into a temp file on disk so
// the archive is never held in memory, returning its path, size and file count.
func packDir(dir string) (path string, size int64, files int, err error) {
	root := filepath.Clean(dir)
	st, err := os.Stat(root)
	if err != nil {
		return "", 0, 0, fmt.Errorf("--sync 目录不可用: %w", err)
	}
	if !st.IsDir() {
		return "", 0, 0, fmt.Errorf("--sync 需要目录: %s", dir)
	}
	tmp, err := os.CreateTemp("", "cshare-bundle-*.tgz")
	if err != nil {
		return "", 0, 0, err
	}
	path = tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(path)
			path = ""
		}
	}()
	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)
	var total int64
	werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if bundleExcludes[d.Name()] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return nil
			}
			h, err := tar.FileInfoHeader(info, link)
			if err != nil {
				return err
			}
			h.Name = relSlash
			return tw.WriteHeader(h)
		case info.IsDir():
			h, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			h.Name = relSlash + "/"
			return tw.WriteHeader(h)
		case info.Mode().IsRegular():
			total += info.Size()
			if total > maxBundleLocal {
				return fmt.Errorf("--sync 目录超过 %d MB 上限", maxBundleLocal>>20)
			}
			h, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			h.Name = relSlash
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(tw, f)
			_ = f.Close()
			if cerr != nil {
				return cerr
			}
			files++
			return nil
		}
		return nil
	})
	if werr != nil {
		err = werr
		return "", 0, 0, err
	}
	if err = tw.Close(); err != nil {
		return "", 0, 0, err
	}
	if err = gz.Close(); err != nil {
		return "", 0, 0, err
	}
	if err = tmp.Close(); err != nil {
		return "", 0, 0, err
	}
	if files == 0 {
		err = fmt.Errorf("目录为空，没有可同步的文件: %s", dir)
		return "", 0, 0, err
	}
	fi, serr := os.Stat(path)
	if serr != nil {
		err = serr
		return "", 0, 0, err
	}
	return path, fi.Size(), files, nil
}

// --- artifact collection -------------------------------------------------------

// artifactCollector downloads and unpacks task artifacts concurrently while
// the job is still running: tasks are enqueued as soon as they reach a
// terminal state, so network and disk work overlaps remaining computation.
// Each download streams to a temp file and is unpacked into its own staging
// directory; staging dirs are merged into dest in task order at the end.
type artifactCollector struct {
	ctx     context.Context
	c       *client
	destAbs string
	work    string

	mu       sync.Mutex
	seen     map[string]bool
	staging  map[string]string
	order    []artifactJob
	firstErr error
	bytes    int64

	queue    chan artifactJob
	wg       sync.WaitGroup
	closeOne sync.Once
}

type artifactJob struct {
	idx    int
	taskID string
}

func collectWorkerCount() int {
	n := runtime.NumCPU()
	if n < 4 {
		n = 4
	}
	if n > 8 {
		n = 8
	}
	return n
}

func newArtifactCollector(ctx context.Context, c *client, dest string) (*artifactCollector, error) {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(absDest, ".cshare-collect-*")
	if err != nil {
		return nil, err
	}
	ac := &artifactCollector{
		ctx: ctx, c: c, destAbs: absDest, work: work,
		seen: map[string]bool{}, staging: map[string]string{},
		queue: make(chan artifactJob, 1024),
	}
	for i := 0; i < collectWorkerCount(); i++ {
		ac.wg.Add(1)
		go ac.worker()
	}
	return ac, nil
}

// enqueue schedules a terminal task's artifact for background collection.
// Tasks without artifacts are ignored; enqueue is idempotent per task id.
func (ac *artifactCollector) enqueue(t *proto.Task) {
	if t == nil || t.ID == "" || t.ArtifactBytes <= 0 {
		return
	}
	ac.mu.Lock()
	if ac.seen[t.ID] {
		ac.mu.Unlock()
		return
	}
	ac.seen[t.ID] = true
	job := artifactJob{idx: t.Index, taskID: t.ID}
	ac.order = append(ac.order, job)
	ac.mu.Unlock()
	select {
	case ac.queue <- job:
	case <-ac.ctx.Done():
	}
}

func (ac *artifactCollector) worker() {
	defer ac.wg.Done()
	for job := range ac.queue {
		ac.mu.Lock()
		skip := ac.firstErr != nil
		ac.mu.Unlock()
		if skip {
			continue
		}
		if err := ac.collectOne(job); err != nil {
			ac.mu.Lock()
			if ac.firstErr == nil {
				ac.firstErr = err
			}
			ac.mu.Unlock()
		}
	}
}

func (ac *artifactCollector) collectOne(job artifactJob) error {
	zipPath := filepath.Join(ac.work, job.taskID+".zip")
	n, err := ac.c.downloadToFile(ac.ctx, "/api/task/"+job.taskID+"/artifact", 2*time.Minute, zipPath)
	if err != nil {
		return fmt.Errorf("任务 %s 产物下载失败: %w", job.taskID, err)
	}
	defer os.Remove(zipPath)
	stg := filepath.Join(ac.work, "out-"+job.taskID)
	if err := os.MkdirAll(stg, 0o755); err != nil {
		return fmt.Errorf("任务 %s 产物解压失败: %w", job.taskID, err)
	}
	if _, err := extractZipFileTo(zipPath, stg); err != nil {
		return fmt.Errorf("任务 %s 产物解压失败: %w", job.taskID, err)
	}
	ac.mu.Lock()
	ac.staging[job.taskID] = stg
	ac.bytes += n
	ac.mu.Unlock()
	return nil
}

// finish stops accepting work, waits for in-flight downloads and merges the
// staged files into dest. It is safe to call more than once.
func (ac *artifactCollector) finish() (int, int, error) {
	ac.closeOne.Do(func() { close(ac.queue) })
	ac.wg.Wait()
	defer os.RemoveAll(ac.work)

	ac.mu.Lock()
	err := ac.firstErr
	staging := make(map[string]string, len(ac.staging))
	for k, v := range ac.staging {
		staging[k] = v
	}
	order := append([]artifactJob(nil), ac.order...)
	totalBytes := ac.bytes
	ac.mu.Unlock()
	if err != nil {
		return 0, 0, err
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].idx < order[j].idx })
	files := 0
	for _, job := range order {
		stg := staging[job.taskID]
		if stg == "" {
			continue
		}
		n, merr := mergeStaging(stg, ac.destAbs)
		if merr != nil {
			return files, 0, fmt.Errorf("任务 %s 产物合并失败: %w", job.taskID, merr)
		}
		files += n
	}
	return files, int(totalBytes), nil
}

// mergeStaging moves all files from a staging dir into dest, preserving
// relative paths. Both dirs are on the same filesystem so renames are cheap.
func mergeStaging(stg, dest string) (int, error) {
	n := 0
	err := filepath.WalkDir(stg, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == stg {
			return nil
		}
		rel, err := filepath.Rel(stg, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		_ = os.Remove(target) // Windows rename needs the target to not exist
		if err := os.Rename(p, target); err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}

func collectArtifacts(ctx context.Context, c *client, tasks []proto.Task, dest string) (int, int, error) {
	ac, err := newArtifactCollector(ctx, c, dest)
	if err != nil {
		return 0, 0, err
	}
	for i := range tasks {
		ac.enqueue(&tasks[i])
	}
	return ac.finish()
}

// extractZipFileTo unpacks zipPath into dest (streaming each entry from disk).
func extractZipFileTo(zipPath, dest string) (int, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	n := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := path.Clean("/" + strings.ReplaceAll(f.Name, "\\", "/"))
		name = strings.TrimPrefix(name, "/")
		if name == "" || name == "." {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		rel, err := filepath.Rel(dest, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return n, err
		}
		rc, err := f.Open()
		if err != nil {
			return n, err
		}
		fw, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = rc.Close()
			return n, err
		}
		_, cerr := io.Copy(fw, rc)
		_ = rc.Close()
		_ = fw.Close()
		if cerr != nil {
			return n, cerr
		}
		n++
	}
	return n, nil
}

// --- small formatting helpers ---------------------------------------------------

func fmtDurMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return fmt.Sprintf("%dm%02ds", ms/60000, (ms%60000)/1000)
}

func humanBytes(b int) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/(1<<10))
	}
	return fmt.Sprintf("%d B", b)
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
