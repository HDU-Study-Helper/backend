package dbbridge

import (
	"context"
	"errors"
	"testing"

	"academic/backend/internal/model"
)

func TestPostgresEmailMigrationPreservesLegacyAccounts(t *testing.T) {
	db := testDBVersion(t, 19)
	ctx := context.Background()
	legacy := fixtureUser(t, db, "legacy", model.RoleUser)
	must(t, db.Migrate(ctx))
	repo := db.Users()
	account := model.User{Username: "student", Email: "student@example.test", DisplayName: "student", Role: model.RoleUser, PasswordHash: "fixture-hash"}
	created, err := repo.Create(ctx, account)
	must(t, err)
	found, err := repo.GetByEmail(ctx, account.Email)
	must(t, err)
	if found.ID != created.ID {
		t.Fatal("email lookup returned the wrong account")
	}
	account.Username = "another"
	if _, err = repo.Create(ctx, account); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("duplicate email: %v", err)
	}
	found, err = repo.GetByUsername(ctx, "legacy")
	must(t, err)
	if found.ID != legacy.ID {
		t.Fatal("migration changed the legacy account")
	}
	_, adminCreated, err := repo.BootstrapAdmin(ctx, model.User{Username: "operator", DisplayName: "operator", PasswordHash: "fixture-hash"})
	must(t, err)
	if !adminCreated {
		t.Fatal("existing ordinary accounts prevented first admin bootstrap")
	}
}
