package store

import (
	"context"
	"database/sql"
	"time"
)

// A charger can answer RemoteStopTransaction with Accepted and then keep
// charging without ever sending StopTransaction. Nothing else re-sends an
// accepted stop, so the watch below does: when the meter keeps rising after
// an acceptance it re-sends the same stop a few times, and when the charger
// still keeps charging it marks the stop ignored and tells the CMS.

const (
	// DefaultV1StopIgnoredFirstWait is how long after the first acceptance the
	// charger may keep delivering energy before the stop is re-sent.
	DefaultV1StopIgnoredFirstWait = 90 * time.Second
	// DefaultV1StopIgnoredResendGap is the wait after each re-sent stop the
	// charger accepted again.
	DefaultV1StopIgnoredResendGap = 60 * time.Second
	// DefaultV1StopIgnoredMinRiseWh is the energy since the latest acceptance
	// that counts as "still charging"; smaller rises are meter noise.
	DefaultV1StopIgnoredMinRiseWh = 20
	// DefaultV1StopIgnoredMaxResends bounds the re-sends before the stop is
	// marked ignored.
	DefaultV1StopIgnoredMaxResends = 3
)

// V1StopResentWhileChargingDetail marks a workflow returned to PERSISTED
// because the charger accepted the stop but kept charging.
const V1StopResentWhileChargingDetail = "re-sent: charger accepted the stop but kept charging"

// V1StopIgnoredCategory is the last_error_category of a stop the charger
// accepted but kept charging through every re-send.
const V1StopIgnoredCategory = "stop_ignored"

const v1StopIgnoredDetail = "charger accepted the stop but kept charging after every re-send"

// V1StopIgnoredWatchConfig holds the watch thresholds. Zero values use the
// defaults above.
type V1StopIgnoredWatchConfig struct {
	FirstWait  time.Duration
	ResendGap  time.Duration
	MinRiseWh  int64
	MaxResends int
	Limit      int
}

func (c V1StopIgnoredWatchConfig) withDefaults() V1StopIgnoredWatchConfig {
	if c.FirstWait <= 0 {
		c.FirstWait = DefaultV1StopIgnoredFirstWait
	}
	if c.ResendGap <= 0 {
		c.ResendGap = DefaultV1StopIgnoredResendGap
	}
	if c.MinRiseWh <= 0 {
		c.MinRiseWh = DefaultV1StopIgnoredMinRiseWh
	}
	if c.MaxResends <= 0 {
		c.MaxResends = DefaultV1StopIgnoredMaxResends
	}
	if c.Limit <= 0 {
		c.Limit = 50
	}
	return c
}

// V1StopWatchAction reports what the watch did to one workflow.
type V1StopWatchAction struct {
	HALTransactionID string
	// Resent is true when the stop went back to PERSISTED for another send;
	// false when it was marked ignored.
	Resent         bool
	IgnoredResends int
	AcceptedMeter  int64
	LatestMeter    int64
}

// v1StopIgnoredCandidate selects an accepted, open, not-yet-ignored stop
// whose wait has passed (90 s after the first acceptance, 60 s after a
// re-send) and whose meter rose by at least the threshold since the latest
// acceptance. Every time is the database clock that wrote updated_at.
// Parameters: $1 first wait seconds, $2 re-send gap seconds, $3 minimum rise.
const v1StopIgnoredCandidate = `w.state='OCPP_ACCEPTED' AND w.ignored_at IS NULL AND w.accepted_at IS NOT NULL AND w.watch_meter_wh IS NOT NULL
 AND t.completed_at IS NULL AND t.latest_meter_wh IS NOT NULL AND t.latest_meter_wh - w.watch_meter_wh >= $3::bigint
 AND w.updated_at <= NOW() - make_interval(secs => CASE WHEN w.ignored_resends = 0 THEN $1::double precision ELSE $2::double precision END)`

// WatchV1AcceptedStops re-sends accepted stops of chargers that keep
// charging, up to MaxResends times, and then marks them ignored. A re-sent
// stop returns to PERSISTED with its linked STOP commands (command.updated
// facts) and is sent by the ordinary claim. An ignored stop keeps its state;
// its commands get the stop_ignored category and a command.updated fact
// carrying the first acceptance meter. A meter that stays flat is never acted
// on: that charger has most likely stopped and only lost its end message.
func (s *PostgresStore) WatchV1AcceptedStops(ctx context.Context, config V1StopIgnoredWatchConfig) ([]V1StopWatchAction, error) {
	config = config.withDefaults()
	first, gap := config.FirstWait.Seconds(), config.ResendGap.Seconds()
	rows, err := s.db.QueryContext(ctx, `SELECT w.hal_transaction_id::text FROM v1_stop_workflows w JOIN v1_transactions t ON t.hal_transaction_id=w.hal_transaction_id WHERE `+v1StopIgnoredCandidate+` ORDER BY w.updated_at,w.hal_transaction_id LIMIT $4`, first, gap, config.MinRiseWh, config.Limit)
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
	actions := make([]V1StopWatchAction, 0, len(candidates))
	for _, halID := range candidates {
		var action *V1StopWatchAction
		err := s.withV1StopLifecycleTransaction(ctx, func(tx *sql.Tx) error {
			action = nil
			// Same lock order as every other stop path: transaction, then workflow.
			locked, err := s.lockV1StopLifecycleRows(ctx, tx, halID)
			if err != nil {
				return err
			}
			if locked.Transaction.CompletedAt != nil || locked.Workflow == nil || locked.Workflow.State != "OCPP_ACCEPTED" {
				return nil
			}
			var resends int
			var acceptedMeter, latestMeter int64
			err = tx.QueryRowContext(ctx, `SELECT w.ignored_resends,w.accepted_meter_wh,t.latest_meter_wh FROM v1_stop_workflows w JOIN v1_transactions t ON t.hal_transaction_id=w.hal_transaction_id WHERE w.hal_transaction_id=$4 AND `+v1StopIgnoredCandidate, first, gap, config.MinRiseWh, halID).Scan(&resends, &acceptedMeter, &latestMeter)
			if err == sql.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
			if resends < config.MaxResends {
				if err := s.resendIgnoredV1StopTx(ctx, tx, halID); err != nil {
					return err
				}
				action = &V1StopWatchAction{HALTransactionID: halID, Resent: true, IgnoredResends: resends + 1, AcceptedMeter: acceptedMeter, LatestMeter: latestMeter}
				return nil
			}
			if err := s.markIgnoredV1StopTx(ctx, tx, halID); err != nil {
				return err
			}
			action = &V1StopWatchAction{HALTransactionID: halID, IgnoredResends: resends, AcceptedMeter: acceptedMeter, LatestMeter: latestMeter}
			return nil
		})
		if err != nil {
			return actions, err
		}
		if action != nil {
			actions = append(actions, *action)
		}
	}
	return actions, nil
}

func (s *PostgresStore) resendIgnoredV1StopTx(ctx context.Context, tx *sql.Tx, halID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET state='PERSISTED',ignored_resends=ignored_resends+1,last_error_category='rearmed',last_error_detail=$2,claimed_until=NULL,updated_at=NOW() WHERE hal_transaction_id=$1 AND state='OCPP_ACCEPTED'`, halID, V1StopResentWhileChargingDetail); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE v1_transactions SET stop_state='PERSISTED',updated_at=NOW() WHERE hal_transaction_id=$1 AND completed_at IS NULL`, halID); err != nil {
		return err
	}
	commandIDs, err := updateV1StopCommandsTx(ctx, tx, `UPDATE v1_remote_commands SET state='PERSISTED',last_error_category='rearmed',last_error_detail=$2,claimed_until=NULL,updated_at=NOW() WHERE stop_workflow_transaction_id=$1 AND kind='STOP' AND state='OCPP_ACCEPTED' RETURNING cms_command_id::text`, halID, V1StopResentWhileChargingDetail)
	if err != nil {
		return err
	}
	return s.insertV1StopCommandFactsTx(ctx, tx, halID, commandIDs)
}

func (s *PostgresStore) markIgnoredV1StopTx(ctx context.Context, tx *sql.Tx, halID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE v1_stop_workflows SET ignored_at=NOW(),last_error_category=$2,last_error_detail=$3,updated_at=NOW() WHERE hal_transaction_id=$1 AND state='OCPP_ACCEPTED' AND ignored_at IS NULL`, halID, V1StopIgnoredCategory, v1StopIgnoredDetail); err != nil {
		return err
	}
	commandIDs, err := updateV1StopCommandsTx(ctx, tx, `UPDATE v1_remote_commands SET last_error_category=$2,last_error_detail=$3,updated_at=NOW() WHERE stop_workflow_transaction_id=$1 AND kind='STOP' AND state='OCPP_ACCEPTED' RETURNING cms_command_id::text`, halID, V1StopIgnoredCategory, v1StopIgnoredDetail)
	if err != nil {
		return err
	}
	return s.insertV1StopCommandFactsTx(ctx, tx, halID, commandIDs)
}

func updateV1StopCommandsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
