package s3

// NP-50: Get reads a body of declared length into one exact-size buffer,
// and the transport keeps enough idle connections for Restore's workers.

import (
	"bytes"
	"io"
	"net/http"
	"testing"
)

func TestNP50ReadBody(t *testing.T) {
	body := bytes.Repeat([]byte("chunk"), 1000)
	resp := func(data []byte, n int64) *http.Response {
		return &http.Response{Body: io.NopCloser(bytes.NewReader(data)), ContentLength: n}
	}
	got, err := readBody(resp(body, int64(len(body))))
	if err != nil || !bytes.Equal(got, body) || cap(got) != len(body) {
		t.Fatalf("declared length: %d bytes (cap %d), %v", len(got), cap(got), err)
	}
	if got, err := readBody(resp(body, -1)); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("unknown length: %d bytes, %v", len(got), err)
	}
	if got, err := readBody(resp(nil, 0)); err != nil || len(got) != 0 {
		t.Fatalf("empty body: %q, %v", got, err)
	}
	// A body shorter than declared is an error (Get retries it as
	// transient), never a short object.
	if _, err := readBody(resp(body[:10], int64(len(body)))); err != io.ErrUnexpectedEOF {
		t.Fatalf("short body: %v", err)
	}
	// A declaration past the prealloc cap is not trusted for the
	// allocation; the body is read as it comes.
	if got, err := readBody(resp([]byte("small"), maxGetPrealloc+1)); err != nil || string(got) != "small" {
		t.Fatalf("huge declaration: %q, %v", got, err)
	}
}

func TestNP50IdleConnsPerHost(t *testing.T) {
	tr, ok := defaultHTTPClient().Transport.(*http.Transport)
	if !ok || tr.MaxIdleConnsPerHost < restoreWorkersForTest() {
		t.Fatalf("MaxIdleConnsPerHost %d, below the restore workers", tr.MaxIdleConnsPerHost)
	}
}

// restoreWorkersForTest is how many fetches Restore runs at once
// (replicate's restoreWorkers, which this package cannot import).
func restoreWorkersForTest() int { return 6 }
