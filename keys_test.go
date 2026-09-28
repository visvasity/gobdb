// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/visvasity/kv"
)

// tidOf returns the stable type id for a test type registered under s.
func tidOf[T any](s *Store) string {
	return s.plans[reflect.TypeFor[T]()].tid
}

// keyStore builds a Store over planObj with a stable type id and one global and
// one scoped index, for the key-layout tests.
func keyStore(t *testing.T) *Store {
	t.Helper()
	s, err := New("ks/", // trailing slash must be trimmed
		WithType[planObj]("obj"),
		WithIndexField[planObj]("by_name", "Name"),
		WithScopedIndexField[planObj]("by_acct_created", "AccountID", "CreatedAt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestKeyBuilders asserts the five key classes produce the exact strings SPEC §4
// prescribes, from stable ids, with correct "/" structure and "+" separators.
func TestKeyBuilders(t *testing.T) {
	s := keyStore(t)
	tid := tidOf[planObj](s)
	if tid != "obj" {
		t.Fatalf("tid = %q, want obj", tid)
	}

	if got, want := s.primaryKey(tid, "k1"), "ks/o/obj/k1"; got != want {
		t.Errorf("primaryKey = %q, want %q", got, want)
	}
	if got, want := s.primaryPrefix(tid), "ks/o/obj/"; got != want {
		t.Errorf("primaryPrefix = %q, want %q", got, want)
	}
	if got, want := s.globalIndexKey(tid, "by_name", "ENC", "k1"), "ks/x/obj/by_name/ENC+k1"; got != want {
		t.Errorf("globalIndexKey = %q, want %q", got, want)
	}
	if got, want := s.globalIndexPrefix(tid, "by_name"), "ks/x/obj/by_name/"; got != want {
		t.Errorf("globalIndexPrefix = %q, want %q", got, want)
	}
	if got, want := s.scopedIndexKey(tid, "by_acct_created", "SV", "OV", "k1"), "ks/s/obj/by_acct_created/SV+OV+k1"; got != want {
		t.Errorf("scopedIndexKey = %q, want %q", got, want)
	}
	if got, want := s.scopedScopePrefix(tid, "by_acct_created", "SV"), "ks/s/obj/by_acct_created/SV+"; got != want {
		t.Errorf("scopedScopePrefix = %q, want %q", got, want)
	}
	if got, want := s.manifestKey(tid, "k1"), "ks/m/obj/k1"; got != want {
		t.Errorf("manifestKey = %q, want %q", got, want)
	}
	if got, want := s.metaKey(tid), "ks/meta/obj"; got != want {
		t.Errorf("metaKey = %q, want %q", got, want)
	}
}

// TestPrimaryPrefixCoversKeys asserts a primary key is under the type's primary
// prefix, so an enumeration by prefix reaches every object (SPEC §7.8).
func TestPrimaryPrefixCoversKeys(t *testing.T) {
	s := keyStore(t)
	tid := tidOf[planObj](s)
	if !strings.HasPrefix(s.primaryKey(tid, "abc"), s.primaryPrefix(tid)) {
		t.Errorf("primaryKey not under primaryPrefix")
	}
}

// TestManifestRoundTrip asserts the compact manifest round-trips through gob via
// the record helpers, that a missing manifest reads as absent, and that the
// entries reconstruct the exact full index keys (SPEC §4 note 3, §7.2).
func TestManifestRoundTrip(t *testing.T) {
	db := newTestDB()
	s := keyStore(t)
	tid := tidOf[planObj](s)
	entries := []manifestEntry{
		{Index: "by_name", Enc: "ENC"},
		{Scoped: true, Index: "by_acct_created", Enc: "SV", Enc2: "OV"},
	}
	wantKeys := []string{
		s.globalIndexKey(tid, "by_name", "ENC", "k1"),
		s.scopedIndexKey(tid, "by_acct_created", "SV", "OV", "k1"),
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
	s := keyStore(t)
	tid := tidOf[planObj](s)
	want := &IndexDescriptor{
		Version: descriptorVersion,
		TypeID:  "obj",
		GoType:  typeName(reflect.TypeFor[planObj]()),
		Indexes: []IndexDesc{
			{Index: "by_name", OrderField: "Name", OrderType: "string"},
			{Index: "by_acct_created", Scoped: true, ScopeField: "AccountID", ScopeType: "string", OrderField: "CreatedAt", OrderType: "time"},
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
