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
	"cshare/internal/discovery"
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
	case "retry":
		err = cli.CmdRetry(ctx, os.Args[2:])
	case "upgrade":
		err = cli.CmdUpgrade(ctx, os.Args[2:])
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
	slots := fs.Int("slots", 0, "本机节点最大并发槽位（0 = 自动：等于核数，默认全部参与；可在控制台勾选启用）")
	work := fs.String("work", "", "本机节点工作目录（默认 ~/.cshare/agent）")
	quiet := fs.Bool("quiet", false, "不打印日志")
	discover := fs.Bool("discover", true, "局域网 UDP 自动发现（agent 可零配置自动加入；--discover=false 关闭）")
	discoverToken := fs.Bool("discover-token", true, "发现应答中携带集群口令，便于自动加入（局域网明文，可 --discover-token=false 关闭）")
	discoverPort := fs.Int("discover-port", discovery.Port(), "自动发现 UDP 端口（默认 7978；也可用环境变量 CSHARE_DISCOVER_PORT）")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printMasterUsage()
			return nil
		}
		return err
	}
	srv, err := master.New(master.Config{
		Listen:        *listen,
		Token:         *token,
		DataDir:       *data,
		Logf:          timeLogf(*quiet),
		Worker:        *worker,
		AgentName:     *name,
		Slots:         *slots,
		WorkDir:       *work,
		Discover:      *discover,
		DiscoverToken: *discoverToken,
		DiscoverPort:  *discoverPort,
	})
	if err != nil {
		return err
	}
	return srv.Run(ctx)
}

func cmdAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	masterURL := fs.String("master", envOr("CSHARE_MASTER", ""), "master 地址（默认 $CSHARE_MASTER；留空则局域网自动发现 master 并加入）")
	token := fs.String("token", envOr("CSHARE_TOKEN", ""), "集群口令（默认 $CSHARE_TOKEN；自动发现时采用发现应答中的口令）")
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
  --slots N          本机最大并发槽位（0 = 自动：等于核数，默认全部参与；控制台可勾选启用）
  --work DIR         本机节点工作目录（默认 ~/.cshare/agent）
  --quiet            不打印日志
  --discover         局域网 UDP 自动发现 + 自动选举 leader（默认 true；--discover=false 关闭，本机直接当独立 leader）
  --discover-token   发现应答包含集群口令，便于自动加入（默认 true；局域网明文，可 --discover-token=false 关闭）
  --discover-port N  自动发现 UDP 端口（默认 7978；也可用环境变量 CSHARE_DISCOVER_PORT）

每台机器都运行 cshare master：局域网内自动选出一个 leader（其余 master 自动成为 follower，
把本机算力接入 leader；本机看板显示全局状态，仍可勾选本机算力槽位）。leader 掉线会自动重选。
`)
}

func printAgentUsage() {
	fmt.Print(`用法: cshare agent [--master http://<master-ip>:7979] [选项]

把当前这台机器加入集群，成为工作节点。用它的全部空闲 CPU 核执行任务。
不传 --master（也没有 $CSHARE_MASTER）时：自动在局域网内发现 master（UDP 7978）并加入；
未传 --token 时自动采用发现应答中的集群口令 —— 零配置自动加入。

选项:
  --master URL      master 地址（默认 $CSHARE_MASTER；留空 = 自动发现）
  --token TOKEN     集群口令（默认 $CSHARE_TOKEN；自动发现时自动获取）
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
  cshare retry  <job-id> [--retry N]   重新提交某批次里失败/超时的子任务
  cshare upgrade [--from-dir dist]     发布新版本包并让各平台节点自升级（重启后自动清理旧备份）
  cshare upgrade --check               查看各节点版本与升级状态
  cshare version

自动发现 / 自动选举（零配置，UDP 7978）:
  每台机器都运行 cshare master（不需要区分主从，也不用单独跑 agent）：
    - 局域网内所有 master 互相发现，自动选出一个 leader 做统一调度；
    - 其余 master 自动成为 follower：把本机算力接入 leader，本机看板代理显示全局状态，
      仍可在本机控制台勾选本机参与调度的 CPU 槽位；
    - leader 掉线后，存活 master 中按规则自动重选新 leader；
    - 任意一台机器的 cshare run / status / jobs / nodes / cancel 都可用（自动走 leader）。
    cshare agent 仍保留：适合不想跑 master 的纯工作节点（自动发现 leader 并加入）。
  master 侧: --discover=false 关闭发现/选举（本机即独立 leader）；--discover-token=false 应答不带口令；
  --discover-port 改 UDP 端口。

典型部署（每台机器都跑同样的命令）:
  Mac:        cshare master --name mac-mini          # 或直接双击 cshare-topbar.app
  Windows:    cshare.exe master --name win-pc
  Linux:      cshare-linux-amd64 master --name linux-box
  （加 --token mysecret 可开启口令校验；不加即局域网开放模式）

提交一个任务:
  cshare run --token mysecret --sync . --pool arm64 -- make -j4
  cshare run --token mysecret -- go version
  cshare run --token mysecret --items c_files.txt --sync . --pool darwin-arm64 \
      --artifact "build/*.o" --collect ./out -- 'cc -c -O2 {item} -o build/{item}.o'

环境变量: CSHARE_MASTER / CSHARE_TOKEN 可省去每次传 --master / --token
`, proto.Version)
}
