# ADR-0091: Resource access policies

**Status:** Proposed (2026-09-21) · **Amends:** ADR-0039, ADR-0048 · **Builds on:** ADR-0021, ADR-0088 · **Related:** ADR-0090, ADR-0092

## Context

`orb gen resource` writes a whole module — domain rules, use cases, a repository with hand-written SQL, endpoints, tests and a migration — and in doing so it decides who may read and write those records. Today it makes that decision from one flag with two values, and when the flag is absent it guesses from the app's tenancy. The guess is right for the two shapes gorbital has shipped and wrong for every other one, and the developer cannot see that a guess was made: the filter is simply in the SQL.

ADR-0088 removed the assumption that a tenant is called an organisation. This record removes the assumption that a record belongs to one.

Facts checked on 2026-09-21 against this branch:

| Area | Today | Evidence |
|---|---|---|
| The flag | `--scope` accepts `user` or `org`; anything else is a usage error | `cli/internal/cli/gen_resource.go:113`, `cli/internal/cli/gen_plan.go:123`, `cli/internal/recipes/resource.go:382` |
| The values | `ScopeUser = "user"`, `ScopeOrg = "org"` | `cli/internal/recipes/resource.go:325` |
| The default | `org` when `gorbital.yaml` records `tenancy: multi`, `user` otherwise | `cli/internal/cli/gen_plan.go:137`, `gen_resource.go:131` for the `gorbital.Main` layout |
| The path | `/v1/orgs/{orgId}/<route>` for an organisation resource, `/v1/<route>` otherwise | `resourceRoute`, `gen_resource.go:54` |
| The guard | `guard.Public()`, `guard.Permission(name)`, `guard.OrgMember(permission)` | `gorbital/guard/guard.go:41`, `:59`, `:131` |
| The column | `org_id` plus `created_by`, or `owner_id`; the indexes and the RLS policy are built on it | `cli/internal/recipes/module/migration.sql.tmpl`, `repository_store.go.tmpl:44` |
| What is printed | "Every organisation role gets `<pkg>.<name>.read` and `.write`", or the same sentence for the user role | `gen_resource.go:186–190` |
| Permissions | `Permission{Name, Description, Roles, OrgRoles}`; a permission with `OrgRoles` is an organisation permission and may not also have `Roles` | `gorbital/module.go:98` |
| A module's files | `domain/`, `usecase/`, `repository/`, `delivery/`, one file per operation in the `gorbital.Main` layout | `cli/internal/recipes/module/`, `moduleTemplates`, `module.go:218` |
| Isolation today | `Test<Plural>AreProtected`: a non-member gets 404 on list, create, get, update and delete, and another organisation's record is absent from the list | `cli/internal/recipes/module/module_org_test.go.tmpl:147` |

Two gaps follow. An app whose records are world-readable, or whose access rule is "the courier assigned to this order, until it is delivered", has no value to pass, so it takes `user` or `org` and edits the SQL afterwards — and the isolation tests the generator wrote still assert the rule it no longer follows. And the vocabulary in the generated code, the route and the printed messages is the word *organisation*, which ADR-0088 has just stopped being the framework's business.

## Options

### What the generator assumes about access

| Option | Verdict |
|---|---|
| Always filter by tenant | Rejected: wrong for a public resource and wrong for any custom rule, and a `WHERE org_id = $1` the developer did not ask for is a guess about their business |
| Never filter; the developer adds the rule | Rejected: the common case becomes a footgun, and the failure is silent — a missing filter reads exactly like a correct query |
| **The developer chooses at generation time, and the choice is visible in the generated code** | **Chosen**: the generator states the access rule instead of assuming one |

### How a custom rule is expressed

| Option | Verdict |
|---|---|
| A configuration file the framework interprets | Rejected: a policy language is a worse Go, with no type checking, no debugger and no tests |
| An interface the app implements somewhere else | Rejected: nothing in the generated module points the developer at it, so the module compiles and serves while the rule is missing |
| **A generated `policy.go` inside the module, with failing stubs** | **Chosen**: it is in the file the developer opens next, it does not compile past a lie, and its test is red until the rule exists |

### Where per-user grants live

| Option | Verdict |
|---|---|
| A framework table of user-to-permission rows | Rejected: a privilege change with no code review, in a table gorbital would then own — against ADR-0092 |
| Unsupported; a new role every time | Rejected: real applications grant one person one extra thing, and telling them to deploy a role is not an answer |
| **The app's `ScopeAuthorizer` appends extra permissions from the app's own table, documented with its warning** | **Chosen**: the mechanism already exists, the table is the app's, and the warning is honest |

## Decision

### 1. The rule the generator follows

The generator must state the access rule and never assume one. A silent `WHERE org_id = $1` inserted into code nobody asked for is a guess about somebody's business; a missing one is a data leak. Neither default is safe, so there is no default: the choice is made at generation time and is legible in the generated file afterwards.

### 2. Four scopes

`orb gen resource --scope` accepts `user`, `tenant`, `public` and `custom`. `org` stays as a deprecated alias for `tenant` for all of v0.x, so every script and every documented command keeps working.

| Scope | Ownership column | Reads | Writes |
|---|---|---|---|
| `user` | `owner_id` | `guard.Permission` | `guard.Permission` |
| `tenant` | the scope column, plus `created_by` | `guard.Scope` | `guard.Scope` |
| `public` | none | `guard.Public()` | `guard.Permission` |
| `custom` | none the generator chooses | `Policy.CanRead` behind `guard.Permission` | `Policy.CanWrite` |

The default stays what it is today — `tenant` in an app with a scope, `user` otherwise — because changing it would silently rewrite what an existing command generates. Every generated module records its scope in a header comment and in `gorbital.yaml`, so `orb routes` and `orb doctor` can read it back.

### 3. `tenant` speaks the app's words

A `tenant` resource takes its name, path parameter, column and refusal code from the app's `Scope` (ADR-0088) instead of the hardcoded organisation words: `/v1/merchants/{merchantId}/orders`, `merchant_id`, `merchant_not_found`, and `guard.Scope` rather than `guard.OrgMember`. Roles come from `Scope.Roles`, so the sentence printed after generation names the app's roles. An app on the supplied organisations scope generates byte-identical output to v0.2.1; that equality is a release gate.

Those two sentences pull against each other, because v0.2.1 wrote `guard.OrgMember` and `OrgRoles`. As implemented, the vocabulary decides: an app whose `gorbital.yaml` names a scope gets `guard.Scope`, `Permission.ScopeRoles` and its own words, and an app that names none — every app up to v0.2.1 — gets the organisation words and the two deprecated names, byte for byte what it got before. The release gate wins for apps that never asked for anything else, and `--scope org` and `--scope tenant` are one value with two spellings, so the alias cannot drift from the scope.

### 4. `public`

Reads are `guard.Public()`. Writes are `guard.Permission`, never public, and **no role holds the write permission by default**: the generated `Permission` has `Roles: nil`, and the app names the role that publishes, one of its own such as `editor`, and grants it with `grant-role`. `platform_admin` would do, but sign-in requires a second factor for it and never gives its permissions to an API key. An app without sign-in has no roles to grant: its writes answer 401 until it adds an authenticator of its own, and the generator says so rather than naming `grant-role`. Never `user`: every signed-in account holds it without a grant, a public record has no owner, and update and delete act on any record by ID, so with open registration anyone who signs up could change or delete every record. (Until the release after v0.3.5 the generator gave the permission to `user`, which is what this paragraph now rules out; corrected 2026-11-28.) There is no owner column, and the migration has no tenancy constraint to omit by accident. The delivery file carries the comment in full, because the next reader of this module needs it more than the person who typed the flag:

```go
// Every ⟦.PluralHuman⟧ is world-readable: these routes serve them to
// callers who are not signed in. Do not add a field here that one
// ⟦.Human⟧'s owner would not publish.
```

### 5. `custom`: the module owns its policy

The generator writes `policy.go` into the module. It is the app's file from the moment it lands — the generator never rewrites it, and `orb upgrade` never touches it:

```go
// Policy decides who may see and change a ⟦.Human⟧. gorbital does not know,
// so nothing here is implemented: fill these in and delete the errors.
type Policy struct{ /* the app's dependencies */ }

// CanRead reports whether the actor in ctx may read this ⟦.Human⟧.
func (p Policy) CanRead(ctx context.Context, ⟦.Var⟧ domain.⟦.Ident⟧) error {
	return ErrNotImplemented // decide: which actors may read one ⟦.Human⟧?
}

// CanWrite reports whether the actor in ctx may create, update or delete it.
func (p Policy) CanWrite(ctx context.Context, ⟦.Var⟧ domain.⟦.Ident⟧) error {
	return ErrNotImplemented // decide: who may change one, and in which states?
}

// Filter narrows a list query to the rows the actor in ctx may see. It is
// the only thing standing between a list request and every row in the table.
func (p Policy) Filter(ctx context.Context, q *repository.Query) error {
	return ErrNotImplemented // decide: which rows appear in a list?
}
```

The repository calls `Filter` before every list and search query; the use cases call `CanRead` and `CanWrite` before returning or changing a record. `CanWrite` decides on rows nothing else can change meanwhile, and on what a write would store: create asks about the new record; update asks about the locked row and about the record it would store, in the transaction that locked it; delete asks about the locked row in the transaction that deletes it. A rule that depends on a record's state therefore can't be raced between the answer and the write, and an update can't move a record to where its writer couldn't have created it. (Until the release after v0.3.5, delete read the row unlocked and deleted it outside a transaction, and update didn't ask about the record it stored; corrected 2026-11-28.) The generator adds **no** implicit tenant filter and **no** tenant column to the migration: with `custom`, isolation is the module's own, and pretending otherwise would hide a rule the developer never wrote. A test shipped beside it fails until all three methods return something other than `ErrNotImplemented`, so a `custom` module cannot reach a green build unimplemented.

### 6. What a role means is code; who holds a role is data

This is the split users ask about most, so it is stated once here.

| Question | Where the answer lives | How it changes | Who reviews it |
|---|---|---|---|
| What does `manager` mean? | Go: `Permission{Name, Description, ScopeRoles}` in a module, frozen when `gorbital.New` returns | A deploy | A pull request |
| Who is a `manager`? | The app's data: a membership row | An API call | The app's own audit trail |

The framework never reads the app's membership tables and never learns their names. It asks the authorizer, which answers from them.

### 7. Per-user grants are an extension, not a built-in

An app that must grant one person one extra permission appends to what the role grants, in its own authorizer, from its own table:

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

gorbital supplies no table, no endpoint and no migration for this. The documented warning is that a new role is usually the better answer: a role's grants are declared in Go and reviewed in a pull request, whereas a per-user row is an `INSERT` that nobody reviews. An appended permission whose name starts with `ops.` is refused — operator permissions are reserved to platform roles and are not grantable per user. The refusal is the app's authorizer's, as in the example: the framework has no appender. An earlier version of this section called an `actor.WithExtraPermissions` that does not exist, and appended on any error from the role check, which let non-members, sessions owing a second factor and API keys past their scopes receive grants (SCOPE-2 and DOC-1 in the [v0.3 review](../security/2026-11-v0.3-internal-review.md); corrected 2026-11-28). The corrected example also starts only from an actor that acts in the scope, and holds back as step-up the grants the app marks as needing a second factor, since a grant row has no role to carry `RequireMFA`. The [access-control guide](../guides/access-control.md#per-user-permissions) explains each check.

### 8. Generated isolation tests

For `user` and `tenant` the generator writes the tests that exist today for organisations, in the app's own vocabulary: one owner or tenant cannot read, update, delete or list another's records, and cannot reach them through a list filter or sort. For `custom` it writes one test asserting that the policy is implemented, and nothing else — the framework cannot know what isolation means there.

### 9. `orb routes` and `orb doctor`

`orb routes` gains a SCOPE column: the scope the route requires, or `public`, or `custom`. `orb doctor` lists every module whose declared scope is `tenant` and whose **generated** repository queries do not mention the scope column, and every `custom` module whose policy is still unimplemented. The check is static and reads generated repository files only. Its output says so in those words: it cannot see SQL the developer added later, a query built at runtime, or a view that widens the rows. It is a reminder, not a proof, and a clean `orb doctor` is not evidence that a module is isolated.

## Threat model

| Threat | Mitigation |
|---|---|
| A `custom` module never implements its policy and serves every row to everyone | The three stubs return `ErrNotImplemented` and the shipped test fails until they do not; `orb doctor` names the module while it is unimplemented; `orb routes` shows the route as `custom`, not as guarded |
| A `tenant` module's hand-written query drops the scope column | The generated isolation tests exercise read, update, delete and list across two tenants and fail. The static check in `orb doctor` does not help here — it reads generated files only, and the developer's query is not one. Row-level security (ADR-0061) is the defence that does not depend on the query being right |
| Every account that signs up can change or delete every `public` record | The write permission is held by no role until the app names one; never `user`, which every account holds without a grant. The generated test signs up a real account and expects 403 on create, update and delete |
| A state-dependent `custom` policy is raced, or bypassed by an update that changes the state | Update and delete ask `CanWrite` about the row they locked, inside the transaction that writes it, and update also asks about the record it would store |
| A `public` resource's write path is left unguarded | `public` guards only reads. A write route generated under `public` always carries `guard.Permission`, and the generated test posts, patches and deletes unauthenticated and expects 401. Nothing checks this at registration: the router never learns a module's scope, and a public non-`GET` route is legitimate elsewhere (sign-in, webhooks), so a developer who later marks a write `guard.Public()` is stopped only by that test and by `orb routes`, which lists the route as `public`. An earlier version of this row said registration fails; no such check was built (corrected 2026-11-28) |
| A per-user grant escalates to operator permissions, or reaches a non-member, a session owing a second factor, or an API key past its scopes | The documented authorizer appends only after the role check answered `actor.ErrForbidden` and only to an actor that already acts in the scope, gives the grants the app marks as needing a second factor only to a session verified with one and holds them back as step-up otherwise, passes the grants through `auth.Principal.Restrict`, and refuses any grant whose name starts with `ops.` as a hard error. This is guidance the app copies, not a framework check: the guard verifies only that the returned actor acts in the scope, and no test exercises the grant path (corrected 2026-11-28; an earlier version said a framework appender refused `ops.`, and none exists) |

## Consequences

- The generator stops having an opinion about the business, and starts having one about visibility. That is the trade this record makes.
- Four scopes instead of two: four sets of templates, four isolation-test shapes and nine documented combinations with the sign-in profiles (ADR-0090).
- `custom` generates a module that does not pass its own tests. This is deliberate and needs saying in the CLI output, the guide and the release notes, or it reads as a bug.
- `org` survives as an alias for all of v0.x, so two words for one scope appear in help text, `gorbital.yaml` files and existing scripts.
- `orb doctor` gains a check whose honest description is longer than the check. Accepted: a security check that oversells itself is worse than none.
- Per-user grants are documented without being supported in code, so the quality of that documentation is the whole feature. ADR-0039's single `--scope` axis is amended, and ADR-0048's organisation-shaped resource becomes one scope among four.
