package store

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/config"
)

const testRearmMaxAttempts = 5

func newStopRearmTestStore(t *testing.T) *PostgresStore {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is required for the disposable PostgreSQL stop re-arm regression")
	}
	s, err := NewPostgresStore(config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.db.Close() })
	return s
}

// makeV1StopAmbiguous drives the fixture's stop through the real delivery path
// to AMBIGUOUS after one attempt, exactly as an offline send does.
func makeV1StopAmbiguous(t *testing.T, s *PostgresStore, halID string) {
	t.Helper()
	ctx := context.Background()
	if _, claimed, err := s.ClaimV1StopDelivery(ctx, halID); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if _, err := s.BeginV1StopDelivery(ctx, halID); err != nil {
		t.Fatal(err)
	}
	workflow, err := s.MarkV1StopDelivery(ctx, halID, "AMBIGUOUS", "", "remote stop result unavailable")
	if err != nil || workflow.State != "AMBIGUOUS" || workflow.DeliveryAttempts != 1 {
		t.Fatalf("ambiguous workflow=%#v err=%v", workflow, err)
	}
}

func rearmLater() time.Time { return time.Now().UTC().Add(time.Second) }

func TestV1StopRearmPostgres(t *testing.T) {
	s := newStopRearmTestStore(t)
	ctx := context.Background()

	t.Run("pin_ambiguous_is_not_dispatchable_without_rearm", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		makeV1StopAmbiguous(t, s, f.transaction.HALTransactionID)
		workflows, err := s.ListV1DispatchableStops(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, workflow := range workflows {
			if workflow.HALTransactionID == f.transaction.HALTransactionID {
				t.Fatal("AMBIGUOUS workflow listed as dispatchable")
			}
		}
		if _, claimed, err := s.ClaimV1StopDelivery(ctx, f.transaction.HALTransactionID); err != nil || claimed {
			t.Fatalf("AMBIGUOUS claimed=%v err=%v", claimed, err)
		}
	})

	t.Run("rearms_after_reconnect_and_emits_command_fact", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		halID := f.transaction.HALTransactionID
		makeV1StopAmbiguous(t, s, halID)
		rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100)
		if err != nil || len(rearmed) != 1 || rearmed[0].HALTransactionID != halID || rearmed[0].State != "PERSISTED" || rearmed[0].DeliveryAttempts != 1 || rearmed[0].LastErrorCategory != "rearmed" {
			t.Fatalf("rearmed=%#v err=%v", rearmed, err)
		}
		transaction, err := s.GetV1Transaction(ctx, halID)
		if err != nil || transaction.StopState != "PERSISTED" {
			t.Fatalf("transaction stop_state=%#v err=%v", transaction, err)
		}
		var commandState, factState string
		if err := s.db.QueryRowContext(ctx, `SELECT c.state,f.payload->>'state' FROM v1_remote_commands c JOIN v1_fact_outbox f ON f.aggregate_key=c.id::text AND f.fact_type='command.updated' WHERE c.stop_workflow_transaction_id=$1 AND c.kind='STOP' ORDER BY f.created_at DESC LIMIT 1`, halID).Scan(&commandState, &factState); err != nil || commandState != "PERSISTED" || factState != "PERSISTED" {
			t.Fatalf("command=%q latest fact=%q err=%v", commandState, factState, err)
		}
		again, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100)
		if err != nil || len(again) != 0 {
			t.Fatalf("second re-arm=%#v err=%v", again, err)
		}
		if _, claimed, err := s.ClaimV1StopDelivery(ctx, halID); err != nil || !claimed {
			t.Fatalf("re-armed claim=%v err=%v", claimed, err)
		}
	})

	t.Run("ambiguity_on_current_connection_waits", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		connectedAt := time.Now().UTC().Add(-time.Minute)
		makeV1StopAmbiguous(t, s, f.transaction.HALTransactionID)
		rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, connectedAt, testRearmMaxAttempts, 100)
		if err != nil || len(rearmed) != 0 {
			t.Fatalf("rearmed=%#v err=%v", rearmed, err)
		}
	})

	t.Run("attempt_budget_is_bounded", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		halID := f.transaction.HALTransactionID
		makeV1StopAmbiguous(t, s, halID)
		if _, err := s.db.ExecContext(ctx, `UPDATE v1_stop_workflows SET delivery_attempts=5 WHERE hal_transaction_id=$1`, halID); err != nil {
			t.Fatal(err)
		}
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 0 {
			t.Fatalf("over budget rearmed=%#v err=%v", rearmed, err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE v1_stop_workflows SET delivery_attempts=4 WHERE hal_transaction_id=$1`, halID); err != nil {
			t.Fatal(err)
		}
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 1 {
			t.Fatalf("last attempt rearmed=%#v err=%v", rearmed, err)
		}
	})

	t.Run("completion_between_rearm_and_claim_wins", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		halID := f.transaction.HALTransactionID
		makeV1StopAmbiguous(t, s, halID)
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 1 {
			t.Fatalf("rearmed=%#v err=%v", rearmed, err)
		}
		if _, err := s.CompleteV1Transaction(ctx, halID, f.meterStopWh, "PowerLoss", f.completedAt, f.completedAt); err != nil {
			t.Fatal(err)
		}
		if _, claimed, err := s.ClaimV1StopDelivery(ctx, halID); err != nil || claimed {
			t.Fatalf("claimed after completion=%v err=%v", claimed, err)
		}
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 0 {
			t.Fatalf("completed rearmed=%#v err=%v", rearmed, err)
		}
	})

	t.Run("newer_transaction_on_connector_blocks_rearm", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		halID := f.transaction.HALTransactionID
		makeV1StopAmbiguous(t, s, halID)
		// A later transaction on the same connector proves the charger no longer
		// runs the old one (for example, it stopped offline and started again).
		tr := f.transaction
		now := time.Now().UTC().Truncate(time.Microsecond)
		startInput := V1StartCommandInput{CMSCommandID: NewUUIDString(), RequestDigest: "rearm-newer-start", CPOID: tr.CPOID, CustomerID: NewUUIDString(), CorrelationID: "rearm-newer", CMSStartIntentID: NewUUIDString(), CMSChargerID: tr.CMSChargerID, CMSConnectorID: tr.CMSConnectorID, ChargerOCPPIdentity: tr.ChargerOCPPIdentity, OCPPConnectorNumber: tr.OCPPConnectorNumber, IDTag: "appv1_" + NewUUIDString()[:12], CredentialExpiresAt: now.Add(time.Minute), CommandExpiresAt: now.Add(2 * time.Minute), MaxDurationSeconds: int64ptr(600), DurationLimitSource: "CUSTOMER_TIME", EnergyLimitSource: "NONE", LimitType: "TIME"}
		if _, _, err := s.CreateV1StartCommand(ctx, startInput); err != nil {
			t.Fatal(err)
		}
		newerTx, _, err := s.MaterializeV1Start(ctx, V1StartMaterialization{ChargerOCPPIdentity: tr.ChargerOCPPIdentity, OCPPConnectorNumber: tr.OCPPConnectorNumber, IDTag: startInput.IDTag, MeterStartWh: 2000, ActualStartedAt: now.Add(time.Second), ObservedAt: now.Add(time.Second), OCPPTransactionID: RandomTransactionID()})
		if err != nil {
			t.Fatalf("second materialization on the connector: %v", err)
		}
		newer := newerTx.HALTransactionID
		_ = newer
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 0 {
			t.Fatalf("rearmed despite newer transaction=%#v err=%v", rearmed, err)
		}
	})

	t.Run("other_charger_untouched", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		makeV1StopAmbiguous(t, s, f.transaction.HALTransactionID)
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, "CP-SOMEONE-ELSE", rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 0 {
			t.Fatalf("other charger rearmed=%#v err=%v", rearmed, err)
		}
		if workflow, err := s.GetV1StopWorkflow(ctx, f.transaction.HALTransactionID); err != nil || workflow.State != "AMBIGUOUS" {
			t.Fatalf("workflow=%#v err=%v", workflow, err)
		}
	})

	t.Run("accepted_and_rejected_are_never_rearmed", func(t *testing.T) {
		for _, status := range []string{"Accepted", "Rejected"} {
			f := newV1StopLifecycleFixture(t, s)
			halID := f.transaction.HALTransactionID
			if _, claimed, err := s.ClaimV1StopDelivery(ctx, halID); err != nil || !claimed {
				t.Fatalf("claim=%v err=%v", claimed, err)
			}
			if _, err := s.BeginV1StopDelivery(ctx, halID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.MarkV1StopDelivery(ctx, halID, status, status, ""); err != nil {
				t.Fatal(err)
			}
			if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 0 {
				t.Fatalf("%s rearmed=%#v err=%v", status, rearmed, err)
			}
		}
	})

	t.Run("restart_recovery_ambiguity_is_rearmed", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		halID := f.transaction.HALTransactionID
		if _, claimed, err := s.ClaimV1StopDelivery(ctx, halID); err != nil || !claimed {
			t.Fatalf("claim=%v err=%v", claimed, err)
		}
		if _, err := s.BeginV1StopDelivery(ctx, halID); err != nil {
			t.Fatal(err)
		}
		if err := s.RecoverV1StopDelivery(ctx); err != nil {
			t.Fatal(err)
		}
		if workflow, err := s.GetV1StopWorkflow(ctx, halID); err != nil || workflow.State != "AMBIGUOUS" {
			t.Fatalf("recovered workflow=%#v err=%v", workflow, err)
		}
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 1 {
			t.Fatalf("recovered rearmed=%#v err=%v", rearmed, err)
		}
	})

	t.Run("start_commands_are_never_rearmed", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		if _, err := s.db.ExecContext(ctx, `UPDATE v1_remote_commands SET state='AMBIGUOUS' WHERE cms_command_id=(SELECT cms_command_id FROM v1_transactions WHERE hal_transaction_id=$1)`, f.transaction.HALTransactionID); err != nil {
			t.Fatal(err)
		}
		makeV1StopAmbiguous(t, s, f.transaction.HALTransactionID)
		if rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, rearmLater(), testRearmMaxAttempts, 100); err != nil || len(rearmed) != 1 {
			t.Fatalf("rearmed=%#v err=%v", rearmed, err)
		}
		var startState string
		if err := s.db.QueryRowContext(ctx, `SELECT state FROM v1_remote_commands WHERE cms_command_id=(SELECT cms_command_id FROM v1_transactions WHERE hal_transaction_id=$1)`, f.transaction.HALTransactionID).Scan(&startState); err != nil || startState != "AMBIGUOUS" {
			t.Fatalf("start command state=%q err=%v", startState, err)
		}
	})

	t.Run("concurrent_rearm_and_claim_send_once", func(t *testing.T) {
		f := newV1StopLifecycleFixture(t, s)
		halID := f.transaction.HALTransactionID
		makeV1StopAmbiguous(t, s, halID)
		connectedAt := rearmLater()
		var wg sync.WaitGroup
		var mu sync.Mutex
		total, claims := 0, 0
		var firstErr error
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rearmed, err := s.RearmV1AmbiguousStops(ctx, f.transaction.ChargerOCPPIdentity, connectedAt, testRearmMaxAttempts, 100)
				claimed := false
				if err == nil {
					_, claimed, err = s.ClaimV1StopDelivery(ctx, halID)
				}
				mu.Lock()
				defer mu.Unlock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				total += len(rearmed)
				if claimed {
					claims++
				}
			}()
		}
		wg.Wait()
		if firstErr != nil || total != 1 || claims != 1 {
			t.Fatalf("rearmed=%d claims=%d err=%v", total, claims, firstErr)
		}
	})
}
