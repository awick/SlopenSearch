// Package ojson has the JSON building blocks of the server's responses:
// objects that keep their key order and pre-encoded values.
package ojson

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// KV is one member of an Object. It is an alias of an unnamed struct type so
// that other packages can write unkeyed Object literals.
type KV = struct {
	K string
	V any
}

// Object is a JSON object that keeps the order of its members.
type Object []KV

// Verbatim is already encoded JSON, written as is.
type Verbatim []byte

func (v Verbatim) MarshalJSON() ([]byte, error) { return v, nil }

// Index returns the position of the first member named key, or -1.
func (o Object) Index(key string) int {
	for i, kv := range o {
		if kv.K == key {
			return i
		}
	}
	return -1
}

const hexDigits = "0123456789abcdef"

func appendString(dst []byte, s string) []byte {
	// Fast path: printable ASCII without '"' or '\'.
	simple := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c >= 0x80 {
			simple = false
			break
		}
	}
	if simple {
		dst = append(dst, '"')
		dst = append(dst, s...)
		dst = append(dst, '"')
		return dst
	}
	// If there are non-ASCII bytes, delegate to encoding/json so UTF-8,
	// U+2028/U+2029, and invalid UTF-8 replacement match stdlib identically.
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return append(dst, marshalStdlib(s)...)
		}
	}
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		if start < i {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0f])
		}
		start = i + 1
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

func appendObject(dst []byte, o Object) ([]byte, error) {
	dst = append(dst, '{')
	var err error
	for i, kv := range o {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendString(dst, kv.K)
		dst = append(dst, ':')
		dst, err = appendValue(dst, kv.V)
		if err != nil {
			return nil, err
		}
	}
	dst = append(dst, '}')
	return dst, nil
}

func appendValue(dst []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(dst, "null"...), nil
	case string:
		return appendString(dst, t), nil
	case bool:
		if t {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case int:
		return strconv.AppendInt(dst, int64(t), 10), nil
	case int64:
		return strconv.AppendInt(dst, t, 10), nil
	case int32:
		return strconv.AppendInt(dst, int64(t), 10), nil
	case uint:
		return strconv.AppendUint(dst, uint64(t), 10), nil
	case uint64:
		return strconv.AppendUint(dst, t, 10), nil
	case uint32:
		return strconv.AppendUint(dst, uint64(t), 10), nil
	case Object:
		return appendObject(dst, t)
	case *Object:
		if t == nil {
			return append(dst, "null"...), nil
		}
		return appendObject(dst, *t)
	case Verbatim:
		return append(dst, t...), nil
	case json.RawMessage:
		if t == nil {
			return append(dst, "null"...), nil
		}
		return append(dst, t...), nil
	case []any:
		if t == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		var err error
		for i, elem := range t {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = appendValue(dst, elem)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	case []Object:
		if t == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		var err error
		for i, elem := range t {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = appendObject(dst, elem)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	case []string:
		if t == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i, s := range t {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendString(dst, s)
		}
		return append(dst, ']'), nil
	default:
		var vb bytes.Buffer
		enc := json.NewEncoder(&vb)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return append(dst, bytes.TrimRight(vb.Bytes(), "\n")...), nil
	}
}

func marshalStdlib(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func (o Object) MarshalJSON() ([]byte, error) {
	dst := make([]byte, 0, len(o)*24+2)
	return appendObject(dst, o)
}

// Marshal encodes v like encoding/json without HTML escaping and without the
// trailing newline; errors yield whatever was encoded.
func Marshal(v any) []byte {
	dst, err := appendValue(make([]byte, 0, 64), v)
	if err != nil {
		return nil
	}
	return dst
}

// JacksonEscapes rewrites the string escapes of JSON text encoded by
// encoding/json to the ones Jackson writes: \u escapes with upper-case hex
// (\u001F), and U+2028 / U+2029 unescaped. Use it only on text that passes
// nothing through verbatim (a _source is returned as it was sent).
func JacksonEscapes(b []byte) []byte {
	i := bytes.IndexByte(b, '\\')
	if i < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	out = append(out, b[:i]...)
	for i < len(b) {
		j := bytes.IndexByte(b[i:], '\\')
		if j < 0 {
			break
		}
		out = append(out, b[i:i+j]...)
		i += j
		if i+1 >= len(b) {
			break
		}
		if b[i+1] != 'u' || i+6 > len(b) {
			out = append(out, b[i], b[i+1])
			i += 2
			continue
		}
		switch string(b[i+2 : i+6]) {
		case "2028":
			out = append(out, " "...)
		case "2029":
			out = append(out, " "...)
		default:
			out = append(out, '\\', 'u')
			out = append(out, bytes.ToUpper(b[i+2:i+6])...)
		}
		i += 6
	}
	return append(out, b[i:]...)
}
