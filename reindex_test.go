// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// reindex runs Reindex and fails on error.
func reindex(t *testing.T, db kv.Database, s *Store, typeID string) {
	t.Helper()
	if err := Reindex(context.Background(), s, db, typeID); err != nil {
		t.Fatalf("Reindex(%q): %v", typeID, err)
	}
}

// TestReindexBackfillsNewIndex checks a newly registered index is populated over
// objects written before it existed (SPEC §7.8).
func TestReindexBackfillsNewIndex(t *testing.T) {
	db := newTestDB()
	// "before" build indexes only by_name.
	before, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"))
	setObj(t, db, before, "k1", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 10, Name: "n1"})
	setObj(t, db, before, "k2", &planObj{AccountID: "a", CreatedAt: time.Unix(2, 0), Seq: 20, Name: "n2"})

	// "after" build adds a global index by_seq.
	after, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
	)
	// Before reindex, the new index is empty.
	if keys, _ := collectAscByField[planObj, int64](t, db, after, "Seq", nil, nil); len(keys) != 0 {
		t.Fatalf("pre-reindex by_seq = %v, want empty", keys)
	}

	reindex(t, db, after, "obj")

	keys, err := collectAscByField[planObj, int64](t, db, after, "Seq", nil, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if want := []string{"k1", "k2"}; !equalSlice(keys, want) {
		t.Errorf("post-reindex by_seq = %v, want %v", keys, want)
	}
	checkConsistency[planObj](t, after, db)
}

// TestReindexDropsDeregisteredIndex checks an index removed since the data was
// written is dropped by Reindex (SPEC §7.8).
func TestReindexDropsDeregisteredIndex(t *testing.T) {
	db := newTestDB()
	before, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
	)
	setObj(t, db, before, "k1", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 10, Name: "n1"})
	tid := tidOf[planObj](before)
	// by_seq entry exists now.
	if !rawKeyExists(t, db, before.globalIndexKey(tid, "by_seq", encodeInt64(10), "k1")) {
		t.Fatal("precondition: by_seq entry should exist")
	}

	after, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"))
	reindex(t, db, after, "obj")

	if rawKeyExists(t, db, after.globalIndexKey(tid, "by_seq", encodeInt64(10), "k1")) {
		t.Error("de-registered by_seq entry still present after reindex")
	}
	if !rawKeyExists(t, db, after.globalIndexKey(tid, "by_name", encodeString("n1"), "k1")) {
		t.Error("kept by_name entry missing after reindex")
	}
	checkConsistency[planObj](t, after, db)
}

// TestReindexIdempotent checks running Reindex twice yields the same consistent
// state (SPEC §7.8).
func TestReindexIdempotent(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	for i := int64(1); i <= 5; i++ {
		setObj(t, db, s, keyForSeq(i), &planObj{AccountID: "a", CreatedAt: time.Unix(i, 0), Seq: i, Name: "n"})
	}
	reindex(t, db, s, "obj")
	checkConsistency[planObj](t, s, db)
	reindex(t, db, s, "obj")
	checkConsistency[planObj](t, s, db)

	// Scans still complete and correct.
	keys, err := collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if want := []string{keyForSeq(1), keyForSeq(2), keyForSeq(3), keyForSeq(4), keyForSeq(5)}; !equalSlice(keys, want) {
		t.Errorf("by_seq after double reindex = %v, want %v", keys, want)
	}
}

// TestReindexRestoresMissingEntry checks Reindex re-creates an index entry that a
// stored object requires but that is missing on disk (SPEC §7.8). Forward
// reconcile writes every current entry, so a deleted one is restored.
func TestReindexRestoresMissingEntry(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	tid := tidOf[planObj](s)
	setObj(t, db, s, "k1", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 10, Name: "n1"})

	// Delete a required index entry out from under the object.
	nameKey := s.globalIndexKey(tid, "by_name", encodeString("n1"), "k1")
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return rw.Delete(ctx, nameKey)
	})
	if p := consistencyProblems[planObj](t, s, db); len(p) == 0 {
		t.Fatal("expected pre-reindex inconsistency (missing entry)")
	}

	reindex(t, db, s, "obj")

	if !rawKeyExists(t, db, nameKey) {
		t.Error("missing entry not restored by reindex")
	}
	if p := consistencyProblems[planObj](t, s, db); len(p) != 0 {
		t.Errorf("post-reindex problems: %v", p)
	}
}

// TestReindexChunked checks Reindex spread across many small transactions (a tiny
// per-transaction mutation budget) reconciles every object correctly (SPEC §7.8).
func TestReindexChunked(t *testing.T) {
	db := newTestDB()
	// "before" indexes only by_name; "after" adds by_seq and the scoped index.
	before, _ := New("app", WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"))
	const n = 25
	for i := int64(0); i < n; i++ {
		setObj(t, db, before, keyForSeq(i), &planObj{AccountID: "a", CreatedAt: time.Unix(i, 0), Seq: i, Name: keyForSeq(i)})
	}
	after := indexedStore(t) // by_name, by_seq, by_acct_created

	// One object per transaction exercises the multi-transaction cursor.
	if err := Reindex(context.Background(), after, db, "obj", WithReindexNumObjectsPerTx(1)); err != nil {
		t.Fatalf("Reindex: %v", err)
	}

	checkConsistency[planObj](t, after, db)
	keys, err := collectAscByField[planObj, int64](t, db, after, "Seq", nil, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(keys) != n {
		t.Errorf("by_seq after chunked reindex has %d keys, want %d", len(keys), n)
	}
}

// TestReindexIsolation checks reindexing one type leaves another type's records
// untouched (SPEC §7.8).
func TestReindexIsolation(t *testing.T) {
	db := newTestDB()
	s, _ := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithType[acctObj]("acct"),
		WithIndexField[acctObj]("by_rank", "Rank"),
	)
	setObj(t, db, s, "o1", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Set(ctx, s, rw, "a1", &acctObj{Owner: "bob", Rank: 5})
	})
	acctTID := s.planByTypeID("acct").tid
	acctKey := s.globalIndexKey(acctTID, "by_rank", encodeInt64(5), "a1")
	if !rawKeyExists(t, db, acctKey) {
		t.Fatal("precondition: acct by_rank entry should exist")
	}

	reindex(t, db, s, "obj") // reindex planObj only

	if !rawKeyExists(t, db, acctKey) {
		t.Error("reindexing obj disturbed acct's index entry")
	}
	checkConsistency[planObj](t, s, db)
	checkConsistency[acctObj](t, s, db)
}

// TestReindexEmptyType checks reindexing a type with no objects is a clean no-op
// (SPEC §7.8).
func TestReindexEmptyType(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	reindex(t, db, s, "obj") // no objects stored
	checkConsistency[planObj](t, s, db)
}

// TestReindexUnknownType checks an unknown type id errors (SPEC §7.8).
func TestReindexUnknownType(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	if err := Reindex(context.Background(), s, db, "no_such_type"); err == nil {
		t.Error("Reindex of an unknown type id should fail")
	}
}
