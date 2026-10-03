// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// sliceStore registers planObj with multi-value indexes: a []string global, a
// []int64 global (for range), and a scoped index with a []time.Time order field.
func sliceStore(t *testing.T) *Store {
	t.Helper()
	s, err := New("app",
		WithType[planObj]("obj"),
		WithSliceField[planObj]("by_tag", "Tags"),
		WithSliceField[planObj]("by_score", "Scores"),
		WithScopedSliceField[planObj]("acct_events", "AccountID", "Events"),
	)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestSliceEquality checks a []string index lists an object under each deduped
// element, excludes empty slices, and tracks add/remove on overwrite (SPEC §7.10).
func TestSliceEquality(t *testing.T) {
	db := newTestDB()
	s := sliceStore(t)
	setObj(t, db, s, "k1", &planObj{Tags: []string{"a", "b"}})
	setObj(t, db, s, "k2", &planObj{Tags: []string{"b", "c"}})
	setObj(t, db, s, "k3", &planObj{Tags: []string{"a"}})
	setObj(t, db, s, "k4", &planObj{Tags: []string{"d", "d"}}) // duplicate element
	setObj(t, db, s, "k5", &planObj{Tags: nil})                // empty → absent

	eq := func(tag string, want ...string) {
		t.Helper()
		got, err := collectListByField[planObj, string](t, db, s, "Tags", tag)
		if err != nil {
			t.Fatalf("list %q: %v", tag, err)
		}
		if !equalSlice(got, want) {
			t.Errorf("by_tag=%q = %v, want %v", tag, got, want)
		}
	}
	eq("a", "k1", "k3")
	eq("b", "k1", "k2")
	eq("c", "k2")
	eq("d", "k4") // deduped to a single entry
	eq("z")       // none
	checkConsistency[planObj](t, s, db)

	// Overwrite k1: ["a","b"] -> ["b","c"]. "a" loses k1, "c" gains it.
	setObj(t, db, s, "k1", &planObj{Tags: []string{"b", "c"}})
	eq("a", "k3")
	eq("c", "k1", "k2")
	checkConsistency[planObj](t, s, db)
}

// TestSliceRangeDuplicates checks a range over a []int64 index uses int64 element
// bounds and may yield an object key once per in-range element (SPEC §7.10).
func TestSliceRangeDuplicates(t *testing.T) {
	db := newTestDB()
	s := sliceStore(t)
	setObj(t, db, s, "k1", &planObj{Scores: []int64{12, 18}})
	setObj(t, db, s, "k2", &planObj{Scores: []int64{15}})

	got, err := collectAscByField[planObj, int64](t, db, s, "Scores", ptr[int64](10), ptr[int64](20))
	if err != nil {
		t.Fatalf("range: %v", err)
	}
	// Ordered by score: 12->k1, 15->k2, 18->k1. k1 appears twice (documented).
	if want := []string{"k1", "k2", "k1"}; !equalSlice(got, want) {
		t.Errorf("by_score [10,20) = %v, want %v (duplicate k1 expected)", got, want)
	}
	// A bounded range excludes out-of-range elements.
	got, _ = collectAscByField[planObj, int64](t, db, s, "Scores", ptr[int64](13), ptr[int64](16))
	if want := []string{"k2"}; !equalSlice(got, want) {
		t.Errorf("by_score [13,16) = %v, want %v", got, want)
	}
	checkConsistency[planObj](t, s, db)
}

// TestSliceScopedOrder checks a scoped index with a []time.Time order field:
// within a scope, ordered by event time, with per-element entries (SPEC §7.10).
func TestSliceScopedOrder(t *testing.T) {
	db := newTestDB()
	s := sliceStore(t)
	setObj(t, db, s, "k1", &planObj{AccountID: "acctA", Events: []time.Time{time.Unix(1, 0), time.Unix(3, 0)}})
	setObj(t, db, s, "k2", &planObj{AccountID: "acctA", Events: []time.Time{time.Unix(2, 0)}})
	setObj(t, db, s, "b1", &planObj{AccountID: "acctB", Events: []time.Time{time.Unix(1, 0)}})

	// Ordered by event time within acctA: t1->k1, t2->k2, t3->k1.
	got, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "Events", "acctA", nil, nil)
	if err != nil {
		t.Fatalf("scoped: %v", err)
	}
	if want := []string{"k1", "k2", "k1"}; !equalSlice(got, want) {
		t.Errorf("acctA events = %v, want %v", got, want)
	}
	// Isolation: acctB only.
	got, _ = collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "Events", "acctB", nil, nil)
	if want := []string{"b1"}; !equalSlice(got, want) {
		t.Errorf("acctB events = %v, want %v", got, want)
	}
	// Equality within scope.
	got, _ = collectListScoped[planObj, string, time.Time](t, db, s, "AccountID", "Events", "acctA", time.Unix(2, 0))
	if want := []string{"k2"}; !equalSlice(got, want) {
		t.Errorf("acctA event==2 = %v, want %v", got, want)
	}
	checkConsistency[planObj](t, s, db)
}

// TestSliceFTypeIsElement checks the scan element type must be the slice's element
// type, not the slice type (SPEC §7.10).
func TestSliceFTypeIsElement(t *testing.T) {
	db := newTestDB()
	s := sliceStore(t)
	setObj(t, db, s, "k1", &planObj{Tags: []string{"a"}})

	// F = []string is wrong; the element type is string.
	if _, err := collectAscByField[planObj, []string](t, db, s, "Tags", nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("F=[]string: err = %v, want ErrUnknownIndex", err)
	}
	// F = string is correct.
	if got, err := collectListByField[planObj, string](t, db, s, "Tags", "a"); err != nil || !equalSlice(got, []string{"k1"}) {
		t.Errorf("F=string: got %v, %v", got, err)
	}
}

// TestSliceReindex checks a multi-value index is backfilled over pre-existing
// objects (SPEC §7.10, §7.8).
func TestSliceReindex(t *testing.T) {
	db := newTestDB()
	before, _ := New("app", WithType[planObj]("obj"))
	setObj(t, db, before, "k1", &planObj{Tags: []string{"a", "b"}})
	setObj(t, db, before, "k2", &planObj{Tags: []string{"b"}})

	after := sliceStore(t)
	if got, _ := collectListByField[planObj, string](t, db, after, "Tags", "b"); len(got) != 0 {
		t.Fatalf("pre-reindex by_tag=b = %v, want empty", got)
	}
	reindex(t, db, after, "obj")
	if got, _ := collectListByField[planObj, string](t, db, after, "Tags", "b"); !equalSlice(got, []string{"k1", "k2"}) {
		t.Errorf("post-reindex by_tag=b = %v, want [k1 k2]", got)
	}
	checkConsistency[planObj](t, after, db)
}

// TestSliceCheckIndexesScalarVsSlice checks a scalar<->slice change is detected as
// IndexChanged (SPEC §7.7, §7.10).
func TestSliceCheckIndexesScalarVsSlice(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithType[planObj]("obj"), WithSliceField[planObj]("by_tag", "Tags"))
	// Prior baseline recorded by_tag as a scalar string field.
	putDesc(t, db, s, "obj", IndexDesc{Index: "by_tag", OrderField: "Tags", OrderType: "string", OrderRepeated: false})
	chg := checkIndexes(t, db, s)
	if len(chg) != 1 || chg[0].Kind != IndexChanged || chg[0].Index != "by_tag" {
		t.Fatalf("scalar->slice = %+v, want one IndexChanged", chg)
	}
}

// TestSliceKeyRanger checks the keys-only fast path matches the value path for a
// multi-value index, including the duplicate-yielding range (SPEC §7.10, §4 note 1).
func TestSliceKeyRanger(t *testing.T) {
	db := newTestDB()
	s := sliceStore(t)
	setObj(t, db, s, "k1", &planObj{Tags: []string{"a", "b"}, Scores: []int64{12, 18}})
	setObj(t, db, s, "k2", &planObj{Tags: []string{"b"}, Scores: []int64{15}})

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		calls := new(int)
		kr := keyRangerReader{Reader: r, calls: calls}

		var e1, e2 error
		var viaKeys, viaVals []string
		for k := range AscendByField[planObj, int64](ctx, s, kr, "Scores", ptr[int64](10), ptr[int64](20), &e1) {
			viaKeys = append(viaKeys, k)
		}
		for k := range AscendByField[planObj, int64](ctx, s, r, "Scores", ptr[int64](10), ptr[int64](20), &e2) {
			viaVals = append(viaVals, k)
		}
		if e1 != nil || e2 != nil {
			t.Fatalf("errs %v %v", e1, e2)
		}
		if !equalSlice(viaKeys, viaVals) || !equalSlice(viaKeys, []string{"k1", "k2", "k1"}) {
			t.Errorf("keyRanger %v vs value %v (want [k1 k2 k1])", viaKeys, viaVals)
		}
		if *calls == 0 {
			t.Error("slice keyRanger fast path not exercised")
		}
		return nil
	})
}

// TestSliceByteField checks that a []byte field registered with WithSliceField is
// an ordinary per-byte multi-value index (element kind uint): the object is listed
// under each distinct byte, duplicate bytes dedup, an empty slice is absent, and a
// byte range uses byte element bounds (SPEC §7.10).
func TestSliceByteField(t *testing.T) {
	db := newTestDB()
	s, err := New("app", WithType[planObj]("obj"), WithSliceField[planObj]("by_byte", "Blob"))
	if err != nil {
		t.Fatal(err)
	}
	setObj(t, db, s, "k1", &planObj{Blob: []byte{1, 5, 5}}) // duplicate 5 deduped
	setObj(t, db, s, "k2", &planObj{Blob: []byte{5}})
	setObj(t, db, s, "k3", &planObj{Blob: nil}) // empty → absent

	// Equality on a byte value; the scan element type is byte (= uint8).
	if got, err := collectListByField[planObj, byte](t, db, s, "Blob", byte(5)); err != nil {
		t.Fatalf("list: %v", err)
	} else if want := []string{"k1", "k2"}; !equalSlice(got, want) {
		t.Errorf("Blob==5 = %v, want %v", got, want)
	}
	if got, _ := collectListByField[planObj, byte](t, db, s, "Blob", byte(1)); !equalSlice(got, []string{"k1"}) {
		t.Errorf("Blob==1 = %v, want [k1]", got)
	}
	// Range [1,6): 1->k1, then 5->{k1,k2}; k1 appears twice (once per in-range byte).
	if got, _ := collectAscByField[planObj, byte](t, db, s, "Blob", ptr[byte](1), ptr[byte](6)); !equalSlice(got, []string{"k1", "k1", "k2"}) {
		t.Errorf("Blob [1,6) = %v, want [k1 k1 k2]", got)
	}
	checkConsistency[planObj](t, s, db)
}

// TestSliceDelete checks that deleting an object removes ALL of its per-element
// multi-value entries — global and scoped — leaving none behind, while a sibling
// object keeps its own entries (SPEC §7.4, §7.10).
func TestSliceDelete(t *testing.T) {
	db := newTestDB()
	s := sliceStore(t)
	setObj(t, db, s, "k1", &planObj{
		AccountID: "acctA",
		Tags:      []string{"a", "b", "c"},
		Events:    []time.Time{time.Unix(1, 0), time.Unix(2, 0)},
	})
	setObj(t, db, s, "k2", &planObj{AccountID: "acctA", Tags: []string{"b"}})

	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Delete[planObj](ctx, s, rw, "k1")
	})

	// k1's three tag entries are gone; k2 still holds "b"; "a"/"c" have none.
	if got, _ := collectListByField[planObj, string](t, db, s, "Tags", "a"); len(got) != 0 {
		t.Errorf("Tags==a after delete = %v, want empty", got)
	}
	if got, _ := collectListByField[planObj, string](t, db, s, "Tags", "b"); !equalSlice(got, []string{"k2"}) {
		t.Errorf("Tags==b after delete = %v, want [k2]", got)
	}
	if got, _ := collectListByField[planObj, string](t, db, s, "Tags", "c"); len(got) != 0 {
		t.Errorf("Tags==c after delete = %v, want empty", got)
	}
	// k1's two scoped event entries are gone; acctA now has no events (k2 has none).
	if got, _ := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "Events", "acctA", nil, nil); len(got) != 0 {
		t.Errorf("acctA events after delete = %v, want empty", got)
	}
	// The structural check scans every index entry: a surviving k1 element entry
	// would be flagged as an orphan (its primary is gone).
	checkConsistency[planObj](t, s, db)
}
