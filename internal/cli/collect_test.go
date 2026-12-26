package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cshare/internal/proto"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// artifactServer serves zips by task id and tracks concurrent downloads.
func artifactServer(t *testing.T, zips map[string][]byte, delay map[string]time.Duration) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var active, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/api/task/"
		const suffix = "/artifact"
		if !strings.HasPrefix(r.URL.Path, prefix) || !strings.HasSuffix(r.URL.Path, suffix) {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), suffix)
		data, ok := zips[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		cur := active.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		if d := delay[id]; d > 0 {
			time.Sleep(d)
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(data)
		active.Add(-1)
	}))
	t.Cleanup(srv.Close)
	return srv, &active, &peak
}

func TestCollectArtifactsConcurrentAndStreaming(t *testing.T) {
	const n = 12
	zips := map[string][]byte{}
	var tasks []proto.Task
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("t-%010d", i)
		z := makeZip(t, map[string]string{
			fmt.Sprintf("build/arm64/mod_%03d.o", i): fmt.Sprintf("obj-%d", i),
		})
		zips[id] = z
		tasks = append(tasks, proto.Task{
			ID:            id,
			Index:         i,
			Status:        proto.StatusDone,
			ArtifactBytes: int64(len(z)),
		})
	}
	delay := map[string]time.Duration{}
	for id := range zips {
		delay[id] = 15 * time.Millisecond
	}
	srv, _, peak := artifactServer(t, zips, delay)
	c := newClient(srv.URL, "")
	dest := filepath.Join(t.TempDir(), "out")

	files, bytesOut, err := collectArtifacts(context.Background(), c, tasks, dest)
	if err != nil {
		t.Fatalf("collectArtifacts: %v", err)
	}
	if files != n {
		t.Fatalf("files = %d, want %d", files, n)
	}
	var wantBytes int
	for _, z := range zips {
		wantBytes += len(z)
	}
	if bytesOut != wantBytes {
		t.Fatalf("bytes = %d, want %d", bytesOut, wantBytes)
	}
	for i := 0; i < n; i++ {
		p := filepath.Join(dest, "build", "arm64", fmt.Sprintf("mod_%03d.o", i))
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing artifact %s: %v", p, err)
		}
		if string(got) != fmt.Sprintf("obj-%d", i) {
			t.Fatalf("%s = %q", p, got)
		}
	}
	if peak.Load() <= 1 {
		t.Fatalf("downloads were not concurrent (peak=%d)", peak.Load())
	}
	if int(peak.Load()) > collectWorkerCount() {
		t.Fatalf("peak concurrency %d exceeds worker limit %d", peak.Load(), collectWorkerCount())
	}
	// Staging dir must be cleaned up.
	entries, _ := os.ReadDir(dest)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cshare-collect-") {
			t.Fatalf("staging dir leaked: %s", e.Name())
		}
	}
}

func TestCollectArtifactsDeterministicMergeOrder(t *testing.T) {
	// Task index 0 downloads slower than index 1; the higher index must still
	// win for colliding paths (merge happens in task order).
	low := makeZip(t, map[string]string{"same.txt": "from-index-0", "zero.txt": "0"})
	high := makeZip(t, map[string]string{"same.txt": "from-index-1", "one.txt": "1"})
	zips := map[string][]byte{"t-0000000000": low, "t-0000000001": high}
	srv, _, _ := artifactServer(t, zips, map[string]time.Duration{"t-0000000000": 80 * time.Millisecond})
	c := newClient(srv.URL, "")
	dest := filepath.Join(t.TempDir(), "out")

	tasks := []proto.Task{
		{ID: "t-0000000000", Index: 0, Status: proto.StatusDone, ArtifactBytes: int64(len(low))},
		{ID: "t-0000000001", Index: 1, Status: proto.StatusDone, ArtifactBytes: int64(len(high))},
	}
	files, _, err := collectArtifacts(context.Background(), c, tasks, dest)
	if err != nil {
		t.Fatalf("collectArtifacts: %v", err)
	}
	if files != 4 {
		t.Fatalf("files = %d, want 4", files)
	}
	got, err := os.ReadFile(filepath.Join(dest, "same.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "from-index-1" {
		t.Fatalf("same.txt = %q, want from-index-1", got)
	}
}

func TestCollectArtifactsErrorAndCleanup(t *testing.T) {
	ok := makeZip(t, map[string]string{"a.o": "a"})
	srv, _, _ := artifactServer(t, map[string][]byte{"t-0000000000": ok}, nil)
	c := newClient(srv.URL, "")
	dest := filepath.Join(t.TempDir(), "out")
	tasks := []proto.Task{
		{ID: "t-0000000000", Index: 0, Status: proto.StatusDone, ArtifactBytes: int64(len(ok))},
		{ID: "t-0000000001", Index: 1, Status: proto.StatusDone, ArtifactBytes: 10},
	}
	_, _, err := collectArtifacts(context.Background(), c, tasks, dest)
	if err == nil {
		t.Fatal("expected error for missing artifact")
	}
	if !strings.Contains(err.Error(), "任务 t-0000000001 产物下载失败") {
		t.Fatalf("unexpected error: %v", err)
	}
	entries, _ := os.ReadDir(dest)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cshare-collect-") {
			t.Fatalf("staging dir leaked after error: %s", e.Name())
		}
	}
}

func TestCollectorIncrementalEnqueueIgnoresEmpty(t *testing.T) {
	srv, _, _ := artifactServer(t, map[string][]byte{}, nil)
	c := newClient(srv.URL, "")
	dest := filepath.Join(t.TempDir(), "out")
	ac, err := newArtifactCollector(context.Background(), c, dest)
	if err != nil {
		t.Fatal(err)
	}
	ac.enqueue(&proto.Task{ID: "t-0000000001", Status: proto.StatusDone}) // no artifacts
	ac.enqueue(&proto.Task{ID: "t-0000000002", Status: proto.StatusDone}) // duplicate/no artifacts
	ac.enqueue(nil)
	files, _, err := ac.finish()
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if files != 0 {
		t.Fatalf("files = %d, want 0", files)
	}
}
