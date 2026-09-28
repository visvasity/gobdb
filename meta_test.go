// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"testing"

	"github.com/visvasity/kv"
)

// acctObj is a second registered type, for whole-type and multi-type tests.
type acctObj struct {
	Owner string
	Rank  int32
}

// syncTypes accepts the current baseline for each given type id, failing on error.
func syncTypes(t *testing.T, db kv.Database, s *Store, tids ...string) {
	t.Helper()
	for _, tid := range tids {
		if err := SyncIndexes(context.Background(), s, db, tid); err != nil {
			t.Fatalf("SyncIndexes(%q): %v", tid, err)
		}
	}
}

// checkIndexes runs CheckIndexes and fails on error.
func checkIndexes(t *testing.T, db kv.Database, s *Store) []IndexChange {
	t.Helper()
	changes, err := CheckIndexes(context.Background(), s, db)
	if err != nil {
		t.Fatalf("CheckIndexes: %v", err)
	}
	return changes
}

// putDesc writes a synthetic prior descriptor for type id tid, to simulate an
// earlier baseline.
func putDesc(t *testing.T, db kv.Database, s *Store, tid string, indexes ...IndexDesc) {
	t.Helper()
	d := &IndexDescriptor{Version: descriptorVersion, TypeID: tid, Indexes: indexes}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.putDescriptor(ctx, rw, tid, d)
	})
}

// TestBuildDescriptorCanonical checks the built descriptor is sorted by index id
// regardless of registration order (SPEC §7.7).
func TestBuildDescriptorCanonical(t *testing.T) {
	s1, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_seq", "Seq"),
		WithIndexField[planObj]("by_name", "Name"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	s2, _ := New("app",
		WithType[planObj]("obj"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
	)
	d1 := s1.buildDescriptor(s1.planByTypeID("obj"))
	d2 := s2.buildDescriptor(s2.planByTypeID("obj"))
	if len(d1.Indexes) != 3 {
		t.Fatalf("indexes = %d, want 3", len(d1.Indexes))
	}
	var got []string
	for _, d := range d1.Indexes {
		got = append(got, d.Index)
	}
	if want := []string{"by_acct_created", "by_name", "by_seq"}; !equalSlice(got, want) {
		t.Errorf("index ids = %v, want %v (sorted)", got, want)
	}
	for i := range d1.Indexes {
		if d1.Indexes[i] != d2.Indexes[i] {
			t.Errorf("descriptor not canonical at %d: %+v vs %+v", i, d1.Indexes[i], d2.Indexes[i])
		}
	}
}

// TestCheckFirstRun checks that with no stored descriptor, every index is
// reported IndexAdded (SPEC §7.7).
func TestCheckFirstRun(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	changes := checkIndexes(t, db, s)
	if len(changes) != 3 {
		t.Fatalf("first run changes = %d (%v), want 3", len(changes), changes)
	}
	for _, c := range changes {
		if c.Kind != IndexAdded {
			t.Errorf("change %+v: kind = %v, want IndexAdded", c, c.Kind)
		}
		if c.TypeID != "obj" {
			t.Errorf("change TypeID = %q, want obj", c.TypeID)
		}
	}
}

// TestSyncThenCheckClean checks that after SyncIndexes there is no drift (SPEC
// §7.7).
func TestSyncThenCheckClean(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	if err := SyncIndexes(context.Background(), s, db, "obj"); err != nil {
		t.Fatalf("SyncIndexes: %v", err)
	}
	if changes := checkIndexes(t, db, s); len(changes) != 0 {
		t.Errorf("after sync, changes = %v, want empty", changes)
	}
}

// TestCheckDetectsAddedIndex checks that an index registered after the baseline
// is reported IndexAdded (SPEC §7.7).
func TestCheckDetectsAddedIndex(t *testing.T) {
	db := newTestDB()
	base, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"))
	if err := SyncIndexes(context.Background(), base, db, "obj"); err != nil {
		t.Fatal(err)
	}
	extended, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	changes := checkIndexes(t, db, extended)
	if len(changes) != 1 || changes[0].Kind != IndexAdded || changes[0].Index != "by_acct_created" {
		t.Fatalf("changes = %+v, want one IndexAdded for by_acct_created", changes)
	}
}

// TestCheckDetectsRemovedIndex checks that an index dropped since the baseline is
// reported IndexRemoved (SPEC §7.7).
func TestCheckDetectsRemovedIndex(t *testing.T) {
	db := newTestDB()
	base, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
	)
	if err := SyncIndexes(context.Background(), base, db, "obj"); err != nil {
		t.Fatal(err)
	}
	reduced, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"))
	changes := checkIndexes(t, db, reduced)
	if len(changes) != 1 || changes[0].Kind != IndexRemoved || changes[0].Index != "by_seq" {
		t.Fatalf("changes = %+v, want one IndexRemoved for by_seq", changes)
	}
}

// TestCheckDetectsRetypedField checks that a same-id index whose encoding class
// changed is reported IndexChanged (SPEC §7.7).
func TestCheckDetectsRetypedField(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_seq", "Seq")) // Seq int64 -> "int"
	// Prior baseline recorded by_seq as a string index.
	putDesc(t, db, s, "obj", IndexDesc{Index: "by_seq", OrderField: "Seq", OrderType: "string"})

	changes := checkIndexes(t, db, s)
	if len(changes) != 1 || changes[0].Kind != IndexChanged || changes[0].Index != "by_seq" {
		t.Fatalf("changes = %+v, want one IndexChanged for by_seq", changes)
	}
}

// TestCheckWidthPromotionIsNoChange checks a field promoted int32 -> int64 keeps
// encoding class "int", so no change is reported (SPEC §7.7).
func TestCheckWidthPromotionIsNoChange(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_seq", "Seq")) // int64 -> "int"
	// Prior baseline recorded when Seq was int32 (still class "int").
	putDesc(t, db, s, "obj", IndexDesc{Index: "by_seq", OrderField: "Seq", OrderType: "int"})

	if changes := checkIndexes(t, db, s); len(changes) != 0 {
		t.Errorf("width promotion reported changes = %v, want none", changes)
	}
}

// TestCheckFieldRenameIsNoChange checks that renaming the source field (same
// index id, same encoding class) is not reported as a change — the decoupling of
// on-disk identity from Go field names (SPEC §7.7, §9).
func TestCheckFieldRenameIsNoChange(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_seq", "Seq"))
	// Prior baseline recorded the same index id sourced from a differently-named
	// field of the same encoding class.
	putDesc(t, db, s, "obj", IndexDesc{Index: "by_seq", OrderField: "OldSeqName", OrderType: "int"})

	if changes := checkIndexes(t, db, s); len(changes) != 0 {
		t.Errorf("field rename reported changes = %v, want none", changes)
	}
}

// TestCheckWholeTypeRemoved checks that a stored descriptor for a type no longer
// registered has all its indexes reported IndexRemoved (SPEC §7.7).
func TestCheckWholeTypeRemoved(t *testing.T) {
	db := newTestDB()
	both, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithType[acctObj]("acct"),
		WithIndexField[acctObj]("by_rank", "Rank"),
	)
	syncTypes(t, db, both, "obj", "acct")
	// A later build no longer registers acctObj at all.
	onlyPlan, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"))
	changes := checkIndexes(t, db, onlyPlan)
	if len(changes) != 1 || changes[0].Kind != IndexRemoved || changes[0].Index != "by_rank" {
		t.Fatalf("changes = %+v, want one IndexRemoved for by_rank", changes)
	}
	if changes[0].TypeID != "acct" {
		t.Errorf("removed change TypeID = %q, want acct", changes[0].TypeID)
	}
}

// TestCheckIsReadOnly checks CheckIndexes writes nothing, even on first run (SPEC
// §7.7).
func TestCheckIsReadOnly(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	_ = checkIndexes(t, db, s)
	stored, err := s.readDescriptors(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 0 {
		t.Errorf("CheckIndexes wrote %d descriptors, want 0", len(stored))
	}
}

// TestSyncIndexesPerTypeScoping is the safety property: when two types both
// changed, syncing only one leaves the other's change still reported by the next
// CheckIndexes (SPEC §7.7).
func TestSyncIndexesPerTypeScoping(t *testing.T) {
	db := newTestDB()
	base, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithType[acctObj]("acct"),
		WithIndexField[acctObj]("by_rank", "Rank"),
	)
	syncTypes(t, db, base, "obj", "acct")
	// A later build adds an index to BOTH types.
	next, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
		WithType[acctObj]("acct"),
		WithIndexField[acctObj]("by_rank", "Rank"),
		WithIndexField[acctObj]("by_owner", "Owner"),
	)
	// Accept only planObj's ("obj") new baseline.
	if err := SyncIndexes(context.Background(), next, db, "obj"); err != nil {
		t.Fatal(err)
	}
	// obj is now in sync; acct's added index is still reported.
	changes := checkIndexes(t, db, next)
	if len(changes) != 1 || changes[0].TypeID != "acct" || changes[0].Index != "by_owner" {
		t.Fatalf("changes = %+v, want only acct by_owner still pending", changes)
	}
}

// TestSyncIndexesUnknownType checks syncing an unregistered type id errors.
func TestSyncIndexesUnknownType(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	if err := SyncIndexes(context.Background(), s, db, "no_such_type"); err == nil {
		t.Error("SyncIndexes of an unknown type id should fail")
	}
}

// TestSyncMultipleTypes checks per-type SyncIndexes writes a descriptor per
// registered type (SPEC §7.7).
func TestSyncMultipleTypes(t *testing.T) {
	db := newTestDB()
	s, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithType[acctObj]("acct"),
		WithIndexField[acctObj]("by_rank", "Rank"),
	)
	syncTypes(t, db, s, "obj", "acct")
	stored, err := s.readDescriptors(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Errorf("stored descriptors = %d, want 2", len(stored))
	}
	if changes := checkIndexes(t, db, s); len(changes) != 0 {
		t.Errorf("after multi-type sync, changes = %v, want empty", changes)
	}
}
