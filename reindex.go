// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"encoding/gob"
	"fmt"
	"reflect"
	"strings"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
)

// defaultReindexNumObjectsPerTx is how many objects Reindex reconciles per
// transaction when the caller does not specify (SPEC §7.8). It is a conservative
// default; tune it with WithReindexNumObjectsPerTx for a backend's real limit.
const defaultReindexNumObjectsPerTx = 100

// reindexConfig holds Reindex tuning.
type reindexConfig struct {
	numObjectsPerTx int
}

// ReindexOption tunes Reindex.
type ReindexOption func(*reindexConfig)

// WithReindexNumObjectsPerTx sets how many objects Reindex reconciles in one
// transaction (SPEC §7.8). n <= 0 keeps the default. Choose n with the backend's
// per-transaction mutation/size limit in mind: reconciling one object mutates up
// to 2*(number of indexes)+1 keys, so keep n * (2*numIndexes+1) within that
// limit.
func WithReindexNumObjectsPerTx(n int) ReindexOption {
	return func(c *reindexConfig) {
		if n > 0 {
			c.numObjectsPerTx = n
		}
	}
}

// Reindex reconciles the index and manifest records of the one type named by
// typeID (the stable id reported in IndexChange.TypeID) with that type's
// currently registered index set and its primary data (SPEC §7.8). It is
// non-generic: primaries are decoded through the type's reflected plan, so an
// application can drive it straight from CheckIndexes results without naming Go
// types.
//
// Reindex reconciles each primary in place — writing the object's current index
// keys, deleting any its stored manifest lists that are no longer produced, and
// rewriting the manifest — exactly as Set does. This backfills newly registered
// indexes, drops de-registered ones, and rebuilds re-typed ones. It is idempotent
// and per-type only; an application reconciling several types calls it for each.
//
// It spreads its work across many transactions, each reconciling at most
// WithReindexNumObjectsPerTx objects, so no single transaction exceeds a
// backend's limit; the index stays continuously usable (no delete-everything
// phase) and a re-run completes an interrupted one. It is not resumable across a
// restart
// (it rescans from the start) nor online-coordinated with concurrent writers of a
// different index set — those, and orphan garbage collection, are future work
// (SPEC §7.8, §12).
func Reindex(ctx context.Context, s *Store, db kv.Database, typeID string, opts ...ReindexOption) error {
	cfg := reindexConfig{numObjectsPerTx: defaultReindexNumObjectsPerTx}
	for _, o := range opts {
		o(&cfg)
	}
	tp := s.planByTypeID(typeID)
	if tp == nil {
		return fmt.Errorf("kvgobs: Reindex: unknown type id %q", typeID)
	}
	return s.reindexType(ctx, db, tp, cfg.numObjectsPerTx)
}

// reindexType reconciles a type's primaries in batches of at most batch objects
// per transaction, resuming each batch after the last key of the previous one.
func (s *Store) reindexType(ctx context.Context, db kv.Database, tp *typePlan, batch int) error {
	tid := tp.tid
	primaryPrefix := s.primaryPrefix(tid)
	_, pend := kvutil.PrefixRange(primaryPrefix)
	cursor := primaryPrefix // inclusive lower bound of the next batch

	for {
		done := false
		err := kvutil.WithReadWriter(ctx, db, func(ctx context.Context, rw kv.ReadWriter) error {
			// Collect up to batch primaries, decoding during the scan (the value
			// reader is only valid then); reconcile after the scan closes, so no
			// write happens while the primary range is being iterated.
			type item struct {
				key     string
				entries []manifestEntry
			}
			var items []item
			var last string
			var scanErr, decErr error
			for fk, vr := range rw.Ascend(ctx, cursor, pend, &scanErr) {
				key := strings.TrimPrefix(fk, primaryPrefix)
				obj := reflect.New(tp.rtype) // *T
				if err := gob.NewDecoder(vr).Decode(obj.Interface()); err != nil {
					decErr = fmt.Errorf("kvgobs: reindex decode primary %q: %w", key, err)
					break
				}
				items = append(items, item{key: key, entries: s.computeEntries(tp, obj.Elem())})
				last = fk
				if len(items) >= batch {
					break
				}
			}
			if scanErr != nil {
				return fmt.Errorf("kvgobs: reindex scan primaries: %w", scanErr)
			}
			if decErr != nil {
				return decErr
			}
			if len(items) == 0 {
				done = true
				return nil
			}
			for _, it := range items {
				if err := s.reconcile(ctx, rw, tid, it.key, it.entries); err != nil {
					return err
				}
			}
			cursor = last + "\x00" // resume strictly after the last key (keys carry no NUL)
			return nil
		})
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}
