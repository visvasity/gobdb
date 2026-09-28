// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
)

// opAlphabet is the order-preserving base64 alphabet (SPEC §9.1): 64 symbols in
// strictly ascending ASCII order, so a bytewise compare of the encoded text
// equals a compare of the source bytes. It is "-", "0"-"9", "A"-"Z", "_",
// "a"-"z" — no "/", ".", "+", space, or control byte.
const opAlphabet = "-0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz"

// opEncoding is the standard base64 codec over opAlphabet with no "=" padding.
// Standard base64 is big-endian 6-bit packing with a zero-padded final group, so
// with an ascending alphabet the output is order-preserving over arbitrary byte
// inputs, including those of different lengths: both bit streams are chunked
// identically from bit 0 and read MSB first, so the first differing bit lands in
// the first differing symbol and a bytewise-shorter input yields a
// bytewise-shorter (prefix) encoding. For n input bytes the output is ceil(8n/6)
// symbols, so an 8-byte value is exactly 11 symbols.
var opEncoding = base64.NewEncoding(opAlphabet).WithPadding(base64.NoPadding)

// encodeBytes encodes b with the order-preserving codec (SPEC §9.1).
func encodeBytes(b []byte) string {
	return opEncoding.EncodeToString(b)
}

// encodeUint64 encodes an unsigned value as 8-byte big-endian, yielding a fixed
// 11-character order-preserving string (SPEC §9.1).
func encodeUint64(u uint64) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], u)
	return encodeBytes(b[:])
}

// encodeInt64 encodes a signed value by biasing with 2^63 (flipping the sign
// bit) so negatives sort before non-negatives, then encoding as the unsigned
// case — a fixed 11 characters (SPEC §9.1).
func encodeInt64(i int64) string {
	return encodeUint64(uint64(i) ^ (1 << 63))
}

// encodeString encodes the raw string bytes (any bytes) as a variable-length
// order-preserving string; byte order is preserved, so string index order is
// lexical byte order (SPEC §9.1).
func encodeString(s string) string {
	return encodeBytes([]byte(s))
}

// encodeTypeID returns the reversible, "/"-free <tid> key segment for t:
// base64url(PkgPath) + "." + Name() using RawURLEncoding (SPEC §9.2). Because
// base64url emits no ".", the first "." unambiguously separates the encoded
// package path from the verbatim type name, so the package path is recoverable.
func encodeTypeID(t reflect.Type) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.PkgPath())) + "." + t.Name()
}

// decodeTypeID inverts encodeTypeID, recovering the package path and type name
// from a <tid> segment (SPEC §9.2). It is the round-trip witness used in tests
// and by tooling; the data plane never needs it.
func decodeTypeID(tid string) (pkgPath, name string, err error) {
	i := strings.IndexByte(tid, '.')
	if i < 0 {
		return "", "", fmt.Errorf("kvgobs: malformed type id %q: missing '.'", tid)
	}
	pp, err := base64.RawURLEncoding.DecodeString(tid[:i])
	if err != nil {
		return "", "", fmt.Errorf("kvgobs: malformed type id %q: %w", tid, err)
	}
	return string(pp), tid[i+1:], nil
}

// typeName returns the fully-qualified Go type name (PkgPath + "." + Name) used
// as the human-readable identity in an IndexDescriptor (SPEC §2, §8).
func typeName(t reflect.Type) string {
	return t.PkgPath() + "." + t.Name()
}
