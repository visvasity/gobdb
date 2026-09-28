// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"reflect"
	"testing"

	"github.com/visvasity/kv"
)

// acctObj is a second registered type, for whole-type and multi-type tests.
type acctObj struct {
	Owner string
	Rank  int32
}

// typeIDOf returns the fully-qualified name kvgobs reports in IndexChange.TypeID
// for T, the argument SyncIndexes/Reindex take.
func typeIDOf[T any]() string { return typeName(reflect.TypeFor[T]()) }

// checkIndexes runs CheckIndexes and fails on error.
func checkIndexes(t *testing.T, db kv.Database, s *Store) []IndexChange {
	t.Helper()
	changes, err := CheckIndexes(context.Background(), s, db)
	if err != nil {
		t.Fatalf("CheckIndexes: %v", err)
	}
	return changes
}

// TestBuildDescriptorCanonical checks the built descriptor is sorted by identity
// regardless of registration order (SPEC §7.7).
func TestBuildDescriptorCanonical(t *testing.T) {
	s1, _ := New("app",
		WithIndexField[planObj]("Seq"),
		WithIndexField[planObj]("Name"),
		WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
	)
	s2, _ := New("app",
		WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
		WithIndexField[planObj]("Name"),
		WithIndexField[planObj]("Seq"),
	)
	d1 := s1.buildDescriptor(s1.plans[reflect.TypeFor[planObj]()])
	d2 := s2.buildDescriptor(s2.plans[reflect.TypeFor[planObj]()])
	if !reflect.DeepEqual(d1, d2) {
		t.Errorf("descriptor not canonical:\n d1=%+v\n d2=%+v", d1, d2)
	}
	// Expected sorted identities: AccountID~CreatedAt, Name, Seq.
	want := []string{"AccountID~CreatedAt", "Name", "Seq"}
	var got []string
	for _, d := range d1.Indexes {
		got = append(got, indexIdentity(d))
	}
	if !equalSlice(got, want) {
		t.Errorf("identities = %v, want %v", got, want)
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
	}
}

// TestSyncThenCheckClean checks that after SyncIndexes there is no drift (SPEC
// §7.7).
func TestSyncThenCheckClean(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	if err := SyncIndexes(context.Background(), s, db, typeIDOf[planObj]()); err != nil {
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
	base, _ := New("app", WithIndexField[planObj]("Name"))
	if err := SyncIndexes(context.Background(), base, db, typeIDOf[planObj]()); err != nil {
		t.Fatal(err)
	}
	// A later build adds a scoped index.
	extended, _ := New("app",
		WithIndexField[planObj]("Name"),
		WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
	)
	changes := checkIndexes(t, db, extended)
	if len(changes) != 1 || changes[0].Kind != IndexAdded || changes[0].Index != "AccountID~CreatedAt" {
		t.Fatalf("changes = %+v, want one IndexAdded for AccountID~CreatedAt", changes)
	}
}

// TestCheckDetectsRemovedIndex checks that an index dropped since the baseline is
// reported IndexRemoved (SPEC §7.7).
func TestCheckDetectsRemovedIndex(t *testing.T) {
	db := newTestDB()
	base, _ := New("app",
		WithIndexField[planObj]("Name"),
		WithIndexField[planObj]("Seq"),
	)
	if err := SyncIndexes(context.Background(), base, db, typeIDOf[planObj]()); err != nil {
		t.Fatal(err)
	}
	reduced, _ := New("app", WithIndexField[planObj]("Name"))
	changes := checkIndexes(t, db, reduced)
	if len(changes) != 1 || changes[0].Kind != IndexRemoved || changes[0].Index != "Seq" {
		t.Fatalf("changes = %+v, want one IndexRemoved for Seq", changes)
	}
}

// TestCheckDetectsRetypedField checks that a same-identity index whose encoding
// class changed is reported IndexChanged (SPEC §7.7). The prior baseline is
// simulated by writing a descriptor with a different OrderType.
func TestCheckDetectsRetypedField(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithIndexField[planObj]("Seq")) // Seq is int64 -> class "int"
	tid := tidOf[planObj](s)

	// Pretend Seq was previously a string index.
	prior := &IndexDescriptor{
		Version: descriptorVersion,
		TypeID:  typeName(reflect.TypeFor[planObj]()),
		Indexes: []IndexDesc{{OrderField: "Seq", OrderType: "string"}},
	}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.putDescriptor(ctx, rw, tid, prior)
	})

	changes := checkIndexes(t, db, s)
	if len(changes) != 1 || changes[0].Kind != IndexChanged || changes[0].Index != "Seq" {
		t.Fatalf("changes = %+v, want one IndexChanged for Seq", changes)
	}
}

// TestCheckWidthPromotionIsNoChange is the payoff of the width-independence
// design: a field promoted int32 -> int64 keeps encoding class "int", so no
// change is reported and no reindex is needed (SPEC §7.7).
func TestCheckWidthPromotionIsNoChange(t *testing.T) {
	db := newTestDB()
	s, _ := New("app", WithIndexField[planObj]("Seq")) // int64 -> "int"
	tid := tidOf[planObj](s)

	// Prior baseline recorded when Seq was int32 (still class "int").
	prior := &IndexDescriptor{
		Version: descriptorVersion,
		TypeID:  typeName(reflect.TypeFor[planObj]()),
		Indexes: []IndexDesc{{OrderField: "Seq", OrderType: "int"}},
	}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.putDescriptor(ctx, rw, tid, prior)
	})

	if changes := checkIndexes(t, db, s); len(changes) != 0 {
		t.Errorf("width promotion reported changes = %v, want none", changes)
	}
}

// TestCheckWholeTypeRemoved checks that a stored descriptor for a type no longer
// registered has all its indexes reported IndexRemoved (SPEC §7.7).
func TestCheckWholeTypeRemoved(t *testing.T) {
	db := newTestDB()
	both, _ := New("app",
		WithIndexField[planObj]("Name"),
		WithIndexField[acctObj]("Rank"),
	)
	if err := SyncIndexesAll(context.Background(), both, db); err != nil {
		t.Fatal(err)
	}
	// A later build no longer registers acctObj at all.
	onlyPlan, _ := New("app", WithIndexField[planObj]("Name"))
	changes := checkIndexes(t, db, onlyPlan)
	if len(changes) != 1 || changes[0].Kind != IndexRemoved || changes[0].Index != "Rank" {
		t.Fatalf("changes = %+v, want one IndexRemoved for Rank (acctObj)", changes)
	}
	if changes[0].TypeID != typeName(reflect.TypeFor[acctObj]()) {
		t.Errorf("removed change TypeID = %q, want acctObj", changes[0].TypeID)
	}
}

// TestCheckIsReadOnly checks CheckIndexes writes nothing, even on first run (SPEC
// §7.7).
func TestCheckIsReadOnly(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	_ = checkIndexes(t, db, s)
	// No descriptor should have been written.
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
		WithIndexField[planObj]("Name"),
		WithIndexField[acctObj]("Rank"),
	)
	if err := SyncIndexesAll(context.Background(), base, db); err != nil {
		t.Fatal(err)
	}
	// A later build adds an index to BOTH types.
	next, _ := New("app",
		WithIndexField[planObj]("Name"),
		WithIndexField[planObj]("Seq"),
		WithIndexField[acctObj]("Rank"),
		WithIndexField[acctObj]("Owner"),
	)
	// Accept only planObj's new baseline.
	if err := SyncIndexes(context.Background(), next, db, typeIDOf[planObj]()); err != nil {
		t.Fatal(err)
	}
	// planObj is now in sync; acctObj's added index is still reported.
	changes := checkIndexes(t, db, next)
	if len(changes) != 1 || changes[0].TypeID != typeIDOf[acctObj]() || changes[0].Index != "Owner" {
		t.Fatalf("changes = %+v, want only acctObj Owner still pending", changes)
	}
}

// TestSyncIndexesUnknownType checks syncing an unregistered type id errors.
func TestSyncIndexesUnknownType(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	if err := SyncIndexes(context.Background(), s, db, "no/such.Type"); err == nil {
		t.Error("SyncIndexes of an unknown type id should fail")
	}
}

// TestSyncMultipleTypes checks SyncIndexesAll writes a descriptor per registered
// type (SPEC §7.7).
func TestSyncMultipleTypes(t *testing.T) {
	db := newTestDB()
	s, _ := New("app",
		WithIndexField[planObj]("Name"),
		WithIndexField[acctObj]("Rank"),
	)
	if err := SyncIndexesAll(context.Background(), s, db); err != nil {
		t.Fatal(err)
	}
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
