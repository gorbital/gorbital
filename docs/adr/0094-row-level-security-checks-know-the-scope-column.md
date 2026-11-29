# ADR-0094: The row-level security checks know the scope's column

**Status:** Accepted (2026-11-29) · **Builds on:** ADR-0061, ADR-0088 · **Related:** ADR-0092

## Context

Row-level security (ADR-0061) is checked in three places: the app's startup warning, `migrate --status`, and `orb doctor`, which reads `migrate --status --json`. All three ask `postgres.CheckRowLevelSecurity`, which counts a table as a tenant table, one the policies should cover, when it has a `NOT NULL org_id` column.

Since v0.3.0 an app can name its tenancy (ADR-0088): `orb new --scope merchant` writes tables whose tenant column is `merchant_id`. v0.3.6 fixed `orb add rls` for such apps (RLS-1 in the [v0.3 internal review](../security/2026-11-v0.3-internal-review.md)): `db/row_level_security.sql` now covers tables with a `NOT NULL` scope column. The checks were not changed with it, because changing them adds API, and a patch release adds none. So in a merchant app:

- a `merchant_id` table without row-level security is reported by none of the three checks;
- an app that recorded `rls: true` but whose policy file, written by `orb` up to v0.3.5, protected no table looks the same to `orb doctor` as an app that never turned row-level security on.

The v0.3.6 guide gave a query to run by hand instead.

The library cannot find the column itself. ADR-0088 keeps tenancy the app's: the framework learns the scope's words (`Name`, `PathParam`, `NotFoundCode`) and calls the app's `ScopeAuthorizer`, but it never learns table names or membership, and nothing in `gorbital.Scope` names a column.

## Options

| Option | Verdict |
|---|---|
| Keep the hand-run query in the guide | Rejected: the check exists so that nobody has to remember to run anything, and it says nothing in the one place an operator looks, the startup log |
| Derive the column from the scope's name (`merchant` → `merchant_id`) | Rejected: it is the convention `orb new` follows, not one the library may assume. A `--scope custom` app, or one that renamed its column, would be checked against a column it doesn't have, and the check would pass in silence: the failure this decision is meant to remove |
| Read the columns the existing policies compare | Rejected: the policies are what the check is checking, so a table with no policy names no column, and parsing `USING` expressions is fragile |
| **The app names the column: `gorbital.Scope.Column`, passed to a new `postgres.CheckRowLevelSecurityFor(ctx, db, columns...)`** | **Chosen** |

## Decision

1. **`gorbital.Scope` gains `Column string`**: the column the app's own tenant tables hold the scope ID in, such as `"merchant_id"`. It must be a lowercase snake_case name: `New` fails otherwise, whether it comes through `WithScope` or `WithScopeWords`. Empty means `org_id` only, the column of organisation apps, so every existing app keeps its behaviour. `org_id` always counts, whatever `Column` says, because the library's organisation tables, and an app that moved from organisations to a named scope, still hold it.
2. **`postgres.CheckRowLevelSecurityFor(ctx, db, columns ...string)`** reports like `CheckRowLevelSecurity` and also counts a table with a `NOT NULL` column named one of `columns` as a tenant table, so `Unprotected` lists it when its row-level security is off. `CheckRowLevelSecurity` is unchanged and is `CheckRowLevelSecurityFor` with no columns. The query passes the names as a parameter; nothing is interpolated into SQL.
3. **The checks use it.** The startup warning and `migrate --status` pass the column of the scope the app gave (`WithScope`, `WithScopeWords`), and the warning names the scope ("merchant tables without row-level security: …"). `migrate --status --json` gains `unprotected_tables`, listed whether or not any table has row-level security. `orb doctor` warns when `gorbital.lock` records `rls: true`, no migration is pending (the one `orb add rls` writes may not have run yet) and no table has row-level security but some tenant table exists: the startup warning can't say that, because without `orb add rls` a table without row-level security is the normal state.
4. **`orb new --scope <name>` writes `Column`** in its `gorbital.WithScopeWords` call, so new apps are checked from the start. Existing apps add the line (`orb upgrade` merges it when the call wasn't edited); the upgrade notes say so. **`--scope custom` doesn't**: its membership table (`<name>_members`) holds the same column and must have no isolation policy, as `org_members` has none, because it is read before any tenant is known. Counted, it would draw a warning whose advice locks every member out. The generated `Scope()` says so, and an app sets `Column` once its own row-level security leaves that table out. The library doesn't learn the membership table's name to leave it out itself (ADR-0092).

## Consequences

- An API addition in `gorbital` and `modules/postgres`, recorded in `api/`, so it ships in a minor release, not a patch (ADR-0015). Once this is on `main`, the next release from `main` is a minor version.
- The templates use the new field, so an `orb` built from `main` before that release writes apps that don't build against the published v0.3.6. Releases tag the library and `orb` together, so a released `orb` always matches the library it names.
- The framework still learns no table name. It learns one column name, given by the app, exactly as it learns the path parameter. A table that holds the scope under another name is not counted.
- In a `--scope custom` app that sets `Column`, the membership table is counted, and the warning about it is to be ignored, not followed.
- A wrong `Column` is not detected: the check then looks for a column no table has, and reports nothing for it. `org_id` tables are still checked.
