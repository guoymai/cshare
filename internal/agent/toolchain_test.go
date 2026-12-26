package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"cshare/internal/proto"
)

func TestToolchainProbeManagedBin(t *testing.T) {
	work := t.TempDir()
	m := newTCManager(work, nil)
	binDir := filepath.Join(work, "tools", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "cc"), []byte("#!/bin/sh\necho 'cc (cshare test) 1.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.refresh()
	snap := m.snapshot()
	var c *proto.Toolchain
	for i := range snap {
		if snap[i].ID == "c" {
			c = &snap[i]
			break
		}
	}
	if c == nil {
		t.Fatal("catalog should always include the c toolchain")
	}
	if !c.Installed || !c.Managed || !c.Installable {
		t.Fatalf("fake managed cc not detected: %+v", *c)
	}
	if !strings.Contains(c.Version, "cshare test") {
		t.Fatalf("version not probed: %q", c.Version)
	}
	if !withinDir(m.toolsDir, c.Path) {
		t.Fatalf("path %q should be inside tools dir", c.Path)
	}
}

func TestPrependPath(t *testing.T) {
	env := []string{"HOME=/home/u", "Path=C:\\Windows", "FOO=1"}
	out := prependPath(env, "/opt/cshare/tools/bin")
	sep := string(os.PathListSeparator)
	want := "/opt/cshare/tools/bin" + sep + "C:\\Windows"
	found := false
	for _, kv := range out {
		if strings.HasPrefix(strings.ToUpper(kv), "PATH=") {
			found = true
			if kv[5:] != want {
				t.Fatalf("got %q want %q", kv, "PATH="+want)
			}
		}
	}
	if !found {
		t.Fatalf("PATH missing in %v", out)
	}
}

func TestEnqueueUnsupportedIsNoop(t *testing.T) {
	m := newTCManager(t.TempDir(), nil)
	m.enqueue("go")
	if len(m.queue) != 0 {
		t.Fatalf("unsupported toolchain should not be queued")
	}
	if len(m.seen) != 0 {
		t.Fatalf("seen should stay empty")
	}
}

func TestInstallShimsUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix layout test")
	}
	work := t.TempDir()
	m := newTCManager(work, nil)
	zig := filepath.Join(m.toolsDir, "zig-0.13.0", "zig")
	if err := os.MkdirAll(filepath.Dir(zig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zig, []byte("#!/bin/sh\necho zig\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.installShims(zig); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(m.binDir, "zig"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), zig) || !strings.Contains(string(body), `exec "`) {
		t.Fatalf("unexpected zig shim: %s", body)
	}
}

func TestProbeVersionRejectsStub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell stub test")
	}
	dir := t.TempDir()
	stub := filepath.Join(dir, "cc")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 'xcrun: error: invalid active developer path' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if v, ok := probeVersion(stub, []string{"--version"}); ok {
		t.Fatalf("stub should be rejected, got version %q", v)
	}
}
