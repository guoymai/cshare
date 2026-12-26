package agent

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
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
	toolchainProbeEvery   = 60 * time.Second
	toolchainInstallTTL   = 20 * time.Minute
	toolchainMaxArchive   = 512 << 20 // 512 MiB safety cap
	toolchainProgThrottle = 700 * time.Millisecond
)

type installState struct {
	pct int
}

// tcManager detects installed toolchains on this node and can bootstrap the
// ones cshare knows how to install (currently the C compiler via zig).
type tcManager struct {
	toolsDir string // <workdir>/tools
	binDir   string // <workdir>/tools/bin (prepended to task PATH)
	logf     func(string, ...any)

	mu         sync.Mutex
	cached     []proto.Toolchain
	installing map[string]*installState
	errs       map[string]string
	seen       map[string]bool
	queue      chan string
	lastProg   time.Time
}

func newTCManager(workDir string, logf func(string, ...any)) *tcManager {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tools := filepath.Join(workDir, "tools")
	return &tcManager{
		toolsDir:   tools,
		binDir:     filepath.Join(tools, "bin"),
		logf:       logf,
		installing: map[string]*installState{},
		errs:       map[string]string{},
		seen:       map[string]bool{},
		queue:      make(chan string, 8),
	}
}

// ensureDirs makes the managed tool directories.
func (m *tcManager) ensureDirs() error {
	if err := os.MkdirAll(m.binDir, 0o755); err != nil {
		return err
	}
	return nil
}

// --- probing -------------------------------------------------------------

// probe searches the managed bin dir first, then the process PATH.
func (m *tcManager) probe() []proto.Toolchain {
	defs := toolchain.Catalog()
	out := make([]proto.Toolchain, 0, len(defs))
	for _, def := range defs {
		tc := proto.Toolchain{
			ID:          def.ID,
			Name:        def.Name,
			Installable: toolchain.AutoInstallSupported(def.ID, runtime.GOOS, runtime.GOARCH),
		}
		for _, bin := range def.Bins {
			p := m.findBinary(bin, true)
			if p == "" {
				continue
			}
			ver, ok := probeVersion(p, def.VersionArgs)
			if !ok {
				// Stub or broken wrapper (e.g. macOS /usr/bin/cc without
				// Xcode CLT): treat as missing and keep looking.
				continue
			}
			tc.Installed = true
			tc.Path = p
			tc.Version = ver
			tc.Managed = withinDir(m.toolsDir, p)
			break
		}
		out = append(out, tc)
	}
	return out
}

// findBinary locates name in the managed bin dir (when includeManaged) and
// the process PATH. Returns "" when not found.
func (m *tcManager) findBinary(name string, includeManaged bool) string {
	var dirs []string
	if includeManaged {
		dirs = append(dirs, m.binDir)
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, toolExtraDirs()...)
	seenDir := map[string]bool{}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if seenDir[d] {
			continue
		}
		seenDir[d] = true
		if p := findBinaryInDir(d, name); p != "" {
			return p
		}
	}
	return ""
}

func findBinaryInDir(dir, name string) string {
	var names []string
	if runtime.GOOS == "windows" {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") || strings.HasSuffix(lower, ".com") {
			names = []string{name}
		} else {
			exts := strings.Split(os.Getenv("PATHEXT"), ";")
			var clean []string
			for _, e := range exts {
				e = strings.TrimSpace(e)
				if e != "" {
					clean = append(clean, strings.ToLower(e))
				}
			}
			if len(clean) == 0 {
				clean = []string{".com", ".exe", ".bat", ".cmd"}
			}
			// Prefer .exe/.cmd in a predictable order so a shim .cmd is found.
			order := []string{".cmd", ".exe", ".bat", ".com"}
			for _, want := range order {
				for _, e := range clean {
					if e == want {
						names = append(names, name+e)
					}
				}
			}
			for _, e := range clean {
				found := false
				for _, o := range order {
					if e == o {
						found = true
					}
				}
				if !found {
					names = append(names, name+e)
				}
			}
		}
	} else {
		names = []string{name}
	}
	for _, n := range names {
		p := filepath.Join(dir, n)
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
			continue
		}
		return p
	}
	return ""
}

func probeVersion(path string, args []string) (string, bool) {
	if len(args) == 0 {
		return "", true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	setProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		low := strings.ToLower(text)
		for _, bad := range []string{"xcrun: error", "command not found", "not recognized", "no such file", "不是内部或外部命令"} {
			if strings.Contains(low, bad) || strings.Contains(text, bad) {
				return "", false
			}
		}
		if text == "" {
			return "", false
		}
	}
	line := firstLine(text)
	if len([]rune(line)) > 96 {
		line = string([]rune(line)[:96]) + "…"
	}
	if line == "" {
		return "", false
	}
	return line, true
}

// --- state exposed to the agent loop --------------------------------------

// refresh re-probes the node and updates the cached snapshot.
func (m *tcManager) refresh() {
	snap := m.probe()
	m.mu.Lock()
	m.cached = snap
	m.mu.Unlock()
}

// snapshot returns the toolchain list to report in register/heartbeat,
// including live install progress and the last install error.
func (m *tcManager) snapshot() []proto.Toolchain {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]proto.Toolchain, 0, len(m.cached)+2)
	for _, tc := range m.cached {
		cp := tc
		if info, ok := m.installing[tc.ID]; ok {
			cp.Installing = true
			cp.Progress = info.pct
			cp.Error = ""
		} else if !tc.Installed {
			if e, ok := m.errs[tc.ID]; ok {
				cp.Error = e
			}
		}
		out = append(out, cp)
	}
	return out
}

// refreshLoop re-probes periodically so tools installed outside cshare show up.
func (m *tcManager) refreshLoop(ctx context.Context) {
	t := time.NewTicker(toolchainProbeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.refresh()
		}
	}
}

// --- install queue ---------------------------------------------------------

// enqueue schedules an installation; duplicates (already queued/installing)
// are ignored.
func (m *tcManager) enqueue(id string) {
	if !toolchain.AutoInstallSupported(id, runtime.GOOS, runtime.GOARCH) {
		return
	}
	m.mu.Lock()
	if m.seen[id] {
		m.mu.Unlock()
		return
	}
	m.seen[id] = true
	m.mu.Unlock()
	select {
	case m.queue <- id:
	default:
		m.mu.Lock()
		delete(m.seen, id)
		m.mu.Unlock()
	}
}

// worker installs queued toolchains one at a time until ctx is canceled.
func (m *tcManager) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-m.queue:
			m.runInstall(ctx, id)
		}
	}
}

func (m *tcManager) runInstall(ctx context.Context, id string) {
	m.mu.Lock()
	m.installing[id] = &installState{}
	delete(m.errs, id)
	m.mu.Unlock()

	// Allow the full download/extract budget even if the task context is not
	// tied to a single request.
	ictx, cancel := context.WithTimeout(ctx, toolchainInstallTTL)
	defer cancel()

	var err error
	switch id {
	case toolchain.C:
		err = m.installZig(ictx)
	default:
		err = fmt.Errorf("工具链 %s 暂不支持自动安装", id)
	}

	m.mu.Lock()
	delete(m.installing, id)
	delete(m.seen, id)
	if err != nil {
		m.errs[id] = err.Error()
	}
	m.mu.Unlock()

	if err != nil {
		m.logf("环境配置失败 [%s]: %v", id, err)
		m.refresh()
		return
	}
	m.refresh()
	m.logf("环境配置完成 [%s]: 已安装到 %s 并加入任务 PATH", id, m.toolsDir)
}

func (m *tcManager) setProgress(id string, pct int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.installing[id]; ok {
		st.pct = pct
	}
}

// --- zig bootstrap ---------------------------------------------------------

func (m *tcManager) installZig(ctx context.Context) error {
	asset, ok := toolchain.ZigRelease(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return fmt.Errorf("当前平台 %s/%s 暂不支持自动安装 C 编译器", runtime.GOOS, runtime.GOARCH)
	}
	if err := m.ensureDirs(); err != nil {
		return err
	}
	target := filepath.Join(m.toolsDir, "zig")
	if p := findBinaryInDir(target, "zig"); p != "" {
		if err := m.installShims(p); err != nil {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(m.toolsDir, 0o755); err != nil {
		return err
	}

	var lastErr error
	for i, src := range asset.Sources {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i > 0 {
			m.logf("尝试备用下载源: %s", src.URL)
		} else {
			m.logf("开始下载 zig (%s)…", src.URL)
		}
		m.setProgress(toolchain.C, 0)
		if err := m.installZigFrom(ctx, target, src); err != nil {
			lastErr = err
			m.logf("下载源失败: %v", err)
			continue
		}
		m.logf("zig 已安装到 %s", target)
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可用的下载源")
	}
	return lastErr
}

// installZigFrom downloads one archive and installs it into target.
func (m *tcManager) installZigFrom(ctx context.Context, target string, src toolchain.ZigSource) error {
	tmpArc := filepath.Join(m.toolsDir, ".download-zig."+src.Ext)
	_ = os.Remove(tmpArc)
	defer os.Remove(tmpArc)
	if err := m.download(ctx, src.URL, tmpArc, toolchain.C); err != nil {
		return fmt.Errorf("下载失败: %w", err)
	}

	// Extract into a temp dir, then move the directory containing zig into place.
	tmpDir, err := os.MkdirTemp(m.toolsDir, ".extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	switch src.Ext {
	case "zip":
		if err := unzipTo(tmpArc, tmpDir); err != nil {
			return fmt.Errorf("解压失败: %w", err)
		}
	case "tgz":
		if err := untarGZTo(tmpArc, tmpDir); err != nil {
			return fmt.Errorf("解压失败: %w", err)
		}
	default:
		if err := untarXZ(ctx, tmpArc, tmpDir); err != nil {
			return fmt.Errorf("解压失败: %w", err)
		}
	}
	root, zigBin, err := findZigRoot(tmpDir)
	if err != nil {
		return err
	}
	_ = os.RemoveAll(target)
	if err := os.Rename(root, target); err != nil {
		return fmt.Errorf("放置 zig 失败: %w", err)
	}
	zigPath := filepath.Join(target, filepath.Base(zigBin))
	if err := m.installShims(zigPath); err != nil {
		return err
	}
	return nil
}

// download fetches url into dst, updating toolchain install progress.
func (m *tcManager) download(ctx context.Context, url, dst, tcID string) error {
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
	if resp.ContentLength > toolchainMaxArchive {
		return fmt.Errorf("压缩包过大 (%d MB)", resp.ContentLength>>20)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	pr := &progressReader{r: resp.Body, total: resp.ContentLength, m: m, id: tcID, max: toolchainMaxArchive}
	if _, err := io.Copy(f, pr); err != nil {
		return err
	}
	m.setProgress(tcID, 100)
	return f.Close()
}

type progressReader struct {
	r     io.Reader
	total int64
	done  int64
	max   int64
	m     *tcManager
	id    string
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.done += int64(n)
		if p.done > p.max {
			return n, fmt.Errorf("下载内容超过大小上限")
		}
		if p.total > 0 {
			pct := int(p.done * 100 / p.total)
			if pct > 99 {
				pct = 99
			}
			if pct > 0 {
				p.m.setProgressThrottled(p.id, pct)
			}
		}
	}
	return n, err
}

func (m *tcManager) setProgressThrottled(id string, pct int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if now.Sub(m.lastProg) < toolchainProgThrottle && pct < 100 {
		return
	}
	m.lastProg = now
	if st, ok := m.installing[id]; ok {
		st.pct = pct
	}
}

func unzipTo(archive, dst string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	cleanDst := filepath.Clean(dst) + string(os.PathSeparator)
	var total int64
	for _, f := range zr.File {
		target := filepath.Join(dst, f.Name)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), cleanDst) && filepath.Clean(target) != filepath.Clean(dst) {
			return fmt.Errorf("非法路径 %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode().Perm()|0o200)
		if err != nil {
			rc.Close()
			return err
		}
		n, err := io.Copy(out, io.LimitReader(rc, 1<<40))
		rc.Close()
		cerr := out.Close()
		if err != nil {
			return err
		}
		if cerr != nil {
			return cerr
		}
		total += n
	}
	return nil
}

func untarGZTo(archive, dst string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanDst := filepath.Clean(dst) + string(os.PathSeparator)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(hdr.Name)
		target := filepath.Join(dst, name)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), cleanDst) && filepath.Clean(target) != filepath.Clean(dst) {
			return fmt.Errorf("非法路径 %q", hdr.Name)
		}
		mode := hdr.FileInfo().Mode()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			perm := mode.Perm()
			if perm == 0 {
				perm = 0o644
			}
			// npm tarballs mark binaries executable; keep that bit.
			perm |= 0o600
			if perm&0o111 != 0 {
				perm |= 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		}
	}
}

func untarXZ(ctx context.Context, archive, dst string) error {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(tctx, "tar", "-xf", archive, "-C", dst)
	setProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("tar -xf: %v %s", err, msg)
	}
	return nil
}

// findZigRoot looks for the directory containing the zig executable inside
// an extracted archive.
func findZigRoot(dir string) (root, zigBin string, err error) {
	zigName := "zig"
	if runtime.GOOS == "windows" {
		zigName = "zig.exe"
	}
	var found string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil || found != "" {
			return nil
		}
		if !d.IsDir() && strings.EqualFold(d.Name(), zigName) && (d.Type()&os.ModeSymlink == 0 || runtime.GOOS != "windows") {
			found = path
		}
		return nil
	})
	if found == "" {
		return "", "", fmt.Errorf("压缩包内未找到 %s 可执行文件", zigName)
	}
	return filepath.Dir(found), found, nil
}

// installShims creates small wrappers in tools/bin so tasks can call `zig`
// (and `cc`/`gcc`/`clang` when the machine has no system C compiler).
func (m *tcManager) installShims(zigPath string) error {
	if err := os.MkdirAll(m.binDir, 0o755); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		rel, err := filepath.Rel(m.binDir, zigPath)
		if err != nil {
			return err
		}
		writeCmd := func(name, args string) error {
			body := "@echo off\r\n\"%~dp0" + rel + "\" " + args + "%*\r\n"
			return os.WriteFile(filepath.Join(m.binDir, name+".cmd"), []byte(body), 0o644)
		}
		if err := writeCmd("zig", ""); err != nil {
			return err
		}
		// Provide cc/gcc/clang aliases only if the machine lacks a real compiler,
		// so we never shadow an existing MSVC/mingw toolchain.
		hasSystem := m.findBinary("cc", false) != "" || m.findBinary("gcc", false) != "" || m.findBinary("clang", false) != "" || m.findBinary("cl", false) != ""
		if !hasSystem {
			for _, name := range []string{"cc", "gcc", "clang"} {
				if err := writeCmd(name, "cc "); err != nil {
					return err
				}
			}
		}
		return nil
	}
	esc := escapeShellDoubleQuoted(zigPath)
	writeSh := func(name, args string) error {
		body := "#!/bin/sh\nexec \"" + esc + "\" " + args + "\"$@\"\n"
		return os.WriteFile(filepath.Join(m.binDir, name), []byte(body), 0o755)
	}
	if err := writeSh("zig", ""); err != nil {
		return err
	}
	hasSystem := m.findBinary("cc", false) != "" || m.findBinary("gcc", false) != "" || m.findBinary("clang", false) != ""
	if !hasSystem {
		for _, name := range []string{"cc", "gcc", "clang"} {
			if err := writeSh(name, "cc "); err != nil {
				return err
			}
		}
	}
	return nil
}

func escapeShellDoubleQuoted(s string) string {
	r := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\`")
	return r.Replace(s)
}

// toolExtraDirs returns common toolchain locations that GUI-launched agents
// (macOS menu-bar app, launchd) often lack in PATH: Homebrew, ~/.local/bin,
// ~/go/bin and ~/.cargo/bin.
func toolExtraDirs() []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	cand := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cand = append(cand,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, "go", "bin"),
		)
	}
	var out []string
	for _, d := range cand {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// sortedPending is a small helper for deterministic ordering.
func sortedPending(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
