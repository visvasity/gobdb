// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"errors"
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
			err = Register(s, c.opts...)
			if err == nil {
				t.Fatal("Register succeeded, want an error")
			}
			if errors.Is(err, ErrFrozen) {
				t.Errorf("Register = %v, want a configuration error, not ErrFrozen", err)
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

// TestRegisterAfterFirstUseIsFrozen checks every kind of first use freezes the
// Store: Register then fails with ErrFrozen, as does an option applied to the
// Store directly, and the registry is left as it was.
func TestRegisterAfterFirstUseIsFrozen(t *testing.T) {
	ctx := context.Background()
	uses := []struct {
		name string
		use  func(t *testing.T, s *Store, db kv.Database)
	}{
		{"Set", func(t *testing.T, s *Store, db kv.Database) {
			setObj(t, db, s, "k", &planObj{CreatedAt: time.Unix(1, 0), Name: "n"})
		}},
		{"Get", func(t *testing.T, s *Store, db kv.Database) {
			withR(t, db, func(ctx context.Context, r kv.Reader) error {
				_, _ = Get[planObj](ctx, s, r, "missing")
				return nil
			})
		}},
		{"Get of an unregistered type", func(t *testing.T, s *Store, db kv.Database) {
			withR(t, db, func(ctx context.Context, r kv.Reader) error {
				_, _ = Get[acctObj](ctx, s, r, "missing")
				return nil
			})
		}},
		{"Delete", func(t *testing.T, s *Store, db kv.Database) {
			withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
				return Delete[planObj](ctx, s, rw, "missing")
			})
		}},
		{"AscendByField", func(t *testing.T, s *Store, db kv.Database) {
			_, _ = collectAscByField[planObj, string](t, db, s, "Name", nil, nil)
		}},
		{"AscendByScopedField", func(t *testing.T, s *Store, db kv.Database) {
			_, _ = collectAscScoped[planObj, string, time.Time](t, db, s, "AccountID", "CreatedAt", "a", nil, nil)
		}},
		{"AscendByIndex", func(t *testing.T, s *Store, db kv.Database) {
			_, _ = collectAscIdx[planObj](t, db, s, "nope")
		}},
		{"AscendKeys", func(t *testing.T, s *Store, db kv.Database) {
			withR(t, db, func(ctx context.Context, r kv.Reader) error {
				var serr error
				for range AscendKeys[planObj](ctx, s, r, "", "", &serr) {
				}
				return serr
			})
		}},
		{"CheckIndexes", func(t *testing.T, s *Store, db kv.Database) {
			_ = checkIndexes(t, db, s)
		}},
		{"SyncIndexes", func(t *testing.T, s *Store, db kv.Database) {
			syncTypes(t, db, s, "obj")
		}},
		{"Reindex", func(t *testing.T, s *Store, db kv.Database) {
			reindex(t, db, s, "obj")
		}},
		{"Reindex of an unknown type", func(t *testing.T, s *Store, db kv.Database) {
			_ = Reindex(ctx, s, db, "no_such_type")
		}},
	}
	for _, u := range uses {
		t.Run(u.name, func(t *testing.T) {
			db := newTestDB()
			s, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
			if err != nil {
				t.Fatal(err)
			}
			// Still open before the first use.
			if err := Register(s, WithScopedField[planObj]("by_acct_created", "AccountID", "CreatedAt")); err != nil {
				t.Fatalf("Register before first use: %v", err)
			}

			u.use(t, s, db)

			if err := Register(s, WithField[planObj]("by_seq", "Seq")); !errors.Is(err, ErrFrozen) {
				t.Errorf("Register index after %s = %v, want ErrFrozen", u.name, err)
			}
			if err := Register(s, WithType[acctObj]("acct")); !errors.Is(err, ErrFrozen) {
				t.Errorf("Register type after %s = %v, want ErrFrozen", u.name, err)
			}
			if err := Register(s); !errors.Is(err, ErrFrozen) {
				t.Errorf("Register of nothing after %s = %v, want ErrFrozen", u.name, err)
			}
			if err := WithField[planObj]("by_seq", "Seq")(s); !errors.Is(err, ErrFrozen) {
				t.Errorf("option applied directly after %s = %v, want ErrFrozen", u.name, err)
			}
			if tp := s.plans[reflect.TypeFor[planObj]()]; tp.globals["by_seq"] != nil {
				t.Errorf("a refused registration after %s still added by_seq", u.name)
			}
			if s.byTID["acct"] != nil {
				t.Errorf("a refused registration after %s still added type acct", u.name)
			}
		})
	}
}

// TestRegisterRacesFirstUse runs registrations against the Store's first uses
// concurrently, for the race detector. Whichever side wins, a Register either
// takes effect in full or reports ErrFrozen, and one that took effect is usable.
func TestRegisterRacesFirstUse(t *testing.T) {
	for i := 0; i < 50; i++ {
		db := newTestDB()
		s, err := New("app", WithType[planObj]("obj"), WithField[planObj]("by_name", "Name"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var regIndex, regType error
		wg.Go(func() { regIndex = Register(s, WithField[planObj]("by_seq", "Seq")) })
		wg.Go(func() { regType = Register(s, WithType[acctObj]("acct"), WithField[acctObj]("by_rank", "Rank")) })
		for j := 0; j < 2; j++ {
			wg.Go(func() {
				_, _ = collectAscByField[planObj, string](t, db, s, "Name", nil, nil)
			})
		}
		wg.Wait()

		if regIndex != nil && !errors.Is(regIndex, ErrFrozen) {
			t.Fatalf("Register index = %v, want nil or ErrFrozen", regIndex)
		}
		if regType != nil && !errors.Is(regType, ErrFrozen) {
			t.Fatalf("Register type = %v, want nil or ErrFrozen", regType)
		}
		_, err = collectAscByField[planObj, int64](t, db, s, "Seq", nil, nil)
		if (regIndex == nil) != (err == nil) {
			t.Fatalf("Register index = %v but scanning it = %v", regIndex, err)
		}
		_, err = collectListByField[acctObj, int32](t, db, s, "Rank", 1)
		if (regType == nil) != (err == nil) {
			t.Fatalf("Register type = %v but scanning it = %v", regType, err)
		}
	}
}
