package repository

import (
	"context"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// SetCodexUnauthorized is used only by the verified HTTP 401 branch. A late
// response cannot claim a pre-existing error, an operator stop or a new grant.
func (r *accountRepository) SetCodexUnauthorized(ctx context.Context, sent *service.Account) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	client := tx.Client()
	if _, err = client.ExecContext(ctx, "SELECT id FROM accounts WHERE id=$1 AND deleted_at IS NULL FOR UPDATE", sent.ID); err != nil {
		return err
	}
	current, err := r.GetByID(dbent.NewTxContext(ctx, tx), sent.ID)
	if err != nil {
		return err
	}
	generation := service.CodexPoolGeneration(current)
	if generation == "" || generation != service.CodexPoolGeneration(sent) ||
		current.GetChatGPTUserID() != sent.GetChatGPTUserID() || current.GetChatGPTUserID() == "" {
		return nil
	}
	if current.Status == service.StatusError {
		// A fresh failure on an already replaced grant supersedes the prior
		// approval. Never turn a pre-existing error into a 401 origin.
		if _, err = client.ExecContext(ctx, `DELETE FROM codex_auth_recoveries WHERE account_id=$1 AND rotated_at IS NOT NULL`, sent.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if current.Status != service.StatusActive {
		return nil
	}
	if _, err = client.ExecContext(ctx, `UPDATE accounts SET status='error',schedulable=false,
        error_message=COALESCE(NULLIF(error_message,''),'Codex upstream authentication failed (401)'), updated_at=clock_timestamp()
        WHERE id=$1`, sent.ID); err != nil {
		return err
	}
	if current.Schedulable && current.ErrorMessage == "" && sent.Schedulable && sent.Status == service.StatusActive {
		if _, err = client.ExecContext(ctx, `INSERT INTO codex_auth_recoveries(account_id,failed_generation) VALUES($1,$2)`, sent.ID, generation); err != nil {
			return err
		}
	}
	if err = enqueueSchedulerOutbox(ctx, client, service.SchedulerOutboxEventAccountChanged, &sent.ID, nil, nil); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.syncSchedulerAccountSnapshot(ctx, sent.ID)
	return nil
}
