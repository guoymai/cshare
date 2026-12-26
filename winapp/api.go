package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cshare/internal/discovery"
	"cshare/internal/proto"
)

var apiClient = &http.Client{Timeout: 2500 * time.Millisecond}

// endpoint is the concrete master this panel talks to. For a zero-config agent
// it is filled in from the LAN discovery reply (URL + cluster token) so the
// panel can auto-authenticate exactly like the bundled CLI does.
type endpoint struct {
	URL   string
	Token string
	Auto  bool // resolved via LAN discovery
}

func discoverMaster(timeout time.Duration) (*discovery.Announce, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout+300*time.Millisecond)
	defer cancel()
	return discovery.Discover(ctx, timeout)
}

// resolveEndpoint works out where the master is and which token to use:
//   - master role: local master; token may be empty (open mode)
//   - agent with Master set: use it; if Token is empty, ask discovery (address
//     must match) to adopt the token announced by the master (auto-auth)
//   - agent with Master empty: LAN discovery (UDP 7978) → announced URL + token
func resolveEndpoint(cfg Config) (endpoint, error) {
	if cfg.Mode == modeMaster {
		return endpoint{URL: "http://127.0.0.1:" + listenPort(cfg.Listen), Token: cfg.Token}, nil
	}
	if cfg.Master == "" {
		ann, err := discoverMaster(1500 * time.Millisecond)
		if err != nil {
			return endpoint{Auto: true}, err
		}
		return endpoint{URL: strings.TrimRight(ann.URL, "/"), Token: ann.Token, Auto: true}, nil
	}
	ep := endpoint{URL: cfg.Master, Token: cfg.Token}
	if cfg.Token == "" {
		if ann, err := discoverMaster(500 * time.Millisecond); err == nil && ann != nil && sameMaster(ann.URL, cfg.Master) {
			ep.Token = ann.Token
			ep.Auto = true
		}
	}
	return ep, nil
}

// sameMaster compares two master URLs by scheme://host:port.
func sameMaster(a, b string) bool {
	na, err1 := normalizeMasterURL(a)
	nb, err2 := normalizeMasterURL(b)
	return err1 == nil && err2 == nil && na == nb
}

func normalizeMasterURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errors.New("bad url")
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + host + ":" + port, nil
}

// installToolchain queues a toolchain installation on nodeID (currently "c"
// → zig compiler bundle). Master delivers the request on the node's next
// heartbeat; progress is reported via nodes[].toolchains in /api/state.
func installToolchain(baseURL, token, nodeID, tc string) error {
	if baseURL == "" {
		return errors.New("Master 地址为空")
	}
	body, _ := json.Marshal(map[string]string{"toolchain": tc})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/nodes/"+url.PathEscape(nodeID)+"/env/install", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-CShare-Token", token)
	}
	resp, err := apiClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return errors.New("口令校验失败（401）")
		case http.StatusServiceUnavailable:
			return errors.New("集群正在选举 leader，请稍候重试")
		}
		if e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// startUpgrade asks the leader to upgrade one node (id or name) to the
// published version. The command is delivered on the node's next heartbeat.
func startUpgrade(baseURL, token, nodeID string, force bool) (*proto.UpgradeStartResp, error) {
	if baseURL == "" {
		return nil, errors.New("Master 地址为空")
	}
	body, _ := json.Marshal(proto.UpgradeStartReq{Nodes: []string{nodeID}, Force: force})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/upgrade/start", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-CShare-Token", token)
	}
	resp, err := apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return nil, errors.New("口令校验失败（401）")
		case http.StatusServiceUnavailable:
			return nil, errors.New("集群正在选举 leader，请稍候重试")
		}
		if e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out proto.UpgradeStartResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// fetchState reads /api/state from the master, authenticating with the token header.
func fetchState(baseURL, token string) (*proto.StateView, error) {
	if baseURL == "" {
		return nil, errors.New("未配置 Master 地址")
	}
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/state", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-CShare-Token", token)
	}
	resp, err := apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("口令校验失败（401）：master 已开启口令，请检查 Token 或留空使用自动认证")
	case resp.StatusCode == http.StatusServiceUnavailable:
		return nil, errors.New("集群正在选举 leader，请稍候…")
	case resp.StatusCode >= 400:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var st proto.StateView
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, fmt.Errorf("响应格式不对：%v", err)
	}
	return &st, nil
}
