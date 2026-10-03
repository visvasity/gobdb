// Copyright (c) 2026 Visvasity LLC

package gobdb_test

import (
	"context"
	"testing"

	"github.com/visvasity/gobdb"
	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
	"github.com/visvasity/kvmemdb"
)

type krRec struct {
	Key string
	N   int
}

func collectKeys(t *testing.T, db kv.Database, seqFn func(ctx context.Context, r kv.Reader, errp *error) func(func(string) bool)) []string {
	t.Helper()
	var out []string
	if err := kvutil.WithReader(context.Background(), db, func(ctx context.Context, r kv.Reader) error {
		var scanErr error
		for k := range seqFn(ctx, r, &scanErr) {
			out = append(out, k)
		}
		return scanErr
	}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return out
}

func TestAscendDescendKeys(t *testing.T) {
	ctx := context.Background()
	store, err := gobdb.New("ks", gobdb.WithType[krRec]("rec"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	db := kv.DatabaseFrom(kvmemdb.New())

	// Order-preserving keys across two prefixes.
	keys := []string{"a/001", "a/003", "a/002", "b/001"}
	if err := kvutil.WithReadWriter(ctx, db, func(ctx context.Context, rw kv.ReadWriter) error {
		for _, k := range keys {
			if err := gobdb.Set(ctx, store, rw, k, &krRec{Key: k}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	eq := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	// Unbounded ascending: all keys in key order.
	all := collectKeys(t, db, func(ctx context.Context, r kv.Reader, errp *error) func(func(string) bool) {
		return gobdb.AscendKeys[krRec](ctx, store, r, "", "", errp)
	})
	if !eq(all, []string{"a/001", "a/002", "a/003", "b/001"}) {
		t.Errorf("AscendKeys(all) = %v", all)
	}

	// Prefix range "a/" ascending and descending.
	beg, end := kvutil.PrefixRange("a/")
	asc := collectKeys(t, db, func(ctx context.Context, r kv.Reader, errp *error) func(func(string) bool) {
		return gobdb.AscendKeys[krRec](ctx, store, r, beg, end, errp)
	})
	if !eq(asc, []string{"a/001", "a/002", "a/003"}) {
		t.Errorf("AscendKeys(a/) = %v", asc)
	}
	desc := collectKeys(t, db, func(ctx context.Context, r kv.Reader, errp *error) func(func(string) bool) {
		return gobdb.DescendKeys[krRec](ctx, store, r, beg, end, errp)
	})
	if !eq(desc, []string{"a/003", "a/002", "a/001"}) {
		t.Errorf("DescendKeys(a/) = %v", desc)
	}

	// The scan yields keys only; materialize with Get.
	if err := kvutil.WithReader(ctx, db, func(ctx context.Context, r kv.Reader) error {
		rec, err := gobdb.Get[krRec](ctx, store, r, asc[0])
		if err != nil || rec.Key != "a/001" {
			t.Fatalf("Get(%q) = %+v, %v", asc[0], rec, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
