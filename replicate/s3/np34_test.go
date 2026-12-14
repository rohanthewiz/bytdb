package s3

// np34_test.go: NP-34 (neon-relia-perf Phase 4) regression tests for
// the S3 client: transient-failure retries, no redirect following, a
// timeout per list page, and SigV4's (key, value) query ordering.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/serr"
)

// errText is an error's message and its serr context fields, where an
// unexpected response keeps its status and body.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error() + " " + strings.Join(serr.SErrFromErr(err).UserFields(), " ")
}

// scriptedClient points a client at handler, with a fast retry policy
// left at its defaults otherwise.
func scriptedClient(t *testing.T, handler http.HandlerFunc, cfg Config) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg.Endpoint, cfg.Region, cfg.Bucket = srv.URL, testRegion, testBucket
	cfg.AccessKey, cfg.SecretKey = testAccess, testSecret
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestRetriesTransientStatus: a 503 (S3's SlowDown) or 500 is retried
// and the operation succeeds. It used to fail on the first one.
func TestRetriesTransientStatus(t *testing.T) {
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError,
		http.StatusTooManyRequests, http.StatusRequestTimeout} {
		var calls atomic.Int32
		c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) <= 2 {
				w.WriteHeader(code)
				w.Write([]byte("<Error><Code>SlowDown</Code></Error>"))
				return
			}
			w.Write([]byte("payload"))
		}, Config{})
		data, err := c.Get(context.Background(), "k")
		if err != nil || string(data) != "payload" {
			t.Fatalf("status %d: %q %v after %d calls", code, data, err, calls.Load())
		}
		if calls.Load() != 3 {
			t.Fatalf("status %d: %d calls, want 3", code, calls.Load())
		}
	}
}

// TestNoRetryOnPermanentStatus: a 404 or 403 is final; retrying it
// would only delay the error.
func TestNoRetryOnPermanentStatus(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden} {
		var calls atomic.Int32
		c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(code)
		}, Config{})
		if err := c.Put(context.Background(), "k", []byte("x")); err == nil {
			t.Fatalf("status %d: Put succeeded", code)
		}
		if calls.Load() != 1 {
			t.Fatalf("status %d: %d calls, want 1", code, calls.Load())
		}
	}
}

// TestRetriesExhausted: retries stop after MaxRetries, and a negative
// MaxRetries disables them.
func TestRetriesExhausted(t *testing.T) {
	for _, tc := range []struct {
		max  int
		want int32
	}{{0, DefaultMaxRetries + 1}, {1, 2}, {-1, 1}} {
		var calls atomic.Int32
		c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}, Config{MaxRetries: tc.max})
		err := c.Delete(context.Background(), "k")
		if err == nil || !strings.Contains(errText(err), "502") {
			t.Fatalf("MaxRetries %d: %v", tc.max, err)
		}
		if calls.Load() != tc.want {
			t.Fatalf("MaxRetries %d: %d calls, want %d", tc.max, calls.Load(), tc.want)
		}
	}
}

// TestRetriesDroppedConnection: a connection the server drops without
// a response, and a body cut off mid-transfer, are network failures,
// retried like a 5xx.
func TestRetriesDroppedConnection(t *testing.T) {
	var calls atomic.Int32
	c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1: // no response at all
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case 2: // a promised 100-byte body that stops at 7
			w.Header().Set("Content-Length", "100")
			w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		default:
			w.Write([]byte("whole"))
		}
	}, Config{})
	data, err := c.Get(context.Background(), "k")
	if err != nil || string(data) != "whole" {
		t.Fatalf("got %q %v after %d calls", data, err, calls.Load())
	}
}

// TestRetryHonorsContext: a canceled context ends the retries at once.
func TestRetryHonorsContext(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}, Config{})
	if err := c.Put(ctx, "k", nil); err == nil {
		t.Fatal("Put succeeded")
	}
	if calls.Load() != 1 {
		t.Fatalf("%d calls after cancel, want 1", calls.Load())
	}
}

// TestRedirectNotFollowed: a 307 to another region is reported, with
// its body, instead of being re-sent under a signature for the old host.
func TestRedirectNotFollowed(t *testing.T) {
	var calls atomic.Int32
	c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Location", "http://elsewhere.invalid/"+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
		w.Write([]byte("<Error><Code>TemporaryRedirect</Code><Endpoint>eu</Endpoint></Error>"))
	}, Config{})
	err := c.Put(context.Background(), "k", []byte("x"))
	if err == nil || !strings.Contains(errText(err), "307") || !strings.Contains(errText(err), "TemporaryRedirect") {
		t.Fatalf("redirect: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("%d calls, want 1", calls.Load())
	}
}

// TestListPageTimeout: each page gets PageTimeout, so a hung page fails
// in about that long even under a caller context with no deadline.
func TestListPageTimeout(t *testing.T) {
	var calls atomic.Int32
	c := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Write([]byte(`<ListBucketResult><IsTruncated>true</IsTruncated>` +
				`<NextContinuationToken>t2</NextContinuationToken><Contents><Key>a</Key></Contents></ListBucketResult>`))
			return
		}
		<-r.Context().Done() // the second page never answers
	}, Config{PageTimeout: 100 * time.Millisecond, MaxRetries: -1})
	start := time.Now()
	if _, err := c.List(context.Background(), ""); err == nil {
		t.Fatal("List of a hung page succeeded")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("hung page took %v", d)
	}
}

// TestCanonicalQueryKeyOrder: SigV4 sorts by key, then value. Sorting
// the joined "k=v" strings put "a-b" before "a", because '-' sorts
// below '='.
func TestCanonicalQueryKeyOrder(t *testing.T) {
	got := canonicalQueryString(url.Values{"a-b": {"2"}, "a": {"9", "1"}})
	if want := "a=1&a=9&a-b=2"; got != want {
		t.Fatalf("canonical query %q, want %q", got, want)
	}
}
