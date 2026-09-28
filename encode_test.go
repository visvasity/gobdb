// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestAlphabet asserts the order-preserving alphabet is 64 distinct symbols in
// strictly ascending ASCII order and free of the reserved bytes (SPEC §9.1).
func TestAlphabet(t *testing.T) {
	if len(opAlphabet) != 64 {
		t.Fatalf("alphabet length = %d, want 64", len(opAlphabet))
	}
	for i := 1; i < len(opAlphabet); i++ {
		if opAlphabet[i-1] >= opAlphabet[i] {
			t.Fatalf("alphabet not strictly ascending at %d: %q >= %q", i, opAlphabet[i-1], opAlphabet[i])
		}
	}
	for _, bad := range []byte{'/', '.', '+', ' ', 0} {
		if strings.IndexByte(opAlphabet, bad) >= 0 {
			t.Errorf("alphabet contains reserved byte %q", bad)
		}
	}
	// '+' (the separator) must sort below every alphabet symbol (SPEC §4, §9.3).
	if '+' >= opAlphabet[0] {
		t.Errorf("separator '+' (%d) must sort below lowest alphabet symbol %q (%d)", '+', opAlphabet[0], opAlphabet[0])
	}
}

// TestNumericWidth asserts every numeric/time encoding is exactly 11 characters
// and never contains '+' (SPEC §9.1).
func TestNumericWidth(t *testing.T) {
	enc := []string{
		encodeUint64(0), encodeUint64(math.MaxUint64), encodeUint64(42),
		encodeInt64(math.MinInt64), encodeInt64(0), encodeInt64(math.MaxInt64),
		encodeInt64(time.Unix(0, 0).UnixNano()),
	}
	for _, e := range enc {
		if len(e) != 11 {
			t.Errorf("encoding %q has length %d, want 11", e, len(e))
		}
		if strings.ContainsRune(e, '+') {
			t.Errorf("encoding %q contains '+'", e)
		}
		for _, r := range e {
			if strings.IndexRune(opAlphabet, r) < 0 {
				t.Errorf("encoding %q contains non-alphabet rune %q", e, r)
			}
		}
	}
}

// TestUint64OrderPreserving checks enc order matches value order for unsigned
// values (SPEC §9.1).
func TestUint64OrderPreserving(t *testing.T) {
	vals := []uint64{0, 1, 2, 255, 256, 1 << 32, math.MaxUint64 - 1, math.MaxUint64}
	for i := 1; i < len(vals); i++ {
		a, b := encodeUint64(vals[i-1]), encodeUint64(vals[i])
		if !(a < b) {
			t.Errorf("uint order broken: enc(%d)=%q not < enc(%d)=%q", vals[i-1], a, vals[i], b)
		}
	}
}

// TestInt64OrderPreserving checks enc order matches value order across negatives
// and the sign boundary (SPEC §9.1).
func TestInt64OrderPreserving(t *testing.T) {
	vals := []int64{math.MinInt64, math.MinInt64 + 1, -1 << 32, -256, -1, 0, 1, 256, 1 << 32, math.MaxInt64 - 1, math.MaxInt64}
	for i := 1; i < len(vals); i++ {
		a, b := encodeInt64(vals[i-1]), encodeInt64(vals[i])
		if !(a < b) {
			t.Errorf("int order broken: enc(%d)=%q not < enc(%d)=%q", vals[i-1], a, vals[i], b)
		}
	}
}

// TestTimeOrderPreserving checks chronological order is preserved (SPEC §9.1).
func TestTimeOrderPreserving(t *testing.T) {
	now := time.Now()
	times := []time.Time{
		time.Unix(0, 0).Add(-time.Hour),
		time.Unix(0, 0),
		time.Unix(0, 1),
		time.Unix(1<<31, 0),
		now,
		now.Add(time.Hour),
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	for i := 1; i < len(times); i++ {
		a, b := encodeInt64(times[i-1].UnixNano()), encodeInt64(times[i].UnixNano())
		if !(a < b) {
			t.Errorf("time order broken: enc(%v)=%q not < enc(%v)=%q", times[i-1], a, times[i], b)
		}
	}
}

// TestStringOrderPreserving checks lexical byte order is preserved for arbitrary
// bytes, including NUL, control bytes, non-UTF-8, and length-varying prefixes
// (SPEC §5, §9.1). It sorts a sample by raw bytes and asserts the encodings are
// in the same order.
func TestStringOrderPreserving(t *testing.T) {
	samples := []string{
		"", "\x00", "\x00\x00", "\x00a", "\x01", "A", "AB", "AZ", "B",
		"a", "ab", "abc", "b", "z", "\x7f", "\x80", "\xff", "\xff\x00", "\xff\xff",
		"hello", "hello\x00", "hellp",
	}
	sort.Strings(samples)
	for i := 1; i < len(samples); i++ {
		a, b := encodeString(samples[i-1]), encodeString(samples[i])
		if samples[i-1] == samples[i] {
			continue
		}
		if !(a < b) {
			t.Errorf("string order broken: enc(%q)=%q not < enc(%q)=%q", samples[i-1], a, samples[i], b)
		}
	}
}

// TestEncodeBytesEmpty asserts the empty input encodes to the empty string, so a
// zero-length value sorts before any non-empty one (SPEC §9.1).
func TestEncodeBytesEmpty(t *testing.T) {
	if got := encodeBytes(nil); got != "" {
		t.Errorf("encodeBytes(nil) = %q, want empty", got)
	}
}

type tidSample struct{ X int }

// TestTypeIDRoundTrip asserts <tid> recovers the package path, is "/"-free, and
// contains no "." except the single separator (SPEC §9.2).
func TestTypeIDRoundTrip(t *testing.T) {
	rt := reflect.TypeFor[tidSample]()
	tid := encodeTypeID(rt)
	if strings.ContainsRune(tid, '/') {
		t.Errorf("tid %q contains '/'", tid)
	}
	if n := strings.Count(tid, "."); n != 1 {
		t.Errorf("tid %q has %d '.' separators, want exactly 1", tid, n)
	}
	pkg, name, err := decodeTypeID(tid)
	if err != nil {
		t.Fatalf("decodeTypeID(%q) error: %v", tid, err)
	}
	if pkg != rt.PkgPath() {
		t.Errorf("recovered pkg %q, want %q", pkg, rt.PkgPath())
	}
	if name != rt.Name() {
		t.Errorf("recovered name %q, want %q", name, rt.Name())
	}
}

// TestDecodeTypeIDMalformed rejects a tid with no separator.
func TestDecodeTypeIDMalformed(t *testing.T) {
	if _, _, err := decodeTypeID("no-dot-here"); err == nil {
		t.Errorf("decodeTypeID of a tid without '.' should fail")
	}
}
