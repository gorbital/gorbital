# Security

How gorbital handles security, and the results of its reviews.

| Document | What it covers |
|---|---|
| [Threat model](../adr/0029-threat-model.md) (ADR-0029) | Assets, trust boundaries, every threat with its control and status per milestone |
| [Internal security review, September 2026](2026-09-internal-review.md) | Pre-1.0 review of the library, `orb` and the golden apps: 43 findings, every one fixed or accepted with a regression test, deviations from recommended fixes, open maintainer actions |
| [Internal security review of the v0.2 diff, September 2026](2026-09-v0.2-internal-review.md) | Adversarial review of everything v0.2 added or moved — sign-in in the library, routes and guards, the security layers, `/ops`, the development-only surfaces and the tooling that writes into apps: 17 findings, and an audit of the phase threat models' "tested" claims |
| [Internal security review of the v0.3 diff, November 2026](2026-11-v0.3-internal-review.md) | Adversarial review of v0.3.0 to v0.3.5: the tenancy contract, sign-in profiles, the code `orb` generates for the new scopes, row-level security under a renamed scope, and the Dev Portal's reset: 11 findings, and an audit of the claims in ADR-0088, ADR-0089 and ADR-0091 |
| [Reviewer pack](reviewer-pack.md) | For the external review: what to review and where the code is, what earlier reviews left open, and how to get a working copy running |
| [ADR-0053](../adr/0053-internal-security-review.md) | Why the review was internal first, its method, severity scale and fix rule |
| [Upgrade notes](../guides/upgrade-notes.md) | What existing apps must do for each release, including the review's fixes |
| [Secrets and keys](../guides/secrets-and-keys.md) | Encryption keys, rotation and where secrets live |
| [Running in production](../guides/production.md) | TLS, trusted proxies and callers, rate limits, health endpoints |
| [Go-live checklist](../sign-in/go-live.md) | Every production value to check before real people use an app |

## Reporting a vulnerability

Report privately through the repository's **Security** tab (**Report a vulnerability**), never in public issues. Supported versions and response times: [SECURITY.md](../../SECURITY.md).

## Reviews

| Date | Kind | Scope | Report | Status |
|---|---|---|---|---|
| 2026-09-16 | Internal | Library, CLI and generator, release pipeline, golden apps | [2026-09-internal-review.md](2026-09-internal-review.md) | Done: every finding fixed or accepted |
| 2026-09-17 | Internal | The v0.2 diff: sign-in in the library, routes and guards, the security layers, `/ops` and organisations, the tunnel and sign-in tests, `orb eject` and `orb upgrade` | [2026-09-v0.2-internal-review.md](2026-09-v0.2-internal-review.md) | Done: ten findings fixed with a regression test, seven left to the maintainer with a written reason |
| 2026-11-28 | Internal | The v0.3 diff (`v0.2.1..45bbceb2`): scopes and authorizers, sign-in profiles, `orb new --auth/--scope`, `orb gen module --scope`, `orb add rls`, `orb doctor --security`, the Dev Portal, the v0.3.5 security changes | [2026-11-v0.3-internal-review.md](2026-11-v0.3-internal-review.md) | Done in v0.3.6: every finding fixed or documented. Since v0.4.0 the start-up warning also sees a named scope's column ([ADR-0094](../adr/0094-row-level-security-checks-know-the-scope-column.md)), and the `orb doctor` check for a scope without `Session` was never built and isn't planned |
| Before v1.0.0 | External | Authentication, sessions, tenancy, generator | Not yet | **Open:** `v1.0.0` awaits its sign-off |

A review is repeated before each major release ([ADR-0053](../adr/0053-internal-security-review.md)).
