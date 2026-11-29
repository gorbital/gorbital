package scope

// A finished AuthorizeScope for an app created with --scope custom, which
// CI puts in place of the one orb new generates so that the scope
// module's authorizer_test.go runs against a working rule. It does the
// duties the generated authorizer.go lists, in that order, on the tables
// of db/migrations/20260916000001_scope.sql. A change to those duties or
// to those tables is a change here too.

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"gorbital.dev/actor"
	"gorbital.dev/gorbital"
	"gorbital.dev/modules/auth"
)

// AuthorizeScope lets a signed-in member act in their tenant with the
// permissions of their role, limited by the API key's scopes.
func (t *Tenants) AuthorizeScope(ctx context.Context, scopeID, permission string) (context.Context, error) {
	a, ok := actor.From(ctx)
	if !ok || a.ID == "" || a.Kind != actor.KindUser {
		return ctx, actor.ErrUnauthenticated
	}
	p, _ := auth.PrincipalFrom(ctx)
	var role string
	err := t.db.QueryRow(ctx, `
		SELECT m.role
		FROM tenant_members m
		JOIN tenants s ON s.id = m.tenant_id
		WHERE m.tenant_id = $1 AND m.user_id = $2 AND s.deleted_at IS NULL`,
		scopeID, a.ID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ctx, gorbital.ErrScopeNotFound
	}
	if err != nil {
		return ctx, err
	}
	granted, stepUp := t.catalog.PermissionsFor([]string{role}, p.MFAVerified)
	a.Permissions, a.StepUp = p.Restrict(granted, stepUp)
	a.OrgID = scopeID
	ctx = actor.With(ctx, a)
	return ctx, actor.Require(ctx, permission)
}
