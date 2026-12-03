// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/visvasity/kv"
)

// TestRegisterAddsTypesAndIndexes checks Register extends a Store built by New:
// a new type with its index, and a further index on a type New registered, all
// behave as if they had been passed to New.
func TestRegisterAddsTypesAndIndexes(t *testing.T) {
	db := newTestDB()
	s, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Register(s, WithField[planObj]("by_seq", "Seq")); err != nil {
		t.Fatalf("Register index on existing type: %v", err)
	}
	if err := Register(s, WithType[acctObj]("acct"), WithField[acctObj]("by_rank", "Rank")); err != nil {
		t.Fatalf("Register new type: %v", err)
	}

	setObj(t, db, s, "k2", &planObj{CreatedAt: time.Unix(1, 0), Seq: 2, Name: "b"})
	setObj(t, db, s, "k1", &planObj{CreatedAt: time.Unix(1, 0), Seq: 1, Name: "a"})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Set(ctx, s, rw, "a1", &acctObj{Owner: "bob", Rank: 5})
	})

	if got, err := collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil); err != nil || !equalSlice(got, []string{"k1", "k2"}) {
		t.Errorf("by_seq (registered later) = %v, %v", got, err)
	}
	if got, err := collectAscByField[planObj, string](t, db, s, "Name", nil, nil); err != nil || !equalSlice(got, []string{"k1", "k2"}) {
		t.Errorf("by_name (registered by New) = %v, %v", got, err)
	}
	if got, err := collectListByField[acctObj, int32](t, db, s, "Rank", 5); err != nil || !equalSlice(got, []string{"a1"}) {
		t.Errorf("by_rank (type registered later) = %v, %v", got, err)
	}
	checkConsistency[planObj](t, s, db)
	checkConsistency[acctObj](t, s, db)
}

// TestRegisterErrors checks Register rejects what New rejects, including a clash
// with a registration made earlier.
func TestRegisterErrors(t *testing.T) {
	cases := []struct {
		name string
		opts []Option
	}{
		{"type already registered", []Option{WithType[planObj]("other")}},
		{"type id already used", []Option{WithType[acctObj]("obj")}},
		{"index id already used", []Option{WithField[planObj]("by_name", "Seq")}},
		{"field already indexed", []Option{WithField[planObj]("by_name2", "Name")}},
		{"index before its type", []Option{WithField[acctObj]("by_rank", "Rank")}},
		{"unknown field", []Option{WithField[planObj]("ix", "Nope")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
			if err != nil {
				t.Fatal(err)
			}
			if err := Register(s, c.opts...); err == nil {
				t.Fatal("Register succeeded, want an error")
			}
		})
	}
}

// TestRegisterIsAllOrNothing checks a Register whose later option fails leaves
// nothing of the batch behind, neither a new type nor a new index on an existing
// type.
func TestRegisterIsAllOrNothing(t *testing.T) {
	s, err := New("app", WithType[planObj]("obj"))
	if err != nil {
		t.Fatal(err)
	}
	err = Register(s,
		WithType[acctObj]("acct"),
		WithField[planObj]("by_name", "Name"),
		WithField[acctObj]("ix", "Nope"), // fails
	)
	if err == nil {
		t.Fatal("Register with a bad option succeeded")
	}
	// Had the first two options stuck, both of these would be duplicates.
	if err := Register(s, WithType[acctObj]("acct"), WithField[planObj]("by_name", "Name")); err != nil {
		t.Errorf("Register after a failed batch: %v (the failed batch left registrations behind)", err)
	}
}

// TestRegisterAfterUse checks Register works on a Store that is already in use,
// and that an index registered after objects were written covers them once the
// type is reindexed.
func TestRegisterAfterUse(t *testing.T) {
	db := newTestDB()
	s, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
	if err != nil {
		t.Fatal(err)
	}
	setObj(t, db, s, "k2", &planObj{CreatedAt: time.Unix(1, 0), Seq: 2, Name: "b"})
	setObj(t, db, s, "k1", &planObj{CreatedAt: time.Unix(1, 0), Seq: 1, Name: "a"})

	if err := Register(s, WithField[planObj]("by_seq", "Seq")); err != nil {
		t.Fatalf("Register index after use: %v", err)
	}
	if err := Register(s, WithType[acctObj]("acct")); err != nil {
		t.Fatalf("Register type after use: %v", err)
	}

	// Objects written before by_seq existed have no entries in it yet.
	setObj(t, db, s, "k3", &planObj{CreatedAt: time.Unix(1, 0), Seq: 3, Name: "c"})
	if got, err := collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil); err != nil || !equalSlice(got, []string{"k3"}) {
		t.Errorf("by_seq before Reindex = %v, %v; want [k3]", got, err)
	}

	reindex(t, db, s, "obj")
	if got, err := collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil); err != nil || !equalSlice(got, []string{"k1", "k2", "k3"}) {
		t.Errorf("by_seq after Reindex = %v, %v; want [k1 k2 k3]", got, err)
	}
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return Set(ctx, s, rw, "a1", &acctObj{Owner: "bob"})
	})
	checkConsistency[planObj](t, s, db)
	checkConsistency[acctObj](t, s, db)
}

// TestRegisterConcurrently checks concurrent Register calls do not lose each
// other's registrations.
func TestRegisterConcurrently(t *testing.T) {
	for i := 0; i < 50; i++ {
		s, err := New("app", WithType[planObj]("obj"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var regIndex, regType error
		wg.Go(func() { regIndex = Register(s, WithField[planObj]("by_seq", "Seq")) })
		wg.Go(func() { regType = Register(s, WithType[acctObj]("acct"), WithField[acctObj]("by_rank", "Rank")) })
		wg.Wait()
		if regIndex != nil || regType != nil {
			t.Fatalf("Register index = %v, Register type = %v", regIndex, regType)
		}
		if tp := s.reg.Load().plans[reflect.TypeFor[planObj]()]; tp.globals["by_seq"] == nil {
			t.Fatal("by_seq was lost")
		}
		if s.reg.Load().byTID["acct"] == nil {
			t.Fatal("type acct was lost")
		}
	}
}

// TestRegisterRacesOperations runs Register concurrently with data-plane and
// maintenance operations, for the race detector.
func TestRegisterRacesOperations(t *testing.T) {
	for i := 0; i < 20; i++ {
		db := newTestDB()
		s, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var regIndex, regType error
		wg.Go(func() { regIndex = Register(s, WithField[planObj]("by_seq", "Seq")) })
		wg.Go(func() { regType = Register(s, WithType[acctObj]("acct"), WithField[acctObj]("by_rank", "Rank")) })
		wg.Go(func() {
			setObj(t, db, s, "k", &planObj{CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"})
		})
		wg.Go(func() {
			withR(t, db, func(ctx context.Context, r kv.Reader) error {
				_, _ = Get[planObj](ctx, s, r, "k")
				return nil
			})
		})
		wg.Go(func() {
			_, _ = collectAscByField[planObj, string](t, db, s, "Name", nil, nil)
		})
		wg.Go(func() { _ = checkIndexes(t, db, s) })
		wg.Wait()
		if regIndex != nil || regType != nil {
			t.Fatalf("Register index = %v, Register type = %v", regIndex, regType)
		}
		reindex(t, db, s, "obj")
		checkConsistency[planObj](t, s, db)
	}
}

// TestOptionAppliedDirectlyFails checks an option applied to a Store directly,
// rather than passed to New or Register, fails and changes nothing.
func TestOptionAppliedDirectlyFails(t *testing.T) {
	s, err := New("app", WithType[planObj]("obj"))
	if err != nil {
		t.Fatal(err)
	}
	if err := WithType[acctObj]("acct")(s); err == nil {
		t.Error("WithType applied directly succeeded")
	}
	if err := WithField[planObj]("by_seq", "Seq")(s); err == nil {
		t.Error("WithField applied directly succeeded")
	}
	if s.reg.Load().byTID["acct"] != nil || s.reg.Load().plans[reflect.TypeFor[planObj]()].globals["by_seq"] != nil {
		t.Error("an option applied directly changed the registry")
	}
}
