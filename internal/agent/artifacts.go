package agent

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxArtifactFileBytes  = 256 << 20
	maxArtifactTotalBytes = 512 << 20
)

// limitedBuffer keeps at most limit bytes and records truncation.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		if len(p) > remain {
			b.buf.Write(p[:remain])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	s := b.buf.String()
	if b.truncated {
		s += "\n…(输出超过 1MB，已截断)"
	}
	return s
}

// storedArtifactExts are file extensions whose content is already compressed;
// zipping them with Deflate wastes CPU for no size win, so they are stored.
var storedArtifactExts = map[string]bool{
	".zip": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true, ".zst": true,
	".7z": true, ".rar": true, ".apk": true, ".jar": true, ".wasm": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".avif": true, ".heic": true,
	".mp3": true, ".aac": true, ".ogg": true, ".opus": true, ".flac": true,
	".mp4": true, ".mov": true, ".mkv": true, ".avi": true, ".webm": true,
	".woff": true, ".woff2": true,
}

// packArtifacts collects files matching the glob patterns (relative to cwd,
// directories are walked recursively) and writes them into a zip stored at a
// temp file under tmpDir. Files are streamed into the zip one by one (never
// buffered whole in memory) and read back from disk by the uploader. It
// returns the zip path (empty when nothing matched), the file list and the
// zip size.
func packArtifacts(cwd string, patterns []string, tmpDir string) (zipPath string, files []string, size int64, err error) {
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return "", nil, 0, err
	}
	f, err := os.CreateTemp(tmpDir, "artifacts-*.zip")
	if err != nil {
		return "", nil, 0, err
	}
	zipPath = f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(zipPath)
	}

	zw := zip.NewWriter(f)
	// BestSpeed cuts node-side compression CPU; artifacts are transferred over
	// LAN so shaving milliseconds here is more valuable than squeezing bytes.
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestSpeed)
	})

	seen := map[string]bool{}
	var total int64

	addFile := func(abs string) error {
		rel, err := filepath.Rel(cwd, abs)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == ".." || strings.HasPrefix(rel, "../") || seen[rel] {
			return nil
		}
		st, err := os.Stat(abs)
		if err != nil || !st.Mode().IsRegular() {
			return nil
		}
		if st.Size() > maxArtifactFileBytes {
			return fmt.Errorf("artifact too large: %s (%d bytes)", rel, st.Size())
		}
		total += st.Size()
		if total > maxArtifactTotalBytes {
			return fmt.Errorf("artifacts exceed %d MB", maxArtifactTotalBytes>>20)
		}
		src, err := os.Open(abs)
		if err != nil {
			return err
		}
		defer src.Close()
		h, err := zip.FileInfoHeader(st)
		if err != nil {
			return err
		}
		h.Name = rel
		if storedArtifactExts[strings.ToLower(filepath.Ext(rel))] {
			h.Method = zip.Store
		} else {
			h.Method = zip.Deflate
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		if _, err := io.Copy(w, src); err != nil {
			return err
		}
		seen[rel] = true
		files = append(files, rel)
		return nil
	}

	var walkDir func(abs string) error
	walkDir = func(abs string) error {
		entries, err := os.ReadDir(abs)
		if err != nil {
			return err
		}
		for _, e := range entries {
			p := filepath.Join(abs, e.Name())
			st, err := os.Lstat(p)
			if err != nil {
				continue
			}
			if st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if st.IsDir() {
				if err := walkDir(p); err != nil {
					return err
				}
				continue
			}
			if err := addFile(p); err != nil {
				return err
			}
		}
		return nil
	}

	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if filepath.IsAbs(pat) || strings.HasPrefix(pat, "/") || strings.HasPrefix(pat, "\\") {
			cleanup()
			return "", nil, 0, fmt.Errorf("absolute artifact pattern not allowed: %s", pat)
		}
		pat = filepath.FromSlash(pat)
		matches, err := filepath.Glob(filepath.Join(cwd, pat))
		if err != nil {
			cleanup()
			return "", nil, 0, fmt.Errorf("bad pattern %q: %w", pat, err)
		}
		for _, m := range matches {
			if !withinDir(cwd, m) {
				continue
			}
			st, err := os.Lstat(m)
			if err != nil || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if st.IsDir() {
				if err := walkDir(m); err != nil {
					cleanup()
					return "", nil, 0, err
				}
				continue
			}
			if err := addFile(m); err != nil {
				cleanup()
				return "", nil, 0, err
			}
		}
	}
	if len(files) == 0 {
		cleanup()
		return "", nil, 0, nil
	}
	if err := zw.Close(); err != nil {
		cleanup()
		return "", nil, 0, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(zipPath)
		return "", nil, 0, err
	}
	st, err := os.Stat(zipPath)
	if err != nil {
		_ = os.Remove(zipPath)
		return "", nil, 0, err
	}
	sort.Strings(files)
	return zipPath, files, st.Size(), nil
}
