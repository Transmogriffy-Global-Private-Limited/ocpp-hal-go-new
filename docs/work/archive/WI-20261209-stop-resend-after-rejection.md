# WI-20261209-stop-resend-after-rejection

Status: Complete
Owner: Anubhab
Collaborators: Claude (cloud thread)
Started: 2026-12-09
Last updated: 2026-12-10

Development-plan reference: CMS `docs/DEVELOPMENT_PLAN.md` follow-up 1.3b; CMS ADR 0018 rule 23
Detailed-plan reference: 1.3b plan (Claude Doc), approved 2026-12-09 with all defaults
Issue/PR reference: None (branch `anubhab-claude`, no PR by owner rule)

## Outcome

A RemoteStop the charger answered with `Rejected` is sent again, with the same
OCPP transaction ID, when a new stop reason arrives: a CMS stop at once, a
meter cap or the duration deadline after 60 s and under 5 attempts.

## Scope

- `ensureV1StopWorkflowTx` re-arms an `OCPP_REJECTED` workflow of an open
  transaction (`rearmRejectedV1StopTx`), with an `explicit` flag set only by
  `CreateV1StopCommand`.
- `MarkV1StopDelivery` leaves commands already `OCPP_REJECTED` unchanged.
- Diagnostic trace "Stop re-armed after charger rejection" on automatic
  re-arms.

## Non-goals

- `OCPP_ACCEPTED` stops whose charger never sends `StopTransaction` (separate
  gap, to be discussed after this slice).
- Re-sending an `AMBIGUOUS` stop on the current connection (1.3 rule kept).
- Starts and charger operations.

## Claimed surfaces

`internal/store/{postgres.go,v1.go,v1_lifecycle_postgres.go,v1_postgres.go}`,
`internal/ocpp16hal/v1.go`, `internal/integration` tests, contract and state
docs.

## Dependencies and blockers

CMS companion change (ev-cms-backend-new 631f0d7): a rejection reopens the
session, a tap or close after a rejection sends a new stop. Deploy HAL first.

## Contract impact

Additive behaviour: a STOP workflow may go `OCPP_REJECTED` -> `PERSISTED` ->
delivery result. The rejected command keeps `OCPP_REJECTED`. No schema change.

## Data and migration impact

None. No migration.

## Current state

Merged to `main` (6c67b4b) and live on VPS2 since 2026-12-10 (owner report).
Real-charger checks L1-L4 not yet reported.

## Verification

Full suite (`TZ=Asia/Kolkata`, `HAL_RUN_CONTRACT_LIFECYCLE=true`) green on
fresh PostgreSQL 19 and 17. 7 new integration tests. 5 of 6 mutations caught.
Cloud end-to-end with the `ocpphal` binary and `cpconsole` (reject, then
accept): old binary leaves the second stop `PERSISTED`, new binary sends it
and the transaction completes. Real-charger checks L1-L4 pending.

## Handoff

Merge `anubhab-claude` into `main`, then deploy with the VPS2 paste package in
the CMS project files folder `hal-1-3b-2026-12-09/`.

## Completion

Completed 2026-12-10: merged to `main` at 6c67b4b and deployed to VPS2
(`ocpphalnew.service`), with the CMS companion change (ev-cms-backend-new
`b840520`). Open separate gap: an `OCPP_ACCEPTED` stop whose charger never
sends `StopTransaction` (to be discussed).
