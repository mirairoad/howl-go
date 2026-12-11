package jobs

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// JobID is the id a job gets when the caller does not choose one: the event
// name, a dash, and an FNV-1a hash of the event and the payload.
//
// Deterministic on purpose. Emitting the same event with the same payload
// twice addresses the same job, so a double click, a retried request and a
// redelivered webhook are one job rather than three — dedup with no lookup.
// The payload is serialised with its keys sorted, so two structs with the same
// fields in a different order, or a map and a struct, hash alike.
//
// The hash is hound's, bit for bit: FNV-1a over the UTF-16 code units of
// `event:canonical-json`, because that is what JavaScript's charCodeAt walks.
// A Go process and a Deno process therefore agree on the id of the same job,
// which is what lets one emit and the other wait. testdata/hound_golden.json
// holds ids computed by hound itself, and TestParityJobID holds this to them.
func JobID(event string, payload any) string {
	return event + "-" + fnv1a(event+":"+canonicalJSON(payload))
}

// canonicalJSON renders v as hound's JSON.stringify(sortKeys(v)) would.
//
// That is not "keys sorted". sortKeys inserts the keys in sorted order, but a
// JavaScript object does not keep insertion order for keys that look like
// array indices: those come first, in numeric order, whatever order they were
// added in. So {"10":…, "9":…, "a":…} serialises 9, 10, a — and a payload
// keyed by numeric ids, which is an ordinary payload, hashes differently
// under a plain sort. The rest are ordered as Array.prototype.sort orders
// strings, by UTF-16 code unit, which is not byte order above U+FFFF.
//
// Going through `any` first is what makes a struct, a map and raw JSON of the
// same value one job.
func canonicalJSON(v any) string {
	raw := rawJSON(v)
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return string(raw)
	}
	if decoded == nil {
		return "{}" // hound: `data ?? {}`
	}
	var b strings.Builder
	writeCanonical(&b, decoded)
	return b.String()
}

func writeCanonical(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case float64:
		if t == 0 {
			b.WriteByte('0') // JSON.stringify(-0) is "0"
			return
		}
		// encoding/json and ECMAScript agree on when a number goes
		// exponential (below 1e-6, from 1e21) and on the shortest digits.
		n, _ := json.Marshal(t)
		b.Write(n)
	case string:
		writeCanonicalString(b, t)
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return jsKeyLess(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonicalString(b, k)
			b.WriteByte(':')
			writeCanonical(b, t[k])
		}
		b.WriteByte('}')
	}
}

// writeCanonicalString quotes s as JSON.stringify does: the two-character
// escapes, \u00XX for the other control characters, and everything else as
// it is — including <, > and &, and U+2028 and U+2029, all of which
// encoding/json escapes.
func writeCanonicalString(b *strings.Builder, s string) {
	const hexDigits = "0123456789abcdef"
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[r>>4])
				b.WriteByte(hexDigits[r&0xf])
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

// arrayIndex reports whether k is what ECMAScript calls an array index — a
// canonical decimal integer below 2^32-1 — and its value.
func arrayIndex(k string) (uint64, bool) {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return 0, false
	}
	var n uint64
	for i := 0; i < len(k); i++ {
		if k[i] < '0' || k[i] > '9' {
			return 0, false
		}
		n = n*10 + uint64(k[i]-'0')
	}
	return n, n <= 4294967294
}

// jsKeyLess is the order of an object's keys after sortKeys: array indices
// first, numerically, then the rest by UTF-16 code unit.
func jsKeyLess(a, b string) bool {
	ai, aok := arrayIndex(a)
	bi, bok := arrayIndex(b)
	switch {
	case aok && bok:
		return ai < bi
	case aok != bok:
		return aok
	}
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// rawJSON is the payload as bytes. nil is an empty object rather than null:
// hound's emit treats "no data" as {}, and a handler written against a struct
// decodes {} into its zero value instead of failing on null.
func rawJSON(v any) json.RawMessage {
	switch d := v.(type) {
	case nil:
		return json.RawMessage(`{}`)
	case json.RawMessage:
		if len(bytes.TrimSpace(d)) == 0 || bytes.Equal(bytes.TrimSpace(d), []byte("null")) {
			return json.RawMessage(`{}`)
		}
		return d
	}
	b, err := json.Marshal(v)
	if err != nil || bytes.Equal(b, []byte("null")) {
		return json.RawMessage(`{}`)
	}
	return b
}

const (
	fnvOffset uint32 = 2166136261
	fnvPrime  uint32 = 16777619
)

func fnv1a(s string) string {
	h := fnvOffset
	for _, unit := range utf16.Encode([]rune(s)) {
		// The whole code unit is XORed in, not its bytes — that is what
		// `hash ^= BigInt(str.charCodeAt(i))` does, and why hash/fnv cannot
		// be used here.
		h ^= uint32(unit)
		h *= fnvPrime
	}
	return fmt.Sprintf("%08x", h)
}

// execID names one execution's terminal record:
// queues:{queue}:{jobId}:completed:{execId}. Eight hex characters, for the
// audit trail only — a job that ran three times keeps three records.
func execID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ConfigError is a wiring mistake rather than a failure: no handler for the
// event, a payload that is not a job. Retrying cannot fix it, so a job that
// fails with one is never retried whatever its budget says.
type ConfigError struct{ Message string }

func (e *ConfigError) Error() string { return e.Message }

// IsConfigError reports whether err is, or wraps, a ConfigError.
func IsConfigError(err error) bool {
	var c *ConfigError
	return errors.As(err, &c)
}

// TimeoutError is EmitAndWait giving up. It is not the job failing: the job
// may still be queued or running when this is returned.
type TimeoutError struct{ Message string }

func (e *TimeoutError) Error() string { return e.Message }

// IsTimeoutError reports whether err is, or wraps, a TimeoutError.
func IsTimeoutError(err error) bool {
	var t *TimeoutError
	return errors.As(err, &t)
}

// ErrStopped is what a pending EmitAndWait returns when the Hound is stopped
// underneath it.
var ErrStopped = errors.New("Hound stopped")
