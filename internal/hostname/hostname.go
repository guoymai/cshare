// Package hostname resolves a human-readable machine name.
//
// macOS sometimes reports a machine-generated hexadecimal string as the kernel
// hostname (kern.hostname), e.g. "087190f67d18", which then leaks into logs,
// the dashboard and node lists. LocalHostName / ComputerName are the friendly
// names shown by Finder and Bonjour, so we fall back to them when the kernel
// hostname looks like such an id.
package hostname

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Friendly returns the best available name for this machine.
func Friendly() string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if runtime.GOOS == "darwin" && (host == "" || LooksRandom(host)) {
		if n := scutil("LocalHostName"); n != "" && !LooksRandom(n) {
			return n
		}
		if n := scutil("ComputerName"); n != "" && !LooksRandom(n) {
			return n
		}
	}
	return host
}

// LooksRandom reports whether h looks like a generated id rather than a
// readable host name: at least 8 characters, all hexadecimal (e.g. a 12-digit
// DHCP / macOS random hostname).
func LooksRandom(h string) bool {
	s := strings.ToLower(strings.TrimSpace(h))
	s = strings.TrimSuffix(s, ".local")
	if len(s) < 8 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func scutil(key string) string {
	out, err := exec.Command("/usr/sbin/scutil", "--get", key).Output()
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(out))
	if v == "" || strings.HasPrefix(v, "not set") {
		return ""
	}
	return v
}
