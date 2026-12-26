// Package discovery implements zero-config LAN discovery of a cshare master.
//
// A master answers UDP probes ("CSHARE_DISCOVER 1") on DefaultUDPPort with a
// JSON Announce. Agents and the CLI probe the subnet broadcast / loopback
// addresses and use the first valid reply, so machines on the same LAN can
// join without knowing the master IP or token up front.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultUDPPort is the UDP port used for LAN discovery.
	DefaultUDPPort = 7978
	// Magic identifies a discovery reply.
	Magic = "cshare/1"
	// Request is the probe payload sent by agents / CLI.
	Request = "CSHARE_DISCOVER 1"
)

// Announce is the JSON payload a master replies with.
type Announce struct {
	Magic   string `json:"magic"`
	Name    string `json:"name,omitempty"` // master host name
	URL     string `json:"url"`            // reachable master URL (leader URL once elected)
	Version string `json:"version,omitempty"`
	Token   string `json:"token,omitempty"` // cluster token (when advertised)
	// Master election fields (all masters answer discovery and elect one leader).
	ID      string `json:"id,omitempty"`       // stable id of this master instance
	SelfURL string `json:"self_url,omitempty"` // this master's own HTTP URL
	Role    string `json:"role,omitempty"`     // "leader" | "follower" | "candidate"
}

// Valid reports whether the announce looks like a usable cshare master.
func (a Announce) Valid() bool {
	if a.Magic != Magic {
		return false
	}
	return strings.HasPrefix(a.URL, "http://") || strings.HasPrefix(a.URL, "https://")
}

// Port returns the UDP discovery port: CSHARE_DISCOVER_PORT if set, else 7978.
func Port() int {
	if v := strings.TrimSpace(os.Getenv("CSHARE_DISCOVER_PORT")); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			return p
		}
	}
	return DefaultUDPPort
}

func control(network, address string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) { setSocketOptions(fd) })
}

// Serve answers discovery probes with ann until ctx is canceled.
// port <= 0 selects DefaultUDPPort. logf may be nil.
func Serve(ctx context.Context, port int, ann Announce, logf func(string, ...any)) error {
	return ServeFunc(ctx, port, func() Announce { return ann }, logf)
}

// ServeFunc is like Serve but calls annFn for every probe, so a master can
// advertise a role that changes over time (election / failover).
func ServeFunc(ctx context.Context, port int, annFn func() Announce, logf func(string, ...any)) error {
	if port <= 0 {
		port = DefaultUDPPort
	}
	lc := net.ListenConfig{Control: control}
	pc, err := lc.ListenPacket(ctx, "udp4", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	defer pc.Close()
	stop := context.AfterFunc(ctx, func() { _ = pc.Close() })
	defer stop()

	buf := make([]byte, 1024)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			// Transient read errors happen (e.g. ICMP unreachable from a
			// previous reply on some platforms); pause briefly and continue.
			if logf != nil {
				logf("发现服务读取出错: %v", err)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		if strings.TrimSpace(string(buf[:n])) != Request {
			continue
		}
		ann := annFn()
		if ann.Magic == "" {
			ann.Magic = Magic
		}
		payload, merr := json.Marshal(ann)
		if merr != nil {
			continue
		}
		if _, werr := pc.WriteTo(payload, addr); werr != nil && logf != nil {
			logf("发现应答失败（%s）: %v", addr, werr)
		}
	}
}

// Discover probes the LAN for a cshare master and returns the first valid reply.
// timeout <= 0 defaults to 800ms.
func Discover(ctx context.Context, timeout time.Duration) (*Announce, error) {
	all, err := discover(ctx, Port(), timeout, false)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, errors.New("局域网内未发现 cshare master（UDP " + strconv.Itoa(Port()) + "）")
	}
	return &all[0], nil
}

// DiscoverAll probes the LAN and collects every distinct valid reply received
// before the timeout. Used by masters to see all peers for leader election.
func DiscoverAll(ctx context.Context, port int, timeout time.Duration) []Announce {
	if port <= 0 {
		port = Port()
	}
	all, err := discover(ctx, port, timeout, true)
	if err != nil {
		return nil
	}
	return all
}

func discover(ctx context.Context, dport int, timeout time.Duration, all bool) ([]Announce, error) {
	if timeout <= 0 {
		timeout = 800 * time.Millisecond
	}
	lc := net.ListenConfig{Control: control}
	pc, err := lc.ListenPacket(ctx, "udp4", ":0")
	if err != nil {
		return nil, err
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, errors.New("discovery: unexpected packet connection type")
	}
	defer conn.Close()

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()

	_ = conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	req := []byte(Request)
	for _, ip := range probeTargets() {
		_, _ = conn.WriteToUDP(req, &net.UDPAddr{IP: ip, Port: dport})
	}

	var out []Announce
	seen := map[string]bool{}
	buf := make([]byte, 2048)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(remaining))
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			continue
		}
		var ann Announce
		if json.Unmarshal(buf[:n], &ann) != nil || !ann.Valid() {
			continue
		}
		normalizeReply(&ann, from)
		key := ann.ID
		if key == "" {
			key = ann.URL + "|" + ann.SelfURL
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ann)
		if !all {
			return out, nil
		}
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if len(out) == 0 {
		return nil, errors.New("局域网内未发现 cshare master（UDP " + strconv.Itoa(dport) + "）")
	}
	return out, nil
}

// normalizeReply rewrites the announced URL host to the source IP of the reply
// so the URL is reachable from the asker even if the master advertises a
// different interface (VPN, multiple NICs, ...).
func normalizeReply(ann *Announce, from *net.UDPAddr) {
	rewriteHost := func(raw string) string {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" {
			return raw
		}
		// An explicitly loopback-only master can only be reached via loopback;
		// don't rewrite it to the interface IP of the reply.
		switch strings.ToLower(u.Hostname()) {
		case "127.0.0.1", "::1", "localhost":
			return strings.TrimRight(u.String(), "/")
		}
		if from != nil && from.IP != nil && !from.IP.IsUnspecified() {
			port := u.Port()
			if port == "" {
				if u.Scheme == "https" {
					port = "443"
				} else {
					port = "80"
				}
			}
			u.Host = net.JoinHostPort(from.IP.String(), port)
		}
		return strings.TrimRight(u.String(), "/")
	}
	ann.URL = rewriteHost(ann.URL)
	if ann.SelfURL != "" {
		ann.SelfURL = rewriteHost(ann.SelfURL)
	}
}

// probeTargets returns the broadcast + loopback addresses to probe:
// 255.255.255.255, 127.0.0.1 and the directed broadcast of every
// broadcast-capable IPv4 interface (handles multi-NIC / VPN hosts better).
func probeTargets() []net.IP {
	seen := map[string]bool{}
	var out []net.IP
	add := func(ip net.IP) {
		if ip == nil {
			return
		}
		key := ip.String()
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, ip)
	}
	add(net.IPv4bcast)
	add(net.IPv4(127, 0, 0, 1))

	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			mask := ipn.Mask
			if len(mask) == net.IPv6len {
				mask = mask[12:]
			}
			if len(mask) != net.IPv4len {
				continue
			}
			b := make(net.IP, net.IPv4len)
			for i := 0; i < net.IPv4len; i++ {
				b[i] = ip4[i] | ^mask[i]
			}
			add(b)
		}
	}
	return out
}
