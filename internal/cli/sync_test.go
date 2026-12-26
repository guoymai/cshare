package cli

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestSyncPatternMatches(t *testing.T) {
	cases := []struct {
		pat, rel, base string
		want           bool
	}{
		{".repos", ".repos", ".repos", true},
		{".repos", "apps/.repos", ".repos", true},
		{"*.log", "logs/app.log", "app.log", true},
		{"*.log", "logs/app.txt", "app.txt", false},
		{"apps/*/dist", "apps/web/dist", "dist", true},
		{"apps/*/dist", "apps/web/src", "src", false},
		{"docs/build/**", "docs/build", "build", true},
		{"docs/build/**", "docs/build/a/b.html", "b.html", true},
		{"docs/build/**", "docs/other", "other", false},
		{"**/foo.txt", "a/b/foo.txt", "foo.txt", true},
		{"**/a/b.txt", "x/a/b.txt", "b.txt", true},
		{"**/a/b.txt", "x/c/b.txt", "b.txt", false},
	}
	for _, c := range cases {
		if got := syncPatternMatches(c.pat, c.rel, c.base); got != c.want {
			t.Errorf("syncPatternMatches(%q, %q, %q) = %v, want %v", c.pat, c.rel, c.base, got, c.want)
		}
	}
}

func TestPackDirExcludes(t *testing.T) {
	dir := t.TempDir()
	files := []string{
		"src/main.c",
		"src/app.log",
		".repos/mirror/a.txt",
		"apps/web/dist/index.html",
		"apps/docs/dist/index.html",
		"docs/build/page.html",
		"node_modules/pkg/index.js",
		".cshareignore",
	}
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x-"+f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// .cshareignore excludes .repos and the web dist; extra --exclude adds
	// docs/build/**, *.log and a redundant trailing-slash path.
	if err := os.WriteFile(filepath.Join(dir, ".cshareignore"), []byte("# comment\n.repos\napps/web/dist\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, _, n, err := packDir(dir, []string{"docs/build/**", "*.log", "apps/web/dist/"})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var got []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			got = append(got, h.Name)
		}
	}
	sort.Strings(got)
	want := []string{
		"apps/docs/dist/index.html", // docs build stays (only web dist excluded)
		"src/main.c",
	}
	if len(got) != len(want) {
		t.Fatalf("packed files = %v, want %v (n=%d)", got, want, n)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("packed files = %v, want %v", got, want)
		}
	}
	if n != len(want) {
		t.Fatalf("file count = %d, want %d", n, len(want))
	}
}

func TestLoadSyncExcludesRejectsBadPattern(t *testing.T) {
	dir := t.TempDir()
	if _, err := loadSyncExcludes(dir, []string{"apps/[bad"}); err == nil {
		t.Fatal("bad glob pattern should be rejected")
	}
}

func TestTopLevelSummary(t *testing.T) {
	got := topLevelSummary(map[string]int64{
		".repos": 222 << 20,
		"apps":   100 << 20,
		"docs":   1 << 20,
	})
	if got == "" {
		t.Fatal("empty summary")
	}
	// Largest entry must be listed first.
	if wantPrefix := ".repos "; len(got) < len(wantPrefix) || got[:len(wantPrefix)] != wantPrefix {
		t.Fatalf("summary = %q, want prefix %q", got, wantPrefix)
	}
}
