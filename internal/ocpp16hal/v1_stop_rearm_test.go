package ocpp16hal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/store"
)

type stopRearmStoreSpy struct {
	store.V1Store
	mu          sync.Mutex
	calls       []stopRearmCall
	fail        bool
	returnCount int
}

type stopRearmCall struct {
	identity    string
	connectedAt time.Time
	maxAttempts int
	limit       int
}

func (s *stopRearmStoreSpy) RearmV1AmbiguousStops(_ context.Context, identity string, connectedAt time.Time, maxAttempts, limit int) ([]*store.V1StopWorkflow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, stopRearmCall{identity, connectedAt, maxAttempts, limit})
	if s.fail {
		return nil, errors.New("database unavailable")
	}
	out := make([]*store.V1StopWorkflow, s.returnCount)
	for i := range out {
		out[i] = &store.V1StopWorkflow{HALTransactionID: "tx", State: "PERSISTED", DeliveryAttempts: 1}
	}
	return out, nil
}

func (s *stopRearmStoreSpy) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func newStopRearmTestHAL(spy *stopRearmStoreSpy) *HAL {
	return &HAL{v1Store: spy, connections: newConnectionTracker(), logger: slog.New(slog.NewTextHandler(io.Discard, nil)), stopRearmGrace: 50 * time.Millisecond}
}

func TestStopRearmWaitsForGraceThenRunsOncePerConnection(t *testing.T) {
	spy := &stopRearmStoreSpy{}
	h := newStopRearmTestHAL(spy)
	first, _ := h.connections.register("CP-A", "k1", "addr", "")
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 0 {
		t.Fatal("re-arm ran inside the grace period")
	}
	time.Sleep(60 * time.Millisecond)
	h.rearmAmbiguousV1Stops(context.Background())
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 1 {
		t.Fatalf("calls=%d want 1 per connection", spy.callCount())
	}
	call := spy.calls[0]
	if call.identity != "CP-A" || !call.connectedAt.Equal(first.ConnectedAt) || call.maxAttempts != v1StopRearmMaxAttempts || call.limit != v1StopRearmBatch {
		t.Fatalf("call=%#v", call)
	}
	// A new connection (new generation) gets its own pass after its own grace.
	h.connections.register("CP-A", "k2", "addr", "")
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 1 {
		t.Fatal("re-arm ran inside the new connection's grace")
	}
	time.Sleep(60 * time.Millisecond)
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 2 {
		t.Fatalf("calls=%d want 2 after reconnect", spy.callCount())
	}
}

func TestStopRearmRetriesAfterFailureAndFullBatch(t *testing.T) {
	spy := &stopRearmStoreSpy{fail: true}
	h := newStopRearmTestHAL(spy)
	h.connections.register("CP-B", "k1", "addr", "")
	time.Sleep(60 * time.Millisecond)
	h.rearmAmbiguousV1Stops(context.Background())
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 2 {
		t.Fatalf("failed pass was marked done: calls=%d", spy.callCount())
	}
	spy.mu.Lock()
	spy.fail, spy.returnCount = false, v1StopRearmBatch
	spy.mu.Unlock()
	h.rearmAmbiguousV1Stops(context.Background())
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 4 {
		t.Fatalf("full batch was marked done: calls=%d", spy.callCount())
	}
	spy.mu.Lock()
	spy.returnCount = 1
	spy.mu.Unlock()
	h.rearmAmbiguousV1Stops(context.Background())
	h.rearmAmbiguousV1Stops(context.Background())
	if spy.callCount() != 5 {
		t.Fatalf("partial batch not marked done: calls=%d", spy.callCount())
	}
}

func TestStopRearmDefaultGraceIsThirtySeconds(t *testing.T) {
	h := New(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if h.v1StopRearmGrace() != 30*time.Second || v1StopRearmMaxAttempts != 5 {
		t.Fatalf("grace=%v attempts=%d", h.v1StopRearmGrace(), v1StopRearmMaxAttempts)
	}
	h.SetStopRearmGrace(0)
	if h.v1StopRearmGrace() != 30*time.Second {
		t.Fatal("non-positive grace changed the default")
	}
}
