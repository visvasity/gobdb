// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/visvasity/kv"
)

// tidOf returns the encoded <tid> for a test type registered under s.
func tidOf[T any](s *Store) string {
	return s.plans[reflect.TypeFor[T]()].tid
}

// TestKeyBuilders asserts the five key classes produce the exact strings SPEC §4
// prescribes, with correct "/" structure and "+" separators.
func TestKeyBuilders(t *testing.T) {
	s, err := New("ks/", // trailing slash must be trimmed
		WithIndexField[planObj]("Name"),
		WithScopedIndexField[planObj]("AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	tid := tidOf[planObj](s)

	if got, want := s.primaryKey(tid, "k1"), "ks/o/"+tid+"/k1"; got != want {
		t.Errorf("primaryKey = %q, want %q", got, want)
	}
	if got, want := s.primaryPrefix(tid), "ks/o/"+tid+"/"; got != want {
		t.Errorf("primaryPrefix = %q, want %q", got, want)
	}
	if got, want := s.globalIndexKey(tid, "Name", "ENC", "k1"), "ks/x/"+tid+"/Name/ENC+k1"; got != want {
		t.Errorf("globalIndexKey = %q, want %q", got, want)
	}
	if got, want := s.globalFieldPrefix(tid, "Name"), "ks/x/"+tid+"/Name/"; got != want {
		t.Errorf("globalFieldPrefix = %q, want %q", got, want)
	}
	if got, want := s.scopedIndexKey(tid, "AccountID~CreatedAt", "SV", "OV", "k1"), "ks/s/"+tid+"/AccountID~CreatedAt/SV+OV+k1"; got != want {
		t.Errorf("scopedIndexKey = %q, want %q", got, want)
	}
	if got, want := s.scopedScopePrefix(tid, "AccountID~CreatedAt", "SV"), "ks/s/"+tid+"/AccountID~CreatedAt/SV+"; got != want {
		t.Errorf("scopedScopePrefix = %q, want %q", got, want)
	}
	if got, want := s.manifestKey(tid, "k1"), "ks/m/"+tid+"/k1"; got != want {
		t.Errorf("manifestKey = %q, want %q", got, want)
	}
	if got, want := s.metaKey(tid), "ks/meta/"+tid; got != want {
		t.Errorf("metaKey = %q, want %q", got, want)
	}
}

// TestKeyDeterminism asserts key builders are pure (same inputs, same output)
// and that <tid> is "/"-free so it never breaks the segment structure (SPEC §4,
// §9.2).
func TestKeyDeterminism(t *testing.T) {
	s, err := New("ks", WithIndexField[planObj]("Name"))
	if err != nil {
		t.Fatal(err)
	}
	tid := tidOf[planObj](s)
	if strings.ContainsRune(tid, '/') {
		t.Errorf("tid %q contains '/'", tid)
	}
	a := s.globalIndexKey(tid, "Name", "ENC", "k1")
	b := s.globalIndexKey(tid, "Name", "ENC", "k1")
	if a != b {
		t.Errorf("globalIndexKey not deterministic: %q vs %q", a, b)
	}
}

// TestPrimaryPrefixCoversKeys asserts a primary key is under the type's primary
// prefix, so an enumeration by prefix reaches every object (SPEC §7.8).
func TestPrimaryPrefixCoversKeys(t *testing.T) {
	s, _ := New("ks")
	tp, _ := s.planFor(reflect.TypeFor[planObj]())
	if !strings.HasPrefix(s.primaryKey(tp.tid, "abc"), s.primaryPrefix(tp.tid)) {
		t.Errorf("primaryKey not under primaryPrefix")
	}
}

// TestManifestRoundTrip asserts the compact manifest round-trips through gob via
// the record helpers, that a missing manifest reads as absent, and that the
// entries reconstruct the exact full index keys (SPEC §4 note 3, §7.2).
func TestManifestRoundTrip(t *testing.T) {
	db := newTestDB()
	s, err := New("ks", WithIndexField[planObj]("Name"))
	if err != nil {
		t.Fatal(err)
	}
	tid := tidOf[planObj](s)
	entries := []manifestEntry{
		{Scoped: false, Path: "Name", Enc: "ENC"},
		{Scoped: true, Path: "AccountID~CreatedAt", Enc: "SV", Enc2: "OV"},
	}
	wantKeys := []string{
		s.globalIndexKey(tid, "Name", "ENC", "k1"),
		s.scopedIndexKey(tid, "AccountID~CreatedAt", "SV", "OV", "k1"),
	}

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		_, ok, err := s.getManifest(ctx, r, tid, "k1")
		if err != nil {
			t.Fatalf("getManifest (absent): %v", err)
		}
		if ok {
			t.Errorf("expected absent manifest, got present")
		}
		return nil
	})

	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.putManifest(ctx, rw, tid, "k1", entries)
	})

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		got, ok, err := s.getManifest(ctx, r, tid, "k1")
		if err != nil {
			t.Fatalf("getManifest: %v", err)
		}
		if !ok {
			t.Fatal("expected present manifest")
		}
		if !reflect.DeepEqual(got, entries) {
			t.Errorf("manifest entries = %v, want %v", got, entries)
		}
		if gotKeys := s.indexKeys(tid, "k1", got); !reflect.DeepEqual(gotKeys, wantKeys) {
			t.Errorf("reconstructed keys = %v, want %v", gotKeys, wantKeys)
		}
		return nil
	})

	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.delManifest(ctx, rw, tid, "k1")
	})
	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		_, ok, err := s.getManifest(ctx, r, tid, "k1")
		if err != nil {
			t.Fatalf("getManifest (after delete): %v", err)
		}
		if ok {
			t.Errorf("expected absent manifest after delete")
		}
		return nil
	})
}

// TestDescriptorRoundTrip asserts an IndexDescriptor round-trips through gob and
// a missing one reads as absent (SPEC §4, §7.7).
func TestDescriptorRoundTrip(t *testing.T) {
	db := newTestDB()
	s, err := New("ks", WithIndexField[planObj]("Name"))
	if err != nil {
		t.Fatal(err)
	}
	tid := tidOf[planObj](s)
	want := &IndexDescriptor{
		Version: descriptorVersion,
		TypeID:  typeName(reflect.TypeFor[planObj]()),
		Indexes: []IndexDesc{
			{Scoped: false, OrderField: "Name", OrderType: "string"},
			{Scoped: true, ScopeField: "AccountID", ScopeType: "string", OrderField: "CreatedAt", OrderType: "time.Time"},
		},
	}

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		_, ok, err := s.getDescriptor(ctx, r, tid)
		if err != nil {
			t.Fatalf("getDescriptor (absent): %v", err)
		}
		if ok {
			t.Errorf("expected absent descriptor")
		}
		return nil
	})

	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return s.putDescriptor(ctx, rw, tid, want)
	})

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		got, ok, err := s.getDescriptor(ctx, r, tid)
		if err != nil {
			t.Fatalf("getDescriptor: %v", err)
		}
		if !ok {
			t.Fatal("expected present descriptor")
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("descriptor = %+v, want %+v", got, want)
		}
		return nil
	})
}
