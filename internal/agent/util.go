package agent

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

func defaultWorkDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cshare", "agent")
	}
	return "./cshare-agent"
}

// LoadOrCreateNodeID returns the stable node id kept in dir (the default agent
// work dir when dir is empty), creating the directory and id file if needed.
// Master uses it so its local resource controls address the embedded worker
// before that worker has registered.
func LoadOrCreateNodeID(dir string) string {
	if dir == "" {
		dir = defaultWorkDir()
	}
	_ = os.MkdirAll(dir, 0o755)
	return loadOrCreateNodeID(dir)
}

// loadOrCreateNodeID keeps a stable node id across agent restarts.
func loadOrCreateNodeID(dir string) string {
	p := filepath.Join(dir, "node-id")
	if b, err := os.ReadFile(p); err == nil {
		if id := strings.TrimSpace(string(b)); isNodeID(id) {
			return id
		}
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := "n-" + hex.EncodeToString(b)
	_ = os.WriteFile(p, []byte(id+"\n"), 0o644)
	return id
}

func isHex(s string) bool {
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func isNodeID(id string) bool {
	return len(id) == 10 && strings.HasPrefix(id, "n-") && isHex(id[2:])
}

func isBundleID(id string) bool {
	return len(id) == 12 && isHex(id)
}
