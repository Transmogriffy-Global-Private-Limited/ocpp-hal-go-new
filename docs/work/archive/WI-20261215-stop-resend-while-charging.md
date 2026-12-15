# WI-20261215-stop-resend-while-charging

Status: Complete
Owner: Claude (for Anubhab)
Collaborators: CMS (ev-cms-backend-new) consumes the new fact fields
Started: 2026-12-15
Last updated: 2026-12-15

Development-plan reference: `docs/DEVELOPMENT_PLAN.md` (stop re-send while the charger keeps charging)
Detailed-plan reference: None
Issue/PR reference: None

## Outcome

A charger that accepts RemoteStop but keeps charging gets the stop again (at
most 3 times); if it still charges, CMS is told (`stop_ignored`) so the office
can act and the customer's bill can stop at the first acceptance.

## Scope

- Migration `024` (acceptance evidence on `v1_stop_workflows`).
- `MarkV1StopDelivery` records acceptance; `WatchV1AcceptedStops` re-sends or
  marks ignored; STOP `command.updated` carries the acceptance meter.
- Automatic retry after a rejection skipped once a stop was accepted.
- `cpconsole` faulty-charger policies.

## Non-goals

Acting on a flat meter (CMS closes those sessions); new HTTP routes; new fact
types; office-editable thresholds.

## Claimed surfaces

`internal/store/v1_stop_ignored_postgres.go`, `internal/store/v1_lifecycle_postgres.go`,
`internal/ocpp16hal/v1.go`, `migrations/024_add_v1_stop_accepted_evidence.sql`,
`cmd/cpconsole`, contract sections 8.4 and the stop re-send sections.

## Dependencies and blockers

CMS must read the new fields to freeze billing and alert the office (CMS
`anubhab-claude`, same date). Deploy order is free: old CMS ignores the
additive fields.

## Contract impact

Additive optional fields on STOP `command.updated`; new `last_error_category`
value `stop_ignored`. Schema version unchanged.

## Data and migration impact

Migration `024`: additive nullable columns and one partial index. An old
binary ignores them, so rollback keeps the migration.

## Current state

Merged to `main` (2bc45de) and live on VPS2 since 2026-12-15 (owner report).
Real-charger checks R1-R5 not yet reported.

## Verification

5 PostgreSQL integration tests (`v1_stop_ignored_postgres_test.go`), config
tests, full suite on PG16. Real-charger checks R1-R5 pending.

## Handoff

Apply `024` with `cmd/migrate -file` before starting the new binary.

## Completion

Completed 2026-12-15: merged to `main` at 2bc45de, migration `024` applied and
deployed to VPS2, with the CMS companion change (ev-cms-backend-new
`0656077`, migration `000101`).
