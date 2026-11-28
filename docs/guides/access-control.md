# Access control

Two questions look alike and have different answers, in different places:

| Question | Where the answer lives | Who changes it, and how |
|---|---|---|
| **What does the role `manager` mean?** | Your **code**, in a module's `Permissions` | A developer, in a commit, reviewed and deployed |
| **Is Ahmed a manager at Acme?** | Your **database**, in your own table | Anyone with permission, through your API, while the app runs |

That split is deliberate. If a role's permissions lived in a table, one `UPDATE` could hand somebody `orders.order.refund` with no review and no record of what changed. Keeping the grants in Go means every privilege change goes through the same scrutiny as any other code. Keeping the memberships in your database means adding a manager doesn't need a deploy.

The framework owns neither answer. It collects what your modules declare, checks it on the routes you ask it to, and refuses with 403. It never decides which permissions exist, what a role is called, or who holds one.

## Declaring permissions

A module declares the permissions it checks, and which roles hold them. Names are yours, and they are public API once released ([ADR-0015](../adr/0015-public-api-and-stability-tiers.md)):

```go
func Module() gorbital.Module {
	return gorbital.Module{
		Name: "orders",
		Permissions: []gorbital.Permission{
			{Name: "orders.order.read", Description: "See orders", ScopeRoles: []string{"owner", "manager", "staff"}},
			{Name: "orders.order.write", Description: "Create and change orders", ScopeRoles: []string{"owner", "manager"}},
			{Name: "orders.order.refund", Description: "Refund an order", ScopeRoles: []string{"owner"}},
		},
		Routes: func(r *gorbital.Router, d gorbital.Deps) { /* … */ },
	}
}
```

`ScopeRoles` are roles held **inside a scope** — an organisation, a merchant, a clinic, whatever your app calls its tenant ([Tenancy](tenancy.md)). `Roles` are platform roles, held across the whole app:

```go
{Name: "reports.export.run", Description: "Export the ledger", Roles: []string{"platform_admin"}},
```

A permission sets one or the other, never both: it is held on the platform or in a scope. `gorbital.New` fails naming the module if it sets both.

Nothing else declares permissions. There is no registry to remember, no string to keep in step in a second file, and a typo fails at start-up rather than at run time — `gorbital.New` refuses a guard that names a permission no module declared.

## Checking them

A route says what it needs, next to the route:

```go
orders := r.Group("/v1/merchants/{merchantId}/orders", gorbital.Tags("Orders"))
gorbital.Get(orders, "/{id}", h.getOrder, guard.Scope("orders.order.read"))
gorbital.Post(orders, "/{id}/refund", h.refund, guard.Scope("orders.order.refund"))
```

- [`guard.Scope`](../methods/gorbital-guard.md#Scope) checks membership of the scope in the path **and** the permission.
- [`guard.Permission`](../methods/gorbital-guard.md#Permission) checks a platform permission, with no scope.
- [`guard.Public`](../methods/gorbital-guard.md#Public) lets a route be reached without an actor at all.

Routes are deny by default ([ADR-0082](../adr/0082-routes-guards-and-middleware.md)): a route with no `guard.Public()` needs an authenticated actor, so a forgotten guard is a 401, not a hole.

In a use case, check again where the rule is about the record rather than the route:

```go
if err := actor.Require(ctx, "orders.order.refund"); err != nil {
	return err
}
```

The guard protects the door. The use case protects the decision. A route guard alone is not enough when the answer depends on the row — see [Resource access](resource-access.md).

## Giving somebody a role

Three ways, none of them a deploy.

<div class="steps">

1. **When you invite them**

   ```http
   POST /v1/merchants/mch_1/invitations
   {"email": "ahmed@example.com", "role": "manager"}
   ```

   They accept, a membership row is written, and they are a manager. The endpoint is in your app's own code, so the rules around it are yours: whether managers may invite, whether there can be two owners, whether an invitation expires in a day or a week.

2. **By changing a member's role**

   ```http
   PATCH /v1/merchants/mch_1/members/usr_ahmed
   {"role": "owner"}
   ```

   Underneath it is one statement against your table:

   ```sql
   UPDATE merchant_members SET role = $3 WHERE merchant_id = $1 AND user_id = $2;
   ```

3. **From the terminal, for the first administrator**

   ```bash
   go run ./cmd/api grant-role ahmed@example.com platform_admin
   ```

   This is for **platform** roles, not scope roles, and exists because somebody has to be an administrator before anybody can sign in and appoint one.

</div>

## Per-user permissions

Real applications sometimes grant one person one extra thing, and "deploy a new role" is not always an answer. gorbital supports this as an extension, not a built-in: it supplies no table, no endpoint and no migration for it. Your authorizer appends to what the role grants, from your own table:

```go
func (a *Authorizer) AuthorizeScope(ctx context.Context, scopeID, permission string) (context.Context, error) {
	scoped, err := a.roles.AuthorizeScope(ctx, scopeID, permission)
	if !errors.Is(err, actor.ErrForbidden) {
		// Allowed, or refused for a reason no grant may override: not a
		// member, a deleted scope, no session, a second factor required, or
		// a failed lookup.
		return scoped, err
	}
	// A member whose role doesn't grant permission. Start from the actor the
	// role check put in scoped, never from ctx, and only if it acts in
	// scopeID: a role check that refuses without scoping hands back the
	// caller's platform actor, with its platform permissions.
	acting, _ := actor.From(scoped)
	if acting.Kind != actor.KindUser || acting.OrgID != scopeID {
		return scoped, err // service accounts, jobs and unscoped refusals get no grants
	}
	// Your table. strong are the grants that need a second factor, as the
	// permissions of a role marked RequireMFA do.
	extra, strong, lookupErr := a.grants.For(ctx, acting.ID, scopeID)
	if lookupErr != nil {
		return scoped, lookupErr
	}
	// A grant in both lists needs the second factor.
	extra = slices.DeleteFunc(slices.Clone(extra), func(perm string) bool { return slices.Contains(strong, perm) })
	all := slices.Concat(extra, strong)
	if slices.ContainsFunc(all, func(perm string) bool { return strings.HasPrefix(perm, "ops.") }) {
		return scoped, fmt.Errorf("per-user grant of an operator permission: %v", all)
	}
	// A session verified with a second factor gets the strong grants; any
	// other caller has them held back as step-up. Restrict gives an API key
	// only the grants its scopes allow, and never the held ones.
	p, _ := auth.PrincipalFrom(ctx)
	var held []string
	if p.MFAVerified && !p.APIKey() {
		extra = all
	} else {
		held = strong
	}
	extra, held = p.Restrict(extra, held)
	acting.Permissions = slices.Concat(acting.Permissions, extra)
	acting.StepUp = slices.Concat(acting.StepUp, held)
	scoped = actor.With(scoped, acting)
	return scoped, actor.Require(scoped, permission)
}
```

Append only when the role check said `actor.ErrForbidden`. Any other error means the caller isn't a member of this scope, the scope is gone, or the permission needs a second factor the session doesn't have, and a grant row must not override that. Start from the actor the role check returned, and only when it acts in `scopeID`, so the caller's platform permissions (an operator's `ops.*`, say) are not carried into the scope. `orgs.Authorize` returns that actor along with `ErrForbidden`; an authorizer of your own that returns `ctx` instead gets no grants here, which is the safe side.

A grant row has no role, so nothing marks it as needing a second factor unless your table does. Keep those grants apart (`strong` above; a permission in both lists counts as strong): only a session verified with a second factor gets them, and any other caller has them held back as step-up, so it gets `mfa_required` as it would for a role marked `RequireMFA`. `Restrict` gives an API key only the grants its scopes allow, and never the held ones. A bearer token from another issuer (`modules/jwt`) carries no `auth.Principal`: its token's scopes don't limit the grants, as they don't limit its roles, and it never gets the strong ones. To keep a permission that only a role marked `RequireMFA` grants from reaching `extra` by mistake, derive `strong` from your roles rather than from the row: treat as strong every grant your catalog puts in step-up for those roles. The last line checks the permission with `actor.Require`, so the caller gets the error the guard maps. The framework checks only that the returned actor acts in `scopeID`; everything else here is your authorizer's job.

Two warnings, and they are the whole feature:

- **A new role is usually the better answer.** A role's grants are declared in Go and reviewed in a pull request. A per-user row is an `INSERT` that nobody reviews, and it is invisible in the code that decides what the permission does.
- **Never grant an operator permission this way.** Refuse any permission whose name starts with `ops.`: operator permissions belong to platform roles, not to a scope's members, and the refusal is a hard error rather than a silent drop.

## What the framework does with all this

Four things, all mechanism:

1. **Collects** every module's declarations into one catalog at start-up, so a permission named by a guard and declared by nobody fails `gorbital.New` rather than 403-ing in production.
2. **Checks** `actor.Can(permission)` at the guard and answers 403 `forbidden`, or 403 `mfa_required` when the role grants it only to a session verified with a second factor.
3. **Carries** the granted permissions through the request in [`actor.Actor`](../methods/actor.md), so use cases, audit events and jobs see the same answer the guard saw.
4. **Lists** them at `/ops/auth/permissions`, so an operator can see who can do what without reading the source.

It never decides which permissions exist, who holds them, or what your roles are called.

## Related

- [Tenancy](tenancy.md) — the scope a role is held in, and naming it after your own business
- [Resource access](resource-access.md) — choosing the rule for a resource, and writing your own
- [Guards and middleware](guards-and-middleware.md) — every guard, and the order they run in
- [Row-level security](row-level-security.md) — the database layer underneath all of this
