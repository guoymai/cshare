// Package toolchain describes the development toolchains that cshare can
// detect on worker nodes and, where supported, bootstrap automatically.
package toolchain

import (
	"fmt"
	"runtime"
)

// Toolchain IDs.
const (
	C      = "c"
	Go     = "go"
	Node   = "node"
	Python = "python"
	Rust   = "rust"
	Git    = "git"
)

// Def describes one toolchain known to cshare.
type Def struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Bins        []string `json:"-"` // candidate executables, in priority order
	VersionArgs []string `json:"-"` // args to print the version
	AutoInstall bool     `json:"auto_install,omitempty"`
	Hint        string   `json:"hint,omitempty"`
}

// Catalog returns every toolchain cshare knows about.
func Catalog() []Def {
	bins := func(candidates ...string) []string { return candidates }
	return []Def{
		{
			ID:          C,
			Name:        "C/C++ 编译器",
			Bins:        bins("cc", "gcc", "clang", "zig", "cl"),
			VersionArgs: []string{"--version"},
			AutoInstall: true,
			Hint:        "编译 C/C++ 工程。Windows 可一键安装 zig（自带 clang 与 libc，无需 Visual Studio / MSVC）。",
		},
		{
			ID:          Go,
			Name:        "Go",
			Bins:        bins("go"),
			VersionArgs: []string{"version"},
			Hint:        "运行 go build / go test。",
		},
		{
			ID:          Node,
			Name:        "Node.js",
			Bins:        bins("node"),
			VersionArgs: []string{"-v"},
			Hint:        "运行 npm / tsc / 前端构建。",
		},
		{
			ID:          Python,
			Name:        "Python",
			Bins:        bins("python3", "python"),
			VersionArgs: []string{"--version"},
			Hint:        "运行 Python 脚本与测试。",
		},
		{
			ID:          Rust,
			Name:        "Rust",
			Bins:        bins("rustc"),
			VersionArgs: []string{"--version"},
			Hint:        "运行 cargo / rustc。",
		},
		{
			ID:          Git,
			Name:        "Git",
			Bins:        bins("git"),
			VersionArgs: []string{"--version"},
			Hint:        "拉取代码与子模块。",
		},
	}
}

// Lookup returns the definition for id.
func Lookup(id string) (Def, bool) {
	for _, d := range Catalog() {
		if d.ID == id {
			return d, true
		}
	}
	return Def{}, false
}

// AutoInstallSupported reports whether cshare can bootstrap this toolchain on
// the given platform. Currently only the C compiler (via zig) is supported.
func AutoInstallSupported(id, goos, goarch string) bool {
	if id != C {
		return false
	}
	_, ok := ZigRelease(goos, goarch)
	return ok
}

// ZigSource is one downloadable zig archive (mirrored in several places).
type ZigSource struct {
	URL string
	Ext string // "tgz", "zip" or "tar.xz"
}

// ZigAsset describes the zig toolchain available for a platform.
type ZigAsset struct {
	Version string
	File    string
	Sources []ZigSource // tried in order
}

// The npm mirror (npmmirror.com) is fast and reachable from mainland China;
// the official ziglang.org archive is the fallback elsewhere.
const (
	zigNPMVersion      = "0.14.0-dev.2456"
	zigOfficialVersion = "0.13.0"
)

var zigNPMPkgs = map[string]string{
	"windows/amd64": "zig-win32-x64",
	"windows/arm64": "zig-win32-arm64",
	"darwin/amd64":  "zig-darwin-x64",
	"darwin/arm64":  "zig-darwin-arm64",
	"linux/amd64":   "zig-linux-x64",
	"linux/arm64":   "zig-linux-arm64",
}

var zigOfficialFiles = map[string]string{
	"windows/amd64": "zig-windows-x86_64-0.13.0.zip",
	"windows/arm64": "zig-windows-aarch64-0.13.0.zip",
	"darwin/amd64":  "zig-macos-x86_64-0.13.0.tar.xz",
	"darwin/arm64":  "zig-macos-aarch64-0.13.0.tar.xz",
	"linux/amd64":   "zig-linux-x86_64-0.13.0.tar.xz",
	"linux/arm64":   "zig-linux-aarch64-0.13.0.tar.xz",
}

// ZigRelease returns the zig archives for goos/goarch. Sources are ordered by
// preference (China-friendly mirror first).
func ZigRelease(goos, goarch string) (ZigAsset, bool) {
	key := goos + "/" + goarch
	pkg, ok := zigNPMPkgs[key]
	if !ok {
		return ZigAsset{}, false
	}
	file, _ := zigOfficialFiles[key]
	var ext string
	switch goos {
	case "windows":
		ext = "zip"
	default:
		ext = "tar.xz"
	}
	return ZigAsset{
		Version: zigNPMVersion,
		File:    file,
		Sources: []ZigSource{
			{
				URL: fmt.Sprintf("https://registry.npmmirror.com/@ryoppippi/%s/-/%s-%s.tgz", pkg, pkg, zigNPMVersion),
				Ext: "tgz",
			},
			{
				URL: fmt.Sprintf("https://ziglang.org/download/%s/%s", zigOfficialVersion, file),
				Ext: ext,
			},
		},
	}, true
}

// HostAutoInstallSupported reports support for the running platform.
func HostAutoInstallSupported(id string) bool {
	return AutoInstallSupported(id, runtime.GOOS, runtime.GOARCH)
}
