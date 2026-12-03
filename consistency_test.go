// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// readAll drains an index-entry value (the raw object key) into a string.
func readAll(rd io.Reader) (string, error) {
	b, err := io.ReadAll(rd)
	return string(b), err
}

// checkConsistency verifies the structural invariants Set/Delete must maintain
// for type T and fails the test with each problem found. T MUST be registered.
// It is safe to call after every mutation.
func checkConsistency[T any](t *testing.T, s *Store, db kv.Database) {
	t.Helper()
	for _, p := range consistencyProblems[T](t, s, db) {
		t.Error(p)
	}
}

// consistencyProblems returns every violation of the structural invariants for
// type T (SPEC §6, §7.2, gate for Phase 3), as human-readable strings; an empty
// result means the store is consistent. Keeping detection separate from
// reporting lets a negative test prove the checker has teeth.
//
//  1. Forward — every primary's registered fields produce index entries that
//     exist and carry the object key as their value, and the object's manifest
//     reconstructs exactly that set of index keys.
//  2. Reverse — every global and scoped index entry resolves to a primary that
//     actually produces it (no stale/orphan entries).
//  3. No manifest exists without its primary.
func consistencyProblems[T any](t *testing.T, s *Store, db kv.Database) []string {
	t.Helper()
	tp := s.reg.Load().plans[reflect.TypeFor[T]()]
	if tp == nil {
		t.Fatalf("consistencyProblems: type %s not registered", reflect.TypeFor[T]())
	}
	tid := tp.tid
	primaryPrefix := s.primaryPrefix(tid)
	manifestPrefix := s.keyspace + classManifest + tid + "/"

	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	withR(t, db, func(ctx context.Context, r kv.Reader) error {
		primaries := map[string]bool{}

		// 1. Forward pass over primaries.
		var perr error
		pbeg, pend := kvutil.PrefixRange(primaryPrefix)
		for fk, val := range kvutil.AscendGob[T](ctx, r, pbeg, pend, &perr) {
			objkey := strings.TrimPrefix(fk, primaryPrefix)
			primaries[objkey] = true

			wantKeys := s.indexKeys(tid, objkey, s.computeEntries(tp, reflect.ValueOf(val).Elem()))
			for _, ik := range wantKeys {
				got, err := readValue(ctx, r, ik)
				if err != nil {
					add("primary %q: missing index entry %q: %v", objkey, ik, err)
					continue
				}
				if got != objkey {
					add("index entry %q value = %q, want %q", ik, got, objkey)
				}
			}

			mEntries, ok, err := s.getManifest(ctx, r, tid, objkey)
			if err != nil {
				add("primary %q: getManifest: %v", objkey, err)
			} else if !ok {
				add("primary %q: manifest missing", objkey)
			} else if gotKeys := s.indexKeys(tid, objkey, mEntries); !sameStringSet(gotKeys, wantKeys) {
				add("primary %q: manifest keys %v, want %v", objkey, gotKeys, wantKeys)
			}
		}
		if perr != nil {
			t.Fatalf("scan primaries: %v", perr)
		}

		// 2. Reverse pass over index entries (global, scoped, composite).
		for _, prefix := range []string{
			s.keyspace + classGlobal + tid + "/",
			s.keyspace + classScoped + tid + "/",
			s.keyspace + classComposite + tid + "/",
		} {
			var ierr error
			ibeg, iend := kvutil.PrefixRange(prefix)
			for ik, vr := range r.Ascend(ctx, ibeg, iend, &ierr) {
				objkey, err := readAll(vr)
				if err != nil {
					add("index entry %q: read value: %v", ik, err)
					continue
				}
				if !primaries[objkey] {
					add("orphan index entry %q -> %q (no such primary)", ik, objkey)
					continue
				}
				var val T
				if err := kvutil.GetGob(ctx, r, s.primaryKey(tid, objkey), &val); err != nil {
					add("index entry %q: reload primary %q: %v", ik, objkey, err)
					continue
				}
				produced := s.indexKeys(tid, objkey, s.computeEntries(tp, reflect.ValueOf(&val).Elem()))
				if !slices.Contains(produced, ik) {
					add("stale index entry %q not produced by primary %q", ik, objkey)
				}
			}
			if ierr != nil {
				t.Fatalf("scan index prefix %q: %v", prefix, ierr)
			}
		}

		// 3. No orphan manifests.
		var merr error
		mbeg, mend := kvutil.PrefixRange(manifestPrefix)
		for mk := range r.Ascend(ctx, mbeg, mend, &merr) {
			objkey := strings.TrimPrefix(mk, manifestPrefix)
			if !primaries[objkey] {
				add("orphan manifest %q (no such primary)", mk)
			}
		}
		if merr != nil {
			t.Fatalf("scan manifests: %v", merr)
		}
		return nil
	})
	return problems
}

// TestConsistencyDetectsDrift proves the checker has teeth: a clean store yields
// no problems, and each injected corruption is reported.
func TestConsistencyDetectsDrift(t *testing.T) {
	s := indexedStore(t)
	tid := tidOf[planObj](s)

	// Clean store is consistent.
	db := newTestDB()
	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"})
	if p := consistencyProblems[planObj](t, s, db); len(p) != 0 {
		t.Fatalf("clean store reported problems: %v", p)
	}

	// Orphan index entry (points to a non-existent primary).
	db = newTestDB()
	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return rw.Set(ctx, s.globalIndexKey(tid, "by_name", encodeString("ghost"), "ghostkey"), strings.NewReader("ghostkey"))
	})
	if p := consistencyProblems[planObj](t, s, db); len(p) == 0 {
		t.Error("orphan index entry not detected")
	}

	// Stale index entry (a real primary, but an index value it no longer produces).
	db = newTestDB()
	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return rw.Set(ctx, s.globalIndexKey(tid, "by_name", encodeString("stale"), "k"), strings.NewReader("k"))
	})
	if p := consistencyProblems[planObj](t, s, db); len(p) == 0 {
		t.Error("stale index entry not detected")
	}

	// Missing index entry (delete one the primary requires).
	db = newTestDB()
	setObj(t, db, s, "k", &planObj{AccountID: "a", CreatedAt: time.Unix(1, 0), Seq: 1, Name: "n"})
	withRW(t, db, func(ctx context.Context, rw kv.ReadWriter) error {
		return rw.Delete(ctx, s.globalIndexKey(tid, "by_name", encodeString("n"), "k"))
	})
	if p := consistencyProblems[planObj](t, s, db); len(p) == 0 {
		t.Error("missing index entry not detected")
	}
}

// readValue reads one key's value as a string via a point Get.
func readValue(ctx context.Context, r kv.Reader, key string) (string, error) {
	rd, err := r.Get(ctx, key)
	if err != nil {
		return "", err
	}
	return readAll(rd)
}

// sameStringSet reports whether a and b contain the same strings (order- and
// duplicate-insensitive for the sorted-unique sets gobdb produces).
func sameStringSet(a, b []string) bool {
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	return slices.Equal(as, bs)
}
