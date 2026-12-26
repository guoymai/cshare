package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	appVersion    = "0.1.0"
	appTitle      = "cshare 管理面板"
	modeAgent     = "agent"
	modeMaster    = "master"
	defaultListen = ":7979"
)

// Config mirrors macapp's ~/.cshare/app.json (master/token/name/slots) and adds
// the fields the Windows control panel needs (listen / no_worker).
// 默认模式为 master：新版 cshare 每台机器都运行 master，局域网自动发现并选举
// leader，其余 master 自动作为 follower 接入；agent 模式保留给纯工作节点。
type Config struct {
	Mode     string `json:"mode,omitempty"` // "master" (default) | "agent"
	Master   string `json:"master"`
	Token    string `json:"token"`
	Name     string `json:"name"`
	Slots    int    `json:"slots"`
	Listen   string `json:"listen,omitempty"`    // master listen addr, default ":7979"
	NoWorker bool   `json:"no_worker,omitempty"` // master: do not embed a local worker
}

func cshareHome() string {
	if v := strings.TrimSpace(os.Getenv("CSHARE_HOME")); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cshare")
	}
	return ".cshare"
}

func configPath() string { return filepath.Join(cshareHome(), "app.json") }

func logsDir() string { return filepath.Join(cshareHome(), "logs") }

func serviceLogPath(mode string) string {
	if mode == modeMaster {
		return filepath.Join(logsDir(), "master.log")
	}
	return filepath.Join(logsDir(), "agent.log")
}

func defaultNodeName() string {
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "win-pc"
}

func loadConfig() Config {
	var c Config
	if data, err := os.ReadFile(configPath()); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	return normalizeConfig(c)
}

func saveConfig(c Config) error {
	if err := os.MkdirAll(cshareHome(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(configPath(), data, 0o644)
}

func normalizeConfig(c Config) Config {
	switch c.Mode {
	case modeAgent:
		// 显式选择了纯工作节点
	default:
		// 空值（首次启动）或未知值：默认「自动加入集群」的 master 模式
		c.Mode = modeMaster
	}
	if m, err := normalizeMaster(c.Master); err == nil {
		c.Master = m
	} else {
		c.Master = strings.TrimSpace(c.Master)
	}
	c.Token = strings.TrimSpace(c.Token)
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		c.Name = defaultNodeName()
	}
	if c.Slots < 0 {
		c.Slots = 0
	}
	if l, err := normalizeListen(c.Listen); err == nil {
		c.Listen = l
	} else {
		c.Listen = defaultListen
	}
	return c
}

// normalizeMaster trims, adds a default http:// scheme and removes trailing slashes.
func normalizeMaster(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("格式应为 http://192.168.1.20:7979")
	}
	return strings.TrimRight(s, "/"), nil
}

func normalizeListen(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultListen, nil
	}
	if _, err := strconv.Atoi(s); err == nil {
		s = ":" + s
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", errors.New("监听地址格式应为 :7979 或 0.0.0.0:7979")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return "", errors.New("端口需为 1-65535 之间的数字")
	}
	if host == "" {
		return ":" + strconv.Itoa(p), nil
	}
	return net.JoinHostPort(host, strconv.Itoa(p)), nil
}

func listenPort(listen string) string {
	if _, p, err := net.SplitHostPort(listen); err == nil && p != "" {
		return p
	}
	return "7979"
}

// configured reports whether the local service can run. 新版 cshare 默认
// 「免密自动发现 + 自动加入」：工作节点不填 Master 地址也能运行（自动探测局域网
// master 并采用发现应答里的口令），调度中心不填口令即开放模式，因此总是可运行。
func (c Config) configured() bool { return true }

// autoJoin reports whether the agent joins the LAN master without any
// configured address/token (zero-config passwordless mode).
func (c Config) autoJoin() bool { return c.Mode == modeAgent && c.Master == "" }

// masterOpen reports whether the master runs without token (open mode).
func (c Config) masterOpen() bool { return c.Mode == modeMaster && c.Token == "" }

// baseURL is the master URL used for API polling and the web dashboard.
func (c Config) baseURL() string {
	if c.Mode == modeMaster {
		return "http://127.0.0.1:" + listenPort(c.Listen)
	}
	return c.Master
}

func (c Config) roleLabel() string {
	if c.Mode == modeMaster {
		return "自动加入集群（Master）"
	}
	return "工作节点（Agent）"
}

// serviceArgs builds the cshare-cli command line for the current role.
func (c Config) serviceArgs() []string {
	if c.Mode == modeMaster {
		args := []string{"master", "--listen", c.Listen, "--name", c.Name}
		if c.Token != "" {
			args = append(args, "--token", c.Token)
		}
		if c.Slots > 0 {
			args = append(args, "--slots", strconv.Itoa(c.Slots))
		}
		if c.NoWorker {
			args = append(args, "--worker=false")
		}
		return args
	}
	// 不传 --master/--token 时，新版 agent 会自动发现局域网 master（UDP 7978）
	// 并采用发现应答中的集群口令完成自动认证加入（免密零配置）。
	args := []string{"agent", "--name", c.Name}
	if c.Master != "" {
		args = append(args, "--master", c.Master)
	}
	if c.Token != "" {
		args = append(args, "--token", c.Token)
	}
	if c.Slots > 0 {
		args = append(args, "--slots", strconv.Itoa(c.Slots))
	}
	return args
}

func formatDuration(c Config) string {
	if c.Mode == modeMaster {
		if c.Token == "" {
			return fmt.Sprintf("监听 %s · 免密开放模式（自动发现/选举）", c.Listen)
		}
		return fmt.Sprintf("监听 %s · 口令校验（自动发现/选举）", c.Listen)
	}
	if c.Master == "" {
		return "自动发现并加入（免密）"
	}
	if c.Token == "" {
		return c.Master + "（自动认证）"
	}
	return c.Master
}
