package sql

// encode.go: encode(bytea, format), decode(text, format) and to_hex
// (N-126), ported from Postgres's encode.c and to_hex32/to_hex64 so the
// text and the errors are Postgres's own: line-wrapped base64, the
// escape format's octal forms, whitespace skipped where Postgres skips
// it, and padding read as Postgres reads it.

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/serr"
)

// int4Suffix marks to_hex's integer variant (funcCall.variant style):
// the 32-bit two's complement of a negative value.
const int4Suffix = "~int4"

// toHex is to_hex at a width: 'ffffffff' for -1 as an integer,
// 'ffffffffffffffff' as a bigint.
func toHex(v int64, bits int) string {
	if bits == 32 {
		return strconv.FormatUint(uint64(uint32(v)), 16)
	}
	return strconv.FormatUint(uint64(v), 16)
}

// binaryFormat matches a format name as pg_find_encoding does
// (case-insensitively); "" when unknown.
func binaryFormat(f string) string {
	for _, n := range [...]string{"hex", "base64", "escape"} {
		if strings.EqualFold(f, n) {
			return n
		}
	}
	return ""
}

func errUnknownEncoding(f string) error {
	return serr.New(`unrecognized encoding: "` + f + `"`)
}

// pgEncode is encode(data, format).
func pgEncode(b []byte, format string) (string, error) {
	switch binaryFormat(format) {
	case "hex":
		const digits = "0123456789abcdef"
		out := make([]byte, 2*len(b))
		for i, c := range b {
			out[2*i], out[2*i+1] = digits[c>>4], digits[c&15]
		}
		return string(out), nil
	case "base64":
		return base64Encode(b), nil
	case "escape":
		// esc_enc: NUL and high-bit bytes as \ooo, a backslash doubled,
		// every other byte as itself (control characters included).
		var out []byte
		for _, c := range b {
			switch {
			case c == 0 || c >= 0x80:
				out = append(out, '\\', '0'+c>>6, '0'+(c>>3)&7, '0'+c&7)
			case c == '\\':
				out = append(out, '\\', '\\')
			default:
				out = append(out, c)
			}
		}
		return string(out), nil
	}
	return "", errUnknownEncoding(format)
}

// pgDecode is decode(text, format).
func pgDecode(s, format string) ([]byte, error) {
	switch binaryFormat(format) {
	case "hex":
		return hexDecode(s)
	case "base64":
		return base64Decode(s)
	case "escape":
		return escapeDecode(s)
	}
	return nil, errUnknownEncoding(format)
}

const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// base64Encode ports pg_base64_encode: standard alphabet with padding,
// and a newline after every 76 characters, the last line included when
// it is exactly full (57 bytes encode to 76 characters and "\n").
func base64Encode(src []byte) string {
	var out []byte
	buf, pos := uint32(0), 2
	lend := 76
	for _, c := range src {
		buf |= uint32(c) << (uint(pos) << 3)
		pos--
		if pos < 0 {
			out = append(out, base64Alphabet[buf>>18&0x3f], base64Alphabet[buf>>12&0x3f],
				base64Alphabet[buf>>6&0x3f], base64Alphabet[buf&0x3f])
			buf, pos = 0, 2
		}
		if len(out) >= lend {
			out = append(out, '\n')
			lend = len(out) + 76
		}
	}
	if pos != 2 {
		third := byte('=')
		if pos == 0 {
			third = base64Alphabet[buf>>6&0x3f]
		}
		out = append(out, base64Alphabet[buf>>18&0x3f], base64Alphabet[buf>>12&0x3f], third, '=')
	}
	return string(out)
}

// base64Decode ports pg_base64_decode. Whitespace is skipped anywhere.
// '=' may stand only where padding can (third or fourth of a quad); once
// seen, every later quad yields as many bytes as the padded one did, as
// in Postgres ('aGVsbA==aGVs' is \x68656c6c68). A partial final quad is
// "invalid base64 end sequence".
func base64Decode(s string) ([]byte, error) {
	var out []byte
	buf, pos, end := uint32(0), 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		var b uint32
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			continue
		case c == '=':
			if end == 0 {
				switch pos {
				case 2:
					end = 1
				case 3:
					end = 2
				default:
					return nil, serr.New(`unexpected "=" while decoding base64 sequence`)
				}
			}
		default:
			k := strings.IndexByte(base64Alphabet, c)
			if k < 0 {
				_, n := utf8.DecodeRuneInString(s[i:])
				return nil, serr.New(`invalid symbol "` + s[i:i+n] + `" found while decoding base64 sequence`)
			}
			b = uint32(k)
		}
		buf = buf<<6 + b
		pos++
		if pos == 4 {
			out = append(out, byte(buf>>16))
			if end == 0 || end > 1 {
				out = append(out, byte(buf>>8))
			}
			if end == 0 || end > 2 {
				out = append(out, byte(buf))
			}
			buf, pos = 0, 0
		}
	}
	if pos != 0 {
		return nil, serr.New("invalid base64 end sequence",
			"hint", "Input data is missing padding, is truncated, or is otherwise corrupted.")
	}
	if out == nil {
		out = []byte{}
	}
	return out, nil
}

// hexDecode ports hex_decode_safe: whitespace is skipped before a pair,
// not inside one ('0 0' is an invalid digit " ").
func hexDecode(s string) ([]byte, error) {
	out := []byte{}
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			i++
			continue
		}
		hi, err := hexDigit(s, i)
		if err != nil {
			return nil, err
		}
		i++
		if i >= len(s) {
			return nil, serr.New("invalid hexadecimal data: odd number of digits")
		}
		lo, err := hexDigit(s, i)
		if err != nil {
			return nil, err
		}
		i++
		out = append(out, hi<<4|lo)
	}
	return out, nil
}

func hexDigit(s string, i int) (byte, error) {
	switch c := s[i]; {
	case '0' <= c && c <= '9':
		return c - '0', nil
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, nil
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, nil
	}
	_, n := utf8.DecodeRuneInString(s[i:])
	return 0, serr.New(`invalid hexadecimal digit: "` + s[i:i+n] + `"`)
}

// escapeDecode ports esc_dec: \\ is a backslash, \ooo (first digit 0-3)
// a byte, any other backslash Postgres's bytea input error; every other
// byte stands for itself.
func escapeDecode(s string) ([]byte, error) {
	out := []byte{}
	for i := 0; i < len(s); {
		switch {
		case s[i] != '\\':
			out = append(out, s[i])
			i++
		case i+3 < len(s) && '0' <= s[i+1] && s[i+1] <= '3' && '0' <= s[i+2] && s[i+2] <= '7' &&
			'0' <= s[i+3] && s[i+3] <= '7':
			out = append(out, (s[i+1]-'0')<<6|(s[i+2]-'0')<<3|(s[i+3]-'0'))
			i += 4
		case i+1 < len(s) && s[i+1] == '\\':
			out = append(out, '\\')
			i += 2
		default:
			return nil, serr.New("invalid input syntax for type bytea")
		}
	}
	return out, nil
}

// int4Shaped reports whether an integer argument is one Postgres would
// type integer (or smallint), for to_hex's width: an untyped literal in
// int32 range, a cast to integer or smallint, or a column declared so.
// Everything else (arithmetic, generate_series, bigint) is a bigint
// here, as every bytdb integer expression is at run time.
func int4Shaped(e Expr, ts *tscope) bool {
	switch n := e.(type) {
	case *ExLit:
		v, ok := n.Val.(int64)
		return ok && !n.Bound && v >= -1<<31 && v < 1<<31
	case *ExCast:
		switch n.Type {
		case "int", "integer", "int4", "smallint", "int2":
			return true
		}
	case *ExCol:
		for s := ts; s != nil; s = s.outer {
			if s.sc == nil {
				continue
			}
			if ord, err := s.sc.resolve(n.Col); err == nil {
				c := s.sc.column(ord)
				return c.Type == bytdb.TInt && (c.IntBytes == 2 || c.IntBytes == 4)
			}
		}
	}
	return false
}
