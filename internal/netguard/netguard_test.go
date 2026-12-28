package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHostAllowed(t *testing.T) {
	ok := []string{"github.com", "objects.githubusercontent.com", "huggingface.co", "us.aws.cdn.hf.co", "cas-bridge.xethub.hf.co", "GitHub.com."}
	bad := []string{"evilgithub.com", "github.com.evil.io", "example.com", "hf.co.attacker.net", "notgo.dev"}
	for _, h := range ok {
		if !HostAllowed(h) {
			t.Errorf("%s should be allowed", h)
		}
	}
	for _, h := range bad {
		if HostAllowed(h) {
			t.Errorf("%s should be blocked", h)
		}
	}
}

func TestLoopbackClientBlocksRemote(t *testing.T) {
	c := LoopbackClient()
	if _, err := c.Get("http://93.184.216.34/"); err == nil {
		t.Fatal("non-loopback request succeeded")
	}
}

func TestLoopbackClientAllowsLocal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer srv.Close()
	resp, err := LoopbackClient().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestDownloadClientOffline(t *testing.T) {
	_, err := DownloadClient(true).Get("https://github.com/")
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("err = %v, want ErrOffline", err)
	}
}

func TestDownloadClientRejectsHostAndScheme(t *testing.T) {
	c := DownloadClient(false)
	if _, err := c.Get("https://example.com/x"); err == nil {
		t.Fatal("non-allow-listed host accepted")
	}
	if _, err := c.Get("http://github.com/x"); err == nil {
		t.Fatal("plain http accepted")
	}
}
