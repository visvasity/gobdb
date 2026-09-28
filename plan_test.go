// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"reflect"
	"testing"
	"time"
)

// planObj exercises every indexable field kind (SPEC §5).
type planObj struct {
	AccountID string
	CreatedAt time.Time
	Seq       int64
	Count     uint32
	Name      string

	unexported int // not indexable (SPEC §7.1)
	Blob       []byte
}

// TestNewBuildsPlan asserts New resolves the registered indexes into the type
// plan with correct field kinds, stable ids, and diagnostic Go name (SPEC §7.1).
func TestNewBuildsPlan(t *testing.T) {
	s, err := New("ks",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithIndexField[planObj]("by_seq", "Seq"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tp, ok := s.plans[reflect.TypeFor[planObj]()]
	if !ok {
		t.Fatal("plan for planObj not registered")
	}
	if tp.tid != "obj" {
		t.Errorf("tid = %q, want %q", tp.tid, "obj")
	}
	if tp.goType != typeName(reflect.TypeFor[planObj]()) {
		t.Errorf("goType = %q", tp.goType)
	}
	if s.byTID["obj"] != tp {
		t.Errorf("byTID[obj] does not resolve to the plan")
	}
	if len(tp.globals) != 2 {
		t.Errorf("globals = %d, want 2", len(tp.globals))
	}
	if g := tp.globals["by_name"]; g == nil || g.kind != kindString || g.field != "Name" {
		t.Errorf("global by_name = %+v, want kindString on Name", g)
	}
	if g := tp.globals["by_seq"]; g == nil || g.kind != kindInt {
		t.Errorf("global by_seq = %+v, want kindInt", g)
	}
	si := tp.scopeds["by_acct_created"]
	if si == nil {
		t.Fatal("scoped index by_acct_created not registered")
	}
	if si.scopeKind != kindString || si.orderKind != kindTime {
		t.Errorf("scoped kinds = (%v,%v), want (string,time)", si.scopeKind, si.orderKind)
	}
}

// TestKindOf covers the indexable-type classification (SPEC §5).
func TestKindOf(t *testing.T) {
	cases := []struct {
		v    any
		want fieldKind
		ok   bool
	}{
		{"", kindString, true},
		{int(0), kindInt, true},
		{int8(0), kindInt, true},
		{int64(0), kindInt, true},
		{uint(0), kindUint, true},
		{uint8(0), kindUint, true},
		{uint64(0), kindUint, true},
		{time.Time{}, kindTime, true},
		{float64(0), 0, false},
		{true, 0, false},
		{[]byte(nil), 0, false},
		{struct{}{}, 0, false},
	}
	for _, c := range cases {
		got, ok := kindOf(reflect.TypeOf(c.v))
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("kindOf(%T) = (%v,%v), want (%v,%v)", c.v, got, ok, c.want, c.ok)
		}
	}
}

// TestEncodeFieldValue asserts field extraction feeds the matching encoder.
func TestEncodeFieldValue(t *testing.T) {
	s, err := New("ks",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_seq", "Seq"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	tp := s.plans[reflect.TypeFor[planObj]()]
	obj := planObj{AccountID: "acct", CreatedAt: time.Unix(5, 0), Seq: -3, Count: 7, Name: "n"}
	v := reflect.ValueOf(obj)

	gi := tp.globals["by_seq"]
	if got, want := encodeFieldValue(v, gi.index, gi.kind), encodeInt64(-3); got != want {
		t.Errorf("Seq: got %q want %q", got, want)
	}
	si := tp.scopeds["by_acct_created"]
	if got, want := encodeFieldValue(v, si.scopeIndex, si.scopeKind), encodeString("acct"); got != want {
		t.Errorf("AccountID: got %q want %q", got, want)
	}
	if got, want := encodeFieldValue(v, si.orderIndex, si.orderKind), encodeInt64(time.Unix(5, 0).UnixNano()); got != want {
		t.Errorf("CreatedAt: got %q want %q", got, want)
	}
}

// TestNewErrors asserts every configuration mistake makes New return an error
// (SPEC §7.1).
func TestNewErrors(t *testing.T) {
	cases := []struct {
		name string
		fn   func() (*Store, error)
	}{
		{"empty keyspace", func() (*Store, error) {
			return New("")
		}},
		{"non-struct type", func() (*Store, error) {
			return New("ks", WithType[int]("i"))
		}},
		{"invalid type id", func() (*Store, error) {
			return New("ks", WithType[planObj]("bad/id"))
		}},
		{"empty type id", func() (*Store, error) {
			return New("ks", WithType[planObj](""))
		}},
		{"duplicate type registration", func() (*Store, error) {
			return New("ks", WithType[planObj]("a"), WithType[planObj]("b"))
		}},
		{"duplicate type id", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithType[acctObj]("obj"))
		}},
		{"index without WithType", func() (*Store, error) {
			return New("ks", WithIndexField[planObj]("by_name", "Name"))
		}},
		{"unknown field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithIndexField[planObj]("ix", "Nope"))
		}},
		{"unexported field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithIndexField[planObj]("ix", "unexported"))
		}},
		{"unsupported field type", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithIndexField[planObj]("ix", "Blob"))
		}},
		{"invalid index id", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithIndexField[planObj]("bad+id", "Name"))
		}},
		{"duplicate index id", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithIndexField[planObj]("ix", "Name"),
				WithIndexField[planObj]("ix", "Seq"))
		}},
		{"index id collides global/scoped", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithIndexField[planObj]("ix", "Name"),
				WithScopedIndexField[planObj]("ix", "AccountID", "CreatedAt"))
		}},
		{"two global indexes on same field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithIndexField[planObj]("a", "Name"),
				WithIndexField[planObj]("b", "Name"))
		}},
		{"two scoped indexes on same pair", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithScopedIndexField[planObj]("a", "AccountID", "CreatedAt"),
				WithScopedIndexField[planObj]("b", "AccountID", "CreatedAt"))
		}},
		{"scoped unknown order field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithScopedIndexField[planObj]("ix", "AccountID", "Nope"))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := c.fn()
			if err == nil {
				t.Fatalf("expected error, got nil (store=%v)", s)
			}
			if s != nil {
				t.Errorf("expected nil *Store on error, got %v", s)
			}
		})
	}
}

// TestNewTrimsKeyspace asserts a trailing "/" is ignored (SPEC §4).
func TestNewTrimsKeyspace(t *testing.T) {
	s, err := New("ks/")
	if err != nil {
		t.Fatal(err)
	}
	if s.keyspace != "ks" {
		t.Errorf("keyspace = %q, want %q", s.keyspace, "ks")
	}
}

// TestGlobalAndScopedSameFieldCoexist asserts a global and a scoped index over
// the same order field are distinct and both register (SPEC §3.3).
func TestGlobalAndScopedSameFieldCoexist(t *testing.T) {
	s, err := New("ks",
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_created", "CreatedAt"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tp := s.plans[reflect.TypeFor[planObj]()]
	if tp.globals["by_created"] == nil {
		t.Error("global by_created missing")
	}
	if tp.scopeds["by_acct_created"] == nil {
		t.Error("scoped by_acct_created missing")
	}
}
