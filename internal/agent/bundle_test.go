package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func tarGzOf(t *testing.T, entries []struct {
	Name, Body, Link string
	Mode             byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.Name, Mode: 0o644, Size: int64(len(e.Body))}
		if e.Mode == tar.TypeSymlink {
			h.Typeflag = tar.TypeSymlink
			h.Linkname = e.Link
			h.Mode = 0o777
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Symlinks are materialized after all regular entries, so links to files that
// appear later in the archive still work, and links escaping dest are dropped.
func TestExtractTarGzSymlinksSecondPass(t *testing.T) {
	data := tarGzOf(t, []struct {
		Name, Body, Link string
		Mode             byte
	}{
		{Name: "apps/x/link.swift", Mode: tar.TypeSymlink, Link: "../../native/real.swift"},
		{Name: "native/real.swift", Body: "real-content"},
		{Name: "claude/skills", Mode: tar.TypeSymlink, Link: "../skills-dir"},
		{Name: "skills-dir/a.txt", Body: "skill"},
		{Name: "escape", Mode: tar.TypeSymlink, Link: "../../outside"},
	})
	dest := t.TempDir()
	if err := extractTarGz(bytes.NewReader(data), dest); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "apps/x/link.swift")); err != nil || string(b) != "real-content" {
		t.Fatalf("forward link: %q err=%v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "claude/skills/a.txt")); err != nil || string(b) != "skill" {
		t.Fatalf("dir link: %q err=%v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "escape")); err == nil {
		t.Fatal("escaping symlink should not be created")
	}
}

// copyTree must carry linked files and directories into the per-task workspace
// (by symlink, or by copying when symlinks are unavailable).
func TestCopyTreeSymlinks(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "native"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "native/real.swift"), []byte("real-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "apps/x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../native/real.swift", filepath.Join(src, "apps/x/link.swift")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(src, "skills-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "skills-dir/a.txt"), []byte("skill"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../skills-dir", filepath.Join(src, "claude/skills")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "apps/x/link.swift")); err != nil || string(b) != "real-content" {
		t.Fatalf("file link in copy: %q err=%v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "claude/skills/a.txt")); err != nil || string(b) != "skill" {
		t.Fatalf("dir link in copy: %q err=%v", b, err)
	}
}
