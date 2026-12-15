package ocpp16hal

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/store"
)

const v1ChargerOperationRecoveryBatch = 100

const v1ChargerOperationFinalizationTimeout = 5 * time.Second

// defaultV1StopRearmGrace lets a reconnecting charger flush its queued
// StopTransaction before HAL re-sends a stop whose earlier delivery is unknown.
const defaultV1StopRearmGrace = 30 * time.Second

// v1StopRearmMaxAttempts bounds the physical RemoteStop sends of one workflow,
// counting the first one, so a flapping charger cannot cause a retry storm.
const v1StopRearmMaxAttempts = 5

const v1StopRearmBatch = 100

type v1ChargerOperationRecoveryStore interface {
	ClaimV1ChargerOperationDelivery(context.Context, string) (*store.V1ChargerOperation, bool, error)
	MarkV1ChargerOperationDelivery(context.Context, string, string, string, string) (*store.V1ChargerOperation, error)
	ListV1DispatchableChargerOperations(context.Context, string, int) ([]*store.V1ChargerOperation, error)
}

type v1ChargerOperationDispatcher interface {
	DispatchChargerOperation(context.Context, *store.V1ChargerOperation) (string, *core.GetConfigurationConfirmation, error)
}

// dispatchClaimedV1ChargerOperation is the one state-gated physical dispatch
// path for both HTTP acceptance and recovery. Its claim commits the possible
// delivery boundary before it can invoke OCPP. Finalization has a separate,
// shutdown-cancelled lifetime so a CMS request timeout cannot leave a known
// OCPP result in DELIVERY_ATTEMPTED. A finalization failure deliberately leaves
// that state for startup reconciliation instead of risking a second send.
func dispatchClaimedV1ChargerOperation(ctx, finalizationParent context.Context, operations v1ChargerOperationRecoveryStore, dispatcher v1ChargerOperationDispatcher, cmsOperationID string) (*store.V1ChargerOperation, *core.GetConfigurationConfirmation, bool, error) {
	op, claimed, err := operations.ClaimV1ChargerOperationDelivery(ctx, cmsOperationID)
	if err != nil || !claimed {
		return op, nil, false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	result, configuration, dispatchErr := dispatcher.DispatchChargerOperation(callCtx, op)
	state, category := "OCPP_CONFIRMED", ""
	if dispatchErr != nil {
		state, category, result, configuration = "RECONCILIATION_REQUIRED", "delivery_ambiguous", "", nil
	}
	finalizationCtx, finalizationCancel := context.WithTimeout(finalizationParent, v1ChargerOperationFinalizationTimeout)
	defer finalizationCancel()
	completed, err := operations.MarkV1ChargerOperationDelivery(finalizationCtx, cmsOperationID, state, result, category)
	return completed, configuration, true, err
}

// recoverDispatchableV1ChargerOperations drains a bounded durable batch. The
// connection predicate keeps an offline charger in PERSISTED, which is still
// definitely unattempted and can be retried when it reconnects. Per-row
// failures are isolated so one poison row cannot block unrelated operations.
func recoverDispatchableV1ChargerOperations(ctx, finalizationParent context.Context, operations v1ChargerOperationRecoveryStore, dispatcher v1ChargerOperationDispatcher, chargerOCPPIdentity string, connected func(*store.V1ChargerOperation) bool, logger *slog.Logger) error {
	pending, err := operations.ListV1DispatchableChargerOperations(ctx, chargerOCPPIdentity, v1ChargerOperationRecoveryBatch)
	if err != nil {
		return err
	}
	for _, operation := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !connected(operation) {
			continue
		}
		if _, _, _, err := dispatchClaimedV1ChargerOperation(ctx, finalizationParent, operations, dispatcher, operation.CMSOperationID); err != nil && logger != nil {
			logger.Warn("failed to recover persisted charger operation", "cms_operation_id", operation.CMSOperationID, "error", err)
		}
	}
	return nil
}

// DispatchV1ChargerOperation makes a persisted CPO operation eligible for its
// single physical dispatch only while this process has a current connection.
// The connection check is a preflight only; the durable claim remains the
// authority before the OCPP network boundary.
func (h *HAL) DispatchV1ChargerOperation(ctx context.Context, cmsOperationID string) (*store.V1ChargerOperation, *core.GetConfigurationConfirmation, bool, error) {
	if h == nil || h.v1Store == nil {
		return nil, nil, false, store.ErrV1OperationNotFound
	}
	op, err := h.v1Store.GetV1ChargerOperation(ctx, cmsOperationID)
	if err != nil {
		return nil, nil, false, err
	}
	if _, connected := h.connections.current(h.canonicalIdentity(op.ChargerOCPPIdentity)); !connected {
		return op, nil, false, nil
	}
	if traces, ok := h.v1Store.(store.V1TraceStore); ok && op.TraceID != "" {
		// Diagnostics are never allowed to alter physical-command safety.
		_, _ = traces.EnsureV1Trace(ctx, store.V1Trace{TraceID: op.TraceID, CPOID: op.CPOID, CMSChargerOperationID: op.CMSOperationID, HALChargerOperationID: op.HALOperationID, ChargerOCPPIdentity: op.ChargerOCPPIdentity, OCPPConnectorNumber: op.OCPPConnectorNumber})
	}
	return dispatchClaimedV1ChargerOperation(ctx, h.operationRecoveryCtx, h.v1Store, h, cmsOperationID)
}

// DispatchPendingV1ChargerOperations advances one connected charger per
// lifecycle-worker pass. Rotating across current connections keeps a pass
// bounded, eventually drains batches larger than the connection-triggered
// limit, and never polls an offline charger's PERSISTED rows.
func (h *HAL) DispatchPendingV1ChargerOperations(ctx context.Context) error {
	if h == nil || h.v1Store == nil {
		return nil
	}
	chargerOCPPIdentity, ok := h.nextV1ChargerOperationRecoveryIdentity()
	if !ok {
		return nil
	}
	return h.dispatchPendingV1ChargerOperationsForCharger(ctx, chargerOCPPIdentity)
}

func (h *HAL) dispatchPendingV1ChargerOperationsForCharger(ctx context.Context, chargerOCPPIdentity string) error {
	if h == nil || h.v1Store == nil {
		return nil
	}
	chargerOCPPIdentity = h.canonicalIdentity(chargerOCPPIdentity)
	return recoverDispatchableV1ChargerOperations(ctx, h.operationRecoveryCtx, h.v1Store, h, chargerOCPPIdentity, func(operation *store.V1ChargerOperation) bool {
		_, connected := h.connections.current(h.canonicalIdentity(operation.ChargerOCPPIdentity))
		return connected
	}, h.logger)
}

// DispatchV1Stop is the sole HAL-side RemoteStop dispatcher. The store claim
// and recorded DELIVERY_ATTEMPTED state prevent a second worker from guessing
// that it may safely send the same OCPP command after a crash.
func (h *HAL) DispatchV1Stop(ctx context.Context, halTransactionID string) (*store.V1StopWorkflow, error) {
	if h.v1Store == nil {
		return nil, store.ErrV1TransactionNotFound
	}
	workflow, claimed, err := h.v1Store.ClaimV1StopDelivery(ctx, halTransactionID)
	if err != nil || !claimed {
		return workflow, err
	}
	if _, err = h.v1Store.BeginV1StopDelivery(ctx, halTransactionID); err != nil {
		return nil, err
	}
	transaction, err := h.v1Store.GetV1Transaction(ctx, halTransactionID)
	if err != nil {
		return nil, err
	}
	if transaction.CompletedAt != nil {
		return h.v1Store.MarkV1StopDelivery(ctx, halTransactionID, "AMBIGUOUS", "", "transaction completed before dispatch")
	}
	h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "CHARGER", Category: "OCPP_CALL", Protocol: "OCPP1.6", Phase: "STOPPING", Summary: "RemoteStopTransaction", OccurredAt: time.Now().UTC(), Data: map[string]any{"action": "RemoteStopTransaction", "transaction_id": transaction.OCPPTransactionID}})
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	status, callErr := h.RemoteStopTransaction(callCtx, transaction.ChargerOCPPIdentity, int(transaction.OCPPTransactionID))
	if callErr != nil {
		return h.v1Store.MarkV1StopDelivery(ctx, halTransactionID, "AMBIGUOUS", "", "remote stop result unavailable")
	}
	h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "CHARGER", Target: "HAL", Category: "OCPP_CALL", Protocol: "OCPP1.6", Phase: "STOPPING", Summary: "RemoteStopTransaction confirmation: " + status, OccurredAt: time.Now().UTC(), Data: map[string]any{"action": "RemoteStopTransaction", "result": status, "transaction_id": transaction.OCPPTransactionID}})
	return h.v1Store.MarkV1StopDelivery(ctx, halTransactionID, status, status, "")
}

// RecoverV1Lifecycle restores only proven pre-network work. Every durable
// DELIVERY_ATTEMPTED marker becomes an explicit ambiguous/reconciliation state
// because the wire outcome cannot be reconstructed safely.
func (h *HAL) RecoverV1Lifecycle(ctx context.Context) error {
	if h.v1Store == nil {
		return nil
	}
	if err := h.v1Store.RecoverV1CommandDelivery(ctx); err != nil {
		return err
	}
	if err := h.v1Store.RecoverV1StopDelivery(ctx); err != nil {
		return err
	}
	if err := h.v1Store.RecoverV1ChargerOperationDelivery(ctx); err != nil {
		return err
	}
	if err := h.DispatchPendingV1Stops(ctx); err != nil {
		return err
	}
	return h.EnforceV1Deadlines(ctx)
}

// DispatchPendingV1Stops drains only PERSISTED workflows. It never replays a
// workflow that might already have crossed the OCPP network boundary.
func (h *HAL) DispatchPendingV1Stops(ctx context.Context) error {
	if h.v1Store == nil {
		return nil
	}
	workflows, err := h.v1Store.ListV1DispatchableStops(ctx, 100)
	if err != nil {
		return err
	}
	for _, workflow := range workflows {
		if _, err := h.DispatchV1Stop(ctx, workflow.HALTransactionID); err != nil && !errors.Is(err, store.ErrV1DeliveryNotReady) {
			h.logger.Warn("failed to dispatch persisted v1 stop", "hal_transaction_id", workflow.HALTransactionID, "error", err)
		}
	}
	return nil
}

func (h *HAL) EnforceV1Deadlines(ctx context.Context) error {
	if h.v1Store == nil {
		return nil
	}
	h.retryRuntimeProjections(ctx)
	h.rearmAmbiguousV1Stops(ctx)
	h.watchAcceptedV1Stops(ctx)
	transactions, err := h.v1Store.ListV1OverdueTransactions(ctx, time.Now().UTC(), 100)
	if err != nil {
		return err
	}
	for _, transaction := range transactions {
		initiator, reason := v1DeadlineStopCause(transaction.DurationLimitSource, transaction.LimitType)
		workflow, created, err := h.v1Store.EnsureV1StopWorkflow(ctx, transaction.HALTransactionID, initiator, reason)
		if err != nil {
			return err
		}
		if created {
			h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "LIFECYCLE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "Automatic stop condition reached", OccurredAt: time.Now().UTC(), Data: map[string]any{"reason": reason}})
		}
		if workflow != nil && workflow.Rearmed {
			h.recordV1StopRearmedAfterRejection(workflow)
		}
		if _, err := h.DispatchV1Stop(ctx, transaction.HALTransactionID); err != nil && !errors.Is(err, store.ErrV1DeliveryNotReady) {
			h.logger.Warn("failed to dispatch overdue v1 stop", "hal_transaction_id", transaction.HALTransactionID, "error", err)
		}
	}
	return h.DispatchPendingV1Stops(ctx)
}

// SetStopRearmGrace overrides how long a charger must stay connected before
// its AMBIGUOUS stops are re-armed. Production keeps the 30-second default; a
// non-positive value is ignored.
func (h *HAL) SetStopRearmGrace(grace time.Duration) {
	if grace > 0 {
		h.stopRearmGrace = grace
	}
}

// SetStopIgnoredWatch turns on the re-send of accepted stops that a charger
// ignores (it keeps charging). Off by default; when off, an accepted stop is
// never sent again, as before.
func (h *HAL) SetStopIgnoredWatch(enabled bool) {
	h.stopIgnoredWatch = enabled
}

// SetStopIgnoredWatchTiming overrides the waits for tests. Production keeps
// the store defaults (90 s first, 60 s between re-sends); a non-positive
// value is ignored.
func (h *HAL) SetStopIgnoredWatchTiming(firstWait, resendGap time.Duration) {
	if firstWait > 0 {
		h.stopIgnoredWatchConfig.FirstWait = firstWait
	}
	if resendGap > 0 {
		h.stopIgnoredWatchConfig.ResendGap = resendGap
	}
}

// watchAcceptedV1Stops re-sends accepted stops whose charger keeps charging
// and marks them ignored after the last re-send. Re-sent workflows are
// PERSISTED again and go out through DispatchPendingV1Stops in the same pass.
func (h *HAL) watchAcceptedV1Stops(ctx context.Context) {
	if h == nil || h.v1Store == nil || !h.stopIgnoredWatch {
		return
	}
	actions, err := h.v1Store.WatchV1AcceptedStops(ctx, h.stopIgnoredWatchConfig)
	for _, action := range actions {
		data := map[string]any{"accepted_meter_wh": action.AcceptedMeter, "latest_meter_wh": action.LatestMeter, "resends": action.IgnoredResends}
		if action.Resent {
			h.logger.Warn("re-sending v1 stop: charger accepted it but keeps charging", "hal_transaction_id", action.HALTransactionID, "resend", action.IgnoredResends, "accepted_meter_wh", action.AcceptedMeter, "latest_meter_wh", action.LatestMeter)
			h.recordV1Trace(action.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "LIFECYCLE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "Stop re-sent: charger accepted it but keeps charging", OccurredAt: time.Now().UTC(), StateBefore: "OCPP_ACCEPTED", StateAfter: "PERSISTED", Data: data})
			continue
		}
		h.logger.Error("v1 stop ignored: charger kept charging after every re-send", "hal_transaction_id", action.HALTransactionID, "resends", action.IgnoredResends, "accepted_meter_wh", action.AcceptedMeter, "latest_meter_wh", action.LatestMeter)
		h.recordV1Trace(action.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "FAILURE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "Charger ignored the stop", OccurredAt: time.Now().UTC(), Data: data})
	}
	if err != nil {
		h.logger.Warn("v1 accepted-stop watch failed", "error", err)
	}
}

// rearmAmbiguousV1Stops runs at most one successful re-arm pass per charger
// connection, once that connection is older than the grace period. Re-armed
// workflows are PERSISTED again and are sent by DispatchPendingV1Stops in the
// same lifecycle pass through the ordinary state-gated claim. Only stops whose
// ambiguity predates the current connection qualify, so a timeout on a live
// connection waits for the next reconnect.
func (h *HAL) rearmAmbiguousV1Stops(ctx context.Context) {
	if h == nil || h.v1Store == nil || h.connections == nil {
		return
	}
	now := time.Now().UTC()
	for _, identity := range h.connections.identities() {
		if ctx.Err() != nil {
			return
		}
		record, connected := h.connections.current(identity)
		if !connected || now.Sub(record.ConnectedAt) < h.v1StopRearmGrace() || h.stopRearmPassDone(identity, record.Generation) {
			continue
		}
		workflows, err := h.v1Store.RearmV1AmbiguousStops(ctx, identity, record.ConnectedAt, v1StopRearmMaxAttempts, v1StopRearmBatch)
		for _, workflow := range workflows {
			h.logger.Info("re-armed ambiguous v1 stop after charger reconnect", "hal_transaction_id", workflow.HALTransactionID, "charge_point_id", identity, "delivery_attempts", workflow.DeliveryAttempts)
			h.recordV1Trace(workflow.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "LIFECYCLE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "Stop re-armed after charger reconnect", OccurredAt: time.Now().UTC(), StateBefore: "AMBIGUOUS", StateAfter: "PERSISTED", Data: map[string]any{"delivery_attempts": workflow.DeliveryAttempts}})
		}
		if err != nil {
			h.logger.Warn("failed to re-arm ambiguous v1 stops", "charge_point_id", identity, "error", err)
			continue
		}
		if len(workflows) < v1StopRearmBatch {
			h.markStopRearmPassDone(identity, record.Generation)
		}
	}
}

// recordV1StopRearmedAfterRejection records, for diagnostics only, that a
// rejected stop was returned to PERSISTED by a new stop reason (1.3b).
func (h *HAL) recordV1StopRearmedAfterRejection(workflow *store.V1StopWorkflow) {
	h.logger.Info("re-armed rejected v1 stop", "hal_transaction_id", workflow.HALTransactionID, "delivery_attempts", workflow.DeliveryAttempts)
	h.recordV1Trace(workflow.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "LIFECYCLE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "Stop re-armed after charger rejection", OccurredAt: time.Now().UTC(), StateBefore: "OCPP_REJECTED", StateAfter: "PERSISTED", Data: map[string]any{"delivery_attempts": workflow.DeliveryAttempts}})
}

func (h *HAL) v1StopRearmGrace() time.Duration {
	if h.stopRearmGrace > 0 {
		return h.stopRearmGrace
	}
	return defaultV1StopRearmGrace
}

func (h *HAL) stopRearmPassDone(identity string, generation uint64) bool {
	h.stopRearmMu.Lock()
	defer h.stopRearmMu.Unlock()
	return h.stopRearmDone[identity] == generation
}

func (h *HAL) markStopRearmPassDone(identity string, generation uint64) {
	h.stopRearmMu.Lock()
	defer h.stopRearmMu.Unlock()
	if h.stopRearmDone == nil {
		h.stopRearmDone = make(map[string]uint64)
	}
	h.stopRearmDone[identity] = generation
}

func v1DeadlineStopCause(source, legacyLimitType string) (string, string) {
	if source == "CUSTOMER_MONEY" || (source == "" && legacyLimitType == "MONEY") {
		return "MONEY_LIMIT", "money_limit_reached"
	}
	if source == "WALLET" || (source == "" && legacyLimitType == "AUTO") {
		return "WALLET_LIMIT", "wallet_limit_reached"
	}
	return "TIME_LIMIT", "time_limit_reached"
}

type meterPersistenceResult uint8

const (
	meterIgnored meterPersistenceResult = iota
	meterPersisted
	meterPersistenceFailed
)

func (h *HAL) HandleV1MeterValues(chargePointID string, request *core.MeterValuesRequest) meterPersistenceResult {
	chargePointID = h.canonicalIdentity(chargePointID)
	if h.v1Store == nil || request.TransactionId == nil || *request.TransactionId <= 0 {
		return meterIgnored
	}
	telemetry := extractV1MeterTelemetry(request)
	if telemetry.Empty() {
		return meterIgnored
	}
	transaction, accepted, err := h.v1Store.UpdateV1TelemetryForOCPP(context.Background(), chargePointID, int64(*request.TransactionId), telemetry)
	if errors.Is(err, store.ErrV1TransactionNotFound) {
		return meterIgnored
	}
	if errors.Is(err, store.ErrV1InvalidEvidence) {
		return meterIgnored
	}
	if err != nil {
		h.logger.Error("failed to durably persist v1 meter", "charge_point_id", chargePointID, "error", err)
		return meterPersistenceFailed
	}
	if accepted.EnergyAccepted {
		h.registry.ApplyMeterValue(chargePointID, request.ConnectorId, ptrInt64(transaction.OCPPTransactionID), float64(*telemetry.EnergyWh))
		workflow, workflowErr := h.v1Store.GetV1StopWorkflow(context.Background(), transaction.HALTransactionID)
		if workflowErr == nil && workflow.State == "PERSISTED" {
			if workflow.LastErrorDetail == store.V1StopRearmedAfterRejectionDetail {
				h.recordV1StopRearmedAfterRejection(workflow)
			}
			if workflow.DeliveryAttempts == 0 && automaticV1StopInitiator(workflow.RequestedStopInitiator) {
				h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "LIFECYCLE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "Automatic stop condition reached", OccurredAt: time.Now().UTC(), Data: map[string]any{"reason": workflow.RequestedStopReason}})
			}
			if _, err := h.DispatchV1Stop(context.Background(), transaction.HALTransactionID); err != nil {
				h.logger.Warn("failed to dispatch v1 energy stop", "hal_transaction_id", transaction.HALTransactionID, "error", err)
			}
		}
	}
	if accepted.EnergyAccepted || accepted.SoCAccepted {
		h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "CHARGER", Target: "HAL", Category: "METER", Protocol: "OCPP1.6", Phase: "CHARGING", Summary: "Accepted transaction meter observation", OccurredAt: time.Now().UTC(), Data: traceMeterData(telemetry)})
	}
	if accepted.EnergyAccepted || accepted.SoCAccepted {
		return meterPersisted
	}
	return meterIgnored
}

func (h *HAL) HandleV1StopTransaction(chargePointID string, request *core.StopTransactionRequest) bool {
	chargePointID = h.canonicalIdentity(chargePointID)
	if h.v1Store == nil || request.TransactionId <= 0 {
		return false
	}
	transaction, err := h.v1Store.GetV1TransactionByOCPP(context.Background(), chargePointID, int64(request.TransactionId))
	if errors.Is(err, store.ErrV1TransactionNotFound) {
		return false
	}
	if err != nil {
		h.logger.Error("failed to locate v1 transaction for stop", "charge_point_id", chargePointID, "error", err)
		return false
	}
	observedAt := time.Now().UTC()
	h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "CHARGER", Target: "HAL", Category: "OCPP_CALL", Protocol: "OCPP1.6", Phase: "STOPPING", Summary: "StopTransaction received", OccurredAt: observedAt, Data: map[string]any{"action": "StopTransaction", "transaction_id": request.TransactionId, "meter_wh": request.MeterStop, "reason": string(request.Reason)}})
	completedAt := observedAt
	if request.Timestamp != nil && !request.Timestamp.IsZero() {
		completedAt = request.Timestamp.UTC()
	}
	completed, err := h.v1Store.CompleteV1Transaction(context.Background(), transaction.HALTransactionID, int64(request.MeterStop), string(request.Reason), completedAt, observedAt)
	if err != nil {
		h.recordV1Trace(transaction.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "PERSISTENCE", Protocol: "POSTGRES", Phase: "STOPPING", Summary: "StopTransaction persistence failed", OccurredAt: observedAt, Data: map[string]any{"error_class": traceErrorClass(err)}})
		h.logger.Error("failed to complete v1 transaction", "hal_transaction_id", transaction.HALTransactionID, "error", err)
		return false
	}
	if completed.MeterStopWh == nil {
		h.logger.Error("completed v1 transaction has no effective stop meter", "hal_transaction_id", completed.HALTransactionID)
		return false
	}
	if completed.RawMeterStopWh != nil && completed.MeterStopAdjustmentWh != nil && *completed.RawMeterStopWh != *completed.MeterStopWh {
		h.logger.Info("normalized v1 stop meter quantization evidence", "hal_transaction_id", completed.HALTransactionID, "charge_point_id", chargePointID, "raw_meter_stop_wh", *completed.RawMeterStopWh, "effective_meter_stop_wh", *completed.MeterStopWh, "meter_stop_adjustment_wh", *completed.MeterStopAdjustmentWh, "meter_stop_evidence", completed.MeterStopEvidence)
	}
	h.registry.ApplyStopTransaction(chargePointID, completed.OCPPConnectorNumber, float64(*completed.MeterStopWh))
	h.recordV1Trace(completed.HALTransactionID, store.V1TraceEventInput{Source: "HAL", Target: "HAL", Category: "LIFECYCLE", Protocol: "POSTGRES", Phase: "POST_STOP", Summary: "Transaction completion persisted", OccurredAt: observedAt, StateBefore: "ACTIVE", StateAfter: "COMPLETED", Data: map[string]any{"transaction_id": completed.OCPPTransactionID, "meter_wh": *completed.MeterStopWh, "reason": completed.OCPPStopReason}})
	return true
}

func (h *HAL) recordV1Trace(halTransactionID string, input store.V1TraceEventInput) {
	traces, ok := h.v1Store.(store.V1TraceStore)
	if !ok {
		return
	}
	trace, err := traces.FindV1TraceByTransaction(context.Background(), halTransactionID)
	if err != nil {
		return
	}
	if err := traces.AppendV1TraceEvent(context.Background(), trace.TraceID, input); err != nil {
		h.logger.Warn("failed to persist diagnostic v1 trace event", "trace_id", trace.TraceID, "error", err)
	}
}

func (h *HAL) recordV1ConnectorTrace(chargerOCPPIdentity string, connectorNumber int, input store.V1TraceEventInput) {
	traces, ok := h.v1Store.(store.V1TraceStore)
	if !ok {
		return
	}
	trace, err := traces.FindV1TraceForConnector(context.Background(), chargerOCPPIdentity, connectorNumber)
	if err != nil {
		return
	}
	if err := traces.AppendV1TraceEvent(context.Background(), trace.TraceID, input); err != nil {
		h.logger.Warn("failed to persist diagnostic connector trace event", "trace_id", trace.TraceID, "error", err)
	}
}

func automaticV1StopInitiator(initiator string) bool {
	switch initiator {
	case "ENERGY_LIMIT", "TIME_LIMIT", "MONEY_LIMIT", "WALLET_LIMIT":
		return true
	default:
		return false
	}
}
func traceMeterData(telemetry store.V1MeterTelemetry) map[string]any {
	data := map[string]any{}
	if telemetry.EnergyWh != nil {
		data["meter_wh"] = *telemetry.EnergyWh
	}
	return data
}
func traceErrorClass(err error) string {
	if err == nil {
		return ""
	}
	return "persistence_error"
}

func ptrInt64(value int64) *int64 { return &value }

func extractV1MeterTelemetry(request *core.MeterValuesRequest) store.V1MeterTelemetry {
	telemetry := store.V1MeterTelemetry{}
	receivedAt := time.Now().UTC()
	for _, meterValue := range request.MeterValue {
		observedAt := receivedAt
		if meterValue.Timestamp != nil && !meterValue.Timestamp.IsZero() {
			observedAt = meterValue.Timestamp.UTC()
		}
		for _, sample := range meterValue.SampledValue {
			measurand := strings.TrimSpace(string(sample.Measurand))
			if strings.EqualFold(measurand, "Energy.Active.Import.Register") || strings.EqualFold(measurand, "Energy.Active.Import") {
				if value, ok := parseV1EnergyWh(sample.Value, string(sample.Unit)); ok && (telemetry.EnergyObservedAt == nil || !observedAt.Before(*telemetry.EnergyObservedAt)) {
					telemetry.EnergyWh, telemetry.EnergyObservedAt = &value, timePtr(observedAt)
				}
				continue
			}
			if strings.EqualFold(measurand, "SoC") && validV1SoCUnit(string(sample.Unit)) {
				if value, ok := store.ParseV1SoCPercent(sample.Value); ok && (telemetry.SoCObservedAt == nil || !observedAt.Before(*telemetry.SoCObservedAt)) {
					telemetry.SoCPercent, telemetry.SoCObservedAt = &value, timePtr(observedAt)
				}
			}
		}
	}
	return telemetry
}

func parseV1EnergyWh(raw, rawUnit string) (int64, bool) {
	rational, ok := new(big.Rat).SetString(strings.TrimSpace(raw))
	if !ok {
		return 0, false
	}
	unit := strings.ToLower(strings.TrimSpace(rawUnit))
	if unit == "kwh" || unit == "kilowatthour" {
		rational.Mul(rational, big.NewRat(1000, 1))
	}
	if !rational.IsInt() || !rational.Num().IsInt64() {
		return 0, false
	}
	return rational.Num().Int64(), true
}

// OCPP 1.6 allows a unit to be omitted; for the standard SoC measurand that
// means its defined percentage default. Arbitrary units are never reinterpreted.
func validV1SoCUnit(raw string) bool {
	unit := strings.ToLower(strings.TrimSpace(raw))
	return unit == "" || unit == "percent" || unit == "%"
}

func timePtr(value time.Time) *time.Time { return &value }
