package store

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/config"
)

func TestV1PostgresChargerOperationConfigurationKeys(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required for the disposable PostgreSQL charger-operation configuration-key regression test")
	}
	s, err := NewPostgresStore(config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		kind string
		keys []string
		want []string
	}{
		{name: "reset", kind: "RESET", want: []string{}},
		{name: "unlock connector", kind: "UNLOCK_CONNECTOR", want: []string{}},
		{name: "change availability", kind: "CHANGE_AVAILABILITY", want: []string{}},
		{name: "clear cache", kind: "CLEAR_CACHE", want: []string{}},
		{name: "change configuration", kind: "CHANGE_CONFIGURATION", want: []string{}},
		{name: "trigger message", kind: "TRIGGER_MESSAGE", want: []string{}},
		{name: "get configuration omitted", kind: "GET_CONFIGURATION", want: []string{}},
		{name: "get configuration explicit empty", kind: "GET_CONFIGURATION", keys: []string{}, want: []string{}},
		{name: "get configuration selected keys", kind: "GET_CONFIGURATION", keys: []string{"HeartbeatInterval", "ConnectionTimeOut"}, want: []string{"HeartbeatInterval", "ConnectionTimeOut"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := V1ChargerOperationInput{CMSOperationID: NewUUIDString(), TraceID: NewUUIDString(), RequestDigest: "configuration-keys-" + NewUUIDString(), CPOID: NewUUIDString(), CMSChargerID: NewUUIDString(), ChargerOCPPIdentity: "CP-V1-CONFIG-" + NewUUIDString()[:8], Kind: test.kind, Parameters: map[string]string{}, ConfigurationKeys: test.keys, CorrelationID: "test-correlation"}
			created, replay, err := s.CreateV1ChargerOperation(context.Background(), input)
			if err != nil || replay || created.ConfigurationKeys == nil || !reflect.DeepEqual(created.ConfigurationKeys, test.want) {
				t.Fatalf("create = %#v, replay=%t, err=%v", created, replay, err)
			}
			persisted, err := s.GetV1ChargerOperation(context.Background(), input.CMSOperationID)
			if err != nil || persisted.ConfigurationKeys == nil || !reflect.DeepEqual(persisted.ConfigurationKeys, test.want) {
				t.Fatalf("persisted = %#v, err=%v", persisted, err)
			}
		})
	}
}

func TestV1PostgresTriggerMessageFollowOnWindowIndexesAndDurability(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required for the disposable PostgreSQL TriggerMessage follow-on-window regression")
	}
	s, err := NewPostgresStore(config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ix_v1_trigger_message_follow_on_match", "ix_v1_trigger_message_follow_on_due"} {
		var present bool
		if err := s.db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, name).Scan(&present); err != nil || !present {
			t.Fatalf("index %s present=%t err=%v", name, present, err)
		}
	}
	acceptedAt := time.Now().UTC().Add(-time.Minute)
	traceID := NewUUIDString()
	if _, err := s.EnsureV1Trace(context.Background(), V1Trace{TraceID: traceID, CPOID: NewUUIDString(), ChargerOCPPIdentity: "CP-WINDOW-" + traceID[:8], OCPPConnectorNumber: 1}); err != nil {
		t.Fatal(err)
	}
	trace, err := s.GetV1Trace(context.Background(), traceID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendV1AcceptedTriggerMessageTrace(context.Background(), traceID, acceptedTriggerMessageTraceInput(acceptedAt), "Heartbeat"); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM v1_trigger_message_follow_on_windows WHERE trace_id=$1::uuid`, traceID).Scan(&state); err != nil || state != "OPEN" {
		t.Fatalf("atomic window state=%q err=%v", state, err)
	}
	if closed, err := s.CloseV1TriggerMessageFollowOnWindows(context.Background(), acceptedAt.Add(time.Minute), 1); err != nil || closed != 1 {
		t.Fatalf("closed=%d err=%v", closed, err)
	}
	if matched, err := s.RecordV1TriggerMessageFollowOn(context.Background(), trace.ChargerOCPPIdentity, "Heartbeat", 0, acceptedAt.Add(time.Second)); err != nil || matched != 0 {
		t.Fatalf("closed window matched=%d err=%v", matched, err)
	}
	events, err := s.ListV1TraceEvents(context.Background(), traceID, time.Time{}, "", 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("events=%#v err=%v", events, err)
	}
	if events[0].Category != "CHARGER_OPERATION_FOLLOW_ON_CLOSED" || events[1].Category != "CHARGER_OPERATION_OCPP" {
		t.Fatalf("non-monotonic event sequence=%#v", events)
	}
}

func TestV1PostgresStoreDurabilityAndRuntime(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required for PostgreSQL v1 integration test")
	}
	ctx := context.Background()
	s, err := NewPostgresStore(config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}

	input := V1MappingInput{CPOID: NewUUIDString(), CMSChargerID: NewUUIDString(), ChargerOCPPIdentity: "CP-V1-PG-" + NewUUIDString()[:8], Enabled: true, CorrelationID: "test-correlation", RequestDigest: "mapping-digest", Connectors: []V1ConnectorMappingInput{{CMSConnectorID: NewUUIDString(), OCPPConnectorNumber: 1}}}
	mapping, existed, err := s.SyncV1Mapping(ctx, input)
	if err != nil || existed || len(mapping.Connectors) != 1 {
		t.Fatalf("sync mapping=%#v existed=%v err=%v", mapping, existed, err)
	}
	if _, existed, err = s.SyncV1Mapping(ctx, input); err != nil || !existed {
		t.Fatalf("repeat mapping existed=%v err=%v", existed, err)
	}
	conflict := input
	conflict.ChargerOCPPIdentity = "CP-V1-PG-OTHER"
	if _, _, err = s.SyncV1Mapping(ctx, conflict); err != ErrV1MappingConflict {
		t.Fatalf("mapping conflict=%v", err)
	}
	if err = s.ValidateV1Mapping(ctx, input.CPOID, input.CMSChargerID, input.Connectors[0].CMSConnectorID, input.ChargerOCPPIdentity, 1); err != nil {
		t.Fatal(err)
	}
	if err = s.ValidateV1ChargerAdmission(ctx, input.ChargerOCPPIdentity, ""); err != nil {
		t.Fatal(err)
	}
	if err = s.ValidateV1ChargerAdmission(ctx, "CP-V1-UNKNOWN-"+NewUUIDString()[:8], ""); err != ErrV1MappingNotFound {
		t.Fatalf("unknown charger admission=%v", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	energy, duration := int64(9000), int64(3600)
	commandInput := V1StartCommandInput{CMSCommandID: NewUUIDString(), RequestDigest: "command-digest", CPOID: input.CPOID, CustomerID: NewUUIDString(), CorrelationID: "test-correlation", CMSStartIntentID: NewUUIDString(), CMSChargerID: input.CMSChargerID, CMSConnectorID: input.Connectors[0].CMSConnectorID, ChargerOCPPIdentity: input.ChargerOCPPIdentity, OCPPConnectorNumber: 1, IDTag: "appv1_" + NewUUIDString()[:12], CredentialExpiresAt: now.Add(time.Minute), CommandExpiresAt: now.Add(2 * time.Minute), LimitType: "ENERGY", EnergyLimitWh: &energy, EnergyLimitSource: "CUSTOMER_ENERGY", MaxDurationSeconds: &duration, DurationLimitSource: "CUSTOMER_TIME"}
	type commandResult struct {
		command *V1RemoteCommand
		existed bool
		err     error
	}
	results := make(chan commandResult, 2)
	for range 2 {
		go func() {
			command, existed, err := s.CreateV1StartCommand(ctx, commandInput)
			results <- commandResult{command, existed, err}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.command.HALCommandID != second.command.HALCommandID || first.existed == second.existed {
		t.Fatalf("concurrent commands first=%#v second=%#v", first, second)
	}
	command := first.command
	if _, claimed, err := s.ClaimV1StartDelivery(ctx, commandInput.CMSCommandID); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if _, claimed, err := s.ClaimV1StartDelivery(ctx, commandInput.CMSCommandID); err != nil || claimed {
		t.Fatalf("repeat claim=%v err=%v", claimed, err)
	}
	replayed, existed, err := s.CreateV1StartCommand(ctx, commandInput)
	if err != nil || !existed || replayed.HALCommandID != command.HALCommandID {
		t.Fatalf("replay=%#v existed=%v err=%v", replayed, existed, err)
	}
	changed := commandInput
	changed.RequestDigest = "different"
	if _, _, err = s.CreateV1StartCommand(ctx, changed); err != ErrV1IdempotencyConflict {
		t.Fatalf("command conflict=%v", err)
	}
	if err = s.AuthorizeV1Credential(ctx, input.ChargerOCPPIdentity, commandInput.IDTag, now); err != nil {
		t.Fatal(err)
	}
	if err = s.AuthorizeV1Credential(ctx, "CP-WRONG", commandInput.IDTag, now); err != ErrV1CredentialRejected {
		t.Fatalf("wrong charger authorize=%v", err)
	}
	credential, err := s.GetV1Credential(ctx, commandInput.IDTag)
	if err != nil || credential.ChargerOCPPIdentity != input.ChargerOCPPIdentity || credential.OCPPConnectorNumber != 1 {
		t.Fatalf("credential=%#v err=%v", credential, err)
	}
	ocppTransactionID := RandomTransactionID()
	tx, duplicate, err := s.MaterializeV1Start(ctx, V1StartMaterialization{ChargerOCPPIdentity: input.ChargerOCPPIdentity, OCPPConnectorNumber: 1, IDTag: commandInput.IDTag, MeterStartWh: 12345, ActualStartedAt: now, ObservedAt: now, OCPPTransactionID: ocppTransactionID})
	if err != nil || duplicate {
		t.Fatalf("materialize=%#v duplicate=%v err=%v", tx, duplicate, err)
	}
	retransmit, duplicate, err := s.MaterializeV1Start(ctx, V1StartMaterialization{ChargerOCPPIdentity: input.ChargerOCPPIdentity, OCPPConnectorNumber: 1, IDTag: commandInput.IDTag, MeterStartWh: 12345, ActualStartedAt: now, ObservedAt: now, OCPPTransactionID: RandomTransactionID()})
	if err != nil || !duplicate || retransmit.OCPPTransactionID != ocppTransactionID {
		t.Fatalf("retransmit=%#v duplicate=%v err=%v", retransmit, duplicate, err)
	}
	if tx.StopDeadlineAt == nil || !tx.StopDeadlineAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("deadline=%v", tx.StopDeadlineAt)
	}
	meter := int64(21345)
	observed := now.Add(time.Second)
	updated, accepted, err := s.UpdateV1TelemetryForOCPP(ctx, input.ChargerOCPPIdentity, ocppTransactionID, V1MeterTelemetry{EnergyWh: &meter, EnergyObservedAt: &observed})
	if err != nil || !accepted.EnergyAccepted || updated.MeterSequence != 1 || updated.LatestMeterWh == nil || *updated.LatestMeterWh != 21345 {
		t.Fatalf("accepted meter=%#v accepted=%v err=%v", updated, accepted, err)
	}
	meter = 20000
	observed = now.Add(2 * time.Second)
	regressive, accepted, err := s.UpdateV1TelemetryForOCPP(ctx, input.ChargerOCPPIdentity, ocppTransactionID, V1MeterTelemetry{EnergyWh: &meter, EnergyObservedAt: &observed})
	if err != nil || accepted.EnergyAccepted || regressive.MeterSequence != 1 || *regressive.LatestMeterWh != 21345 {
		t.Fatalf("regressive meter=%#v accepted=%v err=%v", regressive, accepted, err)
	}
	meter = 21344
	quantized, accepted, err := s.UpdateV1TelemetryForOCPP(ctx, input.ChargerOCPPIdentity, ocppTransactionID, V1MeterTelemetry{EnergyWh: &meter, EnergyObservedAt: &observed})
	if err != nil || accepted.EnergyAccepted || quantized.MeterSequence != 1 || quantized.LatestMeterWh == nil || *quantized.LatestMeterWh != 21345 || quantized.MeterQuantizationAnomalyCount != 1 {
		t.Fatalf("one Wh periodic rollback=%#v accepted=%v err=%v", quantized, accepted, err)
	}
	workflow, err := s.GetV1StopWorkflow(ctx, tx.HALTransactionID)
	if err != nil || workflow.RequestedStopInitiator != "ENERGY_LIMIT" || workflow.State != "PERSISTED" {
		t.Fatalf("energy workflow=%#v err=%v", workflow, err)
	}
	workflow, created, err := s.EnsureV1StopWorkflow(ctx, tx.HALTransactionID, "CPO", "cpo_requested")
	if err != nil || created || workflow.RequestedStopInitiator != "ENERGY_LIMIT" {
		t.Fatalf("racing workflow=%#v created=%v err=%v", workflow, created, err)
	}
	stopInput := V1StopCommandInput{CMSCommandID: NewUUIDString(), RequestDigest: "stop-digest", CPOID: input.CPOID, CMSChargingSessionID: NewUUIDString(), CMSChargerID: input.CMSChargerID, CMSConnectorID: input.Connectors[0].CMSConnectorID, ChargerOCPPIdentity: input.ChargerOCPPIdentity, OCPPConnectorNumber: 1, HALTransactionID: tx.HALTransactionID, OCPPTransactionID: ocppTransactionID, RequestedStopInitiator: "CPO", RequestedStopReason: "cpo_requested", CommandExpiresAt: now.Add(time.Minute)}
	if stop, duplicate, err := s.CreateV1StopCommand(ctx, stopInput); err != nil || duplicate || stop.HALTransactionID != tx.HALTransactionID {
		t.Fatalf("stop command=%#v duplicate=%v err=%v", stop, duplicate, err)
	}
	if stop, duplicate, err := s.CreateV1StopCommand(ctx, stopInput); err != nil || !duplicate || stop.HALTransactionID != tx.HALTransactionID {
		t.Fatalf("duplicate stop command=%#v duplicate=%v err=%v", stop, duplicate, err)
	}
	completed, err := s.CompleteV1Transaction(ctx, tx.HALTransactionID, 21344, "Remote", now.Add(3*time.Second), now.Add(3*time.Second))
	if err != nil || completed.CompletedAt == nil || completed.MeterStopWh == nil || *completed.MeterStopWh != 21345 || completed.RawMeterStopWh == nil || *completed.RawMeterStopWh != 21344 || completed.MeterStopAdjustmentWh == nil || *completed.MeterStopAdjustmentWh != 1 || completed.MeterStopEvidence != string(v1MeterEvidenceQuantizationNormalized) || completed.OCPPStopReason != "Remote" || completed.RequestedStopInitiator != "ENERGY_LIMIT" {
		t.Fatalf("completion=%#v err=%v", completed, err)
	}
	// The outbox is shared with earlier suites on the same database; claim
	// enough to include this transaction's facts.
	facts, err := s.ClaimV1Facts(ctx, now.Add(time.Minute), 1000)
	if err != nil || len(facts) < 3 {
		t.Fatalf("facts=%d err=%v", len(facts), err)
	}
	var completionPayload map[string]any
	for _, fact := range facts {
		if fact.FactType == "transaction.completed" {
			var payload map[string]any
			if err := json.Unmarshal(fact.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload["hal_transaction_id"] != tx.HALTransactionID {
				continue
			}
			completionPayload = payload
			break
		}
	}
	if completionPayload["meter_stop_wh"] != float64(21345) || completionPayload["raw_meter_stop_wh"] != float64(21344) || completionPayload["meter_stop_adjustment_wh"] != float64(1) || completionPayload["meter_stop_evidence"] != string(v1MeterEvidenceQuantizationNormalized) {
		t.Fatalf("completion fact payload=%#v", completionPayload)
	}
	command, err = s.GetV1Command(ctx, commandInput.CMSCommandID)
	if err != nil || command.State != "MATERIALIZED" {
		t.Fatalf("materialized command=%#v err=%v", command, err)
	}
	if _, claimed, err := s.ClaimV1StartDelivery(ctx, commandInput.CMSCommandID); err != nil || claimed {
		t.Fatalf("materialized command redispatch claim=%v err=%v", claimed, err)
	}
	recoveryInput := commandInput
	recoveryInput.CMSCommandID, recoveryInput.CMSStartIntentID, recoveryInput.IDTag = NewUUIDString(), NewUUIDString(), "appv1_"+NewUUIDString()[:12]
	recoveryInput.RequestDigest = "recovery-digest"
	if _, _, err := s.CreateV1StartCommand(ctx, recoveryInput); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := s.ClaimV1StartDelivery(ctx, recoveryInput.CMSCommandID); err != nil || !claimed {
		t.Fatalf("recovery pending claim=%v err=%v", claimed, err)
	}
	if err := s.RecoverV1CommandDelivery(ctx); err != nil {
		t.Fatal(err)
	}
	if recovered, err := s.GetV1Command(ctx, recoveryInput.CMSCommandID); err != nil || recovered.State != "PERSISTED" {
		t.Fatalf("pending recovery=%#v err=%v", recovered, err)
	}
	if _, claimed, err := s.ClaimV1StartDelivery(ctx, recoveryInput.CMSCommandID); err != nil || !claimed {
		t.Fatalf("attempt claim=%v err=%v", claimed, err)
	}
	if _, err := s.BeginV1CommandDelivery(ctx, recoveryInput.CMSCommandID); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverV1CommandDelivery(ctx); err != nil {
		t.Fatal(err)
	}
	if recovered, err := s.GetV1Command(ctx, recoveryInput.CMSCommandID); err != nil || recovered.State != "AMBIGUOUS" {
		t.Fatalf("attempt recovery=%#v err=%v", recovered, err)
	}
	if loaded, err := s.GetV1TransactionByStartIntent(ctx, commandInput.CMSStartIntentID); err != nil || loaded.OCPPTransactionID != ocppTransactionID {
		t.Fatalf("transaction restart lookup=%#v err=%v", loaded, err)
	}

	if err = s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, true, false, now); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 2, true, false, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, false, false, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordV1ConnectorStatus(ctx, V1ConnectorRuntime{ChargerOCPPIdentity: input.ChargerOCPPIdentity, OCPPConnectorNumber: 1, Status: "Charging", ErrorCode: "NoError", ObservedAt: &now}); err != nil {
		t.Fatal(err)
	}
	runtime, err := s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "ONLINE" || len(runtime.Connectors) != 1 || runtime.Connectors[0].Status != "Charging" {
		t.Fatalf("runtime=%#v err=%v", runtime, err)
	}
	if err = s.ResetV1ConnectionRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	runtime, err = s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "UNKNOWN" || runtime.Connectors[0].Status != "Charging" {
		t.Fatalf("restart runtime=%#v err=%v", runtime, err)
	}
}

func TestV1ConnectionRuntimeRestartAcceptsNewProcessGeneration(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required for disposable PostgreSQL restart regression")
	}
	ctx := context.Background()
	s, err := NewPostgresStore(config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.db.Close() })

	input := V1MappingInput{
		CPOID:               NewUUIDString(),
		CMSChargerID:        NewUUIDString(),
		ChargerOCPPIdentity: "CP-RESTART-" + NewUUIDString()[:8],
		Enabled:             true,
		CorrelationID:       "restart-generation-test",
		RequestDigest:       "restart-generation-digest",
	}
	if _, existed, err := s.SyncV1Mapping(ctx, input); err != nil || existed {
		t.Fatalf("sync mapping existed=%v err=%v", existed, err)
	}
	t.Cleanup(func() {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_fact_outbox WHERE aggregate_key=$1`, input.ChargerOCPPIdentity)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_charger_runtime WHERE charger_ocpp_identity=$1`, input.ChargerOCPPIdentity)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_mapping_audit WHERE cms_charger_id=$1::uuid`, input.CMSChargerID)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_charger_mappings WHERE cms_charger_id=$1::uuid`, input.CMSChargerID)
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 3, true, false, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetV1ConnectionRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	runtime, err := s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "UNKNOWN" || runtime.ConnectionGeneration != 0 || runtime.ConnectionSequence != 2 {
		t.Fatalf("startup reset runtime=%#v err=%v", runtime, err)
	}
	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, true, false, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 2, true, false, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, false, false, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	runtime, err = s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "ONLINE" || runtime.ConnectionGeneration != 2 || runtime.ConnectionSequence != 4 {
		t.Fatalf("current runtime=%#v err=%v", runtime, err)
	}

	rows, err := s.db.QueryContext(ctx, `SELECT sequence,payload->>'connection_state',payload->>'connection_generation' FROM v1_fact_outbox WHERE aggregate_key=$1 AND fact_type='charger.connection.updated' ORDER BY sequence`, input.ChargerOCPPIdentity)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []struct {
		sequence   int64
		state      string
		generation string
	}
	for rows.Next() {
		var item struct {
			sequence   int64
			state      string
			generation string
		}
		if err := rows.Scan(&item.sequence, &item.state, &item.generation); err != nil {
			t.Fatal(err)
		}
		got = append(got, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		sequence   int64
		state      string
		generation string
	}{
		{sequence: 1, state: "ONLINE", generation: "3"},
		{sequence: 2, state: "UNKNOWN", generation: "0"},
		{sequence: 3, state: "ONLINE", generation: "1"},
		{sequence: 4, state: "ONLINE", generation: "2"},
	}
	if len(got) != len(want) {
		t.Fatalf("connection facts=%#v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("connection fact %d=%#v want=%#v", i, got[i], want[i])
		}
	}
}

func TestV1CurrentConnectionRenewal(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required for disposable PostgreSQL liveness regression")
	}
	ctx := context.Background()
	s, err := NewPostgresStore(config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.db.Close() })

	input := V1MappingInput{
		CPOID:               NewUUIDString(),
		CMSChargerID:        NewUUIDString(),
		ChargerOCPPIdentity: "CP-LIVENESS-" + NewUUIDString()[:8],
		Enabled:             true,
		CorrelationID:       "connection-liveness-test",
		RequestDigest:       "connection-liveness-digest",
	}
	if _, existed, err := s.SyncV1Mapping(ctx, input); err != nil || existed {
		t.Fatalf("sync mapping existed=%v err=%v", existed, err)
	}
	t.Cleanup(func() {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_fact_outbox WHERE aggregate_key=$1`, input.ChargerOCPPIdentity)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_charger_runtime WHERE charger_ocpp_identity=$1`, input.ChargerOCPPIdentity)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_mapping_audit WHERE cms_charger_id=$1::uuid`, input.CMSChargerID)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_charger_mappings WHERE cms_charger_id=$1::uuid`, input.CMSChargerID)
	})

	first := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, true, false, first); err != nil {
		t.Fatal(err)
	}
	second := first.Add(time.Minute)
	if err := s.RenewCurrentV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, second); err != nil {
		t.Fatal(err)
	}
	third := second.Add(time.Minute)
	if err := s.RenewCurrentV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, third); err != nil {
		t.Fatal(err)
	}
	runtime, err := s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "ONLINE" || runtime.ConnectionGeneration != 1 || runtime.ConnectionSequence != 3 || runtime.LastObservedAt == nil || !runtime.LastObservedAt.Equal(third) {
		t.Fatalf("renewed runtime=%#v err=%v", runtime, err)
	}
	if err := s.RenewCurrentV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, second); err != nil {
		t.Fatal(err)
	}
	runtime, err = s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionSequence != 3 || runtime.LastObservedAt == nil || !runtime.LastObservedAt.Equal(third) {
		t.Fatalf("older renewal changed runtime=%#v err=%v", runtime, err)
	}

	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, false, false, third.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewCurrentV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, third.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	runtime, err = s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "OFFLINE" || runtime.ConnectionGeneration != 1 || runtime.ConnectionSequence != 4 {
		t.Fatalf("offline renewal runtime=%#v err=%v", runtime, err)
	}

	if err := s.RecordV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 2, true, false, third.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewCurrentV1ChargerConnection(ctx, input.ChargerOCPPIdentity, 1, third.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	runtime, err = s.GetV1ChargerRuntime(ctx, input.ChargerOCPPIdentity)
	if err != nil || runtime.ConnectionState != "ONLINE" || runtime.ConnectionGeneration != 2 || runtime.ConnectionSequence != 5 {
		t.Fatalf("stale-generation renewal runtime=%#v err=%v", runtime, err)
	}

	if err := s.RenewCurrentV1ChargerConnection(ctx, "CP-LIVENESS-UNKNOWN", 1, second); err != ErrV1MappingNotFound {
		t.Fatalf("unmapped renewal err=%v", err)
	}
	disabled := input
	disabled.CPOID, disabled.CMSChargerID = NewUUIDString(), NewUUIDString()
	disabled.ChargerOCPPIdentity = "CP-LIVENESS-DISABLED-" + NewUUIDString()[:8]
	disabled.Enabled, disabled.RequestDigest = false, "connection-liveness-disabled"
	if _, existed, err := s.SyncV1Mapping(ctx, disabled); err != nil || existed {
		t.Fatalf("sync disabled mapping existed=%v err=%v", existed, err)
	}
	t.Cleanup(func() {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_charger_runtime WHERE charger_ocpp_identity=$1`, disabled.ChargerOCPPIdentity)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_mapping_audit WHERE cms_charger_id=$1::uuid`, disabled.CMSChargerID)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM v1_charger_mappings WHERE cms_charger_id=$1::uuid`, disabled.CMSChargerID)
	})
	if err := s.RenewCurrentV1ChargerConnection(ctx, disabled.ChargerOCPPIdentity, 1, second); err != ErrV1CredentialRejected {
		t.Fatalf("disabled renewal err=%v", err)
	}

	var facts int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM v1_fact_outbox WHERE aggregate_key=$1 AND fact_type='charger.connection.updated'`, input.ChargerOCPPIdentity).Scan(&facts); err != nil {
		t.Fatal(err)
	}
	if facts != 5 {
		t.Fatalf("connection facts=%d, want 5", facts)
	}
}
