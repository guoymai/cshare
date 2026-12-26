package agent

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxArtifactFileBytes  = 32 << 20
	maxArtifactTotalBytes = 60 << 20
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

// packArtifacts collects files matching the glob patterns (relative to cwd,
// directories are walked recursively) and packs them into a zip whose entry
// names are relative to cwd.
func packArtifacts(cwd string, patterns []string) ([]byte, []string, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	seen := map[string]bool{}
	var files []string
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
		data, err := os.ReadFile(abs)
		if err != nil {
			return err
		}
		h, err := zip.FileInfoHeader(st)
		if err != nil {
			return err
		}
		h.Name = rel
		h.Method = zip.Deflate
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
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
			return nil, nil, fmt.Errorf("absolute artifact pattern not allowed: %s", pat)
		}
		pat = filepath.FromSlash(pat)
		matches, err := filepath.Glob(filepath.Join(cwd, pat))
		if err != nil {
			return nil, nil, fmt.Errorf("bad pattern %q: %w", pat, err)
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
					return nil, nil, err
				}
				continue
			}
			if err := addFile(m); err != nil {
				return nil, nil, err
			}
		}
	}
	if len(files) == 0 {
		return nil, nil, nil
	}
	if err := zw.Close(); err != nil {
		return nil, nil, err
	}
	sort.Strings(files)
	return buf.Bytes(), files, nil
}
