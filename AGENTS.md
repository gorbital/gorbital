# Working in this repository

Rules for anyone changing gorbital, people and automated agents alike. They point at the documents that already hold the detail; read those before you change the thing they cover.

## Read first

| For | Read |
|---|---|
| How a change gets in | [CONTRIBUTING.md](CONTRIBUTING.md), [GOVERNANCE.md](GOVERNANCE.md) |
| What the framework is and must not become | [Architecture](docs/architecture.md), the decision records in [docs/adr](docs/adr/) |
| What counts as a public surface | [Stability](docs/guides/stability.md) |
| What is defended, and how | [Threat model](docs/adr/0029-threat-model.md), [security reviews](docs/security/) |
| Reporting a vulnerability | [SECURITY.md](SECURITY.md) |
| Releasing | [CONTRIBUTING.md § Releasing](CONTRIBUTING.md#releasing) |

## How work moves

1. **Plan.** Say what changes and why, which modules and files it touches, how existing apps receive it (ADR-0016), and what would prove it works. A public surface needs an accepted ADR before the code merges.
2. **Implement** on a branch, one change per pull request.
3. **Review independently.** The author does not approve their own change. Security-sensitive areas (sign-in, sessions, tokens, keys, tenancy, guards, `/ops`, the Dev Portal, anything that logs or returns user data) also get a security review. Separately, the areas [GOVERNANCE.md](GOVERNANCE.md) lists need two approvals; that list is the one that counts for approvals.
4. **Release** only from green `main`, through the runbook. No tag, release or deploy goes out without a maintainer's approval.

## Rules that do not bend

- **Report results as they are.** A test you didn't run hasn't passed. A review that didn't happen isn't "reviewed". Work that isn't finished isn't marked done. If a check was skipped, say so.
- **A test must fail without the protection it claims to test.** Break the protection, watch the test fail, then restore it. If a claim can't be tested behaviourally, label it as a source-level check or say it is untested.
- **CI stays green.** When a generated template is out of date, fix its source and regenerate with `cd cli && go generate ./internal/recipes/`. The source is the golden app in `examples/`, or, for the parts of `v0.3` that no golden app holds (such as the custom-scope stub), the hand-written overlay in `cli/internal/recipes/gen/tree`. Never edit the generated trees in `cli/internal/recipes` (`minimal`, `full`, `full-multi`, `v0.3`) by hand.
- **The framework never owns sign-in or organisation business logic.** Apps own membership and tenancy, and the framework calls them through contracts ([ADR-0088](docs/adr/0088-scope-tenancy-as-a-contract.md)).
- **Logs carry IDs, never email addresses, tokens or secrets.** Errors returned to clients don't carry driver or provider text.
- **Released migrations never change, and pushed tags never move.** A tag that reaches the module proxy is permanent.
- **Get explicit approval for anything irreversible or outward-facing:** production deploys, destructive migrations, breaking public API, and changes to sign-in or security policy.

## Before you open a pull request

In every module you touched (each directory with a `go.mod`), and in the modules that depend on it when you changed the root module or `gorbital`:

```bash
gofmt -l . && go vet ./... && go test -race ./...
```

`gofmt -l` must print nothing; it exits 0 either way.

Tests need the services from `docker compose up -d --wait` and the `GORBITAL_TEST_*` variables in [CONTRIBUTING.md](CONTRIBUTING.md#set-up). Then:

- regenerate what you affected (the templates, OpenAPI, the Methods and reference pages) and commit it;
- add a changelog entry, and a row in the [upgrade notes](docs/guides/upgrade-notes.md) when generated apps are affected;
- fill in the [pull request template](.github/pull_request_template.md), and say in the description which review the change had.
