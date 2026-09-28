// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// collectAscScoped gathers the keys AscendByScopedField yields.
func collectAscScoped[T any, S any, F any](t *testing.T, db kv.Database, s *Store, scopeField, orderField string, scope S, beg, end *F) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range AscendByScopedField[T, S, F](ctx, s, r, scopeField, orderField, scope, beg, end, &scanErr) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// collectDescScoped gathers the keys DescendByScopedField yields.
func collectDescScoped[T any, S any, F any](t *testing.T, db kv.Database, s *Store, scopeField, orderField string, scope S, beg, end *F) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range DescendByScopedField[T, S, F](ctx, s, r, scopeField, orderField, scope, beg, end, &scanErr) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// collectListScoped gathers the keys ListByScopedField yields.
func collectListScoped[T any, S any, F any](t *testing.T, db kv.Database, s *Store, scopeField, orderField string, scope S, value F) ([]string, error) {
	t.Helper()
	var keys []string
	var scanErr error
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		for k := range ListByScopedField[T, S, F](ctx, s, r, scopeField, orderField, scope, value, &scanErr) {
			keys = append(keys, k)
		}
		return nil
	})
	return keys, scanErr
}

// seedScoped stores an object under key with the given account and creation time.
func seedScoped(t *testing.T, db kv.Database, s *Store, key, account string, at time.Time) {
	t.Helper()
	setObj(t, db, s, key, &planObj{AccountID: account, CreatedAt: at, Seq: 1, Name: "n"})
}

// TestScopedOrderWithinScope checks per-scope ordering by the order field (SPEC
// §7.6).
func TestScopedOrderWithinScope(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// acctA objects out of time order.
	seedScoped(t, db, s, "a3", "acctA", time.Unix(300, 0))
	seedScoped(t, db, s, "a1", "acctA", time.Unix(100, 0))
	seedScoped(t, db, s, "a2", "acctA", time.Unix(200, 0))

	keys, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acctA", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{"a1", "a2", "a3"}; !equalSlice(keys, want) {
		t.Errorf("scoped ascending = %v, want %v", keys, want)
	}
}

// TestScopedIsolation is the tenancy property: a scan of one scope never yields
// another scope's keys, even with interleaved data (SPEC §7.6).
func TestScopedIsolation(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// Interleave two accounts with overlapping times.
	seedScoped(t, db, s, "a1", "acctA", time.Unix(100, 0))
	seedScoped(t, db, s, "b1", "acctB", time.Unix(150, 0))
	seedScoped(t, db, s, "a2", "acctA", time.Unix(200, 0))
	seedScoped(t, db, s, "b2", "acctB", time.Unix(250, 0))
	seedScoped(t, db, s, "a3", "acctA", time.Unix(300, 0))

	a, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acctA", nil, nil)
	if err != nil {
		t.Fatalf("scan A: %v", err)
	}
	if want := []string{"a1", "a2", "a3"}; !equalSlice(a, want) {
		t.Errorf("scope A = %v, want %v", a, want)
	}
	b, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acctB", nil, nil)
	if err != nil {
		t.Fatalf("scan B: %v", err)
	}
	if want := []string{"b1", "b2"}; !equalSlice(b, want) {
		t.Errorf("scope B = %v, want %v", b, want)
	}
	checkConsistency[planObj](t, s, db)
}

// TestScopedIsolationAdjacentScopeValues stresses isolation when one scope value
// is a prefix of another (the trailing separator in the scope prefix must
// prevent bleed-through) (SPEC §4 note 1, §7.6).
func TestScopedIsolationAdjacentScopeValues(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// "acct" is a prefix of "acct2".
	seedScoped(t, db, s, "x", "acct", time.Unix(100, 0))
	seedScoped(t, db, s, "y", "acct2", time.Unix(50, 0))

	keys, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acct", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{"x"}; !equalSlice(keys, want) {
		t.Errorf("scope \"acct\" = %v, want %v (must not include \"acct2\" entry)", keys, want)
	}
}

// TestScopedBounds checks the half-open [beg, end) order-value range within a
// scope (SPEC §7.6).
func TestScopedBounds(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	for i := int64(1); i <= 5; i++ {
		seedScoped(t, db, s, keyForSeq(i), "acctA", time.Unix(i*100, 0))
	}
	keys, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acctA",
		ptr(time.Unix(200, 0)), ptr(time.Unix(400, 0)))
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{keyForSeq(2), keyForSeq(3)}; !equalSlice(keys, want) { // 200 incl, 400 excl
		t.Errorf("bounded scoped = %v, want %v", keys, want)
	}
}

// TestScopedDescend checks descending order within a scope (SPEC §7.6).
func TestScopedDescend(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedScoped(t, db, s, "a1", "acctA", time.Unix(100, 0))
	seedScoped(t, db, s, "a2", "acctA", time.Unix(200, 0))
	seedScoped(t, db, s, "a3", "acctA", time.Unix(300, 0))

	keys, err := collectDescScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acctA", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{"a3", "a2", "a1"}; !equalSlice(keys, want) {
		t.Errorf("scoped descending = %v, want %v", keys, want)
	}
}

// TestListByScopedFieldEquality checks equality lookup confined to a scope (SPEC
// §7.6).
func TestListByScopedFieldEquality(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	// Two acctA objects at the same time, one acctB at that time.
	seedScoped(t, db, s, "a1", "acctA", time.Unix(500, 0))
	seedScoped(t, db, s, "a2", "acctA", time.Unix(500, 0))
	seedScoped(t, db, s, "b1", "acctB", time.Unix(500, 0))

	keys, err := collectListScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "acctA", time.Unix(500, 0))
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if want := []string{"a1", "a2"}; !equalSlice(keys, want) { // b1 excluded by scope
		t.Errorf("ListByScopedField = %v, want %v", keys, want)
	}
}

// TestScopedEmptyScope checks a scope with no entries yields nothing (SPEC §7.6).
func TestScopedEmptyScope(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedScoped(t, db, s, "a1", "acctA", time.Unix(100, 0))

	keys, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "ghost", nil, nil)
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	if len(keys) != 0 {
		t.Errorf("empty scope yielded %v", keys)
	}
}

// TestScopedUnknownIndex checks the ErrUnknownIndex conditions for scoped scans
// (SPEC §7.6).
func TestScopedUnknownIndex(t *testing.T) {
	db := newTestDB()
	s := indexedStore(t)
	seedScoped(t, db, s, "a1", "acctA", time.Unix(100, 0))

	// Unregistered scoped pair.
	if _, err := collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "Seq", "acctA", nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("unknown scoped pair: err = %v, want ErrUnknownIndex", err)
	}
	// Wrong scope type S (AccountID is string, given as int).
	if _, err := collectAscScoped[planObj, int, time.Time](t, db, s, "AccountID", "CreatedAt", 7, nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("S mismatch: err = %v, want ErrUnknownIndex", err)
	}
	// Wrong order type F (CreatedAt is time.Time, given as int).
	if _, err := collectAscScoped[planObj, string, int](t, db, s, "AccountID", "CreatedAt", "acctA", nil, nil); !errors.Is(err, ErrUnknownIndex) {
		t.Errorf("F mismatch: err = %v, want ErrUnknownIndex", err)
	}
}
