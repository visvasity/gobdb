// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"iter"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// keyRangerReader wraps a kv.Reader and adds AscendKeys/DescendKeys, so tests can
// exercise the scan fast path even though the pinned kvmemdb does not implement
// keyRanger. It delegates to the value-loading range but yields only keys, and
// counts calls so a test can confirm the fast path actually ran.
type keyRangerReader struct {
	kv.Reader
	calls *int
}

func (k keyRangerReader) AscendKeys(ctx context.Context, beg, end string, errp *error) iter.Seq[string] {
	*k.calls++
	return func(yield func(string) bool) {
		for key := range k.Reader.Ascend(ctx, beg, end, errp) {
			if !yield(key) {
				return
			}
		}
	}
}

func (k keyRangerReader) DescendKeys(ctx context.Context, beg, end string, errp *error) iter.Seq[string] {
	*k.calls++
	return func(yield func(string) bool) {
		for key := range k.Reader.Descend(ctx, beg, end, errp) {
			if !yield(key) {
				return
			}
		}
	}
}

// TestScanKeyRangerMatchesValuePath checks that the keys-only fast path yields the
// same object keys as the value-loading fallback, including an object key that
// contains the '+' separator (which must be recovered by parsing after the
// encoded value, not the last '+').
func TestScanKeyRangerMatchesValuePath(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	setObj(t, db, s, "k1", &planObj{AccountID: "acctA", CreatedAt: time.Unix(1, 0), Seq: 3, Name: "n1"})
	setObj(t, db, s, "k2", &planObj{AccountID: "acctA", CreatedAt: time.Unix(2, 0), Seq: 1, Name: "n2"})
	setObj(t, db, s, "a+b", &planObj{AccountID: "acctA", CreatedAt: time.Unix(3, 0), Seq: 2, Name: "n3"})

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		calls := new(int)
		kr := keyRangerReader{Reader: r, calls: calls}
		var _ keyRanger = kr // compile-time: the wrapper satisfies the optional interface

		collect := func(seq iter.Seq[string]) []string {
			var out []string
			for k := range seq {
				out = append(out, k)
			}
			return out
		}
		check := func(name string, run func(rd kv.Reader, errp *error) iter.Seq[string]) {
			t.Helper()
			var eKeys, eVals error
			viaKeys := collect(run(kr, &eKeys))
			viaVals := collect(run(r, &eVals))
			if eKeys != nil || eVals != nil {
				t.Fatalf("%s: errors keyRanger=%v value=%v", name, eKeys, eVals)
			}
			if !equalSlice(viaKeys, viaVals) {
				t.Errorf("%s: keyRanger path %v != value path %v", name, viaKeys, viaVals)
			}
		}

		check("AscendByField/Seq", func(rd kv.Reader, errp *error) iter.Seq[string] {
			return AscendByField[planObj, int64](ctx, s, rd, "Seq", nil, nil, errp)
		})
		check("DescendByField/Seq", func(rd kv.Reader, errp *error) iter.Seq[string] {
			return DescendByField[planObj, int64](ctx, s, rd, "Seq", nil, nil, errp)
		})
		check("ListByField/Name=n3", func(rd kv.Reader, errp *error) iter.Seq[string] {
			return ListByField[planObj, string](ctx, s, rd, "Name", "n3", errp)
		})
		check("AscendByScopedField", func(rd kv.Reader, errp *error) iter.Seq[string] {
			return AscendByScopedField[planObj, string, time.Time](ctx, s, rd, "AccountID", "CreatedAt", "acctA", nil, nil, errp)
		})

		if *calls == 0 {
			t.Error("keyRanger fast path was never exercised")
		}
		return nil
	})
}
