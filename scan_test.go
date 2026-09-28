// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// ptr returns a pointer to v, for scan bounds.
func ptr[T any](v T) *T { return &v }

// collectAscByField gathers the keys AscendByField yields for a global index.
func collectAscByField[T any, F any](t *testing.T, db kv.Database, s *Store, field string, beg, end *F) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range AscendByField[T, F](ctx, s, r, field, beg, end, &scanErr) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// collectDescByField gathers the keys DescendByField yields.
func collectDescByField[T any, F any](t *testing.T, db kv.Database, s *Store, field string, beg, end *F) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range DescendByField[T, F](ctx, s, r, field, beg, end, &scanErr) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// collectListByField gathers the keys ListByField yields.
func collectListByField[T any, F any](t *testing.T, db kv.Database, s *Store, field string, value F) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range ListByField[T, F](ctx, s, r, field, value, &scanErr) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// seedSeq stores objects keyed "k<Seq>" with the given Seq values.
func seedSeq(t *testing.T, db kv.Database, s *Store, seqs ...int64) {
	t.Helper()
	for _, q := range seqs {
		setObj(t, db, s, keyForSeq(q), &planObj{AccountID: "a", CreatedAt: time.Unix(q, 0), Seq: q, Name: "n"})
	}
}

func keyForSeq(q int64) string {
	return fmt.Sprintf("k%02d", q)
}

// TestAscendByFieldOrder checks ascending order matches the field's value order
// (SPEC §7.5).
func TestAscendByFieldOrder(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// Insert out of order.
	seedSeq(t, db, s, 3, 1, 2, 5, 4)

	keys, err := collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	want := []string{keyForSeq(1), keyForSeq(2), keyForSeq(3), keyForSeq(4), keyForSeq(5)}
	if !equalSlice(keys, want) {
		t.Errorf("ascending keys = %v, want %v", keys, want)
	}
}

// TestDescendByFieldOrder checks descending order (SPEC §7.5).
func TestDescendByFieldOrder(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedSeq(t, db, s, 3, 1, 2, 5, 4)

	keys, err := collectDescByField[planObj, int64](t, db, s, "Seq", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	want := []string{keyForSeq(5), keyForSeq(4), keyForSeq(3), keyForSeq(2), keyForSeq(1)}
	if !equalSlice(keys, want) {
		t.Errorf("descending keys = %v, want %v", keys, want)
	}
}

// TestAscendByFieldBounds checks the half-open [beg, end) semantics: beg
// inclusive, end exclusive (SPEC §7.5).
func TestAscendByFieldBounds(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedSeq(t, db, s, 1, 2, 3, 4, 5)

	keys, err := collectAscByField[planObj, int64](t, db, s, "Seq", ptr[int64](2), ptr[int64](4))
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	want := []string{keyForSeq(2), keyForSeq(3)} // 2 included, 4 excluded
	if !equalSlice(keys, want) {
		t.Errorf("bounded keys = %v, want %v", keys, want)
	}

	// beg only (>= 4).
	keys, _ = collectAscByField[planObj, int64](t, db, s, "Seq", ptr[int64](4), nil)
	if want := []string{keyForSeq(4), keyForSeq(5)}; !equalSlice(keys, want) {
		t.Errorf("beg-only keys = %v, want %v", keys, want)
	}

	// end only (< 3).
	keys, _ = collectAscByField[planObj, int64](t, db, s, "Seq", nil, ptr[int64](3))
	if want := []string{keyForSeq(1), keyForSeq(2)}; !equalSlice(keys, want) {
		t.Errorf("end-only keys = %v, want %v", keys, want)
	}
}

// TestDescendByFieldBounds checks Descend covers the same [beg, end) interval,
// reversed (SPEC §7.5).
func TestDescendByFieldBounds(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedSeq(t, db, s, 1, 2, 3, 4, 5)

	keys, err := collectDescByField[planObj, int64](t, db, s, "Seq", ptr[int64](2), ptr[int64](4))
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	want := []string{keyForSeq(3), keyForSeq(2)} // [2,4) reversed
	if !equalSlice(keys, want) {
		t.Errorf("descending bounded keys = %v, want %v", keys, want)
	}
}

// TestEmptyRange checks an empty value range yields nothing (SPEC §7.5).
func TestEmptyRange(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedSeq(t, db, s, 1, 2, 3)

	keys, err := collectAscByField[planObj, int64](t, db, s, "Seq", ptr[int64](2), ptr[int64](2))
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if len(keys) != 0 {
		t.Errorf("empty range yielded %v", keys)
	}
}

// TestListByFieldEquality checks equality lookup returns exactly the matching
// keys (SPEC §7.5).
func TestListByFieldEquality(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// Two objects with Name "dup", one with "solo".
	setObj(t, db, s, "a", &planObj{AccountID: "x", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "dup"})
	setObj(t, db, s, "b", &planObj{AccountID: "x", CreatedAt: time.Unix(2, 0), Seq: 2, Name: "dup"})
	setObj(t, db, s, "c", &planObj{AccountID: "x", CreatedAt: time.Unix(3, 0), Seq: 3, Name: "solo"})

	keys, err := collectListByField[planObj, string](t, db, s, "Name", "dup")
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{"a", "b"}; !equalSlice(keys, want) { // ties ordered by key
		t.Errorf("ListByField(dup) = %v, want %v", keys, want)
	}

	keys, _ = collectListByField[planObj, string](t, db, s, "Name", "missing")
	if len(keys) != 0 {
		t.Errorf("ListByField(missing) = %v, want empty", keys)
	}
}

// TestScanTiesOrderedByKey checks equal field values tie-break by object key
// (SPEC §7.5).
func TestScanTiesOrderedByKey(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// Same Seq, different keys inserted out of key order.
	for _, k := range []string{"kc", "ka", "kb"} {
		setObj(t, db, s, k, &planObj{AccountID: "x", CreatedAt: time.Unix(1, 0), Seq: 7, Name: "n"})
	}
	keys, err := collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{"ka", "kb", "kc"}; !equalSlice(keys, want) {
		t.Errorf("tie order = %v, want %v", keys, want)
	}
}

// TestScanUnknownIndex checks the ErrUnknownIndex conditions (SPEC §7.5).
func TestScanUnknownIndex(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedSeq(t, db, s, 1)

	// Unregistered field.
	if _, err := collectAscByField[planObj, int64](t, db, s, "Nope", nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("unknown field: err = %v, want ErrUnknownIndex", err)
	}
	// Wrong F type (Seq is int64, scanned as string).
	if _, err := collectAscByField[planObj, string](t, db, s, "Seq", nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("F mismatch: err = %v, want ErrUnknownIndex", err)
	}
	// A scoped-only field is not a global index (CreatedAt is only the scoped
	// order field here).
	if _, err := collectAscByField[planObj, time.Time](t, db, s, "CreatedAt", nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("scoped-only field as global: err = %v, want ErrUnknownIndex", err)
	}
	// Unregistered type.
	type other struct{ Z int }
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for range AscendByField[other, int](ctx, s, r, "Z", nil, nil, &scanErr) {
		}
		return nil
	})
	if !errors.Is(scanErr, ErrUnknownIndex) {
		t.Errorf("unregistered type: err = %v, want ErrUnknownIndex", scanErr)
	}
}

// TestScanInvalidBoundsError checks a beg>end range surfaces the backend's error
// through errp (SPEC §7.5: kv errors stop iteration via errp).
func TestScanInvalidBoundsError(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedSeq(t, db, s, 1, 2, 3)

	// beg (5) > end (1): the encoded begin sorts after the encoded end.
	keys, err := collectAscByField[planObj, int64](t, db, s, "Seq", ptr[int64](5), ptr[int64](1))
	if err == nil {
		t.Errorf("expected an error for beg>end, got keys=%v", keys)
	}
}

// TestScanStringField exercises a string global index end to end (SPEC §5, §7.5).
func TestScanStringField(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	for i, name := range []string{"charlie", "alice", "bob"} {
		setObj(t, db, s, "k"+string(rune('0'+i)), &planObj{AccountID: "x", CreatedAt: time.Unix(int64(i), 0), Seq: int64(i), Name: name})
	}
	keys, err := collectAscByField[planObj, string](t, db, s, "Name", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	// Ascending by Name: alice(k1), bob(k2), charlie(k0).
	if want := []string{"k1", "k2", "k0"}; !equalSlice(keys, want) {
		t.Errorf("string scan keys = %v, want %v", keys, want)
	}
}

// equalSlice reports element-wise equality (order-sensitive).
func equalSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
