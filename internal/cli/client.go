// Package cli implements the user-facing commands (run, status, jobs, ...).
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"cshare/internal/discovery"
)

type client struct {
	base  string
	token string
	hc    *http.Client
}

func newClient(master, token string) *client {
	master = strings.TrimRight(strings.TrimSpace(master), "/")
	if master == "" {
		master = "http://127.0.0.1:7979"
	}
	if !strings.HasPrefix(master, "http://") && !strings.HasPrefix(master, "https://") {
		master = "http://" + master
	}
	tr := &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 60 * time.Second}
	return &client{base: master, token: strings.TrimSpace(token), hc: &http.Client{Transport: tr}}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// masterAndToken resolves --master/--token flags with env fallbacks.
// When no master is given (flag or $CSHARE_MASTER), it falls back to LAN
// auto-discovery and finally http://127.0.0.1:7979. When only the token is
// missing and the master address is known, a brief discovery fills it in if
// the discovered master matches the address.
func masterAndToken(flagMaster, flagToken string) (string, string) {
	m := strings.TrimSpace(flagMaster)
	if m == "" {
		m = strings.TrimSpace(os.Getenv("CSHARE_MASTER"))
	}
	t := strings.TrimSpace(flagToken)
	if t == "" {
		t = strings.TrimSpace(os.Getenv("CSHARE_TOKEN"))
	}
	if m != "" {
		if t == "" {
			if ann, err := discovery.Discover(context.Background(), 400*time.Millisecond); err == nil && ann != nil && sameURL(ann.URL, m) {
				t = ann.Token
			}
		}
		return m, t
	}
	if ann, err := discovery.Discover(context.Background(), 800*time.Millisecond); err == nil && ann != nil {
		if t == "" {
			t = ann.Token
		}
		return ann.URL, t
	}
	return "http://127.0.0.1:7979", t
}

func sameURL(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimRight(strings.TrimSpace(s), "/")
		if s != "" && !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
			s = "http://" + s
		}
		return s
	}
	return norm(a) == norm(b)
}

func (c *client) newReq(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("X-CShare-Token", c.token)
	}
	return req, nil
}

type httpError struct {
	Code int
	Msg  string
}

func (e *httpError) Error() string {
	switch e.Code {
	case http.StatusUnauthorized:
		return "master 拒绝访问（401）：token 不对，请检查 --token 或环境变量 CSHARE_TOKEN"
	case http.StatusNotFound:
		return "master 返回 404：" + e.Msg
	default:
		return fmt.Sprintf("master 返回 HTTP %d：%s", e.Code, e.Msg)
	}
}

func (c *client) doJSON(ctx context.Context, method, path string, in any, out any, timeout time.Duration) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := c.newReq(ctx2, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("连接 master (%s) 失败: %w", c.base, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return &httpError{Code: resp.StatusCode, Msg: strings.TrimSpace(string(data))}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// downloadToFile streams a GET response body straight to dst on disk.
func (c *client) downloadToFile(ctx context.Context, path string, timeout time.Duration, dst string) (int64, error) {
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := c.newReq(ctx2, "GET", path, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("连接 master 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, &httpError{Code: resp.StatusCode, Msg: strings.TrimSpace(string(b))}
	}
	f, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return 0, err
	}
	return n, nil
}

// postFile uploads the file at path by streaming it (Content-Length set).
func (c *client) postFile(ctx context.Context, path, filePath, contentType string, timeout time.Duration) ([]byte, error) {
	return c.sendFile(ctx, "POST", path, filePath, contentType, timeout)
}

// putFile streams a file with PUT (used to publish upgrade binaries).
func (c *client) putFile(ctx context.Context, path, filePath, contentType string, timeout time.Duration) ([]byte, error) {
	return c.sendFile(ctx, "PUT", path, filePath, contentType, timeout)
}

func (c *client) sendFile(ctx context.Context, method, path, filePath, contentType string, timeout time.Duration) ([]byte, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := c.newReq(ctx2, method, path, f)
	if err != nil {
		return nil, err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Content-Type", contentType)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接 master (%s) 失败: %w", c.base, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &httpError{Code: resp.StatusCode, Msg: strings.TrimSpace(string(out))}
	}
	return out, nil
}

func (c *client) postBytes(ctx context.Context, path string, data []byte, contentType string, timeout time.Duration) ([]byte, error) {
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := c.newReq(ctx2, "POST", path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接 master (%s) 失败: %w", c.base, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &httpError{Code: resp.StatusCode, Msg: strings.TrimSpace(string(out))}
	}
	return out, nil
}

// colors (only emitted when stdout is a terminal)
var useColor = func() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}()

func color(code, s string) string {
	if !useColor {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func green(s string) string  { return color("32", s) }
func red(s string) string    { return color("31", s) }
func yellow(s string) string { return color("33", s) }
func cyan(s string) string   { return color("36", s) }
func dim(s string) string    { return color("2", s) }
func bold(s string) string   { return color("1", s) }
