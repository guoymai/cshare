package toolchain

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Zig is the portable zig environment package id (also a C/C++ compiler).
const Zig = "zig"

// Env IDs known to the portable environment catalog.
func KnownEnvID(id string) bool {
	switch id {
	case Node, Python, Zig:
		return true
	}
	return false
}

// ParseEnvSpec parses a portable environment request such as "node@22",
// "node", "python@3.12" or "zig". The returned want is the requested version
// (possibly a prefix like "22" or "3.12"); empty means the default version.
func ParseEnvSpec(spec string) (id, want string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", fmt.Errorf("空的环境名")
	}
	id, want, _ = strings.Cut(spec, "@")
	id = strings.ToLower(strings.TrimSpace(id))
	want = strings.TrimSpace(want)
	if !KnownEnvID(id) {
		return "", "", fmt.Errorf("不支持的便携环境 %q（支持: node, python, zig）", id)
	}
	return id, want, nil
}

// EnvSource is one downloadable archive for an environment package.
type EnvSource struct {
	URL string
	Ext string // "tar.gz" or "zip"
}

// EnvAsset describes a portable environment package for one platform.
type EnvAsset struct {
	ID       string
	Version  string
	Key      string // unique cache key, e.g. node-22.12.0
	Sources  []EnvSource
	PathDirs []string // dirs relative to the env root added to PATH ("." = root)
	Bins     []string // binaries that must exist after extraction
}

// Paths returns the absolute directories to prepend to PATH for this env.
func (a EnvAsset) Paths(root string) []string {
	out := make([]string, 0, len(a.PathDirs))
	for _, d := range a.PathDirs {
		if d == "" || d == "." {
			out = append(out, root)
		} else {
			out = append(out, filepath.Join(root, filepath.FromSlash(d)))
		}
	}
	return out
}

// ResolveEnv resolves spec (e.g. "node@22") into a concrete package for
// goos/goarch. Returns an error for unknown ids, versions or platforms.
func ResolveEnv(spec, goos, goarch string) (EnvAsset, error) {
	id, want, err := ParseEnvSpec(spec)
	if err != nil {
		return EnvAsset{}, err
	}
	switch id {
	case Node:
		return resolveNode(want, goos, goarch)
	case Python:
		return resolvePython(want, goos, goarch)
	case Zig:
		return resolveZig(want, goos, goarch)
	}
	return EnvAsset{}, fmt.Errorf("不支持的便携环境 %q", id)
}

// pickVersion matches want against a list of available versions. Empty,
// "latest" or "*" picks def. An exact match wins; otherwise a dotted prefix
// ("22", "3.12") matches and the highest version is chosen.
func pickVersion(want, def string, versions []string) (string, error) {
	if want == "" || want == "latest" || want == "*" {
		return def, nil
	}
	var matches []string
	for _, v := range versions {
		if v == want {
			return v, nil
		}
		if strings.HasPrefix(v, want+".") {
			matches = append(matches, v)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("不支持的版本 %q，可选: %s", want, strings.Join(versions, ", "))
	}
	sort.Slice(matches, func(i, j int) bool { return versionLess(matches[i], matches[j]) })
	return matches[len(matches)-1], nil
}

// versionLess compares dotted numeric versions ("22.9.0" < "22.12.0").
func versionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		ai, _ := strconv.Atoi(as[i])
		bi, _ := strconv.Atoi(bs[i])
		if ai != bi {
			return ai < bi
		}
	}
	return len(as) < len(bs)
}

// --- node ---------------------------------------------------------------------

const defaultNodeVersion = "22.12.0"

var nodeVersions = []string{"20.18.1", "22.12.0", "24.11.0", "26.15.1"}

var nodePlatforms = map[string]struct{ tok, ext string }{
	"darwin/arm64":  {"darwin-arm64", "tar.gz"},
	"darwin/amd64":  {"darwin-x64", "tar.gz"},
	"linux/amd64":   {"linux-x64", "tar.gz"},
	"linux/arm64":   {"linux-arm64", "tar.gz"},
	"windows/amd64": {"win-x64", "zip"},
}

func resolveNode(want, goos, goarch string) (EnvAsset, error) {
	p, ok := nodePlatforms[goos+"/"+goarch]
	if !ok {
		return EnvAsset{}, fmt.Errorf("node 便携包暂不支持平台 %s/%s", goos, goarch)
	}
	ver, err := pickVersion(want, defaultNodeVersion, nodeVersions)
	if err != nil {
		return EnvAsset{}, err
	}
	file := fmt.Sprintf("node-v%s-%s.%s", ver, p.tok, p.ext)
	dirs := []string{"bin"}
	bins := []string{"node", "npm"}
	if goos == "windows" {
		dirs = []string{"."}
		bins = []string{"node.exe", "npm.cmd"}
	}
	return EnvAsset{
		ID:      Node,
		Version: ver,
		Key:     "node-" + ver,
		Sources: []EnvSource{
			// npmmirror binary mirror is fast and reachable from mainland China.
			{URL: fmt.Sprintf("https://cdn.npmmirror.com/binaries/node/v%s/%s", ver, file), Ext: p.ext},
			{URL: fmt.Sprintf("https://nodejs.org/dist/v%s/%s", ver, file), Ext: p.ext},
		},
		PathDirs: dirs,
		Bins:     bins,
	}, nil
}

// --- python (python-build-standalone) ----------------------------------------

const (
	pbsRelease           = "20261215"
	defaultPythonVersion = "3.12.16"
)

var pythonVersions = []string{"3.11.18", "3.12.16", "3.13.18", "3.14.11"}

var pythonPlatforms = map[string]string{
	"darwin/arm64":  "aarch64-apple-darwin",
	"darwin/amd64":  "x86_64-apple-darwin",
	"linux/amd64":   "x86_64-unknown-linux-gnu",
	"linux/arm64":   "aarch64-unknown-linux-gnu",
	"windows/amd64": "x86_64-pc-windows-msvc",
}

func resolvePython(want, goos, goarch string) (EnvAsset, error) {
	tok, ok := pythonPlatforms[goos+"/"+goarch]
	if !ok {
		return EnvAsset{}, fmt.Errorf("python 便携包暂不支持平台 %s/%s", goos, goarch)
	}
	ver, err := pickVersion(want, defaultPythonVersion, pythonVersions)
	if err != nil {
		return EnvAsset{}, err
	}
	file := fmt.Sprintf("cpython-%s+%s-%s-install_only.tar.gz", ver, pbsRelease, tok)
	dirs := []string{"bin"}
	bins := []string{"python3"}
	if goos == "windows" {
		dirs = []string{".", "Scripts"}
		bins = []string{"python.exe"}
	}
	return EnvAsset{
		ID:      Python,
		Version: ver,
		Key:     "python-" + ver,
		Sources: []EnvSource{
			{URL: "https://registry.npmmirror.com/-/binary/python-build-standalone/" + pbsRelease + "/" + file, Ext: "tar.gz"},
			{URL: "https://github.com/astral-sh/python-build-standalone/releases/download/" + pbsRelease + "/" + file, Ext: "tar.gz"},
		},
		PathDirs: dirs,
		Bins:     bins,
	}, nil
}

// --- zig (npm @ryoppippi/zig-* package) ---------------------------------------

func resolveZig(want, goos, goarch string) (EnvAsset, error) {
	z, ok := ZigRelease(goos, goarch)
	if !ok {
		return EnvAsset{}, fmt.Errorf("zig 便携包暂不支持平台 %s/%s", goos, goarch)
	}
	if want != "" && want != "latest" && want != "*" && want != z.Version && !strings.HasPrefix(z.Version, want+"-") && want != "0.14.0" {
		return EnvAsset{}, fmt.Errorf("不支持的 zig 版本 %q（可用: %s）", want, z.Version)
	}
	src := z.Sources[0] // npm tgz mirror (first source), tgz == gzip-compressed tar
	bins := []string{"zig"}
	if goos == "windows" {
		bins = []string{"zig.exe"}
	}
	return EnvAsset{
		ID:       Zig,
		Version:  z.Version,
		Key:      "zig-" + z.Version,
		Sources:  []EnvSource{{URL: src.URL, Ext: "tar.gz"}},
		PathDirs: []string{"."},
		Bins:     bins,
	}, nil
}
