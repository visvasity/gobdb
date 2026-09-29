// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// isActive is the example partial-index predicate: index only "active" objects.
func isActive(o *planObj) bool { return o.Name == "active" }

// compositeStore registers planObj with three composite indexes: a full 2-field
// one, a 1-field partial one, and a 0-field (membership) partial one.
func compositeStore(t *testing.T) *Store {
	t.Helper()
	s, err := New("app",
		WithType[planObj]("obj"),
		WithIndex[planObj]("by_acct_created", nil, "AccountID", "CreatedAt"),
		WithIndex[planObj]("active_by_created", isActive, "CreatedAt"),
		WithIndex[planObj]("active_set", isActive),
	)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// collectAscIdx gathers AscendByIndex keys for a composite index and prefix.
func collectAscIdx[T any](t *testing.T, db kv.Database, s *Store, name string, prefix ...any) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range AscendByIndex[T](ctx, s, r, name, &scanErr, prefix...) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// collectDescIdx gathers DescendByIndex keys.
func collectDescIdx[T any](t *testing.T, db kv.Database, s *Store, name string, prefix ...any) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range DescendByIndex[T](ctx, s, r, name, &scanErr, prefix...) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// TestCompositePrefixScan checks full, prefix-pinned, and exact-tuple scans of a
// multi-field composite index (SPEC §7.9).
func TestCompositePrefixScan(t *testing.T) {
	db := newTestDB()
	s := compositeStore(t)
	obj := func(acct string, sec int64) *planObj {
		return &planObj{AccountID: acct, CreatedAt: time.Unix(sec, 0), Name: "n"}
	}
	setObj(t, db, s, "a1", obj("acctA", 1))
	setObj(t, db, s, "a3", obj("acctA", 3))
	setObj(t, db, s, "a2", obj("acctA", 2))
	setObj(t, db, s, "b1", obj("acctB", 1))

	// No prefix: ordered by (AccountID, CreatedAt).
	if got, err := collectAscIdx[planObj](t, db, s, "by_acct_created"); err != nil || !equalSlice(got, []string{"a1", "a2", "a3", "b1"}) {
		t.Errorf("full = %v, %v", got, err)
	}
	// Pin AccountID=acctA: ordered by CreatedAt (scoped-like).
	if got, err := collectAscIdx[planObj](t, db, s, "by_acct_created", "acctA"); err != nil || !equalSlice(got, []string{"a1", "a2", "a3"}) {
		t.Errorf("pin acctA = %v, %v", got, err)
	}
	// Descending within the pinned prefix.
	if got, err := collectDescIdx[planObj](t, db, s, "by_acct_created", "acctA"); err != nil || !equalSlice(got, []string{"a3", "a2", "a1"}) {
		t.Errorf("desc acctA = %v, %v", got, err)
	}
	// Pin the full tuple (AccountID, CreatedAt).
	if got, err := collectAscIdx[planObj](t, db, s, "by_acct_created", "acctA", time.Unix(2, 0)); err != nil || !equalSlice(got, []string{"a2"}) {
		t.Errorf("pin (acctA,2) = %v, %v", got, err)
	}
	// Isolation: pinning acctB never yields acctA.
	if got, err := collectAscIdx[planObj](t, db, s, "by_acct_created", "acctB"); err != nil || !equalSlice(got, []string{"b1"}) {
		t.Errorf("pin acctB = %v, %v", got, err)
	}
	checkConsistency[planObj](t, s, db)
}

// TestCompositePartialOverwrite checks a partial composite index adds and drops
// membership as the predicate flips on overwrite (SPEC §7.9).
func TestCompositePartialOverwrite(t *testing.T) {
	db := newTestDB()
	s := compositeStore(t)
	setObj(t, db, s, "k1", &planObj{CreatedAt: time.Unix(1, 0), Name: "active"})
	setObj(t, db, s, "k2", &planObj{CreatedAt: time.Unix(2, 0), Name: "inactive"})

	// Only the active object is in the partial index.
	if got, _ := collectAscIdx[planObj](t, db, s, "active_by_created"); !equalSlice(got, []string{"k1"}) {
		t.Errorf("initial active_by_created = %v, want [k1]", got)
	}

	// k1 goes inactive → leaves; k2 goes active → enters.
	setObj(t, db, s, "k1", &planObj{CreatedAt: time.Unix(1, 0), Name: "inactive"})
	setObj(t, db, s, "k2", &planObj{CreatedAt: time.Unix(2, 0), Name: "active"})
	if got, _ := collectAscIdx[planObj](t, db, s, "active_by_created"); !equalSlice(got, []string{"k2"}) {
		t.Errorf("after flip active_by_created = %v, want [k2]", got)
	}
	checkConsistency[planObj](t, s, db)
}

// TestCompositeMembership checks a 0-field partial index yields matching keys in
// object-key order (SPEC §7.9).
func TestCompositeMembership(t *testing.T) {
	db := newTestDB()
	s := compositeStore(t)
	setObj(t, db, s, "k1", &planObj{CreatedAt: time.Unix(3, 0), Name: "active"})
	setObj(t, db, s, "k2", &planObj{CreatedAt: time.Unix(1, 0), Name: "inactive"})
	setObj(t, db, s, "k3", &planObj{CreatedAt: time.Unix(2, 0), Name: "active"})

	// Ordered by object key (not CreatedAt), active only.
	if got, err := collectAscIdx[planObj](t, db, s, "active_set"); err != nil || !equalSlice(got, []string{"k1", "k3"}) {
		t.Errorf("active_set = %v, %v", got, err)
	}
	checkConsistency[planObj](t, s, db)
}

// TestCompositeKeyWithPlus checks an object key containing '+' is recovered from a
// composite key at any pinned-prefix depth (SPEC §7.9, §4 note 1).
func TestCompositeKeyWithPlus(t *testing.T) {
	db := newTestDB()
	s := compositeStore(t)
	setObj(t, db, s, "a+b", &planObj{AccountID: "acctA", CreatedAt: time.Unix(5, 0), Name: "active"})

	for _, prefix := range [][]any{nil, {"acctA"}, {"acctA", time.Unix(5, 0)}} {
		got, err := collectAscIdx[planObj](t, db, s, "by_acct_created", prefix...)
		if err != nil || !equalSlice(got, []string{"a+b"}) {
			t.Errorf("prefix %v: got %v, %v", prefix, got, err)
		}
	}
	checkConsistency[planObj](t, s, db)
}

// TestCompositeScanErrors checks arity/type/unknown conditions report
// ErrUnknownIndex (SPEC §7.9).
func TestCompositeScanErrors(t *testing.T) {
	db := newTestDB()
	s := compositeStore(t)
	setObj(t, db, s, "a1", &planObj{AccountID: "acctA", CreatedAt: time.Unix(1, 0), Name: "n"})

	// Too many prefix values (index has 2 fields).
	if _, err := collectAscIdx[planObj](t, db, s, "by_acct_created", "acctA", time.Unix(1, 0), "extra"); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("arity: err = %v, want ErrUnknownIndex", err)
	}
	// Wrong prefix type (AccountID is string, got int).
	if _, err := collectAscIdx[planObj](t, db, s, "by_acct_created", 7); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("type mismatch: err = %v, want ErrUnknownIndex", err)
	}
	// Unknown index name.
	if _, err := collectAscIdx[planObj](t, db, s, "nope"); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("unknown name: err = %v, want ErrUnknownIndex", err)
	}
	// Unregistered type.
	type other struct{ Z int }
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for range AscendByIndex[other](ctx, s, r, "x", &scanErr) {
		}
		return nil
	})
	if !errors.Is(scanErr, ErrUnknownIndex) {
		t.Errorf("unregistered type: err = %v, want ErrUnknownIndex", scanErr)
	}
}

// TestCompositeReindex checks a composite index is backfilled over pre-existing
// objects and stays consistent (SPEC §7.9, §7.8).
func TestCompositeReindex(t *testing.T) {
	db := newTestDB()
	before, _ := New("app", WithType[planObj]("obj")) // no indexes yet
	setObj(t, db, before, "k1", &planObj{AccountID: "acctA", CreatedAt: time.Unix(1, 0), Name: "active"})
	setObj(t, db, before, "k2", &planObj{AccountID: "acctA", CreatedAt: time.Unix(2, 0), Name: "inactive"})

	after := compositeStore(t)
	if got, _ := collectAscIdx[planObj](t, db, after, "by_acct_created"); len(got) != 0 {
		t.Fatalf("pre-reindex composite = %v, want empty", got)
	}
	reindex(t, db, after, "obj")

	if got, _ := collectAscIdx[planObj](t, db, after, "by_acct_created"); !equalSlice(got, []string{"k1", "k2"}) {
		t.Errorf("post-reindex by_acct_created = %v, want [k1 k2]", got)
	}
	// The partial index backfills only the active object.
	if got, _ := collectAscIdx[planObj](t, db, after, "active_by_created"); !equalSlice(got, []string{"k1"}) {
		t.Errorf("post-reindex active_by_created = %v, want [k1]", got)
	}
	checkConsistency[planObj](t, after, db)
}

// TestCompositeCheckIndexes checks evolution detection for composite indexes: a
// field-type change or a filtered toggle is IndexChanged; a source-field rename is
// not (SPEC §7.7, §7.9).
func TestCompositeCheckIndexes(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithType[planObj]("obj"),
		WithIndex[planObj]("by_seq_created", nil, "Seq", "CreatedAt"))
	// First run: IndexAdded.
	if chg := checkIndexes(t, db, s); len(chg) != 1 || chg[0].Kind != IndexAdded || chg[0].Index != "by_seq_created" {
		t.Fatalf("first run = %+v", chg)
	}
	if err := SyncIndexes(context.Background(), s, db, "obj"); err != nil {
		t.Fatal(err)
	}
	if chg := checkIndexes(t, db, s); len(chg) != 0 {
		t.Fatalf("after sync = %+v, want empty", chg)
	}

	// Field rename (same encoding classes) → no change.
	putDesc(t, db, s, "obj", IndexDesc{
		Index: "by_seq_created", Composite: true,
		Fields: []string{"OldSeq", "OldCreated"}, FieldTypes: []string{"int", "time"},
	})
	if chg := checkIndexes(t, db, s); len(chg) != 0 {
		t.Errorf("field rename reported %v, want none", chg)
	}

	// Field-type change → IndexChanged.
	putDesc(t, db, s, "obj", IndexDesc{
		Index: "by_seq_created", Composite: true,
		Fields: []string{"Seq", "CreatedAt"}, FieldTypes: []string{"string", "time"},
	})
	if chg := checkIndexes(t, db, s); len(chg) != 1 || chg[0].Kind != IndexChanged {
		t.Errorf("retype = %+v, want one IndexChanged", chg)
	}

	// Filtered toggle → IndexChanged.
	putDesc(t, db, s, "obj", IndexDesc{
		Index: "by_seq_created", Composite: true,
		Fields: []string{"Seq", "CreatedAt"}, FieldTypes: []string{"int", "time"}, Filtered: true,
	})
	if chg := checkIndexes(t, db, s); len(chg) != 1 || chg[0].Kind != IndexChanged {
		t.Errorf("filtered toggle = %+v, want one IndexChanged", chg)
	}
}

// TestCompositeKeyRangerMatchesValuePath checks the keys-only fast path yields the
// same composite results as the value path, at multiple pinned depths and with a
// '+'-bearing key (SPEC §7.9, §4 note 1).
func TestCompositeKeyRangerMatchesValuePath(t *testing.T) {
	db := newTestDB()
	s := compositeStore(t)
	setObj(t, db, s, "a1", &planObj{AccountID: "acctA", CreatedAt: time.Unix(1, 0), Name: "active"})
	setObj(t, db, s, "a+b", &planObj{AccountID: "acctA", CreatedAt: time.Unix(2, 0), Name: "active"})
	setObj(t, db, s, "b1", &planObj{AccountID: "acctB", CreatedAt: time.Unix(1, 0), Name: "active"})

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		calls := new(int)
		kr := keyRangerReader{Reader: r, calls: calls}
		check := func(name string, prefix ...any) {
			t.Helper()
			var e1, e2 error
			var viaKeys, viaVals []string
			for k := range AscendByIndex[planObj](ctx, s, kr, name, &e1, prefix...) {
				viaKeys = append(viaKeys, k)
			}
			for k := range AscendByIndex[planObj](ctx, s, r, name, &e2, prefix...) {
				viaVals = append(viaVals, k)
			}
			if e1 != nil || e2 != nil {
				t.Fatalf("%v: errs %v %v", prefix, e1, e2)
			}
			if !equalSlice(viaKeys, viaVals) {
				t.Errorf("%s %v: keyRanger %v != value %v", name, prefix, viaKeys, viaVals)
			}
		}
		check("by_acct_created")          // full, nSkip=2
		check("by_acct_created", "acctA") // pin 1, nSkip=1
		check("active_set")               // 0-field membership, nSkip=0
		if *calls == 0 {
			t.Error("composite keyRanger fast path not exercised")
		}
		return nil
	})
}
