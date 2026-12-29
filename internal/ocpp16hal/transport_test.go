package ocpp16hal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/state"
	"github.com/Transmogriffy-Global-Private-Limited/ocpp-hal-go-new/internal/store"
)

// connectionStore admits every charger except those named REFUSED and keeps
// the connection records in the order they were made.
type connectionStore struct {
	store.V1Store
	mu      sync.Mutex
	records []connectionStoreRecord
}

type connectionStoreRecord struct {
	identity         string
	generation       int64
	online, replaced bool
}

func (*connectionStore) ValidateV1ChargerAdmission(_ context.Context, identity, _ string) error {
	if identity == "REFUSED" {
		return errors.New("unknown charger")
	}
	return nil
}

func (s *connectionStore) RecordV1ChargerConnection(_ context.Context, identity string, generation int64, online, replaced bool, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, connectionStoreRecord{identity, generation, online, replaced})
	return nil
}

func (*connectionStore) RenewCurrentV1ChargerConnection(context.Context, string, int64, time.Time) error {
	return nil
}

func (*connectionStore) ListV1DispatchableChargerOperations(context.Context, string, int) ([]*store.V1ChargerOperation, error) {
	return nil, nil
}

func (s *connectionStore) of(identity string) []connectionStoreRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []connectionStoreRecord
	for _, record := range s.records {
		if record.identity == identity {
			found = append(found, record)
		}
	}
	return found
}

type halUnderTest struct {
	*HAL
	t     *testing.T
	store *connectionStore
	port  int
}

func startHALUnderTest(t *testing.T) *halUnderTest {
	t.Helper()
	records := &connectionStore{}
	h := &halUnderTest{HAL: New(state.NewRegistry(), records, slog.New(slog.NewTextHandler(io.Discard, nil))), t: t, store: records}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.port = free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	go h.Start(h.port, "/{ws:.*}")
	t.Cleanup(h.Stop)
	for deadline := time.Now().Add(3 * time.Second); ; {
		probe, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", h.port))
		if err == nil {
			_ = probe.Close()
			return h
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *halUnderTest) dial(address string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Subprotocols: []string{"ocpp1.6"}}
	conn, _, err := dialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/%s", h.port, address), nil)
	return conn, err
}

func (h *halUnderTest) connect(address string) *websocket.Conn {
	h.t.Helper()
	conn, err := h.dial(address)
	if err != nil {
		h.t.Fatalf("connect %s: %v", address, err)
	}
	h.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// heartbeat sends one message and waits for its answer.
func (h *halUnderTest) heartbeat(conn *websocket.Conn) error {
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`[2,"beat","Heartbeat",{}]`)); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := conn.ReadMessage()
	return err
}

func (h *halUnderTest) clearCache(identity string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status, err := h.ClearCache(ctx, identity)
	if err == nil && status != "Accepted" {
		err = fmt.Errorf("status %q", status)
	}
	return err
}

// acceptCommands answers every command with Accepted until the end.
func acceptCommands(conn *websocket.Conn) {
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var frame []any
		if json.Unmarshal(message, &frame) == nil && len(frame) == 4 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`[3,"%s",{"status":"Accepted"}]`, frame[1])))
		}
	}
}

func TestDroppedChargersNeverFreezeOrCrashTheOthers(t *testing.T) {
	h := startHALUnderTest(t)
	healthy := h.connect("HEALTHY")
	for round := 0; round < 100; round++ {
		var wait sync.WaitGroup
		for n := 0; n < 4; n++ {
			wait.Add(1)
			go func(n int) {
				defer wait.Done()
				conn, err := h.dial(fmt.Sprintf("DROP-%d-%d", round, n))
				if err != nil {
					return
				}
				for m := 0; m < 5; m++ {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`[2,"%d","Heartbeat",{}]`, m)))
				}
				_ = conn.UnderlyingConn().Close()
			}(n)
		}
		wait.Wait()
		if err := h.heartbeat(healthy); err != nil {
			t.Fatalf("round %d: a healthy charger got no answer: %v", round, err)
		}
	}
}

func TestNewestConnectionReplacesTheOlder(t *testing.T) {
	for _, form := range []struct{ first, second string }{
		{"CP", "CP"}, {"CP", "CP/SN"}, {"CP/SN", "CP"}, {"CP/SN", "CP/SN"},
	} {
		t.Run(strings.ReplaceAll(form.first+" then "+form.second, "/", "-"), func(t *testing.T) {
			h := startHALUnderTest(t)
			older := h.connect(form.first)
			if err := h.heartbeat(older); err != nil {
				t.Fatal(err)
			}
			onItsWay := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, err := h.ClearCache(ctx, "CP")
				onItsWay <- err
			}()
			_ = older.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, _, err := older.ReadMessage(); err != nil {
				t.Fatalf("the older connection did not get the command: %v", err)
			}

			newer := h.connect(form.second)
			go acceptCommands(newer)
			if err := <-onItsWay; err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the unanswered command must fail at once, got %v", err)
			}
			if _, _, err := older.ReadMessage(); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
				t.Fatalf("older connection ended with %v", err)
			}
			waitFor(t, func() bool { _, ok := h.connections.current("CP"); return ok && len(h.store.of("CP")) == 3 })
			if err := h.clearCache("CP"); err != nil {
				t.Fatalf("command on the new connection: %v", err)
			}
			want := []connectionStoreRecord{{"CP", 1, true, false}, {"CP", 1, false, false}, {"CP", 2, true, true}}
			if got := h.store.of("CP"); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("connection records %v, want %v", got, want)
			}
		})
	}
}

func TestRefusedAddressNeverTouchesTheOpenConnection(t *testing.T) {
	h := startHALUnderTest(t)
	charger := h.connect("CP")
	for _, address := range []string{"REFUSED", "REFUSED/CP", "CP/SN/extra", "CP//SN"} {
		if conn, err := h.dial(address); err == nil {
			_ = conn.Close()
			t.Fatalf("%s was let in", address)
		}
	}
	if err := h.heartbeat(charger); err != nil {
		t.Fatalf("the open connection was disturbed: %v", err)
	}
	if got := h.store.of("CP"); len(got) != 1 {
		t.Fatalf("connection records %v", got)
	}
}

// A charger on a poor network may reconnect any number of times in a row. It
// is let in and served every time, with no limit, delay or block.
func TestFlakyChargerIsNeverLockedOut(t *testing.T) {
	const reconnects = 300
	h := startHALUnderTest(t)
	started := time.Now()
	for n := 0; n < reconnects; n++ {
		// The older connection is left open, as when the network drops it.
		conn, err := h.dial("FLAKY")
		if err != nil {
			t.Fatalf("reconnect %d was refused: %v", n, err)
		}
		defer conn.Close()
		if err := h.heartbeat(conn); err != nil {
			t.Fatalf("reconnect %d was not served: %v", n, err)
		}
	}
	if took := time.Since(started); took > 30*time.Second {
		t.Fatalf("%d reconnects took %v, so they are being slowed down", reconnects, took)
	}
	if got := len(h.store.of("FLAKY")); got != 2*reconnects-1 {
		t.Fatalf("connection records %d, want %d", got, 2*reconnects-1)
	}
}

func TestManyConnectionsAtOnceLeaveExactlyOne(t *testing.T) {
	h := startHALUnderTest(t)
	for round := 0; round < 20; round++ {
		var wait sync.WaitGroup
		var ended sync.Map
		conns := make([]*websocket.Conn, 30)
		for n := range conns {
			wait.Add(1)
			go func(n int) {
				defer wait.Done()
				address := "CP"
				if n%2 == 0 {
					address = "CP/SN"
				}
				conn, err := h.dial(address)
				if err != nil {
					t.Error(err)
					return
				}
				conns[n] = conn
				go func() {
					acceptCommands(conn)
					ended.Store(n, true)
				}()
			}(n)
		}
		wait.Wait()
		if t.Failed() {
			return
		}
		waitFor(t, func() bool {
			count := 0
			ended.Range(func(any, any) bool { count++; return true })
			return count == len(conns)-1
		})
		waitFor(t, func() bool { _, ok := h.connections.current("CP"); return ok })
		if err := h.clearCache("CP"); err != nil {
			t.Fatalf("round %d: command to the one left: %v", round, err)
		}
		for _, conn := range conns {
			_ = conn.Close()
		}
		waitFor(t, func() bool { _, ok := h.connections.current("CP"); return !ok })
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
	}
}
