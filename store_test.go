// Copyright (c) 2026 Visvasity LLC

package kvgobs

import (
	"context"
	"testing"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
	"github.com/visvasity/kvmemdb"
)

// newTestDB returns a fresh in-memory kv.Database for a test (SPEC §6, §11:
// tests drive kvgobs over kv.DatabaseFrom(kvmemdb.New())).
func newTestDB() kv.Database {
	return kv.DatabaseFrom(kvmemdb.New())
}

// withRW runs fn inside a single read-write transaction, committing on success.
func withRW(t *testing.T, db kv.Database, fn func(ctx context.Context, rw kv.ReadWriter) error) {
	t.Helper()
	if err := kvutil.WithReadWriter(context.Background(), db, fn); err != nil {
		t.Fatalf("read-write transaction: %v", err)
	}
}

// withR runs fn inside a single read-only snapshot.
func withR(t *testing.T, db kv.Database, fn func(ctx context.Context, r kv.Reader) error) {
	t.Helper()
	if err := kvutil.WithReader(context.Background(), db, fn); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
}
