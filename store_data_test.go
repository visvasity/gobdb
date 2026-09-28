// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// indexedStore builds a Store over planObj with two global indexes and one
// scoped index, the fixture for the data-plane tests.
func indexedStore(t *testing.T) *Store {
	t.Helper()
	s, err := New("app",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// setObj stores value under key in its own committed transaction.
func setObj(t *testing.T, db kv.Database, s *Store, key string, value *planObj) {
	t.Helper()
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Set(ctx, s, rw, key, value)
	})
}

// rawKeyExists reports whether a raw storage key is present.
func rawKeyExists(t *testing.T, db kv.Database, key string) bool {
	t.Helper()
	found := false
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		_, err := r.Get(ctx, key)
		if err == nil {
			found = true
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
	return found
}

// TestSetGetRoundTrip stores an object and reads it back typed (SPEC §7.2, §7.3).
func TestSetGetRoundTrip(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	want := &planObj{AccountID: "acct-1", CreatedAt: time.Unix(100, 0), Seq: 7, Count: 3, Name: "alice"}
	setObj(t, db, s, "u1", want)

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		got, err := Get[planObj](ctx, s, r, "u1")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Name != want.Name || got.Seq != want.Seq || got.AccountID != want.AccountID || !got.CreatedAt.Equal(want.CreatedAt) {
			t.Errorf("Get = %+v, want %+v", got, want)
		}
		return nil
	})
	checkConsistency[planObj](t, s, db)
}

// TestOverwriteRemovesStaleIndexEntries is the core correctness test: overwriting
// with changed indexed fields must remove the old global AND scoped entries and
// add the new ones, with no drift (SPEC §7.2).
func TestOverwriteRemovesStaleIndexEntries(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	tid := tidOf[planObj](s)

	old := &planObj{AccountID: "acctA", CreatedAt: time.Unix(100, 0), Seq: 1, Name: "old"}
	setObj(t, db, s, "k", old)
	checkConsistency[planObj](t, s, db)

	// The exact old index keys, which must disappear after the overwrite.
	oldGlobalName := s.globalIndexKey(tid, "by_name", encodeString("old"), "k")
	oldGlobalSeq := s.globalIndexKey(tid, "by_seq", encodeInt64(1), "k")
	oldScoped := s.scopedIndexKey(tid, "by_acct_created", encodeString("acctA"), encodeInt64(time.Unix(100, 0).UnixNano()), "k")
	for _, k := range []string{oldGlobalName, oldGlobalSeq, oldScoped} {
		if !rawKeyExists(t, db, k) {
			t.Fatalf("precondition: old index key %q should exist", k)
		}
	}

	upd := &planObj{AccountID: "acctB", CreatedAt: time.Unix(200, 0), Seq: 2, Name: "new"}
	setObj(t, db, s, "k", upd)

	for _, k := range []string{oldGlobalName, oldGlobalSeq, oldScoped} {
		if rawKeyExists(t, db, k) {
			t.Errorf("stale index key %q still present after overwrite", k)
		}
	}
	newGlobalName := s.globalIndexKey(tid, "by_name", encodeString("new"), "k")
	newGlobalSeq := s.globalIndexKey(tid, "by_seq", encodeInt64(2), "k")
	newScoped := s.scopedIndexKey(tid, "by_acct_created", encodeString("acctB"), encodeInt64(time.Unix(200, 0).UnixNano()), "k")
	for _, k := range []string{newGlobalName, newGlobalSeq, newScoped} {
		if !rawKeyExists(t, db, k) {
			t.Errorf("new index key %q missing after overwrite", k)
		}
	}
	checkConsistency[planObj](t, s, db)
}

// TestOverwriteUnchangedFieldKeepsEntry checks that an overwrite that does not
// change a field neither deletes nor breaks that field's index entry (SPEC §7.2
// step 4: only old-minus-new is removed).
func TestOverwriteUnchangedFieldKeepsEntry(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	tid := tidOf[planObj](s)

	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 5, Name: "same"})
	// Change only Seq; Name and the scoped fields are unchanged.
	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 9, Name: "same"})

	if !rawKeyExists(t, db, s.globalIndexKey(tid, "by_name", encodeString("same"), "k")) {
		t.Error("unchanged Name index entry should still exist")
	}
	if rawKeyExists(t, db, s.globalIndexKey(tid, "by_seq", encodeInt64(5), "k")) {
		t.Error("stale Seq=5 index entry should be gone")
	}
	checkConsistency[planObj](t, s, db)
}

// TestDeleteRemovesEverything checks Delete removes primary, index, and manifest
// (SPEC §7.4).
func TestDeleteRemovesEverything(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	tid := tidOf[planObj](s)

	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 5, Name: "n"})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Delete[planObj](ctx, s, rw, "k")
	})

	if rawKeyExists(t, db, s.primaryKey(tid, "k")) {
		t.Error("primary still present after delete")
	}
	if rawKeyExists(t, db, s.manifestKey(tid, "k")) {
		t.Error("manifest still present after delete")
	}
	if rawKeyExists(t, db, s.globalIndexKey(tid, "by_name", encodeString("n"), "k")) {
		t.Error("index entry still present after delete")
	}
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		if _, err := Get[planObj](ctx, s, r, "k"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Get after delete = %v, want os.ErrNotExist", err)
		}
		return nil
	})
}

// TestDeleteMissingIsNoop checks Delete of an absent key returns nil (SPEC §7.4).
func TestDeleteMissingIsNoop(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		if err := Delete[planObj](ctx, s, rw, "ghost"); err != nil {
			t.Errorf("Delete of missing key = %v, want nil", err)
		}
		return nil
	})
}

// TestGetMissingIsNotExist checks a missing object reports os.ErrNotExist (SPEC
// §7.3).
func TestGetMissingIsNotExist(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		if _, err := Get[planObj](ctx, s, r, "nope"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Get missing = %v, want os.ErrNotExist", err)
		}
		return nil
	})
}

// TestInvalidKey checks empty and NUL-bearing keys report ErrInvalidKey across
// the data plane (SPEC §2, §7.2).
func TestInvalidKey(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	bad := []string{"", "a\x00b"}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		for _, k := range bad {
			if err := Set(ctx, s, rw, k, &planObj{}); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Set(%q) = %v, want ErrInvalidKey", k, err)
			}
			if err := Delete[planObj](ctx, s, rw, k); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Delete(%q) = %v, want ErrInvalidKey", k, err)
			}
			if _, err := Get[planObj](ctx, s, rw, k); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Get(%q) = %v, want ErrInvalidKey", k, err)
			}
		}
		return nil
	})
}

// TestKeyWithPlusByte checks an object key containing the '+' separator byte is
// stored and deleted correctly — the key is carried in the index value, never
// parsed out of the composite index key (SPEC §4 note 1).
func TestKeyWithPlusByte(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	key := "a+b+c"
	setObj(t, db, s, key, &planObj{AccountID: "x", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "p"})
	checkConsistency[planObj](t, s, db)

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		got, err := Get[planObj](ctx, s, r, key)
		if err != nil || got.Name != "p" {
			t.Fatalf("Get(%q) = %+v, %v", key, got, err)
		}
		return nil
	})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Delete[planObj](ctx, s, rw, key)
	})
	if rawKeyExists(t, db, s.primaryKey(tidOf[planObj](s), key)) {
		t.Errorf("primary for %q still present after delete", key)
	}
}

// plain is a registered type with no indexes.
type plain struct {
	V int
	S string
}

// TestRegisteredUnindexedTypeStores checks a type registered with WithType but
// with no index fields still stores, reads, and deletes (SPEC §3.2). The manifest
// is written empty so Delete works, and no index entries are produced.
func TestRegisteredUnindexedTypeStores(t *testing.T) {
	db := newTestDB()
	s, err := New("app",
		WithType[planObj]("obj"), WithIndexField[planObj]("by_name", "Name"),
		WithType[plain]("plain"), // registered, no indexes
	)
	if err != nil {
		t.Fatal(err)
	}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Set(ctx, s, rw, "p1", &plain{V: 42, S: "hi"})
	})
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		got, err := Get[plain](ctx, s, r, "p1")
		if err != nil || got.V != 42 || got.S != "hi" {
			t.Fatalf("Get = %+v, %v", got, err)
		}
		return nil
	})
	// A manifest was written even though there are no index entries, so Delete
	// can tell the object exists.
	tid := s.planByTypeID("plain").tid
	if !rawKeyExists(t, db, s.manifestKey(tid, "p1")) {
		t.Error("expected an (empty) manifest for the unindexed object")
	}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Delete[plain](ctx, s, rw, "p1")
	})
	if rawKeyExists(t, db, s.primaryKey(tid, "p1")) {
		t.Error("primary still present after delete of unindexed object")
	}
}

// TestUnregisteredTypeErrors checks that Set/Get/Delete on a type not registered
// with WithType report ErrUnregisteredType (SPEC §3.2, §7.2).
func TestUnregisteredTypeErrors(t *testing.T) {
	type ghost struct{ X int }
	db := newTestDB()
	s := indexedStore(t) // registers planObj only
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		if err := Set(ctx, s, rw, "g1", &ghost{X: 1}); !errors.Is(err, ErrUnregisteredType) {
			t.Errorf("Set unregistered = %v, want ErrUnregisteredType", err)
		}
		if err := Delete[ghost](ctx, s, rw, "g1"); !errors.Is(err, ErrUnregisteredType) {
			t.Errorf("Delete unregistered = %v, want ErrUnregisteredType", err)
		}
		if _, err := Get[ghost](ctx, s, rw, "g1"); !errors.Is(err, ErrUnregisteredType) {
			t.Errorf("Get unregistered = %v, want ErrUnregisteredType", err)
		}
		return nil
	})
}

// TestSetNilValue checks a nil value pointer is rejected.
func TestSetNilValue(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		if err := Set[planObj](ctx, s, rw, "k", nil); err == nil {
			t.Error("Set with nil value should fail")
		}
		return nil
	})
}
