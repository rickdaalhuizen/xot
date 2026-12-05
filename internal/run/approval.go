package run

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rickdaalhuizen/xot/internal/provider"
)

// An approval is valid for 15 minutes: long enough to pick up a phone, short enough that a forgotten prompt does not run hours later.
const approvalTTL = 15 * time.Minute

var (
	ErrNotPending  = errors.New("run: the approval is not pending")
	errExpired     = errors.New("run: the approval expired")
	errInterrupted = errors.New("run: a side-effecting call failed after it started")
)

type approvalPayload struct {
	ID              int64           `json:"id"`
	ToolName        string          `json:"tool_name"`
	Args            json.RawMessage `json:"args"`
	ExpiresAtUnixMs int64           `json:"expires_at_unix_ms"`
}

type Approval struct {
	ID              int64           `json:"id"`
	RunID           int64           `json:"run_id"`
	ToolName        string          `json:"tool_name"`
	Args            json.RawMessage `json:"args"`
	ExpiresAtUnixMs int64           `json:"expires_at_unix_ms"`
}

func argsHash(args []byte) string {
	sum := sha256.Sum256(args)
	return hex.EncodeToString(sum[:])
}

func (e *Engine) Pending(ctx context.Context) ([]Approval, error) {
	rows, err := e.db.Read.QueryContext(ctx, `SELECT id, run_id, tool_name, args_json, expires_at_unix_ms
		FROM approvals WHERE status = 'pending' AND expires_at_unix_ms > ? ORDER BY id`, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	approvals := []Approval{}
	for rows.Next() {
		var a Approval
		var args string
		if err := rows.Scan(&a.ID, &a.RunID, &a.ToolName, &args, &a.ExpiresAtUnixMs); err != nil {
			return nil, err
		}
		a.Args = json.RawMessage(args)
		approvals = append(approvals, a)
	}
	return approvals, rows.Err()
}

func (e *Engine) Decide(ctx context.Context, approvalID int64, approve bool) error {
	status := "denied"
	if approve {
		status = "approved"
	}
	now := time.Now().UnixMilli()
	res, err := e.db.Write.ExecContext(ctx, `UPDATE approvals SET status = ?, decided_at_unix_ms = ?
		WHERE id = ? AND status = 'pending' AND expires_at_unix_ms > ?`, status, now, approvalID, now)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		var exists bool
		if err := e.db.Read.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM approvals WHERE id = ?)`, approvalID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		e.notify()
		return ErrNotPending
	}
	e.notify()
	return nil
}

func (e *Engine) approvalStatus(ctx context.Context, approvalID int64) (status string, expiresAt int64, err error) {
	err = e.db.Read.QueryRowContext(ctx, `SELECT status, expires_at_unix_ms FROM approvals WHERE id = ?`, approvalID).Scan(&status, &expiresAt)
	return status, expiresAt, err
}

// The tool runs at most once: the executed mark is written before the call, and a restart in between leaves the run interrupted.
func (e *Engine) runWithApproval(ctx, runCtx context.Context, runID, fence int64, use provider.ToolUse, run func(context.Context, json.RawMessage) (string, error)) (string, bool, error) {
	expiresAt := time.Now().Add(approvalTTL).UnixMilli()
	var approvalID int64
	err := e.db.Tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `INSERT INTO approvals (run_id, tool_name, args_json, args_sha256, status, expires_at_unix_ms, created_at_unix_ms)
			SELECT id, ?, ?, ?, 'pending', ?, ? FROM runs WHERE id = ? AND fence_token = ? RETURNING id`,
			use.Name, string(use.Input), argsHash(use.Input), expiresAt, time.Now().UnixMilli(), runID, fence).Scan(&approvalID)
		if errors.Is(err, sql.ErrNoRows) {
			return errStaleFence
		}
		if err != nil {
			return err
		}
		if err := setState(ctx, tx, runID, fence, statePayload{State: AwaitingApproval}, ""); err != nil {
			return err
		}
		return appendEvent(ctx, tx, runID, fence, "approval", approvalPayload{approvalID, use.Name, use.Input, expiresAt})
	})
	if err != nil {
		return "", false, err
	}
	e.notify()

	for {
		changed := e.Changed()
		status, expiresAt, err := e.approvalStatus(ctx, approvalID)
		if err != nil {
			return "", false, err
		}
		if status == "pending" && time.Now().UnixMilli() >= expiresAt {
			if err := e.markExpired(ctx, approvalID); err != nil {
				return "", false, err
			}
			return "", false, errExpired
		}
		switch status {
		case "denied":
			return "the owner denied this call", true, e.resume(ctx, runID, fence)
		case "approved":
			return e.executeApproved(ctx, runCtx, runID, fence, approvalID, run)
		case "pending":
			wait := time.NewTimer(time.Until(time.UnixMilli(expiresAt)))
			select {
			case <-changed:
			case <-wait.C:
			case <-runCtx.Done():
				wait.Stop()
				return "", false, context.Cause(runCtx)
			}
			wait.Stop()
		default:
			return "", false, errExpired
		}
	}
}

func (e *Engine) markExpired(ctx context.Context, approvalID int64) error {
	_, err := e.db.Write.ExecContext(ctx, `UPDATE approvals SET status = 'expired' WHERE id = ? AND status = 'pending'`, approvalID)
	return err
}

func (e *Engine) resume(ctx context.Context, runID, fence int64) error {
	err := e.db.Tx(ctx, func(tx *sql.Tx) error {
		return setState(ctx, tx, runID, fence, statePayload{State: Running}, "")
	})
	if err == nil {
		e.notify()
	}
	return err
}

func (e *Engine) executeApproved(ctx, runCtx context.Context, runID, fence, approvalID int64, run func(context.Context, json.RawMessage) (string, error)) (string, bool, error) {
	var args, hash string
	err := e.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT args_json, args_sha256 FROM approvals WHERE id = ?`, approvalID).Scan(&args, &hash); err != nil {
			return err
		}
		if argsHash([]byte(args)) != hash {
			return fmt.Errorf("approval %d: the stored arguments do not match their hash", approvalID)
		}
		res, err := tx.ExecContext(ctx, `UPDATE approvals SET status = 'executed'
			WHERE id = ? AND status = 'approved' AND expires_at_unix_ms > ?`, approvalID, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return errExpired
		}
		return setState(ctx, tx, runID, fence, statePayload{State: Running}, "")
	})
	if err != nil {
		return "", false, err
	}
	e.notify()
	out, err := run(runCtx, json.RawMessage(args))
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", errInterrupted, err)
	}
	return out, false, nil
}
