package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"cshare/internal/proto"
)

const onlineWindowMS = 30_000

func statusFlags(name string) (*flag.FlagSet, *string, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	master := fs.String("master", "", "master 地址（默认 $CSHARE_MASTER；未设置时局域网自动发现，最后回退 http://127.0.0.1:7979）")
	token := fs.String("token", "", "集群 token（默认 $CSHARE_TOKEN；自动发现时采用发现应答中的口令）")
	return fs, master, token
}

// CmdStatus implements `cshare status`.
func CmdStatus(ctx context.Context, args []string) error {
	fs, master, token := statusFlags("status")
	watch := fs.Bool("watch", false, "持续刷新（默认每 2 秒）")
	interval := fs.Duration("interval", 2*time.Second, "刷新间隔")
	asJSON := fs.Bool("json", false, "输出原始 JSON（供脚本使用）")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("参数错误: %w", err)
	}
	c := newClient(mustMaster(*master, *token))
	fetch := func() error {
		var st proto.StateView
		if err := c.doJSON(ctx, "GET", "/api/state", nil, &st, 10*time.Second); err != nil {
			return err
		}
		if *asJSON {
			b, _ := json.MarshalIndent(st, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		if *watch && useColor {
			fmt.Print("\x1b[H\x1b[2J")
		}
		printStatus(&st)
		return nil
	}
	if !*watch {
		return fetch()
	}
	for {
		if err := fetch(); err != nil {
			fmt.Fprintln(os.Stderr, dim("刷新失败: "+err.Error()))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*interval):
		}
	}
}

// CmdNodes implements `cshare nodes`.
func CmdNodes(ctx context.Context, args []string) error {
	fs, master, token := statusFlags("nodes")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("参数错误: %w", err)
	}
	c := newClient(mustMaster(*master, *token))
	var st proto.StateView
	if err := c.doJSON(ctx, "GET", "/api/state", nil, &st, 10*time.Second); err != nil {
		return err
	}
	printNodes(&st)
	return nil
}

// CmdJobs implements `cshare jobs`.
func CmdJobs(ctx context.Context, args []string) error {
	fs, master, token := statusFlags("jobs")
	n := fs.Int("n", 20, "显示多少个批次")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("参数错误: %w", err)
	}
	c := newClient(mustMaster(*master, *token))
	var st proto.StateView
	if err := c.doJSON(ctx, "GET", "/api/state", nil, &st, 10*time.Second); err != nil {
		return err
	}
	jobs := st.Jobs
	if len(jobs) > *n {
		jobs = jobs[:*n]
	}
	fmt.Printf("%s · 共 %d 个批次（显示最近 %d 个）\n\n", bold("任务批次"), st.Stats.Jobs, len(jobs))
	printJobs(jobs, st.Now)
	return nil
}

// CmdCancel implements `cshare cancel <job-id>`.
func CmdCancel(ctx context.Context, args []string) error {
	fs, master, token := statusFlags("cancel")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("参数错误: %w", err)
	}
	id := fs.Arg(0)
	if id == "" {
		return errors.New("用法: cshare cancel <job-id>")
	}
	c := newClient(mustMaster(*master, *token))
	var out map[string]int
	if err := c.doJSON(ctx, "POST", "/api/jobs/"+id+"/cancel", nil, &out, 15*time.Second); err != nil {
		return err
	}
	fmt.Printf("已取消 %s 中 %d 个排队中的子任务；运行中的子任务会正常跑完。\n", bold(id), out["canceled"])
	return nil
}

func mustMaster(flagMaster, flagToken string) (string, string) {
	return masterAndToken(flagMaster, flagToken)
}

// --- rendering ---------------------------------------------------------------

func printStatus(st *proto.StateView) {
	now := st.Now
	s := st.Stats
	fmt.Printf("%s  v%s · 在线节点 %s/%d · 算力 %s 核 / %s 槽 · 运行 %s · 排队 %s · 已完成 %s · 失败 %s\n\n",
		bold("cshare"), st.Version,
		bold(fmt.Sprintf("%d", s.OnlineNodes)), s.Nodes,
		bold(fmt.Sprintf("%d", s.TotalCores)), fmt.Sprintf("%d", s.TotalSlots),
		yellow(fmt.Sprintf("%d", s.Running)), fmt.Sprintf("%d", s.Pending),
		green(fmt.Sprintf("%d", s.Done)), failColor(s.Failed),
	)
	fmt.Println(bold("节点"))
	printNodes(st)
	jobs := st.Jobs
	if len(jobs) > 6 {
		jobs = jobs[:6]
	}
	fmt.Println()
	fmt.Println(bold("任务批次（最近 6 个）"))
	printJobs(jobs, now)
}

func printNodes(st *proto.StateView) {
	if len(st.Nodes) == 0 {
		fmt.Println(dim("  （还没有节点加入）"))
		return
	}
	now := st.Now
	rows := make([][]string, 0, len(st.Nodes))
	for _, n := range st.Nodes {
		online := now-n.LastSeen <= onlineWindowMS
		state := green("online")
		if !online {
			state = dim("offline")
		}
		cpu := fmt.Sprintf("%d%%", int(n.CPUUsage+0.5))
		mem := fmt.Sprintf("%s/%s", humanGB(n.MemUsed), humanGB(n.MemTotal))
		load := "-"
		if n.Load1 > 0 {
			load = fmt.Sprintf("%.2f", n.Load1)
		}
		hb := fmt.Sprintf("%ds", (now-n.LastSeen)/1000)
		if n.LastSeen == 0 || now-n.LastSeen < 0 {
			hb = "0s"
		}
		rows = append(rows, []string{
			n.Name, n.Pool, state,
			fmt.Sprintf("%d 核", n.Cores),
			fmt.Sprintf("%d/%d", n.Running, n.Slots),
			cpu, mem, load, hb,
		})
	}
	printTable([]string{"节点", "池", "状态", "CPU核数", "槽位", "CPU", "内存", "负载", "心跳"}, rows)
}

func printJobs(jobs []proto.Job, now int64) {
	if len(jobs) == 0 {
		fmt.Println(dim("  （还没有任务）"))
		return
	}
	rows := make([][]string, 0, len(jobs))
	for _, j := range jobs {
		rows = append(rows, []string{
			j.ID,
			jobStatus(j.Status),
			fmt.Sprintf("%d/%d", j.Done, j.Total),
			fmt.Sprintf("%d", j.Failed),
			truncate(j.Name, 40),
			fmtAge(now - j.CreatedAt),
		})
	}
	printTable([]string{"批次", "状态", "完成", "失败", "名称", "经过"}, rows)
}

func jobStatus(s string) string {
	switch s {
	case "running":
		return yellow("running")
	case "done":
		return green("done")
	case "failed":
		return red("failed")
	case "canceled":
		return dim("canceled")
	}
	return s
}

func failColor(n int) string {
	if n > 0 {
		return red(fmt.Sprintf("%d", n))
	}
	return fmt.Sprintf("%d", n)
}

func humanGB(b uint64) string {
	if b == 0 {
		return "-"
	}
	if b >= 1<<30 {
		return fmt.Sprintf("%.1fG", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%.0fM", float64(b)/(1<<20))
}

func fmtAge(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 60_000 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	if ms < 3_600_000 {
		return fmt.Sprintf("%dm%02ds", ms/60000, (ms%60000)/1000)
	}
	return fmt.Sprintf("%dh%02dm", ms/3_600_000, (ms%3_600_000)/60000)
}

// --- tiny table renderer -------------------------------------------------------

func printTable(headers []string, rows [][]string) {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = dispWidth(h)
	}
	for _, r := range rows {
		for i := range headers {
			if i < len(r) {
				if w := dispWidth(r[i]); w > widths[i] {
					widths[i] = w
				}
			}
		}
	}
	var b strings.Builder
	for i, h := range headers {
		b.WriteString(bold(padRight(stripANSI(h), widths[i])))
		b.WriteString("  ")
	}
	b.WriteString("\n")
	for _, r := range rows {
		for i := range headers {
			c := ""
			if i < len(r) {
				c = r[i]
			}
			w := dispWidth(stripANSI(c))
			b.WriteString(c)
			if w < widths[i] {
				b.WriteString(strings.Repeat(" ", widths[i]-w))
			}
			b.WriteString("  ")
		}
		b.WriteString("\n")
	}
	fmt.Print(b.String())
}

func stripANSI(s string) string {
	if !strings.Contains(s, "\x1b[") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func dispWidth(s string) int {
	w := 0
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f ||
			(r >= 0x2e80 && r <= 0xa4cf) ||
			(r >= 0xac00 && r <= 0xd7a3) ||
			(r >= 0xf900 && r <= 0xfaff) ||
			(r >= 0xfe30 && r <= 0xfe4f) ||
			(r >= 0xff00 && r <= 0xff60) ||
			(r >= 0xffe0 && r <= 0xffe6)) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func padRight(s string, w int) string {
	if d := w - dispWidth(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}
