package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// bundleManager downloads and caches code bundles on the agent disk.
type bundleManager struct {
	dir     string
	maxKeep int
	cli     *client
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
}

func newBundleManager(dir string, cli *client) *bundleManager {
	return &bundleManager{dir: dir, maxKeep: 8, cli: cli, locks: map[string]*sync.Mutex{}}
}

func (b *bundleManager) lockFor(id string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.locks[id]
	if m == nil {
		m = &sync.Mutex{}
		b.locks[id] = m
	}
	return m
}

// ensure makes sure bundle `id` is extracted locally and returns its directory.
func (b *bundleManager) ensure(ctx context.Context, id string) (string, error) {
	if !isBundleID(id) {
		return "", errors.New("bad bundle id")
	}
	m := b.lockFor(id)
	m.Lock()
	defer m.Unlock()

	dir := filepath.Join(b.dir, id)
	marker := filepath.Join(b.dir, ".ok-"+id)
	if _, err := os.Stat(marker); err == nil {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir, nil
		}
	}
	if b.cli == nil {
		return "", errors.New("no client configured for bundle download")
	}
	// Stream the archive to a temp file on disk instead of holding the whole
	// bundle in memory, then extract straight from that file.
	dlPath := filepath.Join(b.dir, ".dl-"+id+".tgz")
	if _, err := b.cli.getToFile(ctx, "/api/bundles/"+id, 10*time.Minute, dlPath); err != nil {
		return "", err
	}
	defer os.Remove(dlPath)
	f, err := os.Open(dlPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	tmp := dir + ".tmp"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", err
	}
	if err := extractTarGz(f, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("extract bundle: %w", err)
	}
	_ = os.RemoveAll(dir)
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	_ = os.WriteFile(marker, []byte(id), 0o644)
	b.prune(id)
	return dir, nil
}

// prune keeps the most recent maxKeep bundles, never touching fresh ones.
func (b *bundleManager) prune(keepID string) {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	var dirs []item
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keepID || !isBundleID(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, item{e.Name(), info.ModTime()})
	}
	if len(dirs) < b.maxKeep {
		return
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	for _, d := range dirs[b.maxKeep-1:] {
		if time.Since(d.mod) < 10*time.Minute {
			continue // may still be used by a running task
		}
		_ = os.RemoveAll(filepath.Join(b.dir, d.name))
		_ = os.Remove(filepath.Join(b.dir, ".ok-"+d.name))
	}
}

// extractTarGz extracts a .tgz into dest, rejecting path traversal and
// symlinks pointing outside dest. Symlinks are materialized in a second pass
// (after all regular entries exist) and fall back to copying the referenced
// file/dir when the OS refuses to create a symlink (Windows without privilege).
func extractTarGz(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	type pendingLink struct{ target, link string }
	var links []pendingLink
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// Normalize: clean, never absolute, never escaping.
		name := path.Clean("/" + strings.ReplaceAll(h.Name, "\\", "/"))
		name = strings.TrimPrefix(name, "/")
		if name == "" || name == "." {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if !withinDir(dest, target) || target == dest {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			_ = os.MkdirAll(target, 0o755)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(h.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode|0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Only allow relative links that stay inside the bundle.
			ln := strings.ReplaceAll(h.Linkname, "\\", "/")
			if ln == "" || strings.HasPrefix(ln, "/") || filepath.IsAbs(ln) {
				continue
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), filepath.FromSlash(ln)))
			if !withinDir(dest, resolved) {
				continue
			}
			links = append(links, pendingLink{target: target, link: ln})
		}
	}
	for _, l := range links {
		linkOrDeref(dest, l.target, l.link)
	}
	return nil
}

// linkOrDeref materializes target as a symlink to the relative link; if the
// OS refuses (e.g. Windows symlink privilege missing), it copies the already
// extracted file or directory at the resolved location instead.
func linkOrDeref(dest, target, link string) {
	resolved := filepath.Clean(filepath.Join(filepath.Dir(target), filepath.FromSlash(link)))
	if !withinDir(dest, target) || !withinDir(dest, resolved) {
		return
	}
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	_ = os.RemoveAll(target)
	if err := os.Symlink(filepath.FromSlash(link), target); err == nil {
		return
	}
	_ = os.RemoveAll(target) // drop any partial link left by a failed CreateSymbolicLink
	if resolved == target {
		return
	}
	if st, err := os.Stat(resolved); err == nil {
		if st.IsDir() {
			if destOf, err := filepath.EvalSymlinks(resolved); err == nil && withinDir(dest, destOf) {
				_ = copyTree(destOf, target)
			}
			return
		}
		_ = copyFile(resolved, target, st.Mode().Perm())
	}
}

func withinDir(root, target string) bool {
	r, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	t, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// copyTree copies src into dst (regular files, directories, symlinks).
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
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
			_ = os.RemoveAll(target)
			if err := os.Symlink(link, target); err == nil {
				return nil
			}
			// Windows without symlink privilege (or a transient ERROR_INVALID_HANDLE):
			// dereference from the source tree, which is already complete, so the
			// task still sees the linked file/directory contents.
			real, err := filepath.EvalSymlinks(p)
			if err != nil || !withinDir(src, real) {
				return nil
			}
			st, err := os.Stat(real)
			if err != nil {
				return nil
			}
			// A failed CreateSymbolicLink may have left a dangling link at target;
			// remove it before copying the real content in its place.
			_ = os.RemoveAll(target)
			if st.IsDir() {
				return copyTree(real, target)
			}
			return copyFile(real, target, st.Mode().Perm())
		case info.IsDir():
			return os.MkdirAll(target, 0o755)
		case info.Mode().IsRegular():
			return copyFile(p, target, info.Mode().Perm())
		}
		return nil
	})
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm|0o600)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if e := out.Close(); cerr == nil {
		cerr = e
	}
	return cerr
}
