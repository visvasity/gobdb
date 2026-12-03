// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// planFor returns the index plan registered for t, or nil if there is none. It
// freezes the Store first: every data-plane operation resolves its plan through
// here, so the registry can no longer change once one has run, and the lock-free
// map read is safe for concurrent use.
func (s *Store) planFor(t reflect.Type) *typePlan {
	s.freeze()
	return s.plans[t]
}

// planOf resolves the index plan for t, or reports ErrUnregisteredType if t was
// not registered with WithType. Every stored type must be registered, so its
// on-disk namespace is a caller-assigned stable id.
func (s *Store) planOf(t reflect.Type) (*typePlan, error) {
	tp := s.planFor(t)
	if tp == nil {
		return nil, fmt.Errorf("%w: %s (register it with WithType)", ErrUnregisteredType, typeString(t))
	}
	return tp, nil
}

// computeEntries derives the manifest entries an object occupies from its struct
// value, one per registered index (SPEC §7.2 step 3). The order is canonical (by
// stable index id) so a manifest is deterministic and Set is idempotent. A nil
// plan (unindexed type) yields no entries.
func (s *Store) computeEntries(tp *typePlan, v reflect.Value) []manifestEntry {
	if tp == nil {
		return nil
	}
	entries := make([]manifestEntry, 0, len(tp.globals)+len(tp.scopeds))
	for _, gi := range tp.globals {
		if gi.repeated {
			for _, e := range encodeSliceField(v, gi.index, gi.kind) {
				entries = append(entries, manifestEntry{Index: gi.id, Enc: e})
			}
			continue
		}
		entries = append(entries, manifestEntry{
			Index: gi.id,
			Enc:   encodeFieldValue(v, gi.index, gi.kind),
		})
	}
	for _, si := range tp.scopeds {
		scopeEnc := encodeFieldValue(v, si.scopeIndex, si.scopeKind)
		if si.orderRepeated {
			for _, e := range encodeSliceField(v, si.orderIndex, si.orderKind) {
				entries = append(entries, manifestEntry{Scoped: true, Index: si.id, Enc: scopeEnc, Enc2: e})
			}
			continue
		}
		entries = append(entries, manifestEntry{
			Scoped: true,
			Index:  si.id,
			Enc:    scopeEnc,
			Enc2:   encodeFieldValue(v, si.orderIndex, si.orderKind),
		})
	}
	for _, ci := range tp.composites {
		if ci.keep != nil && !ci.keep(v) {
			continue // partial index: object excluded
		}
		encs := make([]string, len(ci.fields))
		for i := range ci.fields {
			encs[i] = encodeReflect(ci.kinds[i], v.FieldByIndex(ci.indices[i]))
		}
		entries = append(entries, manifestEntry{Composite: true, Index: ci.name, Encs: encs})
	}
	// Canonical order: by index id, then by encoded value(s) so that the several
	// entries a slice index emits for one object have a deterministic order.
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.Index != b.Index {
			return a.Index < b.Index
		}
		if a.Enc != b.Enc {
			return a.Enc < b.Enc
		}
		return a.Enc2 < b.Enc2
	})
	return entries
}

// validateKey enforces the object-key rules: non-empty and no NUL byte (SPEC §2,
// §7.2). It reports ErrInvalidKey.
func validateKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty key", ErrInvalidKey)
	}
	if strings.IndexByte(key, 0) >= 0 {
		return fmt.Errorf("%w: key contains NUL byte", ErrInvalidKey)
	}
	return nil
}

// Set stores value under key and reconciles every index registered for T, within
// the caller's transaction rw (SPEC §7.2). It never reads or decodes the
// previously-stored object; the object's manifest alone drives stale-link
// removal, so removal is correct even after the registered index set changed.
func Set[T any](ctx context.Context, s *Store, rw kv.ReadWriter, key string, value *T) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if value == nil {
		return fmt.Errorf("gobdb: nil value for key %q", key)
	}
	tp, err := s.planOf(reflect.TypeFor[T]())
	if err != nil {
		return err
	}
	tid := tp.tid

	// Write the primary, then reconcile its index entries and manifest. Within one
	// transaction the write order is immaterial; reconcile reads the old manifest
	// (never the old object) to drive stale-link removal.
	entries := s.computeEntries(tp, reflect.ValueOf(value).Elem())
	if err := kvutil.SetGob(ctx, rw, s.primaryKey(tid, key), value); err != nil {
		return fmt.Errorf("gobdb: write primary: %w", err)
	}
	return s.reconcile(ctx, rw, tid, key, entries)
}

// reconcile brings one object's index entries and manifest to match entries (the
// object's currently registered index keys), within rw: it removes every index
// key the object's stored manifest lists that entries no longer produces, writes
// every current index key (value = the object key), and rewrites the manifest. It
// reads the manifest, never the object, and is idempotent — the shared core of
// Set (§7.2) and Reindex (§7.8).
func (s *Store) reconcile(ctx context.Context, rw kv.ReadWriter, tid, key string, entries []manifestEntry) error {
	newKeys := s.indexKeys(tid, key, entries)
	newSet := make(map[string]struct{}, len(newKeys))
	for _, k := range newKeys {
		newSet[k] = struct{}{}
	}

	oldEntries, _, err := s.getManifest(ctx, rw, tid, key)
	if err != nil {
		return err
	}
	for _, k := range s.indexKeys(tid, key, oldEntries) {
		if _, ok := newSet[k]; ok {
			continue
		}
		if err := rw.Delete(ctx, k); err != nil {
			return fmt.Errorf("gobdb: delete stale index key: %w", err)
		}
	}
	for _, k := range newKeys {
		if err := rw.Set(ctx, k, strings.NewReader(key)); err != nil {
			return fmt.Errorf("gobdb: write index key: %w", err)
		}
	}
	if err := s.putManifest(ctx, rw, tid, key, entries); err != nil {
		return fmt.Errorf("gobdb: write manifest: %w", err)
	}
	return nil
}

// Get returns the object stored under key, decoded as T, or a wrapped
// os.ErrNotExist if no such object exists (SPEC §7.3).
func Get[T any](ctx context.Context, s *Store, r kv.Reader, key string) (*T, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	tp, err := s.planOf(reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}
	var out T
	if err := kvutil.GetGob(ctx, r, s.primaryKey(tp.tid, key), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete removes the object under key and all of its index links, within the
// caller's transaction rw (SPEC §7.4). If the object does not exist (no
// manifest) it is a no-op and returns nil. Like Set, it does not decode the
// stored object.
func Delete[T any](ctx context.Context, s *Store, rw kv.ReadWriter, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	tp, err := s.planOf(reflect.TypeFor[T]())
	if err != nil {
		return err
	}
	tid := tp.tid

	entries, ok, err := s.getManifest(ctx, rw, tid, key)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	for _, k := range s.indexKeys(tid, key, entries) {
		if err := rw.Delete(ctx, k); err != nil {
			return fmt.Errorf("gobdb: delete index key: %w", err)
		}
	}
	if err := rw.Delete(ctx, s.primaryKey(tid, key)); err != nil {
		return fmt.Errorf("gobdb: delete primary: %w", err)
	}
	return s.delManifest(ctx, rw, tid, key)
}
