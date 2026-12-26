package master

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"cshare/internal/proto"
)

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestSaveArtifactReaderStreamsAndLimits(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_, ids, err := s.store.CreateJob("art", "", []proto.TaskSpec{{Cmd: "echo 1"}})
	if err != nil {
		t.Fatal(err)
	}
	taskID := ids[0]

	payload := []byte("PK\x03\x04fake-zip-body")
	n, err := s.store.SaveArtifactReader(taskID, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("SaveArtifactReader: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("n = %d, want %d", n, len(payload))
	}
	p, err := s.store.ArtifactPath(taskID)
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, payload) {
		t.Fatalf("on-disk artifact mismatch: %q", onDisk)
	}
	if tk, ok := s.store.GetTask(taskID); !ok || tk.ArtifactBytes != int64(len(payload)) {
		t.Fatalf("task artifact bytes not recorded: %+v", tk)
	}

	// Unknown task → ErrNotFound.
	if _, err := s.store.SaveArtifactReader("t-000000000000", bytes.NewReader(payload)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	// Oversized stream → ErrTooLarge and no leftover files.
	if _, err := s.store.SaveArtifactReader(taskID, io.LimitReader(zeroReader{}, MaxArtifactBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestSaveBundleFromReader(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("fake-tar-gz-bundle")
	resp, err := s.store.SaveBundleFromReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("SaveBundleFromReader: %v", err)
	}
	if resp.Size != int64(len(data)) || len(resp.ID) != 12 {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	p, err := s.store.BundlePath(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(onDisk, data) {
		t.Fatalf("bundle on disk mismatch: %v %q", err, onDisk)
	}
	// Same content again → same id, still readable.
	resp2, err := s.store.SaveBundleFromReader(bytes.NewReader(data))
	if err != nil || resp2.ID != resp.ID {
		t.Fatalf("resave: resp=%+v err=%v", resp2, err)
	}
	if _, err := s.store.SaveBundleFromReader(bytes.NewReader(nil)); err == nil {
		t.Fatal("expected error for empty bundle")
	}
	if _, err := s.store.SaveBundleFromReader(io.LimitReader(zeroReader{}, MaxBundleBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}
