// Copyright (c) 2026 Visvasity LLC

package kvgobs_test

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/visvasity/kv"
	"github.com/visvasity/kv/kvutil"
	"github.com/visvasity/kvgobs"
	"github.com/visvasity/kvmemdb"
)

// Account is an example object type.
type Account struct {
	ID        string
	Email     string
	OrgID     string
	CreatedAt time.Time
}

// Example shows registering a type with a global and a scoped index, storing
// objects within the caller's transaction, and listing keys by an index.
func Example() {
	store, err := kvgobs.New("app/accounts",
		kvgobs.WithType[Account]("account"),
		kvgobs.WithIndexField[Account]("by_email", "Email"),
		kvgobs.WithScopedIndexField[Account]("by_org_created", "OrgID", "CreatedAt"),
	)
	if err != nil {
		log.Fatal(err)
	}

	db := kv.DatabaseFrom(kvmemdb.New())
	ctx := context.Background()

	accounts := []Account{
		{ID: "u3", Email: "carol@example.com", OrgID: "acme", CreatedAt: time.Unix(300, 0)},
		{ID: "u1", Email: "alice@example.com", OrgID: "acme", CreatedAt: time.Unix(100, 0)},
		{ID: "u2", Email: "bob@example.com", OrgID: "hooli", CreatedAt: time.Unix(200, 0)},
	}

	// Store the accounts; each Set composes into the caller's transaction.
	if err := kvutil.WithReadWriter(ctx, db, func(ctx context.Context, rw kv.ReadWriter) error {
		for i := range accounts {
			if err := kvgobs.Set(ctx, store, rw, accounts[i].ID, &accounts[i]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		log.Fatal(err)
	}

	if err := kvutil.WithReader(ctx, db, func(ctx context.Context, r kv.Reader) error {
		// All accounts, ordered by email.
		fmt.Println("by email:")
		var scanErr error
		for key := range kvgobs.AscendByField[Account, string](ctx, store, r, "Email", nil, nil, &scanErr) {
			acct, err := kvgobs.Get[Account](ctx, store, r, key)
			if err != nil {
				return err
			}
			fmt.Printf("  %s %s\n", key, acct.Email)
		}
		if scanErr != nil {
			return scanErr
		}

		// Just the "acme" org's accounts, newest first.
		fmt.Println("acme, newest first:")
		for key := range kvgobs.DescendByScopedField[Account, string, time.Time](ctx, store, r, "OrgID", "CreatedAt", "acme", nil, nil, &scanErr) {
			fmt.Printf("  %s\n", key)
		}
		return scanErr
	}); err != nil {
		log.Fatal(err)
	}

	// Output:
	// by email:
	//   u1 alice@example.com
	//   u2 bob@example.com
	//   u3 carol@example.com
	// acme, newest first:
	//   u3
	//   u1
}
