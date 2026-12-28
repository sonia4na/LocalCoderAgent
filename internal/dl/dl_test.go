package dl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// rangeServer serves data with Range support; failAfter > 0 cuts the first response short.
func rangeServer(data []byte, failAfter int) (*httptest.Server, *int32) {
	var hits int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		start := 0
		if rg := r.Header.Get("Range"); rg != "" {
			s := strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-")
			start, _ = strconv.Atoi(s)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(data)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		}
		body := data[start:]
		if n == 1 && failAfter > 0 && failAfter < len(body) {
			w.Write(body[:failAfter])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Abort the connection so the client sees an unexpected EOF.
			panic(http.ErrAbortHandler)
		}
		w.Write(body)
	})), &hits
}

func TestFetchAndVerify(t *testing.T) {
	data := payload(300_000)
	srv, _ := rangeServer(data, 0)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "sub", "f.bin")
	err := Fetch(context.Background(), Spec{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: digest(data)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if digest(got) != digest(data) {
		t.Fatal("content mismatch")
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part left behind")
	}
}

func TestResumeAfterDroppedConnection(t *testing.T) {
	data := payload(500_000)
	srv, hits := rangeServer(data, 120_000)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "f.bin")
	err := Fetch(context.Background(), Spec{URL: srv.URL, Dest: dest, SHA256: digest(data)}, Options{RetryDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(hits) < 2 {
		t.Fatal("expected a resumed second request")
	}
	got, _ := os.ReadFile(dest)
	if digest(got) != digest(data) {
		t.Fatal("resumed file is corrupt")
	}
}

func TestSecondDownloadOfSameFileIsRefused(t *testing.T) {
	data := payload(100_000)
	release := make(chan struct{})
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data[:1000])
		w.(http.Flusher).Flush()
		close(started)
		<-release
		w.Write(data[1000:])
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "f.bin")
	spec := Spec{URL: srv.URL, Dest: dest, SHA256: digest(data)}

	errc := make(chan error, 1)
	go func() { errc <- Fetch(context.Background(), spec, Options{}) }()
	<-started

	if err := Fetch(context.Background(), spec, Options{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Fetch error = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if err := Fetch(context.Background(), spec, Options{}); err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	if _, err := os.Stat(dest + ".part.lock"); !os.IsNotExist(err) {
		t.Fatal("lock file left behind")
	}
}

func TestResumeFromExistingPart(t *testing.T) {
	data := payload(200_000)
	srv, _ := rangeServer(data, 0)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(dest+".part", data[:50_000], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Fetch(context.Background(), Spec{URL: srv.URL, Dest: dest, SHA256: digest(data)}, Options{}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if digest(got) != digest(data) {
		t.Fatal("content mismatch after resume")
	}
}

func TestHashMismatchDeletes(t *testing.T) {
	data := payload(10_000)
	srv, _ := rangeServer(data, 0)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "f.bin")
	err := Fetch(context.Background(), Spec{URL: srv.URL, Dest: dest, SHA256: digest([]byte("other"))}, Options{})
	if !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("err = %v, want ErrHashMismatch", err)
	}
	for _, p := range []string{dest, dest + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s should not exist", p)
		}
	}
}

func TestExistingVerifiedFileIsKept(t *testing.T) {
	data := payload(10_000)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&calls, 1) }))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "f.bin")
	_ = os.WriteFile(dest, data, 0o644)
	if err := Fetch(context.Background(), Spec{URL: srv.URL, Dest: dest, Size: int64(len(data)), SHA256: digest(data)}, Options{}); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatal("verified file was re-downloaded")
	}
}

func TestNotFoundIsFatalNoRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	err := Fetch(context.Background(), Spec{URL: srv.URL, Dest: filepath.Join(t.TempDir(), "x")}, Options{RetryDelay: time.Millisecond})
	if err == nil || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestCancelKeepsPartial(t *testing.T) {
	data := payload(100_000)
	srv, _ := rangeServer(data, 0)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dest := filepath.Join(t.TempDir(), "f.bin")
	err := Fetch(ctx, Spec{URL: srv.URL, Dest: dest}, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
