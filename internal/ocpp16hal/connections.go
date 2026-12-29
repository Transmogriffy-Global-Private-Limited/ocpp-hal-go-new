package ocpp16hal

import (
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	ocpp16 "github.com/lorenzodonini/ocpp-go/ocpp1.6"
)

type connectionTracker struct {
	mu     sync.Mutex
	next   uint64
	active map[string]connectionRecord
}

type connectionRecord struct {
	ChargerID  string
	Key        string
	Generation uint64
	RemoteAddr string
	// PathSerial is the serial in the connection address, if it had one.
	PathSerial  string
	ConnectedAt time.Time
}

func newConnectionTracker() *connectionTracker {
	return &connectionTracker{
		active: map[string]connectionRecord{},
	}
}

func (t *connectionTracker) register(chargerID string, key string, remoteAddr string, pathSerial string) (connectionRecord, *connectionRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.next++

	record := connectionRecord{
		ChargerID:   chargerID,
		Key:         key,
		Generation:  t.next,
		RemoteAddr:  remoteAddr,
		PathSerial:  pathSerial,
		ConnectedAt: time.Now().UTC(),
	}

	var previous *connectionRecord
	if old, ok := t.active[chargerID]; ok {
		oldCopy := old
		previous = &oldCopy
	}

	t.active[chargerID] = record
	return record, previous
}

func (t *connectionTracker) unregisterIfCurrent(chargerID string, key string) (bool, *connectionRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()

	current, ok := t.active[chargerID]
	if !ok {
		return false, nil
	}

	currentCopy := current

	if current.Key != key {
		return false, &currentCopy
	}

	delete(t.active, chargerID)
	return true, &currentCopy
}

func (t *connectionTracker) current(chargerID string) (*connectionRecord, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	record, ok := t.active[chargerID]
	if !ok {
		return nil, false
	}
	copy := record
	return &copy, true
}

func (t *connectionTracker) identities() []string {
	t.mu.Lock()
	defer t.mu.Unlock()

	identities := make([]string, 0, len(t.active))
	for identity := range t.active {
		identities = append(identities, identity)
	}
	sort.Strings(identities)
	return identities
}

func connectionKey(chargePoint ocpp16.ChargePointConnection) string {
	value := reflect.ValueOf(chargePoint)
	if value.IsValid() {
		if value.Kind() == reflect.Interface && !value.IsNil() {
			value = value.Elem()
		}

		switch value.Kind() {
		case reflect.Ptr, reflect.Chan, reflect.Func, reflect.Map, reflect.Slice, reflect.UnsafePointer:
			if !value.IsNil() {
				return fmt.Sprintf("%s:%x", value.Type().String(), value.Pointer())
			}
		}
	}

	return fmt.Sprintf("%s:%s", chargePoint.ID(), chargePoint.RemoteAddr())
}
