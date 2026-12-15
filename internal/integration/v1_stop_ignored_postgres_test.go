package integration

import (
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/lorenzodonini/ocpp-go/ocpp1.6/core"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/store"
)

// A charger answers RemoteStop with Accepted but keeps charging. HAL re-sends
// the stop while the meter keeps rising (at most 3 times) and then marks the
// stop ignored for the CMS. A flat meter is never acted on.

const (
	testIgnoredFirstWait = 300 * time.Millisecond
	testIgnoredResendGap = 200 * time.Millisecond
)

type stopIgnoredHarness struct {
	*stopRearmHarness
	cp *contractChargePoint
}

// newStopIgnoredHarness reuses the 1.3 harness (one open transaction started
// at 12000 Wh with a 5000 Wh cap, charger offline), brings the charger back
// online and, when watch is true, turns the accepted-stop watch on.
func newStopIgnoredHarness(t *testing.T, watch bool) *stopIgnoredHarness {
	t.Helper()
	base := newStopRearmHarness(t)
	base.postgres.SetStopRejectRetryAfter(testStopRejectRetryAfter)
	base.hal.SetStopIgnoredWatch(watch)
	base.hal.SetStopIgnoredWatchTiming(testIgnoredFirstWait, testIgnoredResendGap)
	cp := newContractChargePoint(t, base.ids.Identity)
	cp.connect(t, base.port)
	t.Cleanup(cp.stop)
	return &stopIgnoredHarness{stopRearmHarness: base, cp: cp}
}

func (h *stopIgnoredHarness) postStop(t *testing.T, commandID string) {
	t.Helper()
	body := h.stopBody()
	body["cms_command_id"] = commandID
	response := contractRequest(t, http.MethodPost, h.api.URL+"/v1/remote-commands/stop", "cms-service-token", commandID, body)
	response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("stop status=%d", response.StatusCode)
	}
}

// acceptFirstStop posts the CMS stop after a first meter reading and waits
// for the charger's Accepted answer.
func (h *stopIgnoredHarness) acceptFirstStop(t *testing.T, meterWh int64) {
	t.Helper()
	h.cp.meter(t, h.transaction.OCPPTransactionID, meterWh)
	h.postStop(t, h.ids.StopCommandID)
	waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
	h.waitStops(t, 1)
}

func (h *stopIgnoredHarness) waitStops(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.cp.receivedRemoteStops()) == want {
			// Let the answer be recorded before the next step.
			time.Sleep(50 * time.Millisecond)
			if got := len(h.cp.receivedRemoteStops()); got != want {
				t.Fatalf("RemoteStop calls=%d want %d", got, want)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("RemoteStop calls=%d want %d", len(h.cp.receivedRemoteStops()), want)
}

type watchRow struct {
	state          string
	resends        int
	acceptedMeter  sql.NullInt64
	watchMeter     sql.NullInt64
	ignored        bool
	lastCategory   string
	deliveryCount  int
	acceptedAtSeen bool
}

func (h *stopIgnoredHarness) watch(t *testing.T) watchRow {
	t.Helper()
	var row watchRow
	var acceptedAt, ignoredAt sql.NullTime
	if err := h.db.QueryRowContext(h.ctx, `SELECT state,ignored_resends,accepted_meter_wh,watch_meter_wh,accepted_at,ignored_at,COALESCE(last_error_category,''),delivery_attempts FROM v1_stop_workflows WHERE hal_transaction_id=$1`, h.transaction.HALTransactionID).Scan(&row.state, &row.resends, &row.acceptedMeter, &row.watchMeter, &acceptedAt, &ignoredAt, &row.lastCategory, &row.deliveryCount); err != nil {
		t.Fatal(err)
	}
	row.ignored, row.acceptedAtSeen = ignoredAt.Valid, acceptedAt.Valid
	return row
}

// lastStopFact returns the newest command.updated fact of the first CMS stop.
func (h *stopIgnoredHarness) lastStopFact(t *testing.T) (state, category string, acceptedMeter sql.NullInt64, acceptedAt sql.NullString) {
	t.Helper()
	command, err := h.postgres.GetV1Command(h.ctx, h.ids.StopCommandID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRowContext(h.ctx, `SELECT payload->>'state',COALESCE(payload->>'last_error_category',''),(payload->>'stop_accepted_meter_wh')::bigint,payload->>'stop_accepted_at' FROM v1_fact_outbox WHERE fact_type='command.updated' AND aggregate_key=$1 ORDER BY created_at DESC,occurred_at DESC LIMIT 1`, command.HALCommandID).Scan(&state, &category, &acceptedMeter, &acceptedAt); err != nil {
		t.Fatal(err)
	}
	return state, category, acceptedMeter, acceptedAt
}

// waitAndTick sleeps past the given wait and runs one lifecycle pass.
func (h *stopIgnoredHarness) waitAndTick(t *testing.T, wait time.Duration) {
	t.Helper()
	time.Sleep(wait + 100*time.Millisecond)
	h.tick(t)
}

// W1: a rising meter after Accepted re-sends the stop 3 times, then the stop
// is marked ignored with the first acceptance meter; nothing is sent after.
func TestV1StopIgnoredIsResentThenMarkedIgnored(t *testing.T) {
	h := newStopIgnoredHarness(t, true)
	h.acceptFirstStop(t, 12100)
	row := h.watch(t)
	if !row.acceptedAtSeen || !row.acceptedMeter.Valid || row.acceptedMeter.Int64 != 12100 || row.watchMeter.Int64 != 12100 || row.resends != 0 {
		t.Fatalf("after first accept=%#v", row)
	}
	if state, _, meter, at := h.lastStopFact(t); state != "OCPP_ACCEPTED" || !meter.Valid || meter.Int64 != 12100 || !at.Valid {
		t.Fatalf("accepted fact state=%s meter=%v at=%v", state, meter, at)
	}

	// Inside the first wait nothing is re-sent, however much the meter rose.
	h.cp.meter(t, h.transaction.OCPPTransactionID, 12300)
	h.tick(t)
	h.waitStops(t, 1)

	meter := int64(12300)
	for resend := 1; resend <= store.DefaultV1StopIgnoredMaxResends; resend++ {
		wait := testIgnoredResendGap
		if resend == 1 {
			wait = testIgnoredFirstWait
		} else {
			meter += 100
			h.cp.meter(t, h.transaction.OCPPTransactionID, meter)
		}
		h.waitAndTick(t, wait)
		h.waitStops(t, 1+resend)
		waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_ACCEPTED")
		row = h.watch(t)
		if row.resends != resend || row.acceptedMeter.Int64 != 12100 || row.watchMeter.Int64 != meter || row.ignored {
			t.Fatalf("after re-send %d=%#v", resend, row)
		}
	}

	meter += 100
	h.cp.meter(t, h.transaction.OCPPTransactionID, meter)
	h.waitAndTick(t, testIgnoredResendGap)
	h.waitStops(t, 1+store.DefaultV1StopIgnoredMaxResends)
	row = h.watch(t)
	if !row.ignored || row.state != "OCPP_ACCEPTED" || row.lastCategory != store.V1StopIgnoredCategory || row.resends != store.DefaultV1StopIgnoredMaxResends {
		t.Fatalf("ignored row=%#v", row)
	}
	state, category, acceptedMeter, _ := h.lastStopFact(t)
	if state != "OCPP_ACCEPTED" || category != store.V1StopIgnoredCategory || acceptedMeter.Int64 != 12100 {
		t.Fatalf("ignored fact state=%s category=%s meter=%v", state, category, acceptedMeter)
	}

	// Once ignored, more energy sends nothing more.
	h.cp.meter(t, h.transaction.OCPPTransactionID, meter+500)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.waitStops(t, 1+store.DefaultV1StopIgnoredMaxResends)

	h.cp.stopTransaction(t, h.transaction.OCPPTransactionID, meter+600, core.ReasonRemote)
	if completed := waitForCompletion(t, h.postgres, h.transaction.HALTransactionID); completed.StopState != "COMPLETED" {
		t.Fatalf("completion=%#v", completed)
	}
}

// W2: with the watch off, an accepted stop is never sent again (behaviour
// before this change), though the acceptance evidence is still recorded.
func TestV1StopIgnoredWatchOffNeverResends(t *testing.T) {
	h := newStopIgnoredHarness(t, false)
	h.acceptFirstStop(t, 12100)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 13000)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 14000)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.waitStops(t, 1)
	row := h.watch(t)
	if row.resends != 0 || row.ignored || !row.acceptedAtSeen || row.acceptedMeter.Int64 != 12100 {
		t.Fatalf("watch off row=%#v", row)
	}
}

// W3: a meter that stays flat, or rises by less than the threshold, is not
// re-sent: that charger has most likely stopped and lost its end message.
func TestV1StopIgnoredFlatMeterIsNotResent(t *testing.T) {
	h := newStopIgnoredHarness(t, true)
	h.acceptFirstStop(t, 12100)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 12100)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 12100+store.DefaultV1StopIgnoredMinRiseWh-1)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.waitStops(t, 1)
	if row := h.watch(t); row.resends != 0 || row.ignored {
		t.Fatalf("flat row=%#v", row)
	}
	// Exactly the threshold counts.
	h.cp.meter(t, h.transaction.OCPPTransactionID, 12100+store.DefaultV1StopIgnoredMinRiseWh)
	h.tick(t)
	h.waitStops(t, 2)
}

// W4: the charger stops after the first re-send: a normal completion, never
// marked ignored.
func TestV1StopIgnoredChargerStopsAfterResend(t *testing.T) {
	h := newStopIgnoredHarness(t, true)
	h.acceptFirstStop(t, 12100)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 12400)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.waitStops(t, 2)
	h.cp.stopTransaction(t, h.transaction.OCPPTransactionID, 12420, core.ReasonRemote)
	waitForCompletion(t, h.postgres, h.transaction.HALTransactionID)
	h.waitAndTick(t, testIgnoredResendGap)
	h.waitStops(t, 2)
	if row := h.watch(t); row.ignored || row.state != "COMPLETED" {
		t.Fatalf("completed row=%#v", row)
	}
}

// W5: a re-send answered Rejected (the charger no longer knows the
// transaction) is not retried automatically, unlike a first rejection; its
// fact carries the acceptance meter. An explicit CMS stop still sends.
func TestV1StopRejectedAfterAcceptedIsNotAutoRetried(t *testing.T) {
	h := newStopIgnoredHarness(t, true)
	h.acceptFirstStop(t, 12100)
	h.cp.setRejectRemoteStops(true)
	h.cp.meter(t, h.transaction.OCPPTransactionID, 12400)
	h.waitAndTick(t, testIgnoredFirstWait)
	h.waitStops(t, 2)
	waitForWorkflow(t, h.postgres, h.transaction.HALTransactionID, "OCPP_REJECTED")
	state, _, acceptedMeter, _ := h.lastStopFact(t)
	if state != "OCPP_REJECTED" || acceptedMeter.Int64 != 12100 {
		t.Fatalf("rejected fact state=%s meter=%v", state, acceptedMeter)
	}

	// A meter cap and the deadline would retry a first rejection (1.3b).
	if _, err := h.db.ExecContext(h.ctx, `UPDATE v1_transactions SET stop_deadline_at=NOW()-INTERVAL '1 second' WHERE hal_transaction_id=$1`, h.transaction.HALTransactionID); err != nil {
		t.Fatal(err)
	}
	h.cp.meter(t, h.transaction.OCPPTransactionID, 17200)
	h.waitAndTick(t, testStopRejectRetryAfter)
	h.waitAndTick(t, testStopRejectRetryAfter)
	h.waitStops(t, 2)

	h.postStop(t, store.NewUUIDString())
	h.waitStops(t, 3)
}
