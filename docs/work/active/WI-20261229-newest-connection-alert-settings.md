# WI-20261229 Newest charger connection wins

- Status: In progress. Owner: Anubhab (built by a Claude thread). Started 2026-12-29.
- Outcome: a charger that connects again is let in at once and its older open connection is ended. HAL no longer freezes on a dead socket or crashes under load, and facts are not held back.
- Owner decisions (2026-12-29): the newest connection wins; no rate-based lockout of any kind.
- Claimed surfaces: `internal/ocpp16hal/`, `internal/store/v1*.go` (connection fact), `internal/v1facts/worker.go`, `cmd/ocpphal/main.go`.
- Contract impact: optional `replaced_open_connection` on `charger.connection.updated` (contract section 9.2).
- Dependencies: the CMS work item of the same name (migration `000117`, the office alert). CMS deploys first. Either order works: an older CMS ignores the field.
- Migration: none. Rollback: the previous binary.
- Verification: see `docs/AI_CHANGELOG.md`, 2026-12-29.
- Open: a real charger that loses its network in the middle of a charge and comes back.
