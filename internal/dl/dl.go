// Package dl downloads large files resumably and verifies them by SHA-256.
package dl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Spec describes one file to fetch.
type Spec struct {
	URL    string
	Dest   string // final path; the partial file is Dest + ".part"
	Size   int64  // expected size in bytes (0 = unknown)
	SHA256 string // expected lowercase hex digest ("" = skip verification)
}

// Progress is reported roughly once per second.
type Progress struct {
	Done  int64
	Total int64
	Rate  float64 // bytes/second, smoothed
}

// ETA returns the remaining time, or 0 if it cannot be estimated.
func (p Progress) ETA() time.Duration {
	if p.Rate <= 0 || p.Total <= p.Done {
		return 0
	}
	return time.Duration(float64(p.Total-p.Done)/p.Rate) * time.Second
}

// Options tunes retry behaviour; zero values give sensible defaults.
type Options struct {
	Client     *http.Client
	Retries    int           // attempts after the first (default 6)
	RetryDelay time.Duration // base delay, doubled each attempt (default 2s)
	OnProgress func(Progress)
}

// ErrHashMismatch means the finished file did not match the expected digest; the file has been deleted.
var ErrHashMismatch = errors.New("downloaded file failed SHA-256 verification")

// ErrBusy means another process is already downloading the same file.
var ErrBusy = errors.New("another download of this file is already running")

// Fetch downloads spec to spec.Dest, resuming a previous partial file when possible.
// An existing Dest of the expected size (and digest, when given and verify is true) is kept.
func Fetch(ctx context.Context, spec Spec, o Options) error {
	if o.Client == nil {
		o.Client = http.DefaultClient
	}
	if o.Retries == 0 {
		o.Retries = 6
	}
	if o.RetryDelay == 0 {
		o.RetryDelay = 2 * time.Second
	}
	if st, err := os.Stat(spec.Dest); err == nil && !st.IsDir() {
		if spec.Size == 0 || st.Size() == spec.Size {
			if spec.SHA256 == "" {
				return nil
			}
			if ok, _ := VerifyFile(spec.Dest, spec.SHA256); ok {
				return nil
			}
		}
		if err := os.Remove(spec.Dest); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(spec.Dest), 0o755); err != nil {
		return err
	}
	part := spec.Dest + ".part"
	unlock, err := lockFile(part + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	var lastErr error
	delay := o.RetryDelay
	for attempt := 0; attempt <= o.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay *= 2
		}
		done, err := fetchOnce(ctx, spec, part, o)
		if err == nil {
			return finish(spec, part, done)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var fatal *fatalError
		if errors.As(err, &fatal) {
			return fatal.err
		}
		lastErr = err
	}
	return fmt.Errorf("download failed after %d attempts: %w", o.Retries+1, lastErr)
}

type fatalError struct{ err error }

func (f *fatalError) Error() string { return f.err.Error() }

func finish(spec Spec, part string, size int64) error {
	if spec.Size > 0 && size != spec.Size {
		_ = os.Remove(part)
		return fmt.Errorf("size mismatch: got %d bytes, expected %d", size, spec.Size)
	}
	if spec.SHA256 != "" {
		ok, err := VerifyFile(part, spec.SHA256)
		if err != nil {
			return err
		}
		if !ok {
			_ = os.Remove(part)
			return ErrHashMismatch
		}
	}
	return os.Rename(part, spec.Dest)
}

// fetchOnce makes a single (possibly ranged) request and appends to the partial file.
func fetchOnce(ctx context.Context, spec Spec, part string, o Options) (int64, error) {
	var have int64
	if st, err := os.Stat(part); err == nil {
		have = st.Size()
	}
	if spec.Size > 0 && have > spec.Size {
		_ = os.Remove(part)
		have = 0
	}
	if spec.Size > 0 && have == spec.Size {
		return have, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.URL, nil)
	if err != nil {
		return 0, &fatalError{err}
	}
	req.Header.Set("User-Agent", "lca")
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return have, err
	}
	defer resp.Body.Close()

	total := spec.Size
	switch resp.StatusCode {
	case http.StatusOK:
		have = 0 // server ignored Range (or none was sent): restart
		if total == 0 {
			total = resp.ContentLength
		}
	case http.StatusPartialContent:
		if total == 0 {
			total = parseTotal(resp.Header.Get("Content-Range"))
		}
	case http.StatusRequestedRangeNotSatisfiable:
		// The partial file is not a prefix of what the server has; start over.
		_ = os.Remove(part)
		return 0, errors.New("server rejected resume offset; restarting")
	case http.StatusNotFound, http.StatusForbidden, http.StatusUnauthorized, http.StatusGone:
		return have, &fatalError{fmt.Errorf("server returned %s for %s", resp.Status, redact(spec.URL))}
	default:
		return have, fmt.Errorf("server returned %s", resp.Status)
	}

	flags := os.O_CREATE | os.O_WRONLY
	if have == 0 {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return have, &fatalError{err}
	}
	defer f.Close()

	buf := make([]byte, 1<<20)
	done := have
	lastReport, lastBytes := time.Now(), done
	var rate float64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return done, &fatalError{werr}
			}
			done += int64(n)
		}
		if o.OnProgress != nil {
			if dt := time.Since(lastReport); dt >= time.Second || rerr == io.EOF {
				inst := float64(done-lastBytes) / dt.Seconds()
				if rate == 0 {
					rate = inst
				} else {
					rate = 0.7*rate + 0.3*inst
				}
				o.OnProgress(Progress{Done: done, Total: total, Rate: rate})
				lastReport, lastBytes = time.Now(), done
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return done, rerr
		}
	}
	if total > 0 && done < total {
		return done, io.ErrUnexpectedEOF
	}
	return done, nil
}

func parseTotal(contentRange string) int64 {
	if i := strings.LastIndex(contentRange, "/"); i >= 0 {
		if n, err := strconv.ParseInt(contentRange[i+1:], 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func redact(u string) string {
	if i := strings.Index(u, "?"); i >= 0 {
		return u[:i]
	}
	return u
}

// VerifyFile checks a file against a lowercase hex SHA-256.
func VerifyFile(path, want string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 4<<20)); err != nil {
		return false, err
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want), nil
}
