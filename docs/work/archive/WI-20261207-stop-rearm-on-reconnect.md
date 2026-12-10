# WI-20261207-stop-rearm-on-reconnect

Status: Complete
Owner: Anubhab
Collaborators: Claude (cloud thread)
Started: 2026-12-07
Last updated: 2026-12-09

Development-plan reference: CMS `docs/DEVELOPMENT_PLAN.md` item 1.3; CMS ADR 0018 rule 23
Detailed-plan reference: Cross-verification plan (Claude Doc), approved 2026-12-07
Issue/PR reference: None (branch `anubhab-claude`, no PR by owner rule)

## Outcome

A RemoteStop that went `AMBIGUOUS` (charger offline, timeout, or HAL restart
mid-send) is sent again, with the same OCPP transaction ID, once the charger
has been reconnected for 30 seconds.

## Scope

- `RearmV1AmbiguousStops` store method (guarded candidate query plus locked
  per-row re-check in transaction-then-workflow lock order).
- `rearmAmbiguousV1Stops` in `EnforceV1Deadlines`, once per connection
  generation after the grace period.
- Baseline repairs found first: two drifted Postgres fixtures, plus two real
  bugs (one-Wh meter dip accepted as latest meter; untyped TriggerMessage
  window parameter).

## Non-goals

- Re-sending starts, charger operations or `OCPP_REJECTED` stops.
- The pre-existing `OCPP_REJECTED` dead end (CMS follow-up 1.3b).
- HAL CI (owner: not needed).

## Claimed surfaces

`internal/store/v1.go`, `internal/store/v1_lifecycle_postgres.go`,
`internal/store/v1_trace_postgres.go`, `internal/ocpp16hal/{hal.go,v1.go}`,
tests under `internal/store`, `internal/ocpp16hal`, `internal/integration`.

## Dependencies and blockers

None. CMS needs no code change; CMS adds a regression test only.

## Contract impact

Additive behaviour only: a STOP command may go `AMBIGUOUS` -> `PERSISTED` ->
`OCPP_ACCEPTED` via ordinary `command.updated` facts. No schema change.

## Data and migration impact

None. No migration.

## Current state

Merged to `main` (8fae2f1) and live on VPS2 since 2026-12-08 (owner report).
Real-charger checks M1-M3 not yet reported.

## Verification

Full suite (`TZ=Asia/Kolkata`, `HAL_RUN_CONTRACT_LIFECYCLE=true`) green on
fresh PostgreSQL 19 and 17 and on a reused PG19 database: 11 packages, no
skips. 11 store subtests, 3 integration scenarios (re-send once, charger stop
within grace, ambiguity on current connection), 3 unit tests. 9 mutations
caught. Real-charger check (manual): unplug network during a session, stop
from the app, reconnect, confirm one RemoteStop and settlement.

## Handoff

Merge `anubhab-claude` into `main`, then deploy with the VPS2 paste package in
the CMS project files folder `hal-stop-rearm-2026-12-07/`.

## Completion

Completed 2026-12-08: merged to `main` at 8fae2f1 and deployed to VPS2
(`ocpphalnew.service`). Follow-up for rejected stops:
`docs/work/archive/WI-20261209-stop-resend-after-rejection.md`.
