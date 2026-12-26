package discovery

import (
	"context"
	"net/url"
	"testing"
	"time"
)

func TestServeAndDiscover(t *testing.T) {
	const port = 38977
	t.Setenv("CSHARE_DISCOVER_PORT", "38977")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ann := Announce{
		Magic:   Magic,
		Name:    "test-master",
		URL:     "http://192.0.2.1:7979",
		Version: "0.1.0",
		Token:   "secret",
	}
	errCh := make(chan error, 1)
	go func() { errCh <- Serve(ctx, port, ann, nil) }()

	var got *Announce
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err = Discover(ctx, 300*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if got.Magic != Magic || got.Name != "test-master" || got.Token != "secret" {
		t.Fatalf("unexpected announce: %+v", *got)
	}
	u, perr := url.Parse(got.URL)
	if perr != nil || u.Port() != "7979" || u.Hostname() == "" || u.Hostname() == "192.0.2.1" {
		t.Fatalf("URL host should be rewritten to reply source: %q (err=%v)", got.URL, perr)
	}

	cancel()
	select {
	case serr := <-errCh:
		if serr != nil {
			t.Fatalf("Serve returned error after cancel: %v", serr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not stop after ctx cancel")
	}
}
