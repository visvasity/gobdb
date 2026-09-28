// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// typeInfo resolves the encoded type id and index plan for t. A type registered
// with at least one index has a plan; any other type has none (tp == nil), so it
// is stored with only a primary and an empty manifest (SPEC goal 1, §3.2). The
// plans map is written only by New, so this read is safe for concurrent use.
func (s *Store) typeInfo(t reflect.Type) (tid string, tp *typePlan) {
	if tp = s.plans[t]; tp != nil {
		return tp.tid, tp
	}
	return encodeTypeID(t), nil
}

// computeEntries derives the manifest entries an object occupies from its struct
// value, one per registered index (SPEC §7.2 step 3). The order is canonical
// (by Path, globals before scoped) so a manifest is deterministic and Set is
// idempotent. A nil plan (unindexed type) yields no entries.
func (s *Store) computeEntries(tp *typePlan, v reflect.Value) []manifestEntry {
	if tp == nil {
		return nil
	}
	entries := make([]manifestEntry, 0, len(tp.globals)+len(tp.scopeds))
	for _, gi := range tp.globals {
		entries = append(entries, manifestEntry{
			Path: gi.field,
			Enc:  encodeFieldValue(v, gi.index, gi.kind),
		})
	}
	for _, si := range tp.scopeds {
		entries = append(entries, manifestEntry{
			Scoped: true,
			Path:   si.name,
			Enc:    encodeFieldValue(v, si.scopeIndex, si.scopeKind),
			Enc2:   encodeFieldValue(v, si.orderIndex, si.orderKind),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Path != entries[j].Path {
			return entries[i].Path < entries[j].Path
		}
		return !entries[i].Scoped && entries[j].Scoped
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
		return fmt.Errorf("kvgobs: nil value for key %q", key)
	}
	tid, tp := s.typeInfo(reflect.TypeFor[T]())

	// New index keys computed from the value.
	entries := s.computeEntries(tp, reflect.ValueOf(value).Elem())
	newKeys := s.indexKeys(tid, key, entries)
	newSet := make(map[string]struct{}, len(newKeys))
	for _, k := range newKeys {
		newSet[k] = struct{}{}
	}

	// Old index keys read from the manifest (never decodes the old object).
	oldEntries, _, err := s.getManifest(ctx, rw, tid, key)
	if err != nil {
		return err
	}

	// Remove stale links: every old key that is not also a new key.
	for _, k := range s.indexKeys(tid, key, oldEntries) {
		if _, ok := newSet[k]; ok {
			continue
		}
		if err := rw.Delete(ctx, k); err != nil {
			return fmt.Errorf("kvgobs: delete stale index key: %w", err)
		}
	}

	// Write the primary.
	if err := kvutil.SetGob(ctx, rw, s.primaryKey(tid, key), value); err != nil {
		return fmt.Errorf("kvgobs: write primary: %w", err)
	}
	// Write each new index key with the object key as its (raw) value.
	for _, k := range newKeys {
		if err := rw.Set(ctx, k, strings.NewReader(key)); err != nil {
			return fmt.Errorf("kvgobs: write index key: %w", err)
		}
	}
	// Write the manifest.
	if err := s.putManifest(ctx, rw, tid, key, entries); err != nil {
		return fmt.Errorf("kvgobs: write manifest: %w", err)
	}
	return nil
}

// Get returns the object stored under key, decoded as T, or a wrapped
// os.ErrNotExist if no such object exists (SPEC §7.3).
func Get[T any](ctx context.Context, s *Store, r kv.Reader, key string) (*T, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	tid, _ := s.typeInfo(reflect.TypeFor[T]())
	var out T
	if err := kvutil.GetGob(ctx, r, s.primaryKey(tid, key), &out); err != nil {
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
	tid, _ := s.typeInfo(reflect.TypeFor[T]())

	entries, ok, err := s.getManifest(ctx, rw, tid, key)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	for _, k := range s.indexKeys(tid, key, entries) {
		if err := rw.Delete(ctx, k); err != nil {
			return fmt.Errorf("kvgobs: delete index key: %w", err)
		}
	}
	if err := rw.Delete(ctx, s.primaryKey(tid, key)); err != nil {
		return fmt.Errorf("kvgobs: delete primary: %w", err)
	}
	return s.delManifest(ctx, rw, tid, key)
}
