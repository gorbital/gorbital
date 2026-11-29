# Reviewer pack

For the external security review that `v1.0.0` waits on ([ADR-0053](../adr/0053-internal-security-review.md)). It says what to review, where the code for each area is, what earlier reviews found and what they left open, and how to get a working copy running. It describes the repository as of the v0.4.0 release.

The three earlier reviews were done by the project, not by an independent party. The v0.3 review was produced with automated review tooling working for the maintainer. No person outside the project, and no second maintainer, has checked any of their findings. Treat their conclusions as claims to test, not as settled.

## What to review

The threat model ([ADR-0029](../adr/0029-threat-model.md)) asks for an external review of four areas before 1.0:

| Area | What it is | Main code |
|---|---|---|
| Authentication | Passwords, magic links, one-time codes, TOTP and recovery codes, passkeys, Google and Apple sign-in, API keys, service accounts, bearer tokens from other issuers | `modules/auth` (`password.go`, `token.go`, `totp.go`, `recovery.go`, `apikey.go`, `middleware.go`, `passkey/`, `social/`), `modules/jwt`, `gorbital/authhttp` |
| Sessions | Session cookies, step-up for a second factor, sign-out everywhere, the principal and its restrictions | `modules/auth` (`auth.go`, `keyring.go`, `middleware.go`), `gorbital/authhttp/internal` |
| Tenancy | The scope contract (the app owns membership, the framework calls its authorizer), the organisations module, guards, row-level security | `gorbital/scope.go`, `gorbital/guard`, `gorbital/orgshttp`, `modules/orgs`, `modules/postgres/rls.go`, `gorbital/router.go` |
| The generator | The code `orb` writes into apps and keeps up to date: `orb new`, `orb gen module`, `orb add rls`, `orb upgrade`, `orb doctor --security`, the Dev Portal | `cli/internal/recipes` (`v0.3/`, `module/`, `gen/`), `cli/internal/cli`, `cli/internal/portal` |

Around those, and in scope if time allows: `/ops` (`gorbital/opshttp`), the HTTP layer (`httpx`, trusted proxies and timeouts), rate limits (`ratelimit`, `modules/ratelimitpg`), webhooks (`webhook`), mail and its log redaction (`mail`, `modules/jobs/redact_log.go`), storage (`modules/storage`), and the release pipeline (`scripts/release.sh`, `.github/workflows`).

## Read first

1. [Architecture](../architecture.md): what the framework owns and what it leaves to the app.
2. [Threat model](../adr/0029-threat-model.md): assets, trust boundaries and every threat with its control and the milestone that added it. The reviews list the claims they found no test for ([v0.2](2026-09-v0.2-internal-review.md#phase-threat-model-claims), [v0.3](2026-11-v0.3-internal-review.md#threat-model-claims)).
3. [ADR-0088](../adr/0088-scope-tenancy-as-a-contract.md) (the scope contract), [ADR-0089](../adr/0089-sign-in-profiles.md) (sign-in profiles: the methods an app serves) and [ADR-0091](../adr/0091-resource-access-policies.md) (per-module access). These are the v0.3 decisions and the newest code.
4. The internal reviews, oldest first: [v0.1](2026-09-internal-review.md), [the v0.2 diff](2026-09-v0.2-internal-review.md), [the v0.3 diff](2026-11-v0.3-internal-review.md). Each has a status per finding and a section of threat-model claims it checked against the tests.

## What is known and left open

The earlier reviews' code findings are fixed with a regression test, and their documentation findings by correcting the documents, except the ones below. Each review's own status column has the detail. These are known, and the review is welcome to say they are worse than stated.

| ID | What | Where it is written up |
|---|---|---|
| GUARD-2 | Nothing pins the set of public routes, so a route that becomes public does so silently | [v0.2 review](2026-09-v0.2-internal-review.md) |
| AUTH-1 | An `AfterLogin` hook that ignores its context outlives the 5 s budget, and an `OnRegister` hook slower than 300 ms reveals which addresses have accounts | [v0.2 review](2026-09-v0.2-internal-review.md); both documented in the [hooks guide](../guides/sign-in-hooks.md#security-rules) since 2026-11-29, behaviour unchanged |
| JWT-3 | Bearer tokens from other issuers: no `typ` or token-type check, and a non-default `AudienceClaim` leaves `aud` unchecked | [v0.2 review](2026-09-v0.2-internal-review.md), documented in v0.3.5 |
| WEBHOOK-1 | Replay inside the tolerance window is possible by design | [v0.2 review](2026-09-v0.2-internal-review.md) |
| DEV-1 | `kill -9 orb dev` on macOS can leave the tunnel running | [v0.2 review](2026-09-v0.2-internal-review.md) |
| CLI-3 | `gorbital.lock` records the library's hash, not an ejected copy's, so an edited ejected module is invisible to `orb doctor` | [v0.2 review](2026-09-v0.2-internal-review.md); `orb doctor --security` (v0.3.0) re-hashes the recorded version, which catches an edited hash but not an edited version and hash; the [guide](../guides/the-code-in-your-repo.md#orb-doctor---security) says to put `gorbital.lock` under `CODEOWNERS` (2026-11-29) |
| Named-scope tables at start-up | In an app with a named scope (`orb new --scope merchant`), the start-up check for tables without row-level security looked at `org_id` only. Since v0.4.0 it, `migrate --status` and `orb doctor` also count the column `gorbital.Scope.Column` names ([ADR-0094](../adr/0094-row-level-security-checks-know-the-scope-column.md)); an app created before v0.4.0 must add `Column` itself, and until it does a `merchant_id` table without a policy isn't reported. `orb add rls` itself covers those tables | [Row-level security](../guides/row-level-security.md#the-database-role) |
| Log redaction | The jobs log handler checks a value's rendering and then lets the inner handler render it again; a value whose rendering changes between the two could show an address | `modules/jobs/redact_log.go`, threat model row 19 |
| AUTH-3 | Turning a sign-in method off leaves its rows and some of its effects: with TOTP off, a user who enrolled can't finish signing in, and a `platform_admin` gets `mfa_required` on `/ops`. Documented, not changed | [v0.3 review](2026-11-v0.3-internal-review.md), [Configuring sign-in](../guides/configuring-sign-in.md) |
| Known before the v0.3 review | JWKS documents past 100 keys are truncated; the Dev Portal's SQL editor runs on whatever database `DATABASE_URL` names, local or not (F11 in the v0.3 review); generated apps ship no CI. The other two items on that list, the go-oidc JWKS refetch (LOW-6) and nested values in the jobs log, were fixed in v0.3.6 | [v0.3 review](2026-11-v0.3-internal-review.md) (its opening list) |
| Accepted risks | Risks the project accepted in writing, with the reason | [v0.1 review](2026-09-internal-review.md#accepted-risks), [threat model, residual risk](../adr/0029-threat-model.md#residual-risk) |
| Unbacked claims | Threat-model claims the v0.2 review found no test for or only a weak one, `modules/jwt` against real providers, and the bearer subject namespace | [v0.2 review, what remains](2026-09-v0.2-internal-review.md#what-remains-for-the-external-review) |
| Repository settings | The release environment, tag rulesets, `CODEOWNERS` teams, domain hardening and required 2FA live outside the repository | [v0.1 review, open maintainer actions](2026-09-internal-review.md#open-maintainer-actions) |

## Where we would most like a second opinion

- **The scope contract.** The framework never learns the app's tables. It calls the app's `ScopeAuthorizer` and trusts what comes back, then sets the tenant for row-level security from it. Can a request reach another tenant's rows through `guard.Scope`, `postgres.WithScope`, a job or a connection from the pool?
- **What a turned-off sign-in method leaves behind.** v0.3.6 stops API keys from authenticating in an app that doesn't serve them (AUTH-2). Are there other credentials, rows or routes that outlive a method being turned off?
- **The code `orb` writes.** A generated app is the app's own code from then on, so a mistake in a template lands in every app generated from it, and `orb upgrade` only proposes changes. The access rules for `--scope public`, `custom` and `tenant` modules, and the generated tests that claim to check them, are where the v0.3 review found the most.
- **Step-up and restrictions.** A session's principal can be restricted (API-key scopes, a missing second factor). Is there a path where a permission is added after the restriction is applied? The per-user-grant example in [Access control](../guides/access-control.md) is the pattern apps are told to copy.
- **The Dev Portal and `orb dev`.** They are development tools that run on the developer's machine, reach a local database and can reset it. Can a web page, a tunnel visitor or a remote `DATABASE_URL` reach them?

## Getting it running

Requirements: Go 1.26 or 1.27 (`orb` warns below 1.26.11 and 1.27.4, which carry the latest standard-library security fixes), Docker, and `git`.

```bash
git clone https://github.com/gorbital/gorbital
cd gorbital
docker compose up -d --wait
export GORBITAL_TEST_DATABASE_URL='postgres://gorbital:gorbital@127.0.0.1:55432/gorbital?sslmode=disable'
export GORBITAL_TEST_MAILPIT_SMTP=127.0.0.1:51025
export GORBITAL_TEST_MAILPIT_URL=http://127.0.0.1:58025
```

The repository is many Go modules. To run one module's tests, change into its directory, for example `cd modules/auth && go test -race ./...`. Every directory with a `go.mod` is one; `find . -name go.mod -not -path './.examples/*'` lists them. CI's matrix in `.github/workflows/ci.yml` names the ones CI tests; `spikes/` and the `testdata` fixtures are not part of the library. [CONTRIBUTING.md](../../CONTRIBUTING.md#set-up) has the rest of the setup.

To try a generated app:

```bash
cd cli && go build -o /tmp/orb ./cmd/orb && cd ..
/tmp/orb new shop --auth full --scope merchant
cd shop && /tmp/orb dev
```

`examples/` holds the golden apps that the templates are generated from. `examples/shelfie` is an app on `gorbital.Main` with user and organisation modules; `orb gen module --scope public` and `--scope custom` show the other two scopes, and `TestGeneratedCodePasses` in `cli/internal/cli` builds and runs all four.

## Reporting

Report findings privately through the repository's **Security** tab (**Report a vulnerability**), as [SECURITY.md](../../SECURITY.md) describes. A finding the project already knows from the table above is still worth reporting if it is worse than written.
