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
// plan with correct field kinds and identities (SPEC §7.1).
func TestNewBuildsPlan(t *testing.T) {
	s, err := New("ks",
		WithIndexField[planObj]("Name"),
		WithIndexField[planObj]("Seq"),
		WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tp, ok := s.plans[reflect.TypeFor[planObj]()]
	if !ok {
		t.Fatal("plan for planObj not registered")
	}
	if len(tp.globals) != 2 {
		t.Errorf("globals = %d, want 2", len(tp.globals))
	}
	if g := tp.globals["Name"]; g == nil || g.kind != kindString {
		t.Errorf("global Name = %+v, want kindString", g)
	}
	if g := tp.globals["Seq"]; g == nil || g.kind != kindInt {
		t.Errorf("global Seq = %+v, want kindInt", g)
	}
	if len(tp.scopeds) != 1 {
		t.Fatalf("scopeds = %d, want 1", len(tp.scopeds))
	}
	si := tp.scopeds["AccountID~CreatedAt"]
	if si == nil {
		t.Fatal("scoped index AccountID~CreatedAt not registered")
	}
	if si.scopeKind != kindString || si.orderKind != kindTime {
		t.Errorf("scoped kinds = (%v,%v), want (string,time)", si.scopeKind, si.orderKind)
	}
	if tp.typeName != typeName(reflect.TypeFor[planObj]()) {
		t.Errorf("typeName = %q", tp.typeName)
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
	obj := planObj{AccountID: "acct", CreatedAt: time.Unix(5, 0), Seq: -3, Count: 7, Name: "n"}
	v := reflect.ValueOf(obj)
	tp, _ := (&Store{plans: map[reflect.Type]*typePlan{}}).planFor(reflect.TypeFor[planObj]())
	gi, _ := tp.resolveGlobal("Seq")
	if got, want := encodeFieldValue(v, gi.index, gi.kind), encodeInt64(-3); got != want {
		t.Errorf("Seq: got %q want %q", got, want)
	}
	si, _ := tp.resolveScoped("AccountID", "CreatedAt")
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
		{"unknown field", func() (*Store, error) {
			return New("ks", WithIndexField[planObj]("Nope"))
		}},
		{"unexported field", func() (*Store, error) {
			return New("ks", WithIndexField[planObj]("unexported"))
		}},
		{"unsupported field type", func() (*Store, error) {
			return New("ks", WithIndexField[planObj]("Blob"))
		}},
		{"duplicate global", func() (*Store, error) {
			return New("ks", WithIndexField[planObj]("Name"), WithIndexField[planObj]("Name"))
		}},
		{"duplicate scoped", func() (*Store, error) {
			return New("ks",
				WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
				WithScopedIndexField[planObj]("AccountID", "CreatedAt"))
		}},
		{"non-struct type", func() (*Store, error) {
			return New("ks", WithIndexField[int]("X"))
		}},
		{"scoped unknown order field", func() (*Store, error) {
			return New("ks", WithScopedIndexField[planObj]("AccountID", "Nope"))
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
		WithIndexField[planObj]("CreatedAt"),
		WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tp := s.plans[reflect.TypeFor[planObj]()]
	if tp.globals["CreatedAt"] == nil {
		t.Error("global CreatedAt missing")
	}
	if tp.scopeds["AccountID~CreatedAt"] == nil {
		t.Error("scoped AccountID~CreatedAt missing")
	}
}
