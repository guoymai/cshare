// Command cshare is a lightweight LAN CPU-sharing cluster for compile and batch jobs.
//
// Roles:
//
//	cshare master   scheduler + web dashboard + embedded local worker
//	cshare agent    worker running on every machine
//	cshare run ...  submit work from any machine
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cshare/internal/agent"
	"cshare/internal/cli"
	"cshare/internal/master"
	"cshare/internal/proto"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "master":
		err = cmdMaster(ctx, os.Args[2:])
	case "agent":
		err = cmdAgent(ctx, os.Args[2:])
	case "run":
		err = cli.CmdRun(ctx, os.Args[2:])
	case "status":
		err = cli.CmdStatus(ctx, os.Args[2:])
	case "nodes":
		err = cli.CmdNodes(ctx, os.Args[2:])
	case "jobs":
		err = cli.CmdJobs(ctx, os.Args[2:])
	case "cancel":
		err = cli.CmdCancel(ctx, os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("cshare %s\n", proto.Version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		if ctx.Err() != nil {
			os.Exit(130)
		}
		fmt.Fprintf(os.Stderr, "\n错误: %v\n", err)
		os.Exit(1)
	}
}

func cmdMaster(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("master", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", envOr("CSHARE_LISTEN", ":7979"), "监听地址，如 :7979 或 0.0.0.0:7979")
	token := fs.String("token", envOr("CSHARE_TOKEN", ""), "集群口令（局域网也建议设置）")
	data := fs.String("data", master.DefaultDataDir(), "数据目录（代码包与产物缓存）")
	worker := fs.Bool("worker", true, "本机同时作为工作节点加入算力池（--worker=false 关闭）")
	name := fs.String("name", "", "本机节点名称（默认主机名）")
	slots := fs.Int("slots", 0, "本机节点并发槽位（0 = 自动：核数-1）")
	work := fs.String("work", "", "本机节点工作目录（默认 ~/.cshare/agent）")
	quiet := fs.Bool("quiet", false, "不打印日志")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printMasterUsage()
			return nil
		}
		return err
	}
	srv, err := master.New(master.Config{
		Listen:    *listen,
		Token:     *token,
		DataDir:   *data,
		Logf:      timeLogf(*quiet),
		Worker:    *worker,
		AgentName: *name,
		Slots:     *slots,
		WorkDir:   *work,
	})
	if err != nil {
		return err
	}
	return srv.Run(ctx)
}

func cmdAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	masterURL := fs.String("master", envOr("CSHARE_MASTER", ""), "master 地址，如 http://192.168.1.10:7979")
	token := fs.String("token", envOr("CSHARE_TOKEN", ""), "集群口令")
	name := fs.String("name", "", "节点名称（默认主机名），如 mac-mini / win-pc")
	slots := fs.Int("slots", 0, "并发槽位（0 = 自动：核数-1；想全核跑设为等于核数）")
	work := fs.String("work", "", "工作目录（默认 ~/.cshare/agent）")
	quiet := fs.Bool("quiet", false, "不打印任务日志")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printAgentUsage()
			return nil
		}
		return err
	}
	return agent.Run(ctx, agent.Config{
		Master:  *masterURL,
		Token:   *token,
		Name:    *name,
		Slots:   *slots,
		WorkDir: *work,
		Logf:    timeLogf(*quiet),
	})
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func timeLogf(quiet bool) func(string, ...any) {
	if quiet {
		return func(string, ...any) {}
	}
	return func(format string, args ...any) {
		fmt.Printf("%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
}

func printMasterUsage() {
	fmt.Print(`用法: cshare master [选项]

启动调度器 + Web 看板，同时默认把自己这台机器也作为工作节点加入算力池。

选项:
  --listen ADDR      监听地址（默认 :7979）
  --token TOKEN      集群口令（也可用环境变量 CSHARE_TOKEN）
  --data DIR         数据目录（默认 ~/.cshare/master）
  --worker           本机同时作为工作节点（默认 true，--worker=false 关闭）
  --name NAME        本机节点名（默认主机名）
  --slots N          本机并发槽位（0 = 自动：核数-1；等于核数即全核参与）
  --work DIR         本机节点工作目录（默认 ~/.cshare/agent）
  --quiet            不打印日志
`)
}

func printAgentUsage() {
	fmt.Print(`用法: cshare agent --master http://<master-ip>:7979 [选项]

把当前这台机器加入集群，成为工作节点。用它的全部空闲 CPU 核执行任务。

选项:
  --master URL      master 地址（也可用环境变量 CSHARE_MASTER）
  --token TOKEN     集群口令（也可用环境变量 CSHARE_TOKEN）
  --name NAME       节点名，如 mac-mini / win-pc（默认主机名）
  --slots N         并发槽位（0 = 自动：核数-1；设成核数即全核参与）
  --work DIR        工作目录（默认 ~/.cshare/agent）
  --quiet           不打印任务日志
`)
}

func usage() {
	fmt.Printf(`cshare %s — 局域网 CPU 算力共享（分布式编译 / 批量任务）

用法:
  cshare master [选项]                 启动调度器 + 看板 + 本机工作节点
  cshare agent  [选项]                 把当前机器加入集群（工作节点）
  cshare run    [选项] -- <命令>       提交任务（单任务，或 --items 切片并行）
  cshare status [--watch] [--json]     查看节点与任务（--watch 持续刷新）
  cshare nodes                         只列节点
  cshare jobs   [-n 20]                列出任务批次
  cshare cancel <job-id>               取消批次里还在排队的子任务
  cshare version

典型三机部署（master 跑在常开的机器上）:
  本机:        cshare master --token mysecret --name mymac
  Mac mini:    cshare agent --master http://<本机IP>:7979 --token mysecret --name mac-mini
  Windows:     cshare.exe agent --master http://<本机IP>:7979 --token mysecret --name win-pc

提交一个任务:
  cshare run --token mysecret --sync . --pool arm64 -- make -j4
  cshare run --token mysecret -- go version
  cshare run --token mysecret --items c_files.txt --sync . --pool darwin-arm64 \
      --artifact "build/*.o" --collect ./out -- 'cc -c -O2 {item} -o build/{item}.o'

环境变量: CSHARE_MASTER / CSHARE_TOKEN 可省去每次传 --master / --token
`, proto.Version)
}
