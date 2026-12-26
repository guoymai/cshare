package agent

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPackArtifactsStreamsToDisk(t *testing.T) {
	cwd := t.TempDir()
	tmpDir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(cwd, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("a.txt", "hello-a")
	mustWrite("sub/b.txt", "hello-b")
	mustWrite("img.png", "\x89PNG\r\n\x1a\nnot-really-compressed")

	zipPath, files, size, err := packArtifacts(cwd, []string{"a.txt", "sub/*.txt", "img.png", "missing*"}, tmpDir)
	if err != nil {
		t.Fatalf("packArtifacts: %v", err)
	}
	if zipPath == "" {
		t.Fatal("expected a zip path")
	}
	defer os.Remove(zipPath)
	if want := []string{"a.txt", "img.png", "sub/b.txt"}; len(files) != len(want) || files[0] != want[0] || files[1] != want[1] || files[2] != want[2] {
		t.Fatalf("files = %v, want %v", files, want)
	}
	st, err := os.Stat(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != size || size == 0 {
		t.Fatalf("size = %d, stat = %d", size, st.Size())
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	got := map[string]string{}
	methods := map[string]uint16{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		buf, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		_ = rc.Close()
		got[f.Name] = string(buf)
		methods[f.Name] = f.Method
	}
	if got["a.txt"] != "hello-a" || got["sub/b.txt"] != "hello-b" {
		t.Fatalf("unexpected contents: %+v", got)
	}
	if methods["a.txt"] != zip.Deflate {
		t.Fatalf("txt method = %d, want deflate", methods["a.txt"])
	}
	if methods["img.png"] != zip.Store {
		t.Fatalf("png method = %d, want store", methods["img.png"])
	}
}

func TestPackArtifactsNoMatchCleansUp(t *testing.T) {
	tmpDir := t.TempDir()
	zipPath, files, size, err := packArtifacts(t.TempDir(), []string{"nope/*"}, tmpDir)
	if err != nil {
		t.Fatalf("packArtifacts: %v", err)
	}
	if zipPath != "" || len(files) != 0 || size != 0 {
		t.Fatalf("expected empty result, got path=%q files=%v size=%d", zipPath, files, size)
	}
	entries, _ := os.ReadDir(tmpDir)
	if len(entries) != 0 {
		t.Fatalf("temp zip leaked: %v", entries)
	}
}
