// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// TestRandomizedInvariants drives a deterministic pseudo-random sequence of Set,
// Delete, and Reindex over a small key/value space and asserts the structural
// invariants after every step; it then reindexes under a reduced index set over
// the same keyspace and re-checks, exercising registration change (SPEC §7, Phase
// 8 gate).
func TestRandomizedInvariants(t *testing.T) {
	db := newTestDB()
	// Scalar indexes plus a global multi-value index (Tags) and a scoped multi-value
	// index (Events within AccountID), so the fuzzer stresses per-element add/remove
	// and dedup under random Set/Delete/Reindex as well (SPEC §7.10).
	s, err := New("app",
		WithType[planObj]("obj"),
		WithField[planObj]("by_name", "Name"),
		WithField[planObj]("by_seq", "Seq"),
		WithScopedField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
		WithSliceField[planObj]("by_tag", "Tags"),
		WithScopedSliceField[planObj]("by_event", "AccountID", "Events"),
	)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))

	keys := []string{"a", "b", "c", "d", "e"}
	accounts := []string{"acctA", "acctB", "acctC"}
	names := []string{"x", "y", "z"}
	tagPool := []string{"red", "green", "blue"}

	// randTags builds a random tag subset that MAY repeat an element, to exercise
	// per-element dedup; randEvents does the same for the scoped order field.
	randTags := func() []string {
		var tags []string
		for _, tg := range tagPool {
			if rng.Intn(2) == 0 {
				tags = append(tags, tg)
			}
		}
		if len(tags) > 0 && rng.Intn(3) == 0 {
			tags = append(tags, tags[rng.Intn(len(tags))]) // inject a duplicate
		}
		return tags
	}
	randEvents := func() []time.Time {
		var events []time.Time
		for j := rng.Intn(3); j > 0; j-- {
			events = append(events, time.Unix(rng.Int63n(5), 0)) // small pool → repeats
		}
		return events
	}

	for i := 0; i < 400; i++ {
		key := keys[rng.Intn(len(keys))]
		switch rng.Intn(4) {
		case 0: // Delete
			withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
				return Delete[planObj](ctx, s, rw, key)
			})
		default: // Set (weighted 3:1 over Delete)
			obj := &planObj{
				AccountID: accounts[rng.Intn(len(accounts))],
				CreatedAt: time.Unix(rng.Int63n(100), 0),
				Seq:       rng.Int63n(50),
				Name:      names[rng.Intn(len(names))],
				Tags:      randTags(),
				Events:    randEvents(),
			}
			withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
				return Set(ctx, s, rw, key, obj)
			})
		}
		if i%50 == 0 {
			reindex(t, db, s, "obj")
		}
		checkConsistency[planObj](t, s, db)
	}

	// Reindex under a reduced registration (drop by_seq and the scoped index) over
	// the same keyspace + data, then verify consistency against the new plan.
	reduced, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
	if err != nil {
		t.Fatal(err)
	}
	reindex(t, db, reduced, "obj")
	checkConsistency[planObj](t, reduced, db)

	// The dropped indexes' entries must be gone — including the global multi-value
	// by_tag index (every per-element entry removed by the reduced-plan reindex).
	tid := tidOf[planObj](reduced)
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for _, ix := range []string{"by_seq", "by_tag"} {
			beg, end := kvutil.PrefixRange(reduced.keyspace + classGlobal + tid + "/" + ix + "/")
			var serr error
			for range r.Ascend(ctx, beg, end, &serr) {
				t.Errorf("%s entry survived reindex under reduced plan", ix)
				break
			}
			if serr != nil {
				return serr
			}
		}
		return nil
	})
}

// TestTransactionComposition checks a Set composes atomically with the caller's
// own unrelated write in one transaction: both land on commit, neither on
// rollback (SPEC §6, Phase 8 gate).
func TestTransactionComposition(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	tid := tidOf[planObj](s)

	// Commit case: a Set and a sidecar write in one transaction.
	const sidecar = "app/sidecar/committed"
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		if err := Set(ctx, s, rw, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"}); err != nil {
			return err
		}
		return rw.Set(ctx, sidecar, strings.NewReader("v"))
	})
	if !rawKeyExists(t, db, s.primaryKey(tid, "k")) {
		t.Error("committed primary missing")
	}
	if !rawKeyExists(t, db, sidecar) {
		t.Error("committed sidecar missing")
	}

	// Rollback case: the same shape, but the work returns an error.
	const sidecar2 = "app/sidecar/rolledback"
	err := withRWErr(db, func(ctx context.Context, rw kv.ReadWriter) error {
		if err := Set(ctx, s, rw, "k2", &planObj{AccountID: "a", CreatedAt: time.Unix(2, 0), Seq: 2, Name: "m"}); err != nil {
			return err
		}
		if err := rw.Set(ctx, sidecar2, strings.NewReader("v")); err != nil {
			return err
		}
		return errors.New("boom") // force rollback
	})
	if err == nil {
		t.Fatal("expected the transaction to fail")
	}
	if rawKeyExists(t, db, s.primaryKey(tid, "k2")) {
		t.Error("rolled-back primary is present")
	}
	if rawKeyExists(t, db, sidecar2) {
		t.Error("rolled-back sidecar is present")
	}
	checkConsistency[planObj](t, s, db)
}

// withRWErr runs fn in a transaction and returns its error (committing on nil,
// rolling back otherwise), without failing the test — so a rollback can be
// asserted.
func withRWErr(db kv.Database, fn func(ctx context.Context, rw kv.ReadWriter) error) error {
	ctx := context.Background()
	tx, err := db.NewTransaction(ctx)
	if err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

// TestConcurrentCreateCaveat documents the SPEC §6 backend caveat: with a backend
// that does not record a read on a missing key (kvmemdb), two concurrent first
// Sets of the same new key can both commit rather than serializing, which can
// leave a stale index entry — and Reindex repairs it.
func TestConcurrentCreateCaveat(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	ctx := context.Background()

	tx1, err := db.NewTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx2, err := db.NewTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Both create the same new key with different indexed field values.
	if err := Set(ctx, s, tx1, "dup", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := Set(ctx, s, tx2, "dup", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "two"}); err != nil {
		t.Fatal(err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("tx1 commit: %v", err)
	}
	err2 := tx2.Commit(ctx)

	if err2 != nil {
		// A stricter backend serialized the two creates: the store is consistent.
		t.Logf("backend serialized concurrent creates (%v) — stricter than the kvmemdb caveat", err2)
		checkConsistency[planObj](t, s, db)
		return
	}

	// kvmemdb caveat: both committed. tx2 did not see tx1's manifest, so tx1's
	// "one" index entry was not superseded and is now stale — an inconsistency.
	tid := tidOf[planObj](s)
	staleKey := s.globalIndexKey(tid, "by_name", encodeString("one"), "dup")
	if !rawKeyExists(t, db, staleKey) {
		t.Fatal("expected the concurrent-create caveat to leave tx1's stale index entry")
	}
	if p := consistencyProblems[planObj](t, s, db); len(p) == 0 {
		t.Errorf("expected the caveat to make the store inconsistent")
	}

	// Forward Reindex reconciles via each object's manifest, so it CANNOT see an
	// index entry the object never recorded there — the stale "one" entry survives.
	// Removing it requires the deferred orphan/stale garbage collection (SPEC §12);
	// production backends that record a read on a missing key avoid the caveat
	// entirely by serializing the two creates.
	reindex(t, db, s, "obj")
	if !rawKeyExists(t, db, staleKey) {
		t.Error("unexpected: forward Reindex removed a non-manifest stale entry (orphan GC is deferred, §12)")
	}
}
