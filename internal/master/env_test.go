package master

import (
	"encoding/json"
	"net/http"
	"testing"

	"cshare/internal/proto"
)

func TestEnvInstallFlow(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	// Register a Windows node with an empty toolchain report.
	win := proto.Node{
		ID: "win-1", Name: "win-host", OS: "windows", Arch: "amd64", Pool: "windows-amd64",
		Cores: 12, Slots: 12,
	}
	rec := doReq(t, s, "POST", "/api/agent/register", "192.0.2.10:1", win)
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}

	// Unsupported toolchain is rejected.
	rec = doReq(t, s, "POST", "/api/nodes/win-1/env/install", "192.0.2.10:2", map[string]string{"toolchain": "node"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported toolchain, got %d %s", rec.Code, rec.Body.String())
	}
	// Unknown node is rejected.
	rec = doReq(t, s, "POST", "/api/nodes/nope/env/install", "192.0.2.10:2", map[string]string{"toolchain": "c"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown node, got %d", rec.Code)
	}

	// Queue C compiler install for the Windows node.
	rec = doReq(t, s, "POST", "/api/nodes/win-1/env/install", "192.0.2.10:2", map[string]string{"toolchain": "c"})
	if rec.Code != http.StatusOK {
		t.Fatalf("queue install: %d %s", rec.Code, rec.Body.String())
	}
	st := getState(t, s, "127.0.0.1:1")
	if len(st.Nodes) != 1 || len(st.Nodes[0].EnvPending) != 1 || st.Nodes[0].EnvPending[0] != "c" {
		t.Fatalf("state should show pending env install, got %+v", st.Nodes[0].EnvPending)
	}

	hb := proto.Heartbeat{
		ID: "win-1", Slots: 12,
		Toolchains: []proto.Toolchain{
			{ID: "c", Name: "C/C++ 编译器", Installable: true},
			{ID: "node", Name: "Node.js", Installed: true, Version: "v22.0.0"},
		},
	}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "192.0.2.10:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	var hresp proto.HeartbeatResp
	if err := json.Unmarshal(rec.Body.Bytes(), &hresp); err != nil {
		t.Fatal(err)
	}
	if len(hresp.Installs) != 1 || hresp.Installs[0] != "c" {
		t.Fatalf("heartbeat should deliver pending install once, got %v", hresp.Installs)
	}
	// Node toolchains snapshot is stored in state.
	st = getState(t, s, "127.0.0.1:1")
	if got := st.Nodes[0].Toolchains; len(got) != 2 || got[0].Installed || !got[1].Installed {
		t.Fatalf("toolchains not stored: %+v", got)
	}
	if len(st.Nodes[0].EnvPending) != 1 {
		t.Fatalf("pending should stay until agent starts, got %v", st.Nodes[0].EnvPending)
	}

	// Agent reports installing: pending is cleared and heartbeat no longer
	// delivers the install.
	hb.Toolchains[0].Installing = true
	hb.Toolchains[0].Progress = 42
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "192.0.2.10:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat(installing): %d", rec.Code)
	}
	hresp = proto.HeartbeatResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &hresp)
	if len(hresp.Installs) != 0 {
		t.Fatalf("pending should be cleared after installing report, got %v", hresp.Installs)
	}
	st = getState(t, s, "127.0.0.1:1")
	if len(st.Nodes[0].EnvPending) != 0 {
		t.Fatalf("env_pending should be cleared, got %v", st.Nodes[0].EnvPending)
	}
	if !st.Nodes[0].Toolchains[0].Installing || st.Nodes[0].Toolchains[0].Progress != 42 {
		t.Fatalf("progress not propagated: %+v", st.Nodes[0].Toolchains[0])
	}

	// Agent reports installed.
	hb.Toolchains[0] = proto.Toolchain{
		ID: "c", Name: "C/C++ 编译器", Installed: true, Managed: true,
		Version: "0.13.0", Path: `C:\Users\me\.cshare\agent\tools\bin\cc.cmd`,
	}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "192.0.2.10:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat(installed): %d", rec.Code)
	}
	st = getState(t, s, "127.0.0.1:1")
	tc := st.Nodes[0].Toolchains[0]
	if !tc.Installed || !tc.Managed || tc.Version != "0.13.0" {
		t.Fatalf("installed toolchain not reflected: %+v", tc)
	}
}

func TestEnvInstallUnsupportedPlatform(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	doReq(t, s, "POST", "/api/agent/register", "192.0.2.10:1",
		proto.Node{ID: "odd-1", Name: "odd", OS: "freebsd", Arch: "riscv64", Cores: 1, Slots: 1})
	rec := doReq(t, s, "POST", "/api/nodes/odd-1/env/install", "192.0.2.10:2", map[string]string{"toolchain": "c"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unsupported platform, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestEnvInstallRequestNotSwallowedByExistingCompiler(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), Worker: false})
	if err != nil {
		t.Fatal(err)
	}
	doReq(t, s, "POST", "/api/agent/register", "192.0.2.10:1",
		proto.Node{ID: "mac-1", Name: "mac", OS: "darwin", Arch: "arm64", Cores: 8, Slots: 8})
	// The node already has a system compiler; an explicit install request
	// (e.g. bootstrap zig) must still be delivered.
	hb := proto.Heartbeat{ID: "mac-1", Slots: 8, Toolchains: []proto.Toolchain{
		{ID: "c", Name: "C/C++ 编译器", Installed: true, Path: "/usr/bin/cc", Version: "Apple clang"},
	}}
	rec := doReq(t, s, "POST", "/api/agent/heartbeat", "192.0.2.10:1", hb)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d", rec.Code)
	}
	rec = doReq(t, s, "POST", "/api/nodes/mac-1/env/install", "192.0.2.10:2", map[string]string{"toolchain": "c"})
	if rec.Code != http.StatusOK {
		t.Fatalf("queue: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s, "POST", "/api/agent/heartbeat", "192.0.2.10:1", hb)
	var hresp proto.HeartbeatResp
	if err := json.Unmarshal(rec.Body.Bytes(), &hresp); err != nil {
		t.Fatal(err)
	}
	if len(hresp.Installs) != 1 || hresp.Installs[0] != "c" {
		t.Fatalf("install request swallowed by existing compiler: %v", hresp.Installs)
	}
}
