package promotion

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"
)

// Claim work in a single statement. A second node can recover an expired lease.
// Never hold a registration transaction open for the HTTP callback.
func (t *Tracker) flush(ctx context.Context, db *sql.DB) error {
	for i := 0; i < 32; i++ {
		var event, token string
		var registered int64
		err := db.QueryRowContext(ctx, `UPDATE promotion_registrations SET next_attempt=now()+interval '90 seconds'
      WHERE user_id=(SELECT user_id FROM promotion_registrations
        WHERE delivered_at IS NULL AND next_attempt<=now() ORDER BY next_attempt
        FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING event_id,action_id,registered`).Scan(&event, &token, &registered)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		r, err := t.post(ctx, map[string]any{"op": "signup", "event": event, "token": token, "registered": registered})
		if err != nil || !r.OK {
			break
		}
		if _, err = db.ExecContext(ctx, "UPDATE promotion_registrations SET delivered_at=now() WHERE event_id=$1 AND delivered_at IS NULL", event); err != nil {
			return err
		}
	}
	var pending int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM promotion_registrations WHERE delivered_at IS NULL").Scan(&pending); err != nil {
		return err
	}
	r, err := t.post(ctx, map[string]any{"op": "heartbeat", "pending": pending})
	if err != nil || !r.OK {
		return errors.New("promotion heartbeat unavailable")
	}
	return nil
}

func (t *Tracker) Run(ctx context.Context, db *sql.DB) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		cycle, cancel := context.WithTimeout(ctx, 12*time.Second)
		err := t.flush(cycle, db)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Print("promotion delivery unavailable, will retry")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
