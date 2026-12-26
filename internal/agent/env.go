package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"cshare/internal/proto"
	"cshare/internal/toolchain"
)

const (
	envMarkerName     = "cshare-env.json"
	envMaxArchive     = 768 << 20 // safety cap for downloaded archives
	envInstallTimeout = 15 * time.Minute
)

// envMarker is written into an installed environment root so it can be
// rediscovered after a restart.
type envMarker struct {
	Key      string   `json:"key"`
	ID       string   `json:"id"`
	Version  string   `json:"version"`
	PathDirs []string `json:"path_dirs"`
}

// envCall tracks an in-flight install so concurrent tasks wait for one
// download instead of racing.
type envCall struct {
	done chan struct{}
	err  error
}

// envManager keeps portable environment packages (node / python / zig) under
// <workdir>/envs/<key>/ and installs them on demand. A node needs no
// pre-installed runtime: the task only declares what it needs and the package
// is downloaded once, cached and prepended to PATH for that task.
type envManager struct {
	root    string // <workdir>/envs
	logf    func(string, ...any)
	resolve func(spec string) (toolchain.EnvAsset, error)

	mu     sync.Mutex
	states map[string]*proto.EnvInfo // key -> state
	calls  map[string]*envCall       // key -> in-flight install
}

func newEnvManager(workDir string, logf func(string, ...any)) *envManager {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	m := &envManager{
		root: filepath.Join(workDir, "envs"),
		logf: logf,
		resolve: func(spec string) (toolchain.EnvAsset, error) {
			return toolchain.ResolveEnv(spec, runtime.GOOS, runtime.GOARCH)
		},
		states: map[string]*proto.EnvInfo{},
		calls:  map[string]*envCall{},
	}
	m.scan()
	return m
}

// scan rediscovers already-installed environments from their marker files.
func (m *envManager) scan() {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(m.root, e.Name())
		b, err := os.ReadFile(filepath.Join(dir, envMarkerName))
		if err != nil {
			continue
		}
		var mk envMarker
		if json.Unmarshal(b, &mk) != nil || mk.Key == "" {
			continue
		}
		if !toolchain.KnownEnvID(mk.ID) {
			continue
		}
		m.states[mk.Key] = &proto.EnvInfo{
			Key:       mk.Key,
			ID:        mk.ID,
			Version:   mk.Version,
			Installed: true,
			Progress:  100,
		}
	}
}

// list returns the state of every environment package known on this node.
func (m *envManager) list() []proto.EnvInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]proto.EnvInfo, 0, len(m.states))
	for _, st := range m.states {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (m *envManager) setProgress(key string, pct int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.states[key]; ok && st.Installing {
		if pct > 99 {
			pct = 99
		}
		if pct > st.Progress {
			st.Progress = pct
		}
	}
}

// ensure resolves spec, installs the package if missing and returns the
// directories to prepend to PATH. Concurrent callers for the same package
// share a single download.
func (m *envManager) ensure(ctx context.Context, spec string) ([]string, error) {
	if m.resolve == nil {
		return nil, fmt.Errorf("env manager has no resolver")
	}
	asset, err := m.resolve(spec)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(m.root, asset.Key)

	m.mu.Lock()
	if st, ok := m.states[asset.Key]; ok && st.Installed {
		m.mu.Unlock()
		return asset.Paths(dir), nil
	}
	if call, ok := m.calls[asset.Key]; ok {
		m.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			return asset.Paths(dir), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &envCall{done: make(chan struct{})}
	m.calls[asset.Key] = call
	st := m.states[asset.Key]
	if st == nil {
		st = &proto.EnvInfo{Key: asset.Key, ID: asset.ID, Version: asset.Version}
		m.states[asset.Key] = st
	}
	st.Installing = true
	st.Progress = 0
	st.Error = ""
	m.mu.Unlock()

	// The install is shared between tasks, so a single caller's cancellation
	// must not abort the download for everyone else.
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), envInstallTimeout)
	iErr := m.install(ictx, asset, dir)
	cancel()

	m.mu.Lock()
	delete(m.calls, asset.Key)
	st.Installing = false
	if iErr != nil {
		st.Error = iErr.Error()
		st.Progress = 0
		call.err = iErr
	} else {
		st.Installed = true
		st.Progress = 100
		st.Error = ""
	}
	close(call.done)
	m.mu.Unlock()

	if iErr != nil {
		return nil, iErr
	}
	return asset.Paths(dir), nil
}

// install downloads and extracts asset into dir, trying each source in order.
func (m *envManager) install(ctx context.Context, asset toolchain.EnvAsset, dir string) error {
	if err := os.MkdirAll(m.root, 0o755); err != nil {
		return err
	}
	m.logf("准备便携环境 %s（%s %s）…", asset.Key, asset.ID, asset.Version)
	var lastErr error
	for i, src := range asset.Sources {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i > 0 {
			m.logf("环境包 %s 改用备用下载源: %s", asset.Key, src.URL)
		}
		if err := m.installFrom(ctx, asset, src, dir); err != nil {
			lastErr = err
			m.logf("环境包 %s 下载源失败: %v", asset.Key, err)
			continue
		}
		m.logf("便携环境 %s 就绪（%s）", asset.Key, dir)
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可用的下载源")
	}
	return fmt.Errorf("环境包 %s 安装失败: %w", asset.Key, lastErr)
}

func (m *envManager) installFrom(ctx context.Context, asset toolchain.EnvAsset, src toolchain.EnvSource, dir string) error {
	tmpArc := filepath.Join(m.root, ".download-"+asset.Key+"-"+src.Ext)
	_ = os.Remove(tmpArc)
	defer os.Remove(tmpArc)
	if err := m.download(ctx, src.URL, tmpArc, asset.Key); err != nil {
		return fmt.Errorf("下载失败: %w", err)
	}
	m.setProgress(asset.Key, 92)

	tmpDir, err := os.MkdirTemp(m.root, ".extract-"+asset.Key+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	switch src.Ext {
	case "zip":
		if err := unzipTo(tmpArc, tmpDir); err != nil {
			return fmt.Errorf("解压失败: %w", err)
		}
	case "tar.gz", "tgz":
		if err := untarGZTo(tmpArc, tmpDir); err != nil {
			return fmt.Errorf("解压失败: %w", err)
		}
	default:
		return fmt.Errorf("不支持的压缩格式 %q", src.Ext)
	}
	m.setProgress(asset.Key, 97)

	root, err := singleRoot(tmpDir)
	if err != nil {
		return err
	}
	if err := verifyEnv(asset, root); err != nil {
		return err
	}
	mk, _ := json.Marshal(envMarker{
		Key: asset.Key, ID: asset.ID, Version: asset.Version, PathDirs: asset.PathDirs,
	})
	if err := os.WriteFile(filepath.Join(root, envMarkerName), mk, 0o644); err != nil {
		return err
	}
	_ = os.RemoveAll(dir)
	if err := os.Rename(root, dir); err != nil {
		return fmt.Errorf("放置环境失败: %w", err)
	}
	return nil
}

// singleRoot strips a lone top-level directory from an extracted archive
// (node-vX/, python/, package/ …). Archives without one are used as-is.
func singleRoot(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var dirs []string
	files := 0
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		} else {
			files++
		}
	}
	if len(dirs) == 1 && files == 0 {
		return filepath.Join(dir, dirs[0]), nil
	}
	return dir, nil
}

func verifyEnv(asset toolchain.EnvAsset, root string) error {
	dirs := asset.Paths(root)
	for _, bin := range asset.Bins {
		found := false
		for _, d := range dirs {
			if p := findBinaryInDir(d, bin); p != "" {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("环境包 %s 中缺少可执行文件 %s", asset.Key, bin)
		}
	}
	return nil
}

func (m *envManager) download(ctx context.Context, url, dst, key string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "cshare/"+proto.Version)
	cli := &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   20 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > envMaxArchive {
		return fmt.Errorf("压缩包过大 (%d MB)", resp.ContentLength>>20)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	pr := &envProgressReader{r: resp.Body, total: resp.ContentLength, m: m, key: key}
	if _, err := io.Copy(f, pr); err != nil {
		return err
	}
	return f.Close()
}

type envProgressReader struct {
	r      io.Reader
	total  int64
	done   int64
	m      *envManager
	key    string
	lastPC int
}

func (p *envProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.done += int64(n)
		if p.done > envMaxArchive {
			return n, fmt.Errorf("下载内容超过大小上限")
		}
		if p.total > 0 {
			pct := int(p.done * 90 / p.total) // download covers 0..90%
			if pct > 90 {
				pct = 90
			}
			if pct != p.lastPC {
				p.lastPC = pct
				p.m.setProgress(p.key, pct)
			}
		}
	}
	return n, err
}
