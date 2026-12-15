package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/gowebpki/jcs"
)

const v1FactProducer = "ocpp-hal-go-new"

// V1FactEnvelope is the exact immutable fact representation sent to the CMS.
// The digest field is omitted only while canonicalizing immutable content.
type V1FactEnvelope struct {
	FactID                 string          `json:"fact_id"`
	FactType               string          `json:"fact_type"`
	SchemaVersion          int             `json:"schema_version"`
	OccurredAt             time.Time       `json:"occurred_at"`
	Producer               string          `json:"producer"`
	ImmutableContentSHA256 string          `json:"immutable_content_sha256"`
	Payload                json.RawMessage `json:"payload"`
}

type v1ImmutableFactEnvelope struct {
	FactID        string          `json:"fact_id"`
	FactType      string          `json:"fact_type"`
	SchemaVersion int             `json:"schema_version"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Producer      string          `json:"producer"`
	Payload       json.RawMessage `json:"payload"`
}

// Envelope returns the wire representation used for CMS fact delivery.
func (f V1Fact) Envelope() V1FactEnvelope {
	return V1FactEnvelope{
		FactID:                 f.FactID,
		FactType:               f.FactType,
		SchemaVersion:          f.SchemaVersion,
		OccurredAt:             f.OccurredAt,
		Producer:               f.Producer,
		ImmutableContentSHA256: f.ContentSHA256,
		Payload:                json.RawMessage(f.Payload),
	}
}

func (f V1Fact) immutableEnvelope() v1ImmutableFactEnvelope {
	return v1ImmutableFactEnvelope{
		FactID:        f.FactID,
		FactType:      f.FactType,
		SchemaVersion: f.SchemaVersion,
		OccurredAt:    f.OccurredAt,
		Producer:      f.Producer,
		Payload:       json.RawMessage(f.Payload),
	}
}

// normalizeV1FactOccurredAt matches PostgreSQL TIMESTAMPTZ's durable precision
// and produces the single representation used for hashing and delivery.
func normalizeV1FactOccurredAt(occurredAt time.Time) time.Time {
	return occurredAt.UTC().Truncate(time.Microsecond)
}

// canonicalV1JSON first establishes ordinary JSON representation, then applies
// RFC 8785 JSON Canonicalization Scheme to that JSON-compatible value.
func canonicalV1JSON(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return jcs.Transform(raw)
}

func (s *PostgresStore) insertV1FactTx(ctx context.Context, tx *sql.Tx, factType, aggregate string, sequence *int64, occurredAt time.Time, payload map[string]any) error {
	occurredAt = normalizeV1FactOccurredAt(occurredAt)
	body, err := canonicalV1JSON(payload)
	if err != nil {
		return err
	}
	factID, err := NewSecureUUIDString()
	if err != nil {
		return err
	}
	fact := V1Fact{
		FactID:        factID,
		FactType:      factType,
		SchemaVersion: 1,
		OccurredAt:    occurredAt,
		Producer:      v1FactProducer,
		Payload:       body,
	}
	envelope, err := canonicalV1JSON(fact.immutableEnvelope())
	if err != nil {
		return err
	}
	digest := sha256.Sum256(envelope)
	statement := `INSERT INTO v1_fact_outbox (fact_id,fact_type,aggregate_key,sequence,payload,content_digest,schema_version,occurred_at,producer,status,next_retry_at) VALUES ($1,$2,$3,$4,$5::jsonb,$6,1,$7,$8,'PENDING',$7) ON CONFLICT (fact_type,aggregate_key,sequence) DO NOTHING`
	completionReserved := false
	if factType == "transaction.completed" {
		// Completion intentionally has no sequence. Reserve its aggregate in the
		// additive terminal-fact key table first, because PostgreSQL considers the
		// NULL sequence distinct in the older three-column outbox uniqueness key.
		reservation, err := tx.ExecContext(ctx, `INSERT INTO v1_transaction_completion_fact_keys (aggregate_key) VALUES ($1) ON CONFLICT (aggregate_key) DO NOTHING`, aggregate)
		if err != nil {
			return err
		}
		created, err := reservation.RowsAffected()
		if err != nil {
			return err
		}
		if created == 0 {
			return nil
		}
		completionReserved = true
	}
	_, err = tx.ExecContext(ctx, statement, fact.FactID, factType, aggregate, sequence, string(body), hex.EncodeToString(digest[:]), occurredAt, v1FactProducer)
	if err != nil || !completionReserved {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE v1_transaction_completion_fact_keys SET fact_id=$2::uuid WHERE aggregate_key=$1 AND fact_id IS NULL`, aggregate, fact.FactID)
	return err
}

func v1CommandFact(command *V1RemoteCommand) map[string]any {
	payload := map[string]any{
		"hal_command_id": command.HALCommandID, "cms_command_id": command.CMSCommandID,
		"kind": command.Kind, "state": command.State, "charger_ocpp_identity": command.ChargerOCPPIdentity,
		"ocpp_connector_number": command.OCPPConnectorNumber, "delivery_attempts": command.DeliveryAttempts,
		"ocpp_result":         nullString(command.LastOCPPResult),
		"last_error_category": nullString(command.LastErrorCategory),
		"last_error_detail":   nullString(command.LastErrorDetail),
		"occurred_at":         command.UpdatedAt,
	}
	if command.HALTransactionID != "" {
		payload["hal_transaction_id"] = command.HALTransactionID
	}
	if command.OCPPTransactionID != nil {
		payload["ocpp_transaction_id"] = *command.OCPPTransactionID
	}
	return payload
}

func v1StartedFact(t *V1Transaction, commandID string) map[string]any {
	return map[string]any{
		"hal_transaction_id": t.HALTransactionID, "ocpp_transaction_id": t.OCPPTransactionID,
		"hal_command_id": commandID, "cms_command_id": t.CMSCommandID,
		"cms_start_intent_id": t.CMSStartIntentID, "cpo_id": t.CPOID,
		"cms_charger_id": t.CMSChargerID, "cms_connector_id": t.CMSConnectorID,
		"charger_ocpp_identity": t.ChargerOCPPIdentity, "ocpp_connector_number": t.OCPPConnectorNumber,
		"id_tag": t.IDTag, "meter_start_wh": t.MeterStartWh, "started_at": t.ActualStartedAt, "limit_type": t.LimitType,
		"energy_limit_source": t.EnergyLimitSource, "duration_limit_source": t.DurationLimitSource,
	}
}

func v1MeterFact(t *V1Transaction) map[string]any {
	return map[string]any{
		"hal_transaction_id": t.HALTransactionID, "ocpp_transaction_id": t.OCPPTransactionID,
		"cms_start_intent_id": t.CMSStartIntentID, "cms_charger_id": t.CMSChargerID,
		"cms_connector_id": t.CMSConnectorID, "charger_ocpp_identity": t.ChargerOCPPIdentity,
		"ocpp_connector_number": t.OCPPConnectorNumber, "meter_sequence": t.MeterSequence,
		"meter_value_wh": *t.LatestMeterWh, "consumed_wh": *t.LatestMeterWh - t.MeterStartWh,
		"meter_observed_at": *t.MeterObservedAt,
	}
}

// v1SoCFact contains only the newly accepted SoC observation. It deliberately
// does not copy the current meter value, so a SoC-only reading cannot pretend
// that energy was sampled at the same time.
func v1SoCFact(t *V1Transaction) map[string]any {
	return map[string]any{
		"hal_transaction_id": t.HALTransactionID, "ocpp_transaction_id": t.OCPPTransactionID,
		"cms_start_intent_id": t.CMSStartIntentID, "cms_charger_id": t.CMSChargerID,
		"cms_connector_id": t.CMSConnectorID, "charger_ocpp_identity": t.ChargerOCPPIdentity,
		"ocpp_connector_number": t.OCPPConnectorNumber, "soc_sequence": t.SoCSequence,
		"soc_percent": t.LatestSoCPercent.String(), "soc_observed_at": *t.SoCObservedAt,
	}
}

func v1CompletedFact(t *V1Transaction, command *V1RemoteCommand) map[string]any {
	payload := map[string]any{
		"hal_transaction_id": t.HALTransactionID, "ocpp_transaction_id": t.OCPPTransactionID,
		"hal_command_id": nil, "cms_command_id": nil,
		"cms_start_intent_id": t.CMSStartIntentID, "cms_charger_id": t.CMSChargerID,
		"cms_connector_id": t.CMSConnectorID, "charger_ocpp_identity": t.ChargerOCPPIdentity,
		"ocpp_connector_number": t.OCPPConnectorNumber, "meter_start_wh": t.MeterStartWh,
		"meter_stop_wh": *t.MeterStopWh, "stopped_at": *t.CompletedAt, "limit_type": t.LimitType,
		"energy_limit_source": t.EnergyLimitSource, "duration_limit_source": t.DurationLimitSource,
		"ocpp_stop_reason":         nullString(t.OCPPStopReason),
		"requested_stop_initiator": nil, "requested_stop_reason": nil,
	}
	if command != nil {
		payload["hal_command_id"] = command.HALCommandID
		payload["cms_command_id"] = command.CMSCommandID
	}
	if t.RequestedStopInitiator != "" {
		payload["requested_stop_initiator"] = t.RequestedStopInitiator
	}
	if t.RequestedStopReason != "" {
		payload["requested_stop_reason"] = t.RequestedStopReason
	}
	if t.RawMeterStopWh != nil && t.MeterStopAdjustmentWh != nil && t.MeterStopEvidence != "" {
		payload["raw_meter_stop_wh"] = *t.RawMeterStopWh
		payload["meter_stop_adjustment_wh"] = *t.MeterStopAdjustmentWh
		payload["meter_stop_evidence"] = t.MeterStopEvidence
	}
	return payload
}

func v1ConnectionFact(cpoID, cmsChargerID, identity, state string, generation, sequence int64, observedAt time.Time) map[string]any {
	return map[string]any{"cpo_id": cpoID, "cms_charger_id": cmsChargerID, "charger_ocpp_identity": identity, "connection_state": state, "connection_generation": generation, "connection_sequence": sequence, "observed_at": observedAt}
}

func v1StatusFact(runtime *V1ConnectorRuntime) map[string]any {
	payload := map[string]any{"cpo_id": runtime.CPOID, "cms_charger_id": runtime.CMSChargerID, "cms_connector_id": runtime.CMSConnectorID, "charger_ocpp_identity": runtime.ChargerOCPPIdentity, "ocpp_connector_number": runtime.OCPPConnectorNumber, "ocpp_connector_status": runtime.Status, "connector_status_sequence": runtime.StatusSequence, "observed_at": *runtime.ObservedAt}
	if runtime.ErrorCode != "" {
		payload["error_code"] = runtime.ErrorCode
	}
	if runtime.Info != "" {
		payload["info"] = runtime.Info
	}
	if runtime.VendorID != "" {
		payload["vendor_id"] = runtime.VendorID
	}
	if runtime.VendorErrorCode != "" {
		payload["vendor_error_code"] = runtime.VendorErrorCode
	}
	return payload
}

func (s *PostgresStore) GetV1TransactionByOCPP(ctx context.Context, identity string, ocppID int64) (*V1Transaction, error) {
	var halID string
	err := s.db.QueryRowContext(ctx, `SELECT hal_transaction_id::text FROM v1_transactions WHERE charger_ocpp_identity=$1 AND ocpp_transaction_id=$2`, identity, ocppID).Scan(&halID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrV1TransactionNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetV1Transaction(ctx, halID)
}

func (s *PostgresStore) UpdateV1TelemetryForOCPP(ctx context.Context, identity string, ocppID int64, telemetry V1MeterTelemetry) (*V1Transaction, V1TelemetryUpdateResult, error) {
	result := V1TelemetryUpdateResult{}
	if telemetry.Empty() {
		return nil, result, ErrV1InvalidEvidence
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, result, err
	}
	defer tx.Rollback()
	var halID string
	var meterStart int64
	var latest sql.NullInt64
	var completed, previousObserved, previousSoCObserved sql.NullTime
	var latestSoC, initialSoC sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT hal_transaction_id::text,meter_start_wh,latest_meter_wh,completed_at,meter_observed_at,initial_soc_percent::text,latest_soc_percent::text,soc_observed_at FROM v1_transactions WHERE charger_ocpp_identity=$1 AND ocpp_transaction_id=$2 FOR UPDATE`, identity, ocppID).Scan(&halID, &meterStart, &latest, &completed, &previousObserved, &initialSoC, &latestSoC, &previousSoCObserved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, result, ErrV1TransactionNotFound
	}
	if err != nil {
		return nil, result, err
	}
	if !completed.Valid && telemetry.EnergyWh != nil && telemetry.EnergyObservedAt != nil && *telemetry.EnergyWh >= meterStart {
		meterWh, observedAt := *telemetry.EnergyWh, telemetry.EnergyObservedAt.UTC()
		acceptEnergy := true
		if latest.Valid && meterWh < latest.Int64 {
			classification, classifyErr := classifyV1MeterEvidence(meterStart, &latest.Int64, meterWh)
			if classifyErr != nil || classification.Class != v1MeterEvidenceQuantizationNormalized {
				acceptEnergy = false
			} else {
				// A periodic one-Wh register rollback is counted as evidence but never
				// regresses the authoritative meter or emits a regressive fact.
				acceptEnergy = false
				if _, err := tx.ExecContext(ctx, `UPDATE v1_transactions SET meter_quantization_anomaly_count=meter_quantization_anomaly_count+1,updated_at=NOW() WHERE hal_transaction_id=$1`, halID); err != nil {
					return nil, result, err
				}
			}
		}
		if acceptEnergy {
			if previousObserved.Valid && observedAt.Before(previousObserved.Time) {
				observedAt = previousObserved.Time
			}
			if _, err := tx.ExecContext(ctx, `UPDATE v1_transactions SET latest_meter_wh=$2,meter_observed_at=$3,meter_sequence=meter_sequence+1,updated_at=NOW() WHERE hal_transaction_id=$1`, halID, meterWh, observedAt); err != nil {
				return nil, result, err
			}
			result.EnergyAccepted = true
		}
	}
	if !completed.Valid && telemetry.SoCPercent != nil && telemetry.SoCObservedAt != nil {
		soc, observedAt := *telemetry.SoCPercent, telemetry.SoCObservedAt.UTC()
		// Equal timestamps are deliberately ignored. The charger does not provide
		// a stable tie-breaker for different values at the same instant, so keeping
		// the first accepted observation prevents arrival order from changing truth.
		acceptSoC := !previousSoCObserved.Valid || observedAt.After(previousSoCObserved.Time)
		if acceptSoC {
			if initialSoC.Valid {
				_, err = tx.ExecContext(ctx, `UPDATE v1_transactions SET latest_soc_percent=$2::numeric/$3,soc_observed_at=$4,soc_sequence=soc_sequence+1,updated_at=NOW() WHERE hal_transaction_id=$1`, halID, int64(soc), v1SoCScale, observedAt)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE v1_transactions SET initial_soc_percent=$2::numeric/$3,latest_soc_percent=$2::numeric/$3,soc_observed_at=$4,soc_sequence=soc_sequence+1,updated_at=NOW() WHERE hal_transaction_id=$1`, halID, int64(soc), v1SoCScale, observedAt)
			}
			if err != nil {
				return nil, result, err
			}
			result.SoCAccepted = true
		}
	}
	current, err := s.getV1TransactionByID(ctx, txByQueryer{tx}, halID)
	if err != nil {
		return nil, result, err
	}
	if result.EnergyAccepted {
		// The transaction row was locked above. If the accepted meter value
		// reaches a limit, create/lock the STOP workflow before appending a fact
		// so this path retains transaction -> workflow -> facts ordering.
		if current.EnergyLimitWh != nil && *current.LatestMeterWh-current.MeterStartWh >= *current.EnergyLimitWh {
			initiator, reason := v1EnergyStopCause(current.EnergyLimitSource, current.LimitType)
			if _, _, err := s.ensureV1StopWorkflowTx(ctx, tx, current, initiator, reason, false); err != nil {
				return nil, result, err
			}
		}
		seq := current.MeterSequence
		if err := s.insertV1FactTx(ctx, tx, "transaction.meter", halID, &seq, *current.MeterObservedAt, v1MeterFact(current)); err != nil {
			return nil, result, err
		}
	}
	if result.SoCAccepted {
		seq := current.SoCSequence
		if err := s.insertV1FactTx(ctx, tx, "transaction.soc", halID, &seq, *current.SoCObservedAt, v1SoCFact(current)); err != nil {
			return nil, result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, result, err
	}
	return current, result, nil
}

func v1EnergyStopCause(source, legacyLimitType string) (string, string) {
	if source == "CUSTOMER_MONEY" || (source == "" && legacyLimitType == "MONEY") {
		return "MONEY_LIMIT", "money_limit_reached"
	}
	if source == "WALLET" || (source == "" && legacyLimitType == "AUTO") {
		return "WALLET_LIMIT", "wallet_limit_reached"
	}
	return "ENERGY_LIMIT", "energy_limit_reached"
}

func (s *PostgresStore) UpdateV1Meter(ctx context.Context, halID string, ocppID, meterWh int64, observedAt time.Time) (*V1Transaction, error) {
	t, err := s.GetV1Transaction(ctx, halID)
	if err != nil {
		return nil, err
	}
	if t.OCPPTransactionID != ocppID {
		return nil, ErrV1TransactionNotFound
	}
	updated, _, err := s.UpdateV1TelemetryForOCPP(ctx, t.ChargerOCPPIdentity, ocppID, V1MeterTelemetry{EnergyWh: &meterWh, EnergyObservedAt: &observedAt})
	return updated, err
}

// DefaultV1StopRejectRetryAfter is how long an automatic stop condition (a
// meter cap or the duration deadline) waits after a charger's Rejected reply
// before it re-arms the stop (owner decision 2026-12-09, follow-up 1.3b).
const DefaultV1StopRejectRetryAfter = 60 * time.Second

// V1StopAutoRetryMaxAttempts bounds the RemoteStop sends, counting the first,
// that automatic stop conditions may cause. An explicit CMS stop request is
// a deliberate action and is not bounded by it.
const V1StopAutoRetryMaxAttempts = 5

// V1StopRearmedAfterRejectionDetail marks a workflow returned to PERSISTED
// after the charger rejected an earlier RemoteStop.
const V1StopRearmedAfterRejectionDetail = "re-armed after charger rejection"

// SetStopRejectRetryAfter overrides how long automatic stop conditions wait
// after a rejection. Production keeps the default; a non-positive value is
// ignored.
func (s *PostgresStore) SetStopRejectRetryAfter(d time.Duration) {
	if d > 0 {
		s.stopRejectRetryAfter = d
	}
}

func (s *PostgresStore) v1StopRejectRetryAfter() time.Duration {
	if s.stopRejectRetryAfter > 0 {
		return s.stopRejectRetryAfter
	}
	return DefaultV1StopRejectRetryAfter
}

// ensureV1StopWorkflowTx returns the transaction's one stop workflow, creating
// it when absent. A workflow the charger answered with Rejected is returned
// to PERSISTED so the ordinary state-gated claim sends RemoteStop again with
// the same OCPP transaction ID: at once for an explicit CMS stop request, and
// for an automatic condition only once the rejection is older than the retry
// delay and fewer than V1StopAutoRetryMaxAttempts sends were made. Earlier
// CMS commands keep their own OCPP_REJECTED answer. A rejection that follows
// an earlier Accepted is never retried automatically: the charger then no
// longer knows the transaction, so another send cannot help.
func (s *PostgresStore) ensureV1StopWorkflowTx(ctx context.Context, tx *sql.Tx, t *V1Transaction, initiator, reason string, explicit bool) (*V1StopWorkflow, bool, error) {
	// Callers must hold the transaction row lock before this second workflow
	// lock. That invariant prevents the RemoteStop-acceptance path and the
	// charger StopTransaction path from taking their shared rows in reverse.
	workflow := &V1StopWorkflow{}
	err := tx.QueryRowContext(ctx, `SELECT hal_transaction_id::text,requested_stop_initiator,requested_stop_reason,state,delivery_attempts,COALESCE(last_ocpp_result,''),COALESCE(last_error_category,''),COALESCE(last_error_detail,''),created_at,updated_at,completed_at FROM v1_stop_workflows WHERE hal_transaction_id=$1 FOR UPDATE`, t.HALTransactionID).Scan(&workflow.HALTransactionID, &workflow.RequestedStopInitiator, &workflow.RequestedStopReason, &workflow.State, &workflow.DeliveryAttempts, &workflow.LastOCPPResult, &workflow.LastErrorCategory, &workflow.LastErrorDetail, &workflow.CreatedAt, &workflow.UpdatedAt, &workflow.CompletedAt)
	if err == nil {
		if workflow.State != "OCPP_REJECTED" || t.CompletedAt != nil {
			return workflow, false, nil
		}
		return s.rearmRejectedV1StopTx(ctx, tx, workflow, explicit)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	if t.CompletedAt != nil {
		return nil, false, ErrV1TransactionNotFound
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO v1_stop_workflows (hal_transaction_id,requested_stop_initiator,requested_stop_reason,state) VALUES ($1,$2,$3,'PERSISTED')`, t.HALTransactionID, initiator, reason)
	if err != nil {
		return nil, false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE v1_transactions SET stop_state='PERSISTED',requested_stop_initiator=$2,requested_stop_reason=$3,updated_at=NOW() WHERE hal_transaction_id=$1`, t.HALTransactionID, initiator, reason)
	if err != nil {
		return nil, false, err
	}
	return &V1StopWorkflow{HALTransactionID: t.HALTransactionID, RequestedStopInitiator: initiator, RequestedStopReason: reason, State: "PERSISTED"}, true, nil
}

// rearmRejectedV1StopTx runs under the caller's transaction and workflow row
// locks. The age and attempt guards are evaluated in SQL on the database clock
// that wrote updated_at.
func (s *PostgresStore) rearmRejectedV1StopTx(ctx context.Context, tx *sql.Tx, workflow *V1StopWorkflow, explicit bool) (*V1StopWorkflow, bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='PERSISTED',last_error_category='rearmed',last_error_detail=$2,claimed_until=NULL,updated_at=NOW() WHERE hal_transaction_id=$1 AND state='OCPP_REJECTED' AND ($3 OR (accepted_at IS NULL AND delivery_attempts < $4 AND updated_at <= NOW() - make_interval(secs => $5)))`, workflow.HALTransactionID, V1StopRearmedAfterRejectionDetail, explicit, V1StopAutoRetryMaxAttempts, s.v1StopRejectRetryAfter().Seconds())
	if err != nil {
		return nil, false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if count != 1 {
		return workflow, false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE v1_transactions SET stop_state='PERSISTED',updated_at=NOW() WHERE hal_transaction_id=$1 AND completed_at IS NULL`, workflow.HALTransactionID); err != nil {
		return nil, false, err
	}
	rearmed := *workflow
	rearmed.State, rearmed.LastErrorCategory, rearmed.LastErrorDetail, rearmed.Rearmed = "PERSISTED", "rearmed", V1StopRearmedAfterRejectionDetail, true
	return &rearmed, false, nil
}

func (s *PostgresStore) EnsureV1StopWorkflow(ctx context.Context, halID, initiator, reason string) (*V1StopWorkflow, bool, error) {
	var workflow *V1StopWorkflow
	var created bool
	err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
		if err != nil {
			return err
		}
		workflow, created, err = s.ensureV1StopWorkflowTx(ctx, tx, rows.Transaction, initiator, reason, false)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return workflow, created, nil
}

func (s *PostgresStore) RequestV1Stop(ctx context.Context, halID, initiator, reason string) (*V1Transaction, bool, error) {
	_, created, err := s.EnsureV1StopWorkflow(ctx, halID, initiator, reason)
	if err != nil {
		return nil, false, err
	}
	t, err := s.GetV1Transaction(ctx, halID)
	return t, created, err
}

func (s *PostgresStore) GetV1StopWorkflow(ctx context.Context, halID string) (*V1StopWorkflow, error) {
	w := &V1StopWorkflow{}
	var completed sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT hal_transaction_id::text,requested_stop_initiator,requested_stop_reason,state,delivery_attempts,COALESCE(last_ocpp_result,''),COALESCE(last_error_category,''),COALESCE(last_error_detail,''),created_at,updated_at,completed_at FROM v1_stop_workflows WHERE hal_transaction_id=$1`, halID).Scan(&w.HALTransactionID, &w.RequestedStopInitiator, &w.RequestedStopReason, &w.State, &w.DeliveryAttempts, &w.LastOCPPResult, &w.LastErrorCategory, &w.LastErrorDetail, &w.CreatedAt, &w.UpdatedAt, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrV1TransactionNotFound
	}
	if err != nil {
		return nil, err
	}
	if completed.Valid {
		w.CompletedAt = &completed.Time
	}
	return w, nil
}

func (s *PostgresStore) ClaimV1StopDelivery(ctx context.Context, halID string) (*V1StopWorkflow, bool, error) {
	claimed := false
	err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
		claimed = false
		rows, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
		if err != nil {
			return err
		}
		if rows.Transaction.CompletedAt != nil || rows.Workflow == nil || rows.Workflow.State != "PERSISTED" {
			return nil
		}
		result, err := tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='PENDING_DELIVERY',claimed_until=NOW()+INTERVAL '30 seconds',updated_at=NOW() WHERE hal_transaction_id=$1 AND state='PERSISTED'`, halID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		claimed = count == 1
		return err
	})
	if err != nil {
		return nil, false, err
	}
	workflow, err := s.GetV1StopWorkflow(ctx, halID)
	return workflow, claimed, err
}

func (s *PostgresStore) BeginV1StopDelivery(ctx context.Context, halID string) (*V1StopWorkflow, error) {
	err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
		if err != nil {
			return err
		}
		if rows.Transaction.CompletedAt != nil || rows.Workflow == nil || rows.Workflow.State != "PENDING_DELIVERY" {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='DELIVERY_ATTEMPTED',delivery_attempts=delivery_attempts+1,claimed_until=NOW()+INTERVAL '2 minutes',updated_at=NOW() WHERE hal_transaction_id=$1 AND state='PENDING_DELIVERY'`, halID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetV1StopWorkflow(ctx, halID)
}

func (s *PostgresStore) MarkV1StopDelivery(ctx context.Context, halID, status, result, detail string) (*V1StopWorkflow, error) {
	state, category := "DELIVERY_ATTEMPTED", ""
	switch status {
	case "Accepted":
		state = "OCPP_ACCEPTED"
	case "Rejected":
		state = "OCPP_REJECTED"
		category = "ocpp"
	case "AMBIGUOUS":
		state = "AMBIGUOUS"
		category = "delivery"
	}
	err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
		if err != nil {
			return err
		}
		if rows.Transaction.CompletedAt != nil || rows.Workflow == nil || rows.Workflow.State == "COMPLETED" || rows.Workflow.State == "SUPERSEDED" {
			return nil
		}
		if _, err = tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state=$2,last_ocpp_result=$3,last_error_category=$4,last_error_detail=$5,claimed_until=NULL,updated_at=NOW() WHERE hal_transaction_id=$1 AND state NOT IN ('COMPLETED','SUPERSEDED')`, halID, state, nullString(result), nullString(category), nullString(detail)); err != nil {
			return err
		}
		if state == "OCPP_ACCEPTED" {
			// The meter the charger had reached when it promised to stop. The
			// first acceptance is kept; every acceptance restarts the watch.
			meterWh := rows.Transaction.MeterStartWh
			if rows.Transaction.LatestMeterWh != nil {
				meterWh = *rows.Transaction.LatestMeterWh
			}
			if _, err = tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET accepted_at=COALESCE(accepted_at,NOW()),accepted_meter_wh=COALESCE(accepted_meter_wh,$2),watch_meter_wh=$2 WHERE hal_transaction_id=$1`, halID, meterWh); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE v1_transactions SET stop_state=$2,updated_at=NOW() WHERE hal_transaction_id=$1 AND completed_at IS NULL`, halID, state); err != nil {
			return err
		}
		commandRows, err := tx.QueryContext(ctx, `UPDATE v1_remote_commands SET state=$2,last_ocpp_result=$3,last_error_category=$4,last_error_detail=$5,claimed_until=NULL,updated_at=NOW() WHERE stop_workflow_transaction_id=$1 AND kind='STOP' AND state NOT IN ('SUPERSEDED','MATERIALIZED','OCPP_REJECTED') RETURNING cms_command_id::text`, halID, state, nullString(result), nullString(category), nullString(detail))
		if err != nil {
			return err
		}
		var commandIDs []string
		for commandRows.Next() {
			var id string
			if err := commandRows.Scan(&id); err != nil {
				return err
			}
			commandIDs = append(commandIDs, id)
		}
		if err := commandRows.Err(); err != nil {
			commandRows.Close()
			return err
		}
		commandRows.Close()
		return s.insertV1StopCommandFactsTx(ctx, tx, halID, commandIDs)
	})
	if err != nil {
		return nil, err
	}
	return s.GetV1StopWorkflow(ctx, halID)
}

// insertV1StopCommandFactsTx appends one command.updated fact per STOP
// command. Once the charger has accepted the stop, each fact also carries
// stop_accepted_at and stop_accepted_meter_wh: the first acceptance, which
// the CMS uses as the billing limit if the charger then ignores the stop.
func (s *PostgresStore) insertV1StopCommandFactsTx(ctx context.Context, tx *sql.Tx, halID string, commandIDs []string) error {
	if len(commandIDs) == 0 {
		return nil
	}
	var acceptedAt sql.NullTime
	var acceptedMeter sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT accepted_at,accepted_meter_wh FROM v1_stop_workflows WHERE hal_transaction_id=$1`, halID).Scan(&acceptedAt, &acceptedMeter); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, commandID := range commandIDs {
		command, err := s.getV1CommandWith(ctx, txByQueryer{tx}, commandID)
		if err != nil {
			return err
		}
		payload := v1CommandFact(command)
		if acceptedAt.Valid && acceptedMeter.Valid {
			payload["stop_accepted_at"] = acceptedAt.Time.UTC()
			payload["stop_accepted_meter_wh"] = acceptedMeter.Int64
		}
		if err := s.insertV1FactTx(ctx, tx, "command.updated", command.HALCommandID, nil, command.UpdatedAt, payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) RecoverV1CommandDelivery(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE v1_remote_commands SET state='PERSISTED',claimed_until=NULL,updated_at=NOW() WHERE kind='START' AND state='PENDING_DELIVERY'`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE v1_remote_commands SET state='AMBIGUOUS',last_error_category='recovery',last_error_detail='process interruption after durable delivery attempt',claimed_until=NULL,updated_at=NOW() WHERE kind='START' AND state='DELIVERY_ATTEMPTED'`)
	return err
}

func (s *PostgresStore) RecoverV1StopDelivery(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='PERSISTED',claimed_until=NULL,updated_at=NOW() WHERE state='PENDING_DELIVERY'`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='AMBIGUOUS',last_error_category='recovery',last_error_detail='process interruption after durable delivery attempt',claimed_until=NULL,updated_at=NOW() WHERE state='DELIVERY_ATTEMPTED'`)
	return err
}

// ListV1DispatchableStops returns only durable workflows whose delivery is
// proven not to have crossed the OCPP network boundary.
func (s *PostgresStore) ListV1DispatchableStops(ctx context.Context, limit int) ([]*V1StopWorkflow, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT w.hal_transaction_id::text,w.requested_stop_initiator,w.requested_stop_reason,w.state,w.delivery_attempts,COALESCE(w.last_ocpp_result,''),COALESCE(w.last_error_category,''),COALESCE(w.last_error_detail,''),w.created_at,w.updated_at,w.completed_at FROM v1_stop_workflows w JOIN v1_transactions t ON t.hal_transaction_id=w.hal_transaction_id WHERE w.state='PERSISTED' AND t.completed_at IS NULL ORDER BY w.created_at,w.hal_transaction_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	workflows := make([]*V1StopWorkflow, 0)
	for rows.Next() {
		workflow := &V1StopWorkflow{}
		var completed sql.NullTime
		if err := rows.Scan(&workflow.HALTransactionID, &workflow.RequestedStopInitiator, &workflow.RequestedStopReason, &workflow.State, &workflow.DeliveryAttempts, &workflow.LastOCPPResult, &workflow.LastErrorCategory, &workflow.LastErrorDetail, &workflow.CreatedAt, &workflow.UpdatedAt, &completed); err != nil {
			return nil, err
		}
		if completed.Valid {
			workflow.CompletedAt = &completed.Time
		}
		workflows = append(workflows, workflow)
	}
	return workflows, rows.Err()
}

// v1StopRearmCandidate is the guard shared by the candidate scan and the
// locked re-check. A workflow is re-armed only when its ambiguity predates the
// charger's current connection, its transaction is still open, its delivery
// budget is not spent, and no later transaction exists on the same connector
// (the charger cannot still be running an older one there).
const v1StopRearmCandidate = `w.state='AMBIGUOUS' AND t.completed_at IS NULL AND t.charger_ocpp_identity=$1 AND w.updated_at < $2 AND w.delivery_attempts < $3 AND NOT EXISTS (SELECT 1 FROM v1_transactions n WHERE n.charger_ocpp_identity=t.charger_ocpp_identity AND n.ocpp_connector_number=t.ocpp_connector_number AND n.hal_transaction_id<>t.hal_transaction_id AND n.created_at > t.created_at)`

// RearmV1AmbiguousStops returns AMBIGUOUS stop workflows of one charger to
// PERSISTED after that charger reconnected (ADR: owner-approved HAL exception
// 2026-12-07). The ordinary state-gated claim still owns the physical send, and
// the same OCPP transaction ID is sent again. Start commands and charger
// operations are never re-armed.
func (s *PostgresStore) RearmV1AmbiguousStops(ctx context.Context, chargerOCPPIdentity string, connectedAt time.Time, maxAttempts, limit int) ([]*V1StopWorkflow, error) {
	if limit <= 0 || maxAttempts <= 0 || chargerOCPPIdentity == "" || connectedAt.IsZero() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT w.hal_transaction_id::text FROM v1_stop_workflows w JOIN v1_transactions t ON t.hal_transaction_id=w.hal_transaction_id WHERE `+v1StopRearmCandidate+` ORDER BY w.updated_at,w.hal_transaction_id LIMIT $4`, chargerOCPPIdentity, connectedAt, maxAttempts, limit)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rearmed := make([]*V1StopWorkflow, 0, len(candidates))
	for _, halID := range candidates {
		changed := false
		err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
			changed = false
			// Same lock order as every other stop path: transaction, then workflow.
			locked, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
			if err != nil {
				return err
			}
			if locked.Transaction.CompletedAt != nil || locked.Workflow == nil || locked.Workflow.State != "AMBIGUOUS" {
				return nil
			}
			var eligible bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM v1_stop_workflows w JOIN v1_transactions t ON t.hal_transaction_id=w.hal_transaction_id WHERE w.hal_transaction_id=$4 AND `+v1StopRearmCandidate+`)`, chargerOCPPIdentity, connectedAt, maxAttempts, halID).Scan(&eligible); err != nil || !eligible {
				return err
			}
			const detail = "re-armed after charger reconnect"
			if _, err := tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='PERSISTED',last_error_category='rearmed',last_error_detail=$2,claimed_until=NULL,updated_at=NOW() WHERE hal_transaction_id=$1 AND state='AMBIGUOUS'`, halID, detail); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE v1_transactions SET stop_state='PERSISTED',updated_at=NOW() WHERE hal_transaction_id=$1 AND completed_at IS NULL`, halID); err != nil {
				return err
			}
			commandRows, err := tx.QueryContext(ctx, `UPDATE v1_remote_commands SET state='PERSISTED',last_error_category='rearmed',last_error_detail=$2,claimed_until=NULL,updated_at=NOW() WHERE stop_workflow_transaction_id=$1 AND kind='STOP' AND state='AMBIGUOUS' RETURNING cms_command_id::text`, halID, detail)
			if err != nil {
				return err
			}
			var commandIDs []string
			for commandRows.Next() {
				var id string
				if err := commandRows.Scan(&id); err != nil {
					commandRows.Close()
					return err
				}
				commandIDs = append(commandIDs, id)
			}
			if err := commandRows.Err(); err != nil {
				commandRows.Close()
				return err
			}
			commandRows.Close()
			for _, commandID := range commandIDs {
				command, err := s.getV1CommandWith(ctx, txByQueryer{tx}, commandID)
				if err != nil {
					return err
				}
				if err := s.insertV1FactTx(ctx, tx, "command.updated", command.HALCommandID, nil, command.UpdatedAt, v1CommandFact(command)); err != nil {
					return err
				}
			}
			changed = true
			return nil
		})
		if err != nil {
			return rearmed, err
		}
		if !changed {
			continue
		}
		workflow, err := s.GetV1StopWorkflow(ctx, halID)
		if err != nil {
			return rearmed, err
		}
		rearmed = append(rearmed, workflow)
	}
	return rearmed, nil
}

func (s *PostgresStore) ListV1OverdueTransactions(ctx context.Context, now time.Time, limit int) ([]*V1Transaction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hal_transaction_id::text FROM v1_transactions WHERE completed_at IS NULL AND stop_deadline_at IS NOT NULL AND stop_deadline_at <= $1 ORDER BY stop_deadline_at LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*V1Transaction
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		t, err := s.GetV1Transaction(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CompleteV1Transaction(ctx context.Context, halID string, meterStopWh int64, ocppReason string, completedAt, observedAt time.Time) (*V1Transaction, error) {
	var completed *V1Transaction
	err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
		if err != nil {
			return err
		}
		transaction := rows.Transaction
		if transaction.CompletedAt != nil {
			expectedRaw := transaction.MeterStopWh
			if transaction.RawMeterStopWh != nil {
				expectedRaw = transaction.RawMeterStopWh
			}
			if expectedRaw == nil || *expectedRaw != meterStopWh || transaction.OCPPStopReason != ocppReason || !transaction.CompletedAt.Equal(completedAt) {
				return ErrV1InvalidEvidence
			}
			completed = transaction
			return nil
		}
		if completedAt.Before(transaction.ActualStartedAt) || observedAt.Before(transaction.ObservedStartedAt) || !plausibleV1ProtocolTime(completedAt, observedAt) {
			return ErrV1InvalidEvidence
		}
		if transaction.MeterObservedAt != nil && transaction.MeterObservedAt.After(completedAt) && transaction.LatestMeterWh != nil && meterStopWh < *transaction.LatestMeterWh {
			// A protocol sample timestamped after the supplied stop cannot explain
			// rounding normalization. Do not let charger clock ordering hide a
			// non-monotonic authoritative projection.
			return ErrV1InvalidEvidence
		}
		classification, classifyErr := classifyV1MeterEvidence(transaction.MeterStartWh, transaction.LatestMeterWh, meterStopWh)
		if classifyErr != nil {
			return ErrV1InvalidEvidence
		}
		effectiveStopWh := classification.EffectiveWh
		meterObservedAt := completedAt
		if transaction.MeterObservedAt != nil && meterObservedAt.Before(*transaction.MeterObservedAt) {
			meterObservedAt = *transaction.MeterObservedAt
		}
		if _, err = tx.ExecContext(ctx, `UPDATE v1_transactions SET meter_stop_wh=$2,raw_meter_stop_wh=$3,meter_stop_adjustment_wh=$4,meter_stop_evidence=$5,latest_meter_wh=$2,meter_observed_at=$6,ocpp_stop_reason=$7,completed_at=$8,observed_completed_at=$9,stop_state='COMPLETED',updated_at=NOW() WHERE hal_transaction_id=$1`, halID, effectiveStopWh, meterStopWh, classification.AdjustmentWh, classification.Class, meterObservedAt, nullString(ocppReason), completedAt, observedAt); err != nil {
			return err
		}
		if rows.Workflow != nil {
			if _, err = tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='COMPLETED',completed_at=$2,claimed_until=NULL,updated_at=NOW() WHERE hal_transaction_id=$1 AND state <> 'COMPLETED'`, halID, completedAt); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE v1_remote_commands SET state='SUPERSEDED',updated_at=NOW() WHERE stop_workflow_transaction_id=$1 AND state NOT IN ('SUPERSEDED','MATERIALIZED')`, halID); err != nil {
			return err
		}
		completed, err = s.getV1TransactionByID(ctx, txByQueryer{tx}, halID)
		if err != nil {
			return err
		}
		command, err := s.getV1CompletionCommandTx(ctx, tx, halID)
		if err != nil {
			return err
		}
		return s.insertV1FactTx(ctx, tx, "transaction.completed", halID, nil, observedAt, v1CompletedFact(completed, command))
	})
	if err != nil {
		return nil, err
	}
	return completed, nil
}

func (s *PostgresStore) getV1CompletionCommandTx(ctx context.Context, tx *sql.Tx, halTransactionID string) (*V1RemoteCommand, error) {
	var cmsCommandID string
	err := tx.QueryRowContext(ctx, `SELECT cms_command_id::text FROM v1_remote_commands WHERE kind='STOP' AND stop_workflow_transaction_id=$1 ORDER BY created_at,id LIMIT 1`, halTransactionID).Scan(&cmsCommandID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.getV1CommandWith(ctx, txByQueryer{tx}, cmsCommandID)
}

func (s *PostgresStore) ClaimV1Facts(ctx context.Context, now time.Time, limit int) ([]V1Fact, error) {
	if limit < 1 {
		return nil, nil
	}
	claimToken, err := NewSecureUUIDString()
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `WITH due AS (SELECT fact_id FROM v1_fact_outbox WHERE ((status IN ('PENDING','RETRY') AND next_retry_at <= $1) OR (status='DELIVERING' AND claimed_until < $1)) AND (claimed_until IS NULL OR claimed_until < $1) ORDER BY next_retry_at,created_at FOR UPDATE SKIP LOCKED LIMIT $2) UPDATE v1_fact_outbox f SET status='DELIVERING',claimed_until=$1+INTERVAL '30 seconds',claim_token=$3::uuid FROM due WHERE f.fact_id=due.fact_id RETURNING f.fact_id::text,f.fact_type,f.schema_version,f.occurred_at,f.producer,f.content_digest,f.payload::text,f.status,f.retries,f.next_retry_at,f.claimed_until,f.claim_token::text,f.delivery_status_code,COALESCE(f.last_error,'')`, now, limit, claimToken)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []V1Fact
	for rows.Next() {
		var f V1Fact
		var claim sql.NullTime
		var status sql.NullInt64
		if err := rows.Scan(&f.FactID, &f.FactType, &f.SchemaVersion, &f.OccurredAt, &f.Producer, &f.ContentSHA256, &f.Payload, &f.Status, &f.Retries, &f.NextRetryAt, &claim, &f.ClaimToken, &status, &f.LastError); err != nil {
			return nil, err
		}
		f.OccurredAt = normalizeV1FactOccurredAt(f.OccurredAt)
		if claim.Valid {
			f.ClaimedUntil = &claim.Time
		}
		if status.Valid {
			v := int(status.Int64)
			f.DeliveryStatus = &v
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) MarkV1FactDelivery(ctx context.Context, factID, claimToken string, statusCode int, success, terminal bool, detail string, next time.Time) error {
	state := "RETRY"
	if success {
		state = "DELIVERED"
	}
	if terminal {
		state = "RECONCILIATION_REQUIRED"
	}
	result, err := s.db.ExecContext(ctx, `UPDATE v1_fact_outbox SET status=$2,retries=CASE WHEN $2='DELIVERED' THEN retries ELSE retries+1 END,next_retry_at=$3,claimed_until=NULL,claim_token=NULL,delivery_status_code=$4,last_error=$5,sent_at=CASE WHEN $2='DELIVERED' THEN NOW() ELSE sent_at END WHERE fact_id=$1 AND status='DELIVERING' AND claim_token=$6::uuid`, factID, state, next, statusCode, nullString(detail), claimToken)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrV1FactClaimLost
	}
	return nil
}

// RequeueV1Fact transitions only a terminal/reconciliation fact back to
// PENDING. The immutable fact row, ID, payload and content digest remain the
// same; the separate audit row preserves the prior receiver evidence.
func (s *PostgresStore) RequeueV1Fact(ctx context.Context, factID, correlationID string) error {
	auditID, err := NewSecureUUIDString()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status, previousError string
	err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(last_error,'') FROM v1_fact_outbox WHERE fact_id=$1 FOR UPDATE`, factID).Scan(&status, &previousError)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrV1FactNotFound
	}
	if err != nil {
		return err
	}
	if status != "RECONCILIATION_REQUIRED" {
		return ErrV1FactNotReconciliable
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO v1_fact_reconciliation_audit (id,fact_id,correlation_id,previous_status,previous_error) VALUES ($1,$2,$3,$4,$5)`, auditID, factID, correlationID, status, nullString(previousError)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE v1_fact_outbox SET status='PENDING',claimed_until=NULL,claim_token=NULL,next_retry_at=NOW(),last_error='manual reconciliation requeue requested' WHERE fact_id=$1`, factID); err != nil {
		return err
	}
	return tx.Commit()
}
