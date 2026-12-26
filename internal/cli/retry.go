package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"cshare/internal/proto"
)

// retrySpecs picks the tasks of a job that ended in failure (failed, timeout
// or lost) and rebuilds their specs for a new job. retryOverride >= 0 replaces
// the per-task retry budget.
func retrySpecs(view proto.JobView, retryOverride int) []proto.TaskSpec {
	var specs []proto.TaskSpec
	for _, t := range view.Tasks {
		switch t.Status {
		case proto.StatusFailed, proto.StatusTimeout, proto.StatusLost:
		default:
			continue
		}
		sp := t.TaskSpec
		if retryOverride >= 0 {
			if retryOverride > 20 {
				retryOverride = 20
			}
			sp.Retries = retryOverride
		}
		specs = append(specs, sp)
	}
	return specs
}

// CmdRetry implements `cshare retry <job-id>`: submit a new job containing
// only the failed/timed-out/lost tasks of an earlier batch.
func CmdRetry(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("retry", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	master := fs.String("master", "", "master 地址（默认 $CSHARE_MASTER；未设置时局域网自动发现，最后回退 http://127.0.0.1:7979）")
	token := fs.String("token", "", "集群 token（默认 $CSHARE_TOKEN；自动发现时采用发现应答中的口令）")
	retry := fs.Int("retry", -1, "覆盖重试任务的自动重试次数（默认沿用原任务设置）")
	name := fs.String("name", "", "新批次名称")
	wait := fs.Bool("wait", true, "等待任务结束（--wait=false 只提交）")
	quiet := fs.Bool("quiet", false, "安静模式：不打印每个任务的完成日志")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print("用法: cshare retry <job-id> [--retry N] [--name 名称] [--wait=false]\n\n" +
				"把某个批次里失败 / 超时 / 失联的子任务按原样（同命令、代码包、环境、产物规则）重新提交为一个新批次。\n")
			return nil
		}
		return fmt.Errorf("参数错误: %w", err)
	}
	id := fs.Arg(0)
	if id == "" {
		return errors.New("用法: cshare retry <job-id> [选项]")
	}
	if *retry < -1 {
		return errors.New("--retry 不能为负数")
	}
	m, t := masterAndToken(*master, *token)
	c := newClient(m, t)

	var view proto.JobView
	if err := c.doJSON(ctx, "GET", "/api/jobs/"+id, nil, &view, 15*time.Second); err != nil {
		return err
	}
	specs := retrySpecs(view, *retry)
	if len(specs) == 0 {
		fmt.Printf("批次 %s 没有失败/超时的子任务，无需重试。\n", bold(id))
		return nil
	}
	shownName := strings.TrimSpace(*name)
	if shownName == "" {
		shownName = truncate("重试 "+view.Job.Name, 60)
	}
	req := proto.CreateJobReq{Name: shownName, SubmittedBy: localSubmitter(), Tasks: specs}
	var resp proto.CreateJobResp
	if err := c.doJSON(ctx, "POST", "/api/jobs", req, &resp, 60*time.Second); err != nil {
		return err
	}
	fmt.Printf("%s 已提交重试批次 %s「%s」 · %d 个失败子任务（来自 %s）\n", cyan("●"), bold(resp.JobID), shownName, len(resp.TaskIDs), id)
	if !*wait {
		fmt.Println("已提交但不等待。查看: cshare status / cshare jobs ；取消: cshare cancel " + resp.JobID)
		return nil
	}

	startWall := time.Now()
	seen := map[string]bool{}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	var final proto.JobView
	for {
		var v proto.JobView
		if err := c.doJSON(ctx, "GET", "/api/jobs/"+resp.JobID, nil, &v, 15*time.Second); err != nil {
			return err
		}
		for i := range v.Tasks {
			tk := &v.Tasks[i]
			if seen[tk.ID] || !proto.IsTerminal(tk.Status) {
				continue
			}
			seen[tk.ID] = true
			if !*quiet {
				printFinishedTask(tk)
			}
		}
		if v.Job.Status != "running" {
			final = v
			break
		}
		select {
		case <-ctx.Done():
			fmt.Printf("\n%s 已中断等待；任务仍在集群运行（%s）。查看: cshare jobs ，取消: cshare cancel %s\n", yellow("!"), resp.JobID, resp.JobID)
			return nil
		case <-tick.C:
		}
	}
	done, failed := printSummary(&final, time.Since(startWall))
	if failed > 0 {
		return fmt.Errorf("%d 个任务失败（%d 成功）", failed, done)
	}
	return nil
}
