// Copyright (c) 2026 Visvasity LLC

package gobdb

import (
	"context"
	"errors"
	"os"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// descriptorVersion is the current IndexDescriptor.Version. It starts at 1 and
// changes only if the descriptor format itself changes (SPEC §8).
const descriptorVersion = 1

// manifestEntry is the compact on-disk form of one index key an object occupies
// (SPEC §4 note 3). It stores only the variable components: the class, the stable
// index id, and the encoded field value(s). The full index key is reconstructed
// by indexKey, which supplies the redundant <ks>/<class>/<tid>/ prefix and the
// repeated +<key> suffix from context, so none of that is persisted.
type manifestEntry struct {
	Scoped    bool     // global/scoped: true == scoped index
	Composite bool     // true == composite index (SPEC §7.9); Encs holds its values
	Index     string   // stable index id / name
	Enc       string   // <enc> (global) or <enc(sv)> (scoped)
	Enc2      string   // "" (global) or <enc(ov)> (scoped)
	Encs      []string // composite: the encoded field values, in order
}

// indexKey reconstructs the full storage key of one manifest entry for object
// key of type tid (SPEC §4 note 3). It is the inverse of recording the entry:
// the same components always rebuild the same key that was written.
func (s *Store) indexKey(tid, key string, e manifestEntry) string {
	switch {
	case e.Composite:
		return s.compositeIndexKey(tid, e.Index, e.Encs, key)
	case e.Scoped:
		return s.scopedIndexKey(tid, e.Index, e.Enc, e.Enc2, key)
	default:
		return s.globalIndexKey(tid, e.Index, e.Enc, key)
	}
}

// indexKeys reconstructs the full index keys of an object from its manifest
// entries, the set fed to stale-link removal (SPEC §7.2, §7.4).
func (s *Store) indexKeys(tid, key string, entries []manifestEntry) []string {
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = s.indexKey(tid, key, e)
	}
	return keys
}

// getManifest reads the manifest entries for object key of type tid. A missing
// manifest returns (nil, false, nil): the object has no recorded index entries.
func (s *Store) getManifest(ctx context.Context, r kv.Reader, tid, key string) ([]manifestEntry, bool, error) {
	var m []manifestEntry
	if err := kvutil.GetGob(ctx, r, s.manifestKey(tid, key), &m); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return m, true, nil
}

// putManifest writes the manifest entries (the compact components of the index
// keys) for object key of type tid.
func (s *Store) putManifest(ctx context.Context, rw kv.ReadWriter, tid, key string, entries []manifestEntry) error {
	return kvutil.SetGob(ctx, rw, s.manifestKey(tid, key), entries)
}

// delManifest removes the manifest for object key of type tid.
func (s *Store) delManifest(ctx context.Context, rw kv.ReadWriter, tid, key string) error {
	return rw.Delete(ctx, s.manifestKey(tid, key))
}

// getDescriptor reads the persisted IndexDescriptor for type tid. A missing
// descriptor returns (nil, false, nil): the type has never been synced (SPEC
// §7.7).
func (s *Store) getDescriptor(ctx context.Context, r kv.Reader, tid string) (*IndexDescriptor, bool, error) {
	var d IndexDescriptor
	if err := kvutil.GetGob(ctx, r, s.metaKey(tid), &d); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return &d, true, nil
}

// putDescriptor writes the baseline IndexDescriptor for type tid (SPEC §7.7).
func (s *Store) putDescriptor(ctx context.Context, rw kv.ReadWriter, tid string, d *IndexDescriptor) error {
	return kvutil.SetGob(ctx, rw, s.metaKey(tid), d)
}
