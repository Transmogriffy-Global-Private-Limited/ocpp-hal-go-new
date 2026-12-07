package integration

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/config"
	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/httpapi"
	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/ocpp16hal"
	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/state"
	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/store"
)

const testStopRearmGrace = 400 * time.Millisecond

type stopRearmHarness struct {
	ctx         context.Context
	postgres    *store.PostgresStore
	db          *sql.DB
	hal         *ocpp16hal.HAL
	api         *httptest.Server
	port        int
	ids         contractIDs
	transaction *store.V1Transaction
	stopExpiry  time.Time
}

// newStopRearmHarness starts HAL with a short re-arm grace, maps one charger,
// starts a transaction through the CMS contract and then takes the charger
// offline. The lifecycle ticker is not running: tests drive EnforceV1Deadlines.
func newStopRearmHarness(t *testing.T) *stopRearmHarness {
	t.Helper()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL is required for the PostgreSQL stop re-arm reconnect test")
	}
	h := &stopRearmHarness{ctx: context.Background(), ids: newContractIDs(), stopExpiry: time.Now().UTC().Add(5 * time.Minute).Truncate(time.Second)}
	postgres, err := store.NewPostgresStore(config.Config{DatabaseURL: os.Getenv("DATABASE_URL")})
	if err != nil {
		t.Fatal(err)
	}
	h.postgres = postgres
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h.db = db
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.hal = ocpp16hal.New(state.NewRegistry(), postgres, logger)
	h.hal.SetStopRearmGrace(testStopRearmGrace)
	h.port = freePort(t)
	go h.hal.Start(h.port, "/{ws}")
	t.Cleanup(h.hal.Stop)
	if err := waitForPort(h.port, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	h.api = httptest.NewServer(httpapi.NewServer(config.Config{V1CMSBearerToken: "cms-service-token"}, logger, h.hal, postgres).Routes())
	t.Cleanup(h.api.Close)

	ids := h.ids
	response := contractRequest(t, http.MethodPut, h.api.URL+"/v1/mappings/chargers/"+ids.ChargerID, "cms-service-token", ids.ChargerID, map[string]any{
		"cpo_id": ids.CPOID, "cms_charger_id": ids.ChargerID, "charger_ocpp_identity": ids.Identity, "enabled": true,
		"connectors": []map[string]any{{"cms_connector_id": ids.ConnectorID, "ocpp_connector_number": 1}},
	})
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("mapping status=%d", response.StatusCode)
	}
	response.Body.Close()

	cp := newContractChargePoint(t, ids.Identity)
	cp.connect(t, h.port)
	now := time.Now().UTC()
	response = contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/start", "cms-service-token", ids.StartCommandID, map[string]any{
		"cms_command_id": ids.StartCommandID, "cms_start_intent_id": ids.StartIntentID,
		"cpo_id": ids.CPOID, "customer_id": ids.CustomerID, "cms_charger_id": ids.ChargerID,
		"cms_connector_id": ids.ConnectorID, "charger_ocpp_identity": ids.Identity,
		"ocpp_connector_number": 1, "id_tag": ids.IDTag,
		"credential_expires_at": now.Add(time.Minute), "command_expires_at": now.Add(2 * time.Minute),
		"energy_limit_wh": 5000, "max_duration_seconds": 3600,
	})
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("start status=%d", response.StatusCode)
	}
	response.Body.Close()
	cp.beginStart(t, ids.IDTag, 12000)
	h.transaction = waitForTransaction(t, postgres, ids.StartIntentID)

	cp.stop()
	h.waitOffline(t)
	return h
}

func (h *stopRearmHarness) waitOffline(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime, err := h.postgres.GetV1ChargerRuntime(h.ctx, h.ids.Identity)
		if err == nil && runtime.ConnectionState != "ONLINE" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("HAL did not observe the charger disconnect")
}

// stopWhileOffline posts the CMS stop while the charger is offline. HAL records
// the failed send as AMBIGUOUS after exactly one delivery attempt.
func (h *stopRearmHarness) stopWhileOffline(t *testing.T) {
	t.Helper()
	response := contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/stop", "cms-service-token", h.ids.StopCommandID, h.stopBody())
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("stop status=%d", response.StatusCode)
	}
	response.Body.Close()
	workflow := waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "AMBIGUOUS")
	if workflow.DeliveryAttempts != 1 {
		t.Fatalf("offline stop workflow=%#v", workflow)
	}
}

func (h *stopRearmHarness) stopBody() map[string]any {
	ids := h.ids
	return map[string]any{
		"cms_command_id": ids.StopCommandID, "cms_charging_session_id": ids.SessionID,
		"cpo_id": ids.CPOID, "customer_id": ids.CustomerID, "cms_charger_id": ids.ChargerID,
		"cms_connector_id": ids.ConnectorID, "charger_ocpp_identity": ids.Identity,
		"ocpp_connector_number": 1, "hal_transaction_id": h.transaction.HALTransactionID,
		"ocpp_transaction_id": h.transaction.OCPPTransactionID, "requested_stop_initiator": "CUSTOMER",
		"requested_stop_reason": "user_requested", "command_expires_at": h.stopExpiry,
	}
}

func (h *stopRearmHarness) tick(t *testing.T) {
	t.Helper()
	if err := h.hal.EnforceV1Deadlines(h.ctx); err != nil {
		t.Fatal(err)
	}
}

func (h *stopRearmHarness) stopCommandStates(t *testing.T) []string {
	t.Helper()
	command, err := h.postgres.GetV1Command(h.ctx, h.ids.StopCommandID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := h.db.QueryContext(h.ctx, `SELECT payload->>'state' FROM v1_fact_outbox WHERE fact_type='command.updated' AND aggregate_key=$1 ORDER BY created_at,occurred_at`, command.HALCommandID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var states []string
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			t.Fatal(err)
		}
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return states
}

// T1: a stop that failed while the charger was offline is re-sent once, with
// the same OCPP transaction ID, after the charger has been back for the grace.
func TestV1StopRearmResendsAmbiguousStopAfterReconnect(t *testing.T) {
	h := newStopRearmHarness(t)
	h.stopWhileOffline(t)

	cp := newContractChargePoint(t, h.ids.Identity)
	cp.connect(t, h.port)
	defer cp.stop()

	// Inside the grace nothing is re-armed or sent.
	h.tick(t)
	if workflow, err := h.postgres.GetV1StopWorkflow(h.ctx, h.transaction.HALTransactionID); err != nil || workflow.State != "AMBIGUOUS" {
		t.Fatalf("re-armed inside grace: workflow=%#v err=%v", workflow, err)
	}
	if stops := cp.receivedRemoteStops(); len(stops) != 0 {
		t.Fatalf("RemoteStop inside grace: %v", stops)
	}

	time.Sleep(testStopRearmGrace + 100*time.Millisecond)
	h.tick(t)
	workflow := waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
	if workflow.DeliveryAttempts != 2 {
		t.Fatalf("re-sent workflow=%#v", workflow)
	}
	stops := cp.receivedRemoteStops()
	if len(stops) != 1 || int64(stops[0]) != h.transaction.OCPPTransactionID {
		t.Fatalf("RemoteStop calls=%v want exactly [%d]", stops, h.transaction.OCPPTransactionID)
	}

	// Further passes on the same connection never send again.
	for range 3 {
		h.tick(t)
	}
	if stops := cp.receivedRemoteStops(); len(stops) != 1 {
		t.Fatalf("RemoteStop repeated: %v", stops)
	}

	// T12: the same CMS stop re-posted is idempotent and sends nothing.
	response := contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/stop", "cms-service-token", h.ids.StopCommandID, h.stopBody())
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("duplicate stop status=%d", response.StatusCode)
	}
	response.Body.Close()
	if stops := cp.receivedRemoteStops(); len(stops) != 1 {
		t.Fatalf("duplicate CMS stop re-sent RemoteStop: %v", stops)
	}

	cp.stopTransaction(t, h.transaction.OCPPTransactionID, 12420, core.ReasonRemote)
	completed := waitForCompletion(t, h.postgres, h.transaction.HALTransactionID)
	if completed.StopState != "COMPLETED" || completed.RequestedStopInitiator != "CUSTOMER" {
		t.Fatalf("completion=%#v", completed)
	}
	states := h.stopCommandStates(t)
	want := []string{"PERSISTED", "AMBIGUOUS", "PERSISTED", "OCPP_ACCEPTED"}
	if len(states) < len(want) {
		t.Fatalf("stop command facts=%v want prefix %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("stop command facts=%v want prefix %v", states, want)
		}
	}
}

// T2: a charger that reports its own StopTransaction on reconnect, within the
// grace, is never sent a RemoteStop.
func TestV1StopRearmSkipsStopCompletedByChargerOnReconnect(t *testing.T) {
	h := newStopRearmHarness(t)
	h.stopWhileOffline(t)

	cp := newContractChargePoint(t, h.ids.Identity)
	cp.connect(t, h.port)
	defer cp.stop()
	cp.stopTransaction(t, h.transaction.OCPPTransactionID, 12300, core.ReasonPowerLoss)
	waitForCompletion(t, h.postgres, h.transaction.HALTransactionID)

	time.Sleep(testStopRearmGrace + 100*time.Millisecond)
	for range 3 {
		h.tick(t)
	}
	if stops := cp.receivedRemoteStops(); len(stops) != 0 {
		t.Fatalf("RemoteStop sent for a completed transaction: %v", stops)
	}
	if workflow, err := h.postgres.GetV1StopWorkflow(h.ctx, h.transaction.HALTransactionID); err != nil || workflow.State != "COMPLETED" || workflow.DeliveryAttempts != 1 {
		t.Fatalf("workflow=%#v err=%v", workflow, err)
	}
}

// T14: a connected charger whose stop became AMBIGUOUS on the current
// connection is left alone until it reconnects.
func TestV1StopRearmWaitsForReconnectWhenAmbiguityIsOnCurrentConnection(t *testing.T) {
	h := newStopRearmHarness(t)
	cp := newContractChargePoint(t, h.ids.Identity)
	cp.connect(t, h.port)
	defer cp.stop()
	// Simulate a live-socket timeout: the stop is marked AMBIGUOUS while this
	// connection is current.
	time.Sleep(20 * time.Millisecond)
	response := contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/stop", "cms-service-token", h.ids.StopCommandID, h.stopBody())
	response.Body.Close()
	waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
	if _, err := h.db.ExecContext(h.ctx, `UPDATE v1_stop_workflows SET state='AMBIGUOUS',updated_at=NOW() WHERE hal_transaction_id=$1`, h.transaction.HALTransactionID); err != nil {
		t.Fatal(err)
	}
	before := len(cp.receivedRemoteStops())
	time.Sleep(testStopRearmGrace + 100*time.Millisecond)
	for range 3 {
		h.tick(t)
	}
	if stops := cp.receivedRemoteStops(); len(stops) != before {
		t.Fatalf("re-sent on the same connection: %v", stops)
	}
	if workflow, err := h.postgres.GetV1StopWorkflow(h.ctx, h.transaction.HALTransactionID); err != nil || workflow.State != "AMBIGUOUS" {
		t.Fatalf("workflow=%#v err=%v", workflow, err)
	}
}
