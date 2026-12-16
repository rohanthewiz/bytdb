// Package s3 is a minimal, dependency-free S3-compatible object store
// client implementing replicate.Storage: Put, Get, List (V2), Delete,
// with AWS Signature Version 4 signing over net/http.
//
// It deliberately covers only what replication needs — no multipart
// uploads, ACLs, or bucket management — which keeps it a few hundred
// lines of stdlib and auditable end to end. It works against AWS S3
// and the S3-compatible stores this feature targets (Linode Object
// Storage, IDrive e2, MinIO, Backblaze B2, ...).
package s3

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rohanthewiz/serr"
)

// defaultHTTPClient bounds how long a request may stall while still
// allowing arbitrarily large bodies. A blanket http.Client.Timeout
// cannot be used: it caps the WHOLE request including the response body,
// which would break a multi-GB restore Get. Instead the transport bounds
// only the phases a black-holed or half-open endpoint stalls in — the
// TCP dial, the TLS handshake, and the wait for response headers — so a
// dead endpoint fails a ship/restore in seconds (letting the next tick
// retry) instead of blocking the replicator, and via shipMu all of
// replication, indefinitely. http.DefaultClient sets none of these.
//
// Redirects are not followed (NP-34). S3 answers a request sent to the
// wrong region or endpoint with a 301/307 naming the right one. Following
// it re-sends a request whose SigV4 signature covers the old host, so it
// can only fail, and the follow hides the store's explanation behind a
// signature error. Returning the 3xx surfaces it through statusErr with
// the body that says what to fix.
func defaultHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          100,
			// net/http keeps 2 idle connections per host by default, but
			// Restore fetches with restoreWorkers (6) at once from one
			// endpoint: 4 of every 6 finished requests closed their
			// connection, and the next fetch paid a fresh TCP and TLS
			// handshake (NP-50). 16 covers the workers with room for a
			// concurrent ship.
			MaxIdleConnsPerHost: 16,
		},
	}
}

// Config identifies the bucket and credentials.
type Config struct {
	// Endpoint is the store's base URL, e.g.
	// "https://us-east-1.linodeobjects.com" or "http://localhost:9000".
	Endpoint string
	// Region for SigV4 scoping, e.g. "us-east-1". S3-compatibles often
	// accept anything here but AWS requires the real one.
	Region string
	// Bucket must already exist; this client never creates buckets.
	Bucket string

	AccessKey string
	SecretKey string

	// SessionToken is the third part of temporary credentials (an IAM
	// role, an STS AssumeRole, an EC2/ECS instance profile). When set it
	// is sent as X-Amz-Security-Token and covered by the signature, as
	// SigV4 requires; static access keys leave it empty. Temporary
	// credentials expire, so a long-running replicator needs a client
	// rebuilt with fresh ones before then — this client does not
	// refresh credentials itself.
	SessionToken string

	// VirtualHost switches addressing from path-style
	// (endpoint/bucket/key — the default, and what most S3-compatibles
	// prefer) to virtual-hosted style (bucket.endpoint/key — AWS's
	// standard).
	VirtualHost bool

	// HTTPClient overrides http.DefaultClient, e.g. to set timeouts.
	HTTPClient *http.Client

	// MaxRetries is how many times a request that failed transiently is
	// retried: a network error, or a 408, 429 or 5xx response. Object
	// stores shed load with 503 SlowDown and 500 InternalError as a
	// matter of course, and S3's own guidance is to retry them with
	// backoff. Every operation here is idempotent (PUT of an immutable
	// key, GET, DELETE, LIST), so a retry is always safe. Zero means
	// DefaultMaxRetries; negative disables retrying.
	MaxRetries int

	// PageTimeout bounds each ListObjectsV2 page request, so a listing
	// of many pages gets time per page rather than one deadline for the
	// whole walk. Zero means DefaultPageTimeout; negative leaves pages
	// bounded only by the caller's context.
	PageTimeout time.Duration
}

// DefaultMaxRetries and DefaultPageTimeout are the Config defaults.
const (
	DefaultMaxRetries  = 3
	DefaultPageTimeout = 30 * time.Second
)

// Client implements replicate.Storage against one bucket.
type Client struct {
	cfg  Config
	base *url.URL // scheme + host to hit (bucket folded in when VirtualHost)
	http *http.Client
}

// New validates cfg and returns a ready client. No network call is
// made; a bad endpoint or credential surfaces on first use.
func New(cfg Config) (*Client, error) {
	switch {
	case cfg.Endpoint == "":
		return nil, serr.New("s3: endpoint is required")
	case cfg.Bucket == "":
		return nil, serr.New("s3: bucket is required")
	case cfg.Region == "":
		return nil, serr.New("s3: region is required")
	case cfg.AccessKey == "" || cfg.SecretKey == "":
		return nil, serr.New("s3: credentials are required")
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, serr.Wrap(err, "op", "parse endpoint", "endpoint", cfg.Endpoint)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, serr.New("s3: endpoint must be http(s)", "endpoint", cfg.Endpoint)
	}
	if cfg.VirtualHost {
		u.Host = cfg.Bucket + "." + u.Host
	}
	c := &Client{cfg: cfg, base: u, http: cfg.HTTPClient}
	if c.http == nil {
		c.http = defaultHTTPClient()
	}
	return c, nil
}

// objectURL returns the request URL and the canonical URI path for key
// ("" addresses the bucket itself, for List).
func (c *Client) objectURL(key string) (*url.URL, string) {
	path := "/"
	if !c.cfg.VirtualHost {
		path += c.cfg.Bucket
		if key != "" {
			path += "/"
		}
	}
	path += uriEncode(key, true)
	u := *c.base
	// RawPath preserves our canonical encoding on the wire, so the
	// bytes signed are the bytes sent.
	u.Path, u.RawPath = mustPathUnescape(path), path
	return &u, path
}

// Put implements replicate.Storage. S3's PUT is atomic: the object
// appears complete or not at all, which is exactly the property the
// replicator's chunk protocol relies on.
func (c *Client) Put(ctx context.Context, key string, data []byte) error {
	return c.retry(ctx, func(ctx context.Context) error {
		resp, err := c.do(ctx, http.MethodPut, key, nil, data)
		if err != nil {
			return err
		}
		return drainAndCheck(resp, "put", key, http.StatusOK)
	})
}

// Get implements replicate.Storage.
func (c *Client) Get(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := c.retry(ctx, func(ctx context.Context) error {
		resp, err := c.do(ctx, http.MethodGet, key, nil, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return statusErr(resp, "get", key)
		}
		// A body cut off mid-transfer (a reset connection) is as
		// transient as a failed request, so the read is inside the retry.
		if data, err = readBody(resp); err != nil {
			return transient(serr.Wrap(err, "op", "get body", "key", key))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

// maxGetPrealloc caps how much of a declared Content-Length Get trusts
// for its up-front allocation. Chunks are at most MaxChunkBytes (8 MiB
// by default); a larger declaration falls back to growing as bytes
// arrive.
const maxGetPrealloc = 64 << 20

// readBody reads a Get response's body into one exact-size buffer when
// the store declared its length (NP-50). io.ReadAll starts at 512 bytes
// and grows by doubling, so an 8 MiB chunk went through ~15
// reallocations, ~16 MiB of garbage per chunk, and ended in a buffer up
// to twice its size; a Restore holds six at once. net/http stops the
// body at Content-Length and reports a short one as
// io.ErrUnexpectedEOF, so ReadFull reads exactly the object.
func readBody(resp *http.Response) ([]byte, error) {
	n := resp.ContentLength
	if n < 0 || n > maxGetPrealloc {
		return io.ReadAll(resp.Body)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(resp.Body, data); err != nil {
		return nil, err
	}
	return data, nil
}

// Delete implements replicate.Storage. S3 returns 204 for missing keys
// too, giving the idempotency the interface asks for.
func (c *Client) Delete(ctx context.Context, key string) error {
	return c.retry(ctx, func(ctx context.Context) error {
		resp, err := c.do(ctx, http.MethodDelete, key, nil, nil)
		if err != nil {
			return err
		}
		return drainAndCheck(resp, "delete", key, http.StatusNoContent, http.StatusOK)
	})
}

// --- retries (NP-34) ---
//
// One attempt used to be all an operation got, so a single 503 SlowDown,
// the store's normal way of shedding load, failed the whole ship or
// restore. The replicator's next tick re-ships, but a restore has no
// next tick: one 503 among thousands of chunk fetches failed it.
//
//	attempt 1 ──fail(transient)──► sleep U(0, 100ms)
//	attempt 2 ──fail(transient)──► sleep U(0, 200ms)
//	attempt 3 ──fail(transient)──► sleep U(0, 400ms)
//	attempt 4 ──fail──► the error
//
// The sleeps are "full jitter" (a uniform draw up to the exponential
// cap), so many clients that failed together do not retry together. A
// permanent failure (403, 404, a malformed request) returns at once,
// and so does a canceled or expired context: the caller's deadline is
// the outer bound on everything here.

// retryBase and retryCap shape the backoff above.
const (
	retryBase = 100 * time.Millisecond
	retryCap  = 2 * time.Second
)

// transientErr marks an error worth retrying.
type transientErr struct{ err error }

func (e *transientErr) Error() string { return e.err.Error() }
func (e *transientErr) Unwrap() error { return e.err }

func transient(err error) error { return &transientErr{err} }

// retry runs op until it succeeds, fails permanently, runs out of
// attempts, or ctx ends. It returns op's last error, unwrapped from its
// transient marker.
func (c *Client) retry(ctx context.Context, op func(context.Context) error) error {
	retries := c.cfg.MaxRetries
	if retries == 0 {
		retries = DefaultMaxRetries
	}
	for attempt := 0; ; attempt++ {
		err := op(ctx)
		var te *transientErr
		if !errors.As(err, &te) {
			return err // nil, or permanent
		}
		if attempt >= retries || ctx.Err() != nil {
			return te.err
		}
		backoff := min(retryBase<<attempt, retryCap)
		t := time.NewTimer(time.Duration(rand.Int64N(int64(backoff) + 1)))
		select {
		case <-ctx.Done():
			t.Stop()
			return te.err
		case <-t.C:
		}
	}
}

// retryableStatus reports whether a response status is worth a retry:
// 408 Request Timeout, 429 Too Many Requests, and every 5xx.
func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

// listResult mirrors the ListObjectsV2 response envelope, keys only.
type listResult struct {
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Keys                  []string `xml:"Contents>Key"`
}

// List implements replicate.Storage, paging ListObjectsV2 until the
// full ascending key set is collected.
func (c *Client) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		page, err := c.listPage(ctx, prefix, q)
		if err != nil {
			return nil, err
		}
		keys = append(keys, page.Keys...)
		if !page.IsTruncated {
			return keys, nil
		}
		// A truncated page without a continuation token cannot be
		// continued. Returning what was collected would hand the caller
		// a silently partial listing — and both of its callers act on
		// absence: restore would pick an older generation or report
		// missing chunks, and pruning would count too few generations.
		// (deep-look D-34)
		if page.NextContinuationToken == "" {
			return nil, serr.New("s3: truncated list page without a continuation token",
				"prefix", prefix, "keysSoFar", fmt.Sprint(len(keys)))
		}
		token = page.NextContinuationToken
	}
}

// listPage fetches and decodes one ListObjectsV2 page, retried as a
// unit and bounded by its own PageTimeout (NP-34). The caller's context
// used to be the only bound, and replicate gives a whole listing one
// operation timeout, so a bucket large enough to need many pages could
// not finish listing within it, and restore or a generation roll failed
// on a healthy store. The body is drained before it is closed, so the
// connection goes back to the pool for the next page instead of being
// torn down.
func (c *Client) listPage(ctx context.Context, prefix string, q url.Values) (*listResult, error) {
	var page listResult
	err := c.retry(ctx, func(ctx context.Context) error {
		if d := c.cfg.PageTimeout; d >= 0 {
			if d == 0 {
				d = DefaultPageTimeout
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d)
			defer cancel()
		}
		resp, err := c.do(ctx, http.MethodGet, "", q, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return statusErr(resp, "list", prefix)
		}
		page = listResult{}
		err = xml.NewDecoder(resp.Body).Decode(&page)
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrain))
		if err != nil {
			// A page cut off mid-body is transient; one that arrived
			// whole and does not parse is not.
			if errors.Is(err, io.ErrUnexpectedEOF) || ctx.Err() != nil {
				return transient(serr.Wrap(err, "op", "read list response", "prefix", prefix))
			}
			return serr.Wrap(err, "op", "decode list response", "prefix", prefix)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &page, nil
}

// maxDrain bounds how much of an unread response body is drained so its
// connection can be reused. Past it, closing and redialing is cheaper.
const maxDrain = 64 << 10

// do builds, signs, and sends one request. body is nil for GET/DELETE.
func (c *Client) do(ctx context.Context, method, key string, query url.Values, body []byte) (*http.Response, error) {
	u, canonicalPath := c.objectURL(key)
	// The wire query is built with the same strict encoder the
	// signature uses (url.Values.Encode would differ on spaces: '+'
	// versus the canonical %20), so the bytes signed are exactly the
	// bytes sent and no server-side re-canonicalization can disagree.
	canonicalQuery := canonicalQueryString(query)
	u.RawQuery = canonicalQuery
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, serr.Wrap(err, "op", "build request", "key", key)
	}
	req.ContentLength = int64(len(body))
	c.sign(req, canonicalPath, canonicalQuery, body, time.Now().UTC())
	resp, err := c.http.Do(req)
	if err != nil {
		err = serr.Wrap(err, "op", strings.ToLower(method), "key", key)
		if ctx.Err() == nil {
			// A refused or reset connection, a dial or header timeout:
			// the network, not the request, so worth another attempt. A
			// canceled or expired ctx is the caller's decision, never
			// retried.
			return nil, transient(err)
		}
		return nil, err
	}
	return resp, nil
}

// sign applies AWS Signature Version 4 with the payload hash carried in
// x-amz-content-sha256 (the S3 variant of SigV4). The payload is always
// fully in memory here, so real hashing costs little and avoids the
// UNSIGNED-PAYLOAD escape hatch some stores reject over plain http.
func (c *Client) sign(req *http.Request, canonicalPath, canonicalQuery string, body []byte, now time.Time) {
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := hex.EncodeToString(sha256Sum(body))

	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	// Canonical headers are lower-cased and sorted by name; the session
	// token, when present, sorts last and must be signed — AWS rejects a
	// request whose security token is sent but not covered.
	canonicalHeaders := "host:" + req.URL.Host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	if tok := strings.TrimSpace(c.cfg.SessionToken); tok != "" {
		req.Header.Set("X-Amz-Security-Token", tok)
		canonicalHeaders += "x-amz-security-token:" + tok + "\n"
		signedHeaders += ";x-amz-security-token"
	}

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalPath,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := dateStamp + "/" + c.cfg.Region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(sha256Sum([]byte(canonicalRequest))),
	}, "\n")

	// Signing key: a four-stage HMAC chain rooted in the secret.
	kDate := hmacSHA256([]byte("AWS4"+c.cfg.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.cfg.Region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.cfg.AccessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
}

// canonicalQueryString renders query per SigV4: keys and values
// strictly URI-encoded, sorted by encoded key and then by encoded value,
// joined with '&'.
//
// The sort is on the (key, value) pair, not on the joined "key=value"
// text (NP-34). The two differ when one key is a prefix of another: SigV4
// puts "a" before "a-b", but the joined strings compare '=' (0x3D)
// against '-' (0x2D) and put "a-b=..." first. The signature then
// covered a different canonical request than the store computes, and
// it refused the request.
func canonicalQueryString(query url.Values) string {
	type kv struct{ k, v string }
	var pairs []kv
	for k, vs := range query {
		ek := uriEncode(k, false)
		for _, v := range vs {
			pairs = append(pairs, kv{ek, uriEncode(v, false)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func sha256Sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func hmacSHA256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// uriEncode is AWS's URI encoding: unreserved characters
// (A-Za-z0-9-._~) pass through, everything else becomes uppercase
// %XX per byte; '/' passes through only in paths.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~',
			keepSlash && c == '/':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// mustPathUnescape decodes an encoded path for url.URL.Path; our
// encoder only ever produces valid escapes, so failure is impossible.
func mustPathUnescape(p string) string {
	out, err := url.PathUnescape(p)
	if err != nil {
		return p
	}
	return out
}

// drainAndCheck consumes and closes the response, accepting any of the
// given status codes.
func drainAndCheck(resp *http.Response, op, key string, okCodes ...int) error {
	defer resp.Body.Close()
	if slices.Contains(okCodes, resp.StatusCode) {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return statusErr(resp, op, key)
}

// statusErr wraps an unexpected response, keeping a snippet of the
// body — S3 errors carry their reason as XML text. A status worth
// retrying (408, 429, 5xx) comes back marked transient. The rest of the
// body is drained so the connection can carry the retry.
func statusErr(resp *http.Response, op, key string) error {
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrain))
	err := serr.New("s3: unexpected response",
		"op", op, "key", key, "status", resp.Status, "body", string(snippet))
	if retryableStatus(resp.StatusCode) {
		return transient(err)
	}
	return err
}
