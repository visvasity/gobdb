// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"reflect"
	"testing"
	"time"
)

// planObj exercises every indexable field kind (SPEC §5), plus slice and
// unsupported fields for the slice/multi-value tests.
type planObj struct {
	AccountID string
	CreatedAt time.Time
	Seq       int64
	Count     uint32
	Name      string

	Tags   []string    // multi-value (slice) index field (SPEC §7.10)
	Events []time.Time // multi-value slice of time
	Scores []int64     // multi-value slice of int, for range tests

	unexported int     // not indexable (SPEC §7.1)
	Ratio      float64 // unsupported scalar type
	Flags      []bool  // unsupported slice element type
	Blob       []byte  // []byte: a per-byte slice index via WithSliceField; rejected by the scalar methods (SPEC §7.10)
}

// TestNewBuildsPlan asserts New resolves the registered indexes into the type
// plan with correct field kinds, stable ids, and diagnostic Go name (SPEC §7.1).
func TestNewBuildsPlan(t *testing.T) {
	s, err := New("ks",
		WithType[planObj]("obj"),
		WithField[planObj]("by_name", "Name"),
		WithField[planObj]("by_seq", "Seq"),
		WithScopedField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tp, ok := s.reg.Load().plans[reflect.TypeFor[planObj]()]
	if !ok {
		t.Fatal("plan for planObj not registered")
	}
	if tp.tid != "obj" {
		t.Errorf("tid = %q, want %q", tp.tid, "obj")
	}
	if tp.goType != typeName(reflect.TypeFor[planObj]()) {
		t.Errorf("goType = %q", tp.goType)
	}
	if s.reg.Load().byTID["obj"] != tp {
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
		WithField[planObj]("by_seq", "Seq"),
		WithScopedField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	tp := s.reg.Load().plans[reflect.TypeFor[planObj]()]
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

// TestEncodeSliceFieldDedup pins the per-element encoding contract directly
// (SPEC §7.10): duplicate and equal-encoding elements collapse to one entry and an
// empty or nil slice yields none. This is asserted at the primitive because
// duplicate elements otherwise produce identical index keys that collapse in the kv
// store and a duplicate-insensitive consistency check, so a lost dedup would be
// invisible to the scan-level tests — only the manifest would bloat.
func TestEncodeSliceFieldDedup(t *testing.T) {
	sf, ok := reflect.TypeFor[planObj]().FieldByName("Tags")
	if !ok {
		t.Fatal("planObj has no Tags field")
	}
	enc := func(tags []string) []string {
		return encodeSliceField(reflect.ValueOf(planObj{Tags: tags}), sf.Index, kindString)
	}
	want := func(ss ...string) []string {
		out := make([]string, len(ss))
		for i, s := range ss {
			out[i] = encodeString(s)
		}
		return out
	}
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"distinct", []string{"a", "b", "c"}, want("a", "b", "c")},
		{"adjacent dup", []string{"d", "d"}, want("d")},
		{"non-adjacent dup", []string{"a", "b", "a"}, want("a", "b")},
		{"all same", []string{"x", "x", "x"}, want("x")},
		{"empty", []string{}, nil},
		{"nil", nil, nil},
	}
	for _, c := range cases {
		// Length catches a lost dedup (sameStringSet alone would not); the set check
		// catches a wrong/missing value, without over-specifying element order.
		if got := enc(c.in); len(got) != len(c.want) || !sameStringSet(got, c.want) {
			t.Errorf("%s: encodeSliceField(%v) = %v, want %v", c.name, c.in, got, c.want)
		}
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
			return New("ks", WithField[planObj]("by_name", "Name"))
		}},
		{"unknown field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithField[planObj]("ix", "Nope"))
		}},
		{"unexported field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithField[planObj]("ix", "unexported"))
		}},
		{"unsupported field type", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithField[planObj]("ix", "Ratio"))
		}},
		{"unsupported slice element type", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithSliceField[planObj]("ix", "Flags"))
		}},
		{"slice field via scalar index method", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithField[planObj]("ix", "Tags"))
		}},
		{"scalar field via slice index method", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithSliceField[planObj]("ix", "Name"))
		}},
		{"scalar order field via scoped slice index method", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithScopedSliceField[planObj]("ix", "AccountID", "CreatedAt"))
		}},
		{"byte slice via scalar index method", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithField[planObj]("ix", "Blob"))
		}},
		{"slice scope field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithScopedField[planObj]("ix", "Tags", "CreatedAt"))
		}},
		{"slice order field via scalar scoped index method", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithScopedField[planObj]("ix", "AccountID", "Events"))
		}},
		{"slice field in composite", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithIndex[planObj]("ix", nil, "Tags"))
		}},
		{"invalid index id", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithField[planObj]("bad+id", "Name"))
		}},
		{"duplicate index id", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithField[planObj]("ix", "Name"),
				WithField[planObj]("ix", "Seq"))
		}},
		{"index id collides global/scoped", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithField[planObj]("ix", "Name"),
				WithScopedField[planObj]("ix", "AccountID", "CreatedAt"))
		}},
		{"two global indexes on same field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithField[planObj]("a", "Name"),
				WithField[planObj]("b", "Name"))
		}},
		{"two scoped indexes on same pair", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"),
				WithScopedField[planObj]("a", "AccountID", "CreatedAt"),
				WithScopedField[planObj]("b", "AccountID", "CreatedAt"))
		}},
		{"scoped unknown order field", func() (*Store, error) {
			return New("ks", WithType[planObj]("obj"), WithScopedField[planObj]("ix", "AccountID", "Nope"))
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
		WithField[planObj]("by_created", "CreatedAt"),
		WithScopedField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tp := s.reg.Load().plans[reflect.TypeFor[planObj]()]
	if tp.globals["by_created"] == nil {
		t.Error("global by_created missing")
	}
	if tp.scopeds["by_acct_created"] == nil {
		t.Error("scoped by_acct_created missing")
	}
}
