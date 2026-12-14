package pgwire

// proto.go: framing and body building for the PostgreSQL
// frontend/backend protocol, version 3.0.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/rohanthewiz/serr"
)

// maxMsgLen bounds one frame's body; anything larger is a corrupt or
// hostile stream.
const maxMsgLen = 1 << 26 // 64 MiB

// maxPreAuthLen bounds frames read before authentication completes: the
// startup packet and the SASL exchange. Postgres caps the startup
// packet at 10,000 bytes; 16 KiB is roomy for any real parameter set or
// SCRAM message. Without the tighter cap, every unauthenticated
// connection could buffer up to maxMsgLen before MaxConns or the
// credential check got a chance to refuse it — 64 MiB of attacker
// -controlled memory per socket, before any authentication.
const maxPreAuthLen = 1 << 14 // 16 KiB

// readBodyPrealloc caps how much of a message body is allocated up front.
// A frame may legitimately reach maxMsgLen, but the length prefix is
// wire-controlled: a client can declare the maximum and then send its
// bytes slowly (or never), so trusting the declared size for the initial
// allocation lets N idle connections pin N × 64 MiB before a single
// payload byte lands. Reading through a bytes.Buffer instead grows the
// allocation as real bytes arrive, so resident memory tracks what was
// actually received; a read deadline (see conn.armBodyDeadline) then reaps
// a connection that stalls part-way through a body.
const readBodyPrealloc = 1 << 16 // 64 KiB

// Startup request codes: the value a startup packet carries in its
// protocol-version field.
const (
	protoVersion3     = 196608 // 3.0
	codeSSLRequest    = 80877103
	codeGSSENCRequest = 80877104
	codeCancelRequest = 80877102
)

// Frontend message types.
const (
	msgQuery     = 'Q'
	msgParse     = 'P'
	msgBind      = 'B'
	msgDescribe  = 'D'
	msgExecute   = 'E'
	msgClose     = 'C'
	msgSync      = 'S'
	msgFlush     = 'H'
	msgTerminate = 'X'
	// 'p' is the frontend's one catch-all credential message; during
	// SCRAM it carries SASLInitialResponse and SASLResponse.
	msgSASLResponse = 'p'
)

// Authentication request codes: the int32 an 'R' (msgAuth) body opens
// with, telling the client what the server wants next.
const (
	authOK           = 0
	authSASL         = 10 // here are my SASL mechanisms; pick one
	authSASLContinue = 11 // mid-exchange challenge (server-first-message)
	authSASLFinal    = 12 // exchange done; server's proof (server-final-message)
)

// Backend message types.
const (
	msgAuth            = 'R'
	msgParameterStatus = 'S'
	msgBackendKeyData  = 'K'
	msgReadyForQuery   = 'Z'
	msgRowDescription  = 'T'
	msgDataRow         = 'D'
	msgCommandComplete = 'C'
	msgEmptyQuery      = 'I'
	msgErrorResponse   = 'E'
	msgParseComplete   = '1'
	msgBindComplete    = '2'
	msgCloseComplete   = '3'
	msgParamDesc       = 't'
	msgNoData          = 'n'
	msgNoticeResponse  = 'N'
	// msgPortalSuspended ends an Execute that delivered its row limit
	// with rows possibly left: the portal stays open, and a later
	// Execute on it continues where this one stopped (NP-30).
	msgPortalSuspended = 's'
	// msgNegotiateProtocol answers a startup that asked for a newer
	// 3.x minor version or sent _pq_. protocol options: the newest
	// minor version served and the options not recognized.
	msgNegotiateProtocol = 'v'
)

// readMessage reads one typed frontend frame: type byte, int32 length
// (self-inclusive), body.
func readMessage(r *bufio.Reader) (byte, []byte, error) {
	typ, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	body, err := readBody(r, maxMsgLen)
	return typ, body, err
}

// readMessagePreAuth is readMessage under the pre-authentication frame
// cap, for the SASL exchange.
func readMessagePreAuth(r *bufio.Reader) (byte, []byte, error) {
	typ, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	body, err := readBody(r, maxPreAuthLen)
	return typ, body, err
}

// readStartup reads one untyped startup frame (the client's first
// message has no type byte). Nothing is authenticated yet, so the small
// cap applies.
func readStartup(r *bufio.Reader) ([]byte, error) {
	return readBody(r, maxPreAuthLen)
}

func readBody(r *bufio.Reader, limit int) ([]byte, error) {
	var lb [4]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(lb[:])) - 4
	if n < 0 || n > limit {
		return nil, serr.New("bad message length", "length", fmt.Sprint(n))
	}
	if n == 0 {
		return nil, nil
	}
	// Pre-size to the smaller of the declared length and the prealloc cap;
	// bytes.Buffer.ReadFrom then grows the remainder geometrically as the
	// payload arrives, so a client that stalls after declaring a huge
	// length never forces the full allocation (see readBodyPrealloc).
	var buf bytes.Buffer
	buf.Grow(min(n, readBodyPrealloc))
	got, err := io.CopyN(&buf, r, int64(n))
	if err != nil {
		// CopyN reports a short stream as plain io.EOF; normalize a
		// partial read to io.ErrUnexpectedEOF so the contract matches the
		// io.ReadFull(body) this replaced (EOF only on a clean boundary).
		if err == io.EOF && got > 0 {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return buf.Bytes(), nil
}

// rbuf consumes a message body; the first short read latches bad, so
// callers can parse a whole message and check once.
type rbuf struct {
	b   []byte
	bad bool
}

func (r *rbuf) byte() byte {
	if r.bad || len(r.b) < 1 {
		r.bad = true
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

func (r *rbuf) u16() int {
	if r.bad || len(r.b) < 2 {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint16(r.b)
	r.b = r.b[2:]
	return int(v)
}

// count reads a u16 element count for a list whose elements take at
// least minSize bytes each, latching bad when the rest of the message
// cannot hold that many. Callers size their slices from it, so a count
// is checked before anything is allocated: a 12-byte Bind declaring
// 65535 parameters, formats and result formats allocated ~2.6 MiB of
// slices before the short read was noticed (NP-18).
func (r *rbuf) count(minSize int) int {
	n := r.u16()
	if r.bad || n*minSize > len(r.b) {
		r.bad = true
		return 0
	}
	return n
}

func (r *rbuf) u32() uint32 {
	if r.bad || len(r.b) < 4 {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *rbuf) cstr() string {
	if r.bad {
		return ""
	}
	for i, c := range r.b {
		if c == 0 {
			s := string(r.b[:i])
			r.b = r.b[i+1:]
			return s
		}
	}
	r.bad = true
	return ""
}

// bytesN consumes an int32-length-prefixed value; -1 is SQL NULL,
// returned as ok=false.
func (r *rbuf) bytesN() (v []byte, ok bool) {
	n := int(int32(r.u32()))
	if r.bad || n < 0 {
		return nil, false
	}
	if len(r.b) < n {
		r.bad = true
		return nil, false
	}
	v = r.b[:n:n]
	r.b = r.b[n:]
	return v, true
}

// wbuf builds a message body.
type wbuf []byte

func (b *wbuf) byte(v byte)   { *b = append(*b, v) }
func (b *wbuf) int16(v int)   { *b = binary.BigEndian.AppendUint16(*b, uint16(v)) }
func (b *wbuf) int32(v int)   { *b = binary.BigEndian.AppendUint32(*b, uint32(v)) }
func (b *wbuf) cstr(s string) { *b = append(append(*b, s...), 0) }
func (b *wbuf) raw(v []byte)  { *b = append(*b, v...) }
