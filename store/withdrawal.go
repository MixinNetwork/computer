package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MixinNetwork/safe/common"
)

type ConfirmedWithdrawal struct {
	Hash      string
	TraceId   string
	CallId    string
	CreatedAt time.Time
}

var confirmedWithdrawalCols = []string{"hash", "trace_id", "call_id", "created_at"}

// WriteConfirmedWithdrawal records a confirmed withdrawal idempotently.
func (s *SQLite3Store) WriteConfirmedWithdrawal(ctx context.Context, w *ConfirmedWithdrawal) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	existed, err := s.checkExistence(ctx, tx, "SELECT hash FROM confirmed_withdrawals WHERE hash=? OR trace_id=?", w.Hash, w.TraceId)
	if err != nil || existed {
		return err
	}

	vals := []any{w.Hash, w.TraceId, w.CallId, w.CreatedAt}
	err = s.execOne(ctx, tx, buildInsertionSQL("confirmed_withdrawals", confirmedWithdrawalCols), vals...)
	if err != nil {
		return fmt.Errorf("INSERT confirmed_withdrawals %v", err)
	}

	return tx.Commit()
}

// ListUnconfirmedWithdrawalIds returns the withdrawal trace IDs of call that
// are not yet recorded in confirmed_withdrawals.
func (s *SQLite3Store) ListUnconfirmedWithdrawalIds(ctx context.Context, call *SystemCall) ([]string, error) {
	if !call.WithdrawalTraces.Valid {
		panic(call.RequestId)
	}
	ids := call.GetWithdrawalIds()
	if len(ids) == 0 {
		return nil, nil
	}

	s.mutex.RLock()
	defer s.mutex.RUnlock()

	placeholders := strings.Repeat("?, ", len(ids))
	placeholders = strings.TrimSuffix(placeholders, ", ")

	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	query := fmt.Sprintf("SELECT trace_id FROM confirmed_withdrawals WHERE trace_id IN (%s)", placeholders)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	confirmed := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		confirmed[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var unconfirmed []string
	for _, id := range ids {
		if !confirmed[id] {
			unconfirmed = append(unconfirmed, id)
		}
	}
	return unconfirmed, nil
}

func (s *SQLite3Store) CheckUnconfirmedWithdrawals(ctx context.Context, call *SystemCall) (bool, error) {
	ids, err := s.ListUnconfirmedWithdrawalIds(ctx, call)
	if err != nil {
		return true, err
	}
	return len(ids) > 0, nil
}
