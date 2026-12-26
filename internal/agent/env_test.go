package agent

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cshare/internal/proto"
	"cshare/internal/toolchain"
)

// makeTarGz builds a .tar.gz in memory. entries maps archive path -> file body;
// files are stored executable (0755) so verifyEnv accepts them on unix.
func makeTarGz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		hdr := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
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

func fakeEnvAsset(url string) toolchain.EnvAsset {
	return toolchain.EnvAsset{
		ID:       "node",
		Version:  "1.0.0",
		Key:      "fake-1.0.0",
		Sources:  []toolchain.EnvSource{{URL: url, Ext: "tar.gz"}},
		PathDirs: []string{"bin"},
		Bins:     []string{"hello"},
	}
}

func TestEnvManagerInstallsAndCaches(t *testing.T) {
	pkg := makeTarGz(t, map[string]string{
		"pkg-1.0.0/bin/hello":  "#!/bin/sh\necho hi\n",
		"pkg-1.0.0/share/data": "x",
	})
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(pkg)
	}))
	defer srv.Close()

	work := t.TempDir()
	m := newEnvManager(work, nil)
	m.resolve = func(string) (toolchain.EnvAsset, error) { return fakeEnvAsset(srv.URL + "/pkg.tar.gz"), nil }

	dirs, err := m.ensure(context.Background(), "fake")
	if err != nil {
		t.Fatal(err)
	}
	wantBin := filepath.Join(work, "envs", "fake-1.0.0", "bin")
	if len(dirs) != 1 || dirs[0] != wantBin {
		t.Fatalf("dirs = %v, want [%s]", dirs, wantBin)
	}
	st, err := os.Stat(filepath.Join(wantBin, "hello"))
	if err != nil || st.IsDir() {
		t.Fatalf("hello not installed: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
		t.Fatalf("hello should be executable, mode=%v", st.Mode())
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	infos := m.list()
	if len(infos) != 1 || !infos[0].Installed || infos[0].Key != "fake-1.0.0" || infos[0].Error != "" {
		t.Fatalf("state = %+v", infos)
	}

	// Second call is served from cache.
	if _, err := m.ensure(context.Background(), "fake"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("cache miss: hits = %d", hits.Load())
	}

	// A fresh manager (agent restart) rediscovers the marker file.
	m2 := newEnvManager(work, nil)
	m2.resolve = func(string) (toolchain.EnvAsset, error) { return fakeEnvAsset(srv.URL + "/pkg.tar.gz"), nil }
	infos = m2.list()
	if len(infos) != 1 || !infos[0].Installed || infos[0].Key != "fake-1.0.0" {
		t.Fatalf("after restart state = %+v", infos)
	}
	if _, err := m2.ensure(context.Background(), "fake"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("restart should reuse cache: hits = %d", hits.Load())
	}
}

func TestEnvManagerSingleFlight(t *testing.T) {
	pkg := makeTarGz(t, map[string]string{"pkg-1.0.0/bin/hello": "#!/bin/sh\necho hi\n"})
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(120 * time.Millisecond)
		w.Write(pkg)
	}))
	defer srv.Close()

	work := t.TempDir()
	m := newEnvManager(work, nil)
	m.resolve = func(string) (toolchain.EnvAsset, error) { return fakeEnvAsset(srv.URL + "/pkg.tar.gz"), nil }

	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = m.ensure(context.Background(), "fake")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("concurrent ensure should download once, hits = %d", hits.Load())
	}
}

func TestEnvManagerFailureThenRetry(t *testing.T) {
	pkg := makeTarGz(t, map[string]string{"pkg-1.0.0/bin/hello": "#!/bin/sh\necho hi\n"})
	var fail atomic.Bool
	fail.Store(true)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Write(pkg)
	}))
	defer srv.Close()

	m := newEnvManager(t.TempDir(), nil)
	m.resolve = func(string) (toolchain.EnvAsset, error) { return fakeEnvAsset(srv.URL + "/pkg.tar.gz"), nil }

	if _, err := m.ensure(context.Background(), "fake"); err == nil {
		t.Fatal("expected install failure")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (no fallback source configured)", hits.Load())
	}
	infos := m.list()
	if len(infos) != 1 || infos[0].Installed || infos[0].Installing || infos[0].Error == "" {
		t.Fatalf("failed state should be reported: %+v", infos)
	}

	fail.Store(false)
	if _, err := m.ensure(context.Background(), "fake"); err != nil {
		t.Fatalf("retry should succeed: %v", err)
	}
	infos = m.list()
	if len(infos) != 1 || !infos[0].Installed || infos[0].Error != "" || infos[0].Progress != 100 {
		t.Fatalf("after retry state = %+v", infos)
	}
}

func TestEnvManagerMissingBinary(t *testing.T) {
	pkg := makeTarGz(t, map[string]string{"pkg-1.0.0/bin/other": "x"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(pkg) }))
	defer srv.Close()

	m := newEnvManager(t.TempDir(), nil)
	m.resolve = func(string) (toolchain.EnvAsset, error) { return fakeEnvAsset(srv.URL + "/pkg.tar.gz"), nil }
	_, err := m.ensure(context.Background(), "fake")
	if err == nil || !strings.Contains(err.Error(), "缺少可执行文件") {
		t.Fatalf("expected missing-binary error, got %v", err)
	}
}

func TestEnvManagerResolverError(t *testing.T) {
	m := newEnvManager(t.TempDir(), nil)
	_, err := m.ensure(context.Background(), "unknown@1")
	if err == nil {
		t.Fatal("unknown env should fail")
	}
	// A resolver that reports an unsupported platform must surface the error.
	m.resolve = func(string) (toolchain.EnvAsset, error) {
		return toolchain.EnvAsset{}, fmt.Errorf("platform unsupported")
	}
	if _, err := m.ensure(context.Background(), "node"); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("expected resolver error, got %v", err)
	}
}

func TestEnvManagerFallbackSource(t *testing.T) {
	pkg := makeTarGz(t, map[string]string{"pkg-1.0.0/bin/hello": "#!/bin/sh\necho hi\n"})
	var badHits, goodHits atomic.Int64
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		io.Copy(w, bytes.NewReader(pkg))
	}))
	defer good.Close()

	asset := fakeEnvAsset(bad.URL + "/a.tar.gz")
	asset.Sources = append(asset.Sources, toolchain.EnvSource{URL: good.URL + "/b.tar.gz", Ext: "tar.gz"})
	m := newEnvManager(t.TempDir(), nil)
	m.resolve = func(string) (toolchain.EnvAsset, error) { return asset, nil }
	if _, err := m.ensure(context.Background(), "fake"); err != nil {
		t.Fatalf("fallback failed: %v", err)
	}
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("expected one try each: bad=%d good=%d", badHits.Load(), goodHits.Load())
	}
}

func makeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEnvManagerZipInstallRootLayout(t *testing.T) {
	// Mirrors the Windows node zip: <root>/node.exe at the package root.
	pkg := makeZip(t, map[string]string{
		"node-v1.0.0/node.exe": "MZ",
		"node-v1.0.0/npm.cmd":  "@echo off",
		"node-v1.0.0/lib/x":    "x",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(pkg) }))
	defer srv.Close()

	m := newEnvManager(t.TempDir(), nil)
	m.resolve = func(string) (toolchain.EnvAsset, error) {
		return toolchain.EnvAsset{
			ID:       "node",
			Version:  "1.0.0",
			Key:      "node-1.0.0-win",
			Sources:  []toolchain.EnvSource{{URL: srv.URL + "/node.zip", Ext: "zip"}},
			PathDirs: []string{"."},
			Bins:     []string{"node.exe", "npm.cmd"},
		}, nil
	}
	dirs, err := m.ensure(context.Background(), "node")
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 1 {
		t.Fatalf("dirs: %v", dirs)
	}
	for _, f := range []string{"node.exe", "npm.cmd"} {
		if st, err := os.Stat(filepath.Join(dirs[0], f)); err != nil || st.IsDir() {
			t.Fatalf("%s missing after zip install: %v", f, err)
		}
	}
}

func TestBuildEnvPrependsPackageDirsFirst(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	task := proto.Task{TaskSpec: proto.TaskSpec{Cmd: "x", Pkgs: []string{"node@22"}}}
	env := buildEnv("/work", "/bundle", "/tools/bin", []string{"/envs/a/bin", "/envs/b/bin"}, &task, "node1", 4)
	var path string
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			path = strings.TrimPrefix(kv, "PATH=")
		}
	}
	sep := string(os.PathListSeparator)
	wantPrefix := "/envs/a/bin" + sep + "/envs/b/bin" + sep + "/tools/bin" + sep
	if !strings.HasPrefix(path, wantPrefix) {
		t.Fatalf("PATH = %q, want prefix %q", path, wantPrefix)
	}
}
