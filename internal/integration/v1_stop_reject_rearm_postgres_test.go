package integration

import (
	"net/http"
	"testing"
	"time"

	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/store"
)

// Follow-up 1.3b (owner decision 2026-12-09): a stop the charger answered with
// Rejected is sent again when a new stop reason arrives. An explicit CMS stop
// re-arms it at once; a meter cap or the duration deadline re-arms it only
// after the retry delay and below the attempt cap.

const testStopRejectRetryAfter = 300 * time.Millisecond

type stopRejectHarness struct {
	*stopRearmHarness
	cp *contractChargePoint
}

// newStopRejectHarness reuses the 1.3 harness (one open transaction, charger
// offline) and brings the charger back online with RemoteStop rejection on.
func newStopRejectHarness(t *testing.T) *stopRejectHarness {
	t.Helper()
	base := newStopRearmHarness(t)
	base.postgres.SetStopRejectRetryAfter(testStopRejectRetryAfter)
	cp := newContractChargePoint(t, base.ids.Identity)
	cp.setRejectRemoteStops(true)
	cp.connect(t, base.port)
	t.Cleanup(cp.stop)
	return &stopRejectHarness{stopRearmHarness: base, cp: cp}
}

// postStop sends one CMS stop command with its own command ID and returns the
// HTTP status.
func (h *stopRejectHarness) postStop(t *testing.T, commandID string) int {
	t.Helper()
	body := h.stopBody()
	body["cms_command_id"] = commandID
	response := contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/stop", "cms-service-token", commandID, body)
	response.Body.Close()
	return response.StatusCode
}

// rejectFirstStop posts the first CMS stop and waits for the charger's
// Rejected answer to be recorded.
func (h *stopRejectHarness) rejectFirstStop(t *testing.T) {
	t.Helper()
	if status := h.postStop(t, h.ids.StopCommandID); status != http.StatusAccepted {
		t.Fatalf("first stop status=%d", status)
	}
	workflow := waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_REJECTED")
	if workflow.DeliveryAttempts != 1 || len(h.cp.receivedRemoteStops()) != 1 {
		t.Fatalf("first stop workflow=%#v stops=%v", workflow, h.cp.receivedRemoteStops())
	}
}

func (h *stopRejectHarness) commandState(t *testing.T, commandID string) string {
	t.Helper()
	command, err := h.postgres.GetV1Command(h.ctx, commandID)
	if err != nil {
		t.Fatal(err)
	}
	return command.State
}

func (h *stopRejectHarness) workflow(t *testing.T) *store.V1StopWorkflow {
	t.Helper()
	workflow, err := h.postgres.GetV1StopWorkflow(h.ctx, h.transaction.HALTransactionID)
	if err != nil {
		t.Fatal(err)
	}
	return workflow
}

func (h *stopRejectHarness) expectStops(t *testing.T, want int) {
	t.Helper()
	stops := h.cp.receivedRemoteStops()
	if len(stops) != want {
		t.Fatalf("RemoteStop calls=%v want %d", stops, want)
	}
	for _, id := range stops {
		if int64(id) != h.transaction.OCPPTransactionID {
			t.Fatalf("RemoteStop calls=%v want transaction %d only", stops, h.transaction.OCPPTransactionID)
		}
	}
}

func (h *stopRejectHarness) makeOverdue(t *testing.T) {
	t.Helper()
	if _, err := h.db.ExecContext(h.ctx, `UPDATE v1_transactions SET stop_deadline_at=NOW()-INTERVAL '1 second' WHERE hal_transaction_id=$1`, h.transaction.HALTransactionID); err != nil {
		t.Fatal(err)
	}
}

// H1 + H7: a new CMS stop after a rejection sends RemoteStop again with the
// same OCPP transaction ID; the earlier command keeps its own answer.
func TestV1StopRejectedIsResentForNewCMSStop(t *testing.T) {
	h := newStopRejectHarness(t)
	h.rejectFirstStop(t)
	if state := h.commandState(t, h.ids.StopCommandID); state != "OCPP_REJECTED" {
		t.Fatalf("first command state=%s", state)
	}

	h.cp.setRejectRemoteStops(false)
	second := store.NewUUIDString()
	if status := h.postStop(t, second); status != http.StatusAccepted {
		t.Fatalf("second stop status=%d", status)
	}
	workflow := waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
	if workflow.DeliveryAttempts != 2 {
		t.Fatalf("workflow=%#v", workflow)
	}
	h.expectStops(t, 2)
	if state := h.commandState(t, second); state != "OCPP_ACCEPTED" {
		t.Fatalf("second command state=%s", state)
	}
	if state := h.commandState(t, h.ids.StopCommandID); state != "OCPP_REJECTED" {
		t.Fatalf("first command changed to %s", state)
	}

	h.cp.stopTransaction(t, h.transaction.OCPPTransactionID, 12500, core.ReasonRemote)
	completed := waitForCompletion(t, h.postgres, h.transaction.HALTransactionID)
	if completed.StopState != "COMPLETED" {
		t.Fatalf("completion=%#v", completed)
	}
}

// H5: an explicit CMS stop is sent even after the automatic attempt cap.
func TestV1StopRejectedCMSStopIgnoresAutomaticAttemptCap(t *testing.T) {
	h := newStopRejectHarness(t)
	h.rejectFirstStop(t)
	if _, err := h.db.ExecContext(h.ctx, `UPDATE v1_stop_workflows SET delivery_attempts=$2 WHERE hal_transaction_id=$1`, h.transaction.HALTransactionID, store.V1StopAutoRetryMaxAttempts); err != nil {
		t.Fatal(err)
	}
	if status := h.postStop(t, store.NewUUIDString()); status != http.StatusAccepted {
		t.Fatalf("second stop status=%d", status)
	}
	workflow := waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_REJECTED")
	if workflow.DeliveryAttempts != store.V1StopAutoRetryMaxAttempts+1 {
		t.Fatalf("workflow=%#v", workflow)
	}
	h.expectStops(t, 2)
}

// H2: a meter sample over the energy cap re-sends a rejected stop only once
// the rejection is older than the retry delay.
func TestV1StopRejectedIsResentByMeterCapAfterRetryDelay(t *testing.T) {
	h := newStopRejectHarness(t)
	h.rejectFirstStop(t)
	h.cp.setRejectRemoteStops(false)

	// The harness transaction started at 12000 Wh with a 5000 Wh cap.
	h.cp.meter(t, h.transaction.OCPPTransactionID, 17100)
	h.tick(t)
	h.expectStops(t, 1)
	if state := h.workflow(t).State; state != "OCPP_REJECTED" {
		t.Fatalf("re-armed inside retry delay: state=%s", state)
	}

	time.Sleep(testStopRejectRetryAfter + 100*time.Millisecond)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 17200)
	workflow := waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
	if workflow.DeliveryAttempts != 2 {
		t.Fatalf("workflow=%#v", workflow)
	}
	h.expectStops(t, 2)
	if state := h.commandState(t, h.ids.StopCommandID); state != "OCPP_REJECTED" {
		t.Fatalf("first command changed to %s", state)
	}
}

// H3 + H4: the duration deadline re-sends a rejected stop after the retry
// delay, and automatic re-sends stop at the attempt cap.
func TestV1StopRejectedDeadlineRetriesUpToAttemptCap(t *testing.T) {
	h := newStopRejectHarness(t)
	h.rejectFirstStop(t)
	h.makeOverdue(t)

	h.tick(t)
	h.expectStops(t, 1)

	for range store.V1StopAutoRetryMaxAttempts + 2 {
		time.Sleep(testStopRejectRetryAfter + 100*time.Millisecond)
		h.tick(t)
	}
	h.expectStops(t, store.V1StopAutoRetryMaxAttempts)
	workflow := h.workflow(t)
	if workflow.State != "OCPP_REJECTED" || workflow.DeliveryAttempts != store.V1StopAutoRetryMaxAttempts {
		t.Fatalf("workflow=%#v", workflow)
	}
}

// H6 + H9: once the charger completes the transaction, neither a new CMS stop
// nor the deadline sends anything.
func TestV1StopRejectedIsNotResentAfterCompletion(t *testing.T) {
	h := newStopRejectHarness(t)
	h.rejectFirstStop(t)
	h.cp.stopTransaction(t, h.transaction.OCPPTransactionID, 12400, core.ReasonLocal)
	waitForCompletion(t, h.postgres, h.transaction.HALTransactionID)
	h.makeOverdue(t)

	h.cp.setRejectRemoteStops(false)
	if status := h.postStop(t, store.NewUUIDString()); status == http.StatusAccepted {
		t.Fatalf("stop for a completed transaction accepted")
	}
	time.Sleep(testStopRejectRetryAfter + 100*time.Millisecond)
	h.tick(t)
	h.expectStops(t, 1)
	if workflow := h.workflow(t); workflow.State != "COMPLETED" {
		t.Fatalf("workflow=%#v", workflow)
	}
}

// H8: a new CMS stop leaves an OCPP_ACCEPTED workflow as it is (the charger
// promised to stop; gap Q5 is handled separately).
func TestV1StopAcceptedIsNotResentForNewCMSStop(t *testing.T) {
	h := newStopRejectHarness(t)
	h.cp.setRejectRemoteStops(false)
	if status := h.postStop(t, h.ids.StopCommandID); status != http.StatusAccepted {
		t.Fatalf("first stop status=%d", status)
	}
	waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
	second := store.NewUUIDString()
	if status := h.postStop(t, second); status != http.StatusAccepted {
		t.Fatalf("second stop status=%d", status)
	}
	time.Sleep(testStopRejectRetryAfter + 100*time.Millisecond)
	h.tick(t)
	h.expectStops(t, 1)
	if workflow := h.workflow(t); workflow.State != "OCPP_ACCEPTED" || workflow.DeliveryAttempts != 1 {
		t.Fatalf("workflow=%#v", workflow)
	}
	if state := h.commandState(t, second); state != "PERSISTED" {
		t.Fatalf("second command state=%s", state)
	}
}

// H8: a new CMS stop on the current connection leaves an AMBIGUOUS workflow
// for the 1.3 reconnect rule.
func TestV1StopAmbiguousIsNotResentForNewCMSStop(t *testing.T) {
	h := newStopRearmHarness(t)
	h.postgres.SetStopRejectRetryAfter(testStopRejectRetryAfter)
	h.stopWhileOffline(t)
	cp := newContractChargePoint(t, h.ids.Identity)
	cp.connect(t, h.port)
	defer cp.stop()
	body := h.stopBody()
	second := store.NewUUIDString()
	body["cms_command_id"] = second
	response := contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/stop", "cms-service-token", second, body)
	response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("second stop status=%d", response.StatusCode)
	}
	if stops := cp.receivedRemoteStops(); len(stops) != 0 {
		t.Fatalf("RemoteStop sent for AMBIGUOUS workflow inside grace: %v", stops)
	}
	if workflow, err := h.postgres.GetV1StopWorkflow(h.ctx, h.transaction.HALTransactionID); err != nil || workflow.State != "AMBIGUOUS" {
		t.Fatalf("workflow=%#v err=%v", workflow, err)
	}
}
