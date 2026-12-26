package toolchain

import (
	"strings"
	"testing"
)

func TestParseEnvSpec(t *testing.T) {
	cases := []struct {
		in, id, want string
		ok           bool
	}{
		{"node", Node, "", true},
		{"node@22", Node, "22", true},
		{"node@22.12.0", Node, "22.12.0", true},
		{"NODE@20", Node, "20", true},
		{" python@3.12 ", Python, "3.12", true},
		{"zig", Zig, "", true},
		{"zig@0.14.0-dev.2456", Zig, "0.14.0-dev.2456", true},
		{"ruby@3", "", "", false},
		{"@22", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		id, want, err := ParseEnvSpec(c.in)
		if c.ok != (err == nil) {
			t.Errorf("ParseEnvSpec(%q) err=%v, want ok=%v", c.in, err, c.ok)
			continue
		}
		if id != c.id || want != c.want {
			t.Errorf("ParseEnvSpec(%q) = (%q, %q), want (%q, %q)", c.in, id, want, c.id, c.want)
		}
	}
}

func TestResolveNodeEnv(t *testing.T) {
	a, err := ResolveEnv("node@22", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if a.Key != "node-22.12.0" || a.Version != "22.12.0" || a.ID != Node {
		t.Fatalf("unexpected asset: %+v", a)
	}
	if len(a.Sources) != 2 || !strings.HasSuffix(a.Sources[0].URL, "/node/v22.12.0/node-v22.12.0-darwin-arm64.tar.gz") {
		t.Fatalf("unexpected sources: %+v", a.Sources)
	}
	if !strings.Contains(a.Sources[0].URL, "npmmirror.com") || !strings.Contains(a.Sources[1].URL, "nodejs.org") {
		t.Fatalf("sources should prefer mirror then official: %+v", a.Sources)
	}
	if len(a.PathDirs) != 1 || a.PathDirs[0] != "bin" {
		t.Fatalf("path dirs: %v", a.PathDirs)
	}

	w, err := ResolveEnv("node", "windows", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if w.Version != defaultNodeVersion || w.Sources[0].Ext != "zip" {
		t.Fatalf("windows node asset: %+v", w)
	}
	if !strings.HasSuffix(w.Sources[0].URL, "/node-v22.12.0-win-x64.zip") {
		t.Fatalf("windows url: %s", w.Sources[0].URL)
	}
	if len(w.PathDirs) != 1 || w.PathDirs[0] != "." {
		t.Fatalf("windows path dirs: %v", w.PathDirs)
	}
	if len(w.Bins) != 2 || w.Bins[0] != "node.exe" {
		t.Fatalf("windows bins: %v", w.Bins)
	}

	// Older LTS pin on Intel mac.
	old, err := ResolveEnv("node@20", "darwin", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if old.Version != "20.18.1" || !strings.HasSuffix(old.Sources[0].URL, "node-v20.18.1-darwin-x64.tar.gz") {
		t.Fatalf("node@20 darwin-x64: %+v", old.Sources)
	}

	// Node 26 (current) on Apple Silicon.
	newer, err := ResolveEnv("node@26", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if newer.Version != "26.15.1" || !strings.HasSuffix(newer.Sources[0].URL, "/node/v26.15.1/node-v26.15.1-darwin-arm64.tar.gz") {
		t.Fatalf("node@26: %+v", newer)
	}

	if _, err := ResolveEnv("node@99", "darwin", "arm64"); err == nil {
		t.Fatal("node@99 should fail")
	}
	if _, err := ResolveEnv("node", "windows", "arm64"); err == nil {
		t.Fatal("unsupported platform should fail")
	}
}

func TestResolvePythonEnv(t *testing.T) {
	a, err := ResolveEnv("python@3.12", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if a.Key != "python-3.12.16" || a.Version != "3.12.16" || a.ID != Python {
		t.Fatalf("unexpected asset: %+v", a)
	}
	wantFile := "cpython-3.12.16+20261215-aarch64-apple-darwin-install_only.tar.gz"
	if !strings.HasSuffix(a.Sources[0].URL, wantFile) {
		t.Fatalf("python source: %s", a.Sources[0].URL)
	}
	if !strings.Contains(a.Sources[0].URL, "npmmirror.com") || !strings.Contains(a.Sources[1].URL, "github.com/astral-sh") {
		t.Fatalf("python sources: %+v", a.Sources)
	}
	if len(a.PathDirs) != 1 || a.PathDirs[0] != "bin" || len(a.Bins) != 1 || a.Bins[0] != "python3" {
		t.Fatalf("python layout: dirs=%v bins=%v", a.PathDirs, a.Bins)
	}

	// Default python and major-only prefix.
	def, err := ResolveEnv("python", "windows", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if def.Version != defaultPythonVersion || !strings.HasSuffix(def.Sources[0].URL, "x86_64-pc-windows-msvc-install_only.tar.gz") {
		t.Fatalf("default python: %+v", def)
	}
	if len(def.PathDirs) != 2 || def.PathDirs[0] != "." || def.PathDirs[1] != "Scripts" {
		t.Fatalf("windows python dirs: %v", def.PathDirs)
	}
	if len(def.Bins) != 1 || def.Bins[0] != "python.exe" {
		t.Fatalf("windows python bins: %v", def.Bins)
	}
	any3, err := ResolveEnv("python@3", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if any3.Version != "3.14.11" {
		t.Fatalf("python@3 should pick highest 3.x, got %s", any3.Version)
	}
	if _, err := ResolveEnv("python@2.7", "darwin", "arm64"); err == nil {
		t.Fatal("python@2.7 should fail")
	}
}

func TestResolveZigEnv(t *testing.T) {
	a, err := ResolveEnv("zig", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != Zig || a.Key != "zig-"+zigNPMVersion || a.Version != zigNPMVersion {
		t.Fatalf("zig asset: %+v", a)
	}
	if !strings.Contains(a.Sources[0].URL, "npmmirror.com") || a.Sources[0].Ext != "tar.gz" {
		t.Fatalf("zig sources: %+v", a.Sources)
	}
	if len(a.PathDirs) != 1 || a.PathDirs[0] != "." || a.Bins[0] != "zig" {
		t.Fatalf("zig layout: %v %v", a.PathDirs, a.Bins)
	}
	w, err := ResolveEnv("zig", "windows", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if w.Bins[0] != "zig.exe" {
		t.Fatalf("windows zig bins: %v", w.Bins)
	}
	if _, err := ResolveEnv("zig@0.1.0", "darwin", "arm64"); err == nil {
		t.Fatal("unknown zig version should fail")
	}
}

func TestEnvAssetPaths(t *testing.T) {
	a := EnvAsset{PathDirs: []string{".", "bin", "Scripts"}}
	got := a.Paths("/root")
	if len(got) != 3 || got[0] != "/root" || got[1] != "/root/bin" || got[2] != "/root/Scripts" {
		t.Fatalf("Paths: %v", got)
	}
}
