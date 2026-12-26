package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cshare/internal/proto"
)

var distPlatforms = []struct {
	OS   string
	Arch string
	Name string
}{
	{"darwin", "amd64", "cshare-darwin-amd64"},
	{"darwin", "arm64", "cshare-darwin-arm64"},
	{"windows", "amd64", "cshare-windows-amd64.exe"},
	{"linux", "amd64", "cshare-linux-amd64"},
	{"linux", "arm64", "cshare-linux-arm64"},
}

func printUpgradeUsage() {
	fmt.Print(`用法: cshare upgrade [选项]

把新版本二进制发布到集群 leader，并让各平台节点自行下载、校验、等空闲后替换重启；
升级成功（新版本重新接入集群）后会自动删除节点上的旧版本备份（.bak）。

首次使用（节点还是旧版本、不认识升级指令）需先手动替换一次，之后即可全自动升级。

选项:
  --from-dir DIR      发布该目录（含 manifest.json 与各平台二进制，通常是 dist/）为升级包
  --publish-only      只发布升级包，不下发升级
  --check             只查看各节点当前版本与升级状态
  --node NAME/ID      只操作指定节点（可重复；默认全部在线节点）
  --pool POOL         只操作该池的节点（如 windows-amd64 / darwin-arm64 / arm64）
  --force             已是目标版本 / 上次失败也重新下发
  --wait              下发后等待升级完成（默认 true）
  --timeout DUR       等待超时（默认 3m）
  --master URL        指定 master（默认自动发现）
  --token TOKEN       集群口令
`)
}

// CmdUpgrade implements `cshare upgrade`.
func CmdUpgrade(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	master := fs.String("master", "", "master 地址（默认自动发现）")
	token := fs.String("token", "", "集群 token")
	fromDir := fs.String("from-dir", "", "发布该目录（含 manifest.json 与各平台二进制，如 dist/）")
	check := fs.Bool("check", false, "只查看各节点版本与升级状态")
	var nodes multiFlag
	fs.Var(&nodes, "node", "只操作指定节点（名称或 ID，可重复）")
	pool := fs.String("pool", "", "只操作该池的节点（如 windows-amd64 / darwin-arm64 / arm64）")
	force := fs.Bool("force", false, "已是最新版本 / 上次失败也重新下发")
	wait := fs.Bool("wait", true, "下发后等待节点完成升级")
	timeout := fs.Duration("timeout", 3*time.Minute, "等待升级完成的超时")
	publishOnly := fs.Bool("publish-only", false, "只发布升级包，不下发升级")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUpgradeUsage()
			return nil
		}
		return fmt.Errorf("参数错误: %w", err)
	}
	c := newClient(mustMaster(*master, *token))

	if *fromDir != "" {
		if err := publishUpgrade(ctx, c, *fromDir); err != nil {
			return err
		}
		if *publishOnly {
			return nil
		}
	}
	if *publishOnly {
		return nil
	}
	if *check {
		return showUpgradeStatus(ctx, c)
	}

	req := proto.UpgradeStartReq{Nodes: []string(nodes), Pool: strings.TrimSpace(*pool), Force: *force}
	var resp proto.UpgradeStartResp
	if err := c.doJSON(ctx, "POST", "/api/upgrade/start", req, &resp, 20*time.Second); err != nil {
		return err
	}
	fmt.Printf("%s 目标版本 v%s：%d 个节点加入升级\n", cyan("↑"), bold(resp.Version), len(resp.Targets))
	for _, t := range resp.Targets {
		fmt.Printf("  %s  v%s → v%s\n", t.Name, t.From, t.To)
	}
	for _, sk := range resp.Skipped {
		fmt.Printf("  %s  %s  跳过：%s\n", dim("·"), sk.Name, sk.Reason)
	}
	if len(resp.Targets) == 0 {
		return nil
	}
	if !*wait {
		return nil
	}
	return waitUpgrade(ctx, c, resp, *timeout)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// loadUpgradeDir reads manifest.json from dir (or builds one from the known
// dist file names when it is missing) and returns the manifest plus the local
// path of every platform binary that exists in dir.
func loadUpgradeDir(dir string) (proto.UpgradeManifest, map[string]string, error) {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return proto.UpgradeManifest{}, nil, fmt.Errorf("--from-dir 目录不可用: %s", dir)
	}
	paths := map[string]string{} // "os-arch" -> local path
	mPath := filepath.Join(dir, "manifest.json")
	var m proto.UpgradeManifest
	if data, err := os.ReadFile(mPath); err == nil {
		if err := json.Unmarshal(data, &m); err != nil {
			return proto.UpgradeManifest{}, nil, fmt.Errorf("解析 %s 失败: %w", mPath, err)
		}
	} else {
		m.Version = proto.Version
		m.Commit = proto.Commit
		m.BuildTime = proto.BuildTime
		for _, p := range distPlatforms {
			path := filepath.Join(dir, p.Name)
			fi, err := os.Stat(path)
			if err != nil || fi.IsDir() {
				continue
			}
			sum, err := fileSHA256(path)
			if err != nil {
				return proto.UpgradeManifest{}, nil, err
			}
			m.Files = append(m.Files, proto.UpgradeFile{
				OS: p.OS, Arch: p.Arch, SHA256: sum, Size: fi.Size(), Name: p.Name,
			})
		}
	}
	if strings.TrimSpace(m.Version) == "" {
		return proto.UpgradeManifest{}, nil, fmt.Errorf("%s 缺少版本号", mPath)
	}
	nameByPlatform := map[string]string{}
	for _, p := range distPlatforms {
		nameByPlatform[p.OS+"-"+p.Arch] = p.Name
	}
	for _, f := range m.Files {
		key := f.OS + "-" + f.Arch
		name := f.Name
		if name == "" {
			name = nameByPlatform[key]
		}
		if name == "" {
			continue
		}
		path := filepath.Join(dir, name)
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
			paths[key] = path
		}
	}
	return m, paths, nil
}

func publishUpgrade(ctx context.Context, c *client, dir string) error {
	m, paths, err := loadUpgradeDir(dir)
	if err != nil {
		return err
	}
	// Only advertise platforms whose binaries are actually present here, so
	// nodes are never told to fetch a missing file.
	files := make([]proto.UpgradeFile, 0, len(m.Files))
	for _, f := range m.Files {
		if _, ok := paths[f.OS+"-"+f.Arch]; ok {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("%s 中没有可发布的平台二进制", dir)
	}
	m.Files = files
	if err := c.doJSON(ctx, "PUT", "/api/upgrades/manifest", m, nil, 15*time.Second); err != nil {
		return err
	}
	fmt.Printf("%s 升级包 v%s（%s）\n", cyan("↑"), bold(m.Version), strings.Join(platformKeys(m.Files), " / "))
	for _, f := range m.Files {
		key := f.OS + "-" + f.Arch
		path := paths[key]
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		if !strings.EqualFold(sum, f.SHA256) {
			return fmt.Errorf("%s 与 manifest 中的 sha256 不一致", path)
		}
		if _, err := c.putFile(ctx, "/api/upgrades/"+m.Version+"/"+f.OS+"/"+f.Arch+"/bin", path, "application/octet-stream", 5*time.Minute); err != nil {
			return fmt.Errorf("上传 %s 失败: %w", path, err)
		}
		fmt.Printf("  ✓ %-7s %s\n", key, dim(humanBytes(int(f.Size))))
	}
	fmt.Printf("  已发布到 leader（v%s）\n", m.Version)
	return nil
}

func platformKeys(files []proto.UpgradeFile) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.OS+"-"+f.Arch)
	}
	sort.Strings(out)
	return out
}

func upgradeStateText(n proto.Node, target string) string {
	if n.Version == target {
		return "已完成 v" + n.Version
	}
	if target == "" {
		return "—"
	}
	if n.Upgrade == nil || n.Upgrade.Version != target {
		return "等待节点接收升级指令"
	}
	switch n.Upgrade.State {
	case proto.UpgradePending:
		return "等待节点接收升级指令"
	case proto.UpgradeDownloading:
		return "下载升级包中"
	case proto.UpgradeVerifying:
		return "校验升级包中"
	case proto.UpgradeWaiting:
		return "已下载并校验，等待运行中的任务结束"
	case proto.UpgradeApplying:
		return "正在替换二进制并重启"
	case proto.UpgradeFailed:
		return "失败: " + n.Upgrade.Error
	case proto.UpgradeDone:
		return "已升级（等待节点重新接入）"
	}
	return n.Upgrade.State
}

func showUpgradeStatus(ctx context.Context, c *client) error {
	var st proto.StateView
	if err := c.doJSON(ctx, "GET", "/api/state", nil, &st, 10*time.Second); err != nil {
		return err
	}
	target := ""
	if st.Upgrade != nil {
		target = st.Upgrade.Version
		fmt.Printf("已发布升级包: %s v%s", bold(st.Upgrade.Version), st.Upgrade.Version)
		if st.Upgrade.Commit != "" {
			fmt.Printf("（%s）", st.Upgrade.Commit)
		}
		fmt.Println()
		if len(st.Upgrade.Binaries) > 0 {
			fmt.Printf("leader 已缓存平台: %s\n", strings.Join(st.Upgrade.Binaries, " / "))
		}
	} else {
		fmt.Println("尚未发布升级包。使用 `cshare upgrade --from-dir dist` 发布并升级。")
	}
	now := st.Now
	rows := make([][]string, 0, len(st.Nodes))
	for _, n := range st.Nodes {
		online := now-n.LastSeen <= onlineWindowMS
		status := upgradeStateText(n, target)
		ver := n.Version
		if ver == "" {
			ver = "—"
		}
		if target != "" && n.Upgrade == nil && online {
			switch proto.CompareVersions(ver, target) {
			case -1:
				status = "可升级 → v" + target
			case 1:
				status = "已高于已发布包 v" + target + "（无需升级）"
			}
		}
		if !online {
			status = dim("离线") + " · " + status
		}
		rows = append(rows, []string{n.Name, n.Pool, "v" + ver, status})
	}
	printTable([]string{"节点", "池", "当前版本", "升级状态"}, rows)
	return nil
}

func waitUpgrade(ctx context.Context, c *client, resp proto.UpgradeStartResp, timeout time.Duration) error {
	target := resp.Version
	wanted := map[string]string{} // node id -> name
	order := make([]string, 0, len(resp.Targets))
	for _, t := range resp.Targets {
		wanted[t.NodeID] = t.Name
		order = append(order, t.NodeID)
	}
	done := map[string]bool{}
	failed := map[string]string{}
	lastText := map[string]string{}
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(700 * time.Millisecond)
	defer tick.Stop()
	fmt.Println("等待节点升级（节点会在完成当前任务后自动重启并重新接入）…")
	for {
		var st proto.StateView
		if err := c.doJSON(ctx, "GET", "/api/state", nil, &st, 10*time.Second); err == nil {
			byID := map[string]proto.Node{}
			for _, n := range st.Nodes {
				byID[n.ID] = n
			}
			for _, id := range order {
				if done[id] || failed[id] != "" {
					continue
				}
				name := wanted[id]
				n, ok := byID[id]
				if !ok {
					continue
				}
				if n.Version == target && (n.Upgrade == nil || n.Upgrade.State == proto.UpgradeDone || n.Upgrade.Version != target) {
					done[id] = true
					fmt.Printf("  %s  %s  %s\n", green("✓"), name, green("已升级到 v"+target))
					continue
				}
				if n.Upgrade != nil && n.Upgrade.Version == target && n.Upgrade.State == proto.UpgradeFailed {
					failed[id] = n.Upgrade.Error
					fmt.Printf("  %s  %s  %s\n", red("✘"), name, red("升级失败: "+n.Upgrade.Error))
					continue
				}
				text := upgradeStateText(n, target)
				if lastText[id] != text {
					lastText[id] = text
					fmt.Printf("  %s  %s  %s（当前 v%s）\n", cyan("·"), name, text, n.Version)
				}
			}
		}
		if len(done)+len(failed) == len(order) {
			break
		}
		if time.Now().After(deadline) {
			var pending []string
			for _, id := range order {
				if !done[id] && failed[id] == "" {
					pending = append(pending, wanted[id])
				}
			}
			var failList []string
			for _, id := range order {
				if failed[id] != "" {
					failList = append(failList, fmt.Sprintf("%s（%s）", wanted[id], failed[id]))
				}
			}
			if len(failList) > 0 {
				return fmt.Errorf("升级未全部成功：失败 %s；超时未完成 %s", strings.Join(failList, ", "), strings.Join(pending, ", "))
			}
			return fmt.Errorf("等待升级超时：%s 尚未完成（可用 cshare upgrade --check 查看进度）", strings.Join(pending, ", "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	if len(failed) > 0 {
		var parts []string
		for _, id := range order {
			if failed[id] != "" {
				parts = append(parts, fmt.Sprintf("%s（%s）", wanted[id], failed[id]))
			}
		}
		return fmt.Errorf("升级失败：%s", strings.Join(parts, ", "))
	}
	fmt.Printf("%s 全部 %d 个节点已升级到 v%s（旧版本备份已自动清理）\n", green("✓"), len(done), target)
	return nil
}
