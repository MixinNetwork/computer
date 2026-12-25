package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/MixinNetwork/safe/common"
	"github.com/MixinNetwork/safe/mtg"
	"github.com/MixinNetwork/safe/util"
	"github.com/gagliardetto/solana-go"
)

const (
	CallTypeDeposit     = "deposit"
	CallTypeMain        = "main"
	CallTypePrepare     = "prepare"
	CallTypePostProcess = "post_process"
)

type SystemCall struct {
	RequestId        string
	Superior         string
	RequestHash      string
	Type             string
	NonceAccount     string
	Public           string
	SkipPostProcess  bool
	MessageHash      string
	Raw              string
	State            int64
	WithdrawalTraces sql.NullString
	Signature        sql.NullString
	RequestSignerAt  sql.NullTime
	Hash             sql.NullString
	RefundTraces     sql.NullString
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

var systemCallCols = []string{"id", "superior_id", "request_hash", "call_type", "nonce_account", "public", "skip_postprocess", "message_hash", "raw", "state", "withdrawal_traces", "signature", "request_signer_at", "hash", "refund_traces", "created_at", "updated_at"}

func systemCallFromRow(row Row) (*SystemCall, error) {
	var c SystemCall
	err := row.Scan(&c.RequestId, &c.Superior, &c.RequestHash, &c.Type, &c.NonceAccount, &c.Public, &c.SkipPostProcess, &c.MessageHash, &c.Raw, &c.State, &c.WithdrawalTraces, &c.Signature, &c.RequestSignerAt, &c.Hash, &c.RefundTraces, &c.CreatedAt, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &c, err
}

func (c *SystemCall) GetWithdrawalIds() []string {
	return util.SplitIds(c.WithdrawalTraces.String, ",")
}

func (c *SystemCall) GetRefundIds() []string {
	return util.SplitIds(c.RefundTraces.String, ",")
}

func (c *SystemCall) UserIdFromPublicPath() string {
	data := common.DecodeHexOrPanic(c.Public)
	if len(data) != 16 {
		panic(fmt.Errorf("invalid public of system call: %v", c))
	}
	if bytes.Equal(data[8:], DefaultPath) {
		panic(fmt.Errorf("invalid user id"))
	}
	id := new(big.Int).SetBytes(data[8:])
	return id.String()
}

func (c *SystemCall) MessageBytes() []byte {
	tx, err := solana.TransactionFromBase64(c.Raw)
	if err != nil {
		panic(err)
	}
	msg, err := tx.Message.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return msg
}

func (c *SystemCall) MessageHex() string {
	return hex.EncodeToString(c.MessageBytes())
}

func (s *SQLite3Store) WriteInitialSystemCallWithRequest(ctx context.Context, req *Request, call *SystemCall, os []*UserOutput) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	err = s.writeSystemCall(ctx, tx, call)
	if err != nil {
		return err
	}

	for _, o := range os {
		query := "UPDATE user_outputs SET state=?, signed_by=?, updated_at=? WHERE output_id=? AND state=? AND user_id=? AND signed_by IS NULL"
		err = s.execOne(ctx, tx, query, common.RequestStatePending, call.RequestId, req.CreatedAt, o.OutputId, common.RequestStateInitial, call.UserIdFromPublicPath())
		if err != nil {
			return fmt.Errorf("SQLite3Store UPDATE user_outputs %v", err)
		}
	}

	err = s.finishRequest(ctx, tx, req, nil, "")
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *SQLite3Store) WriteDepositCallWithRequest(ctx context.Context, req *Request, call *SystemCall, session *Session) error {
	if call.Type != CallTypeDeposit {
		panic(call.Type)
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	err = s.writeSystemCall(ctx, tx, call)
	if err != nil {
		return err
	}
	err = s.writeSession(ctx, tx, session)
	if err != nil {
		return err
	}

	err = s.finishRequest(ctx, tx, req, nil, "")
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *SQLite3Store) ConfirmNonceAvailableWithRequest(ctx context.Context, req *Request, call, sub *SystemCall, sessions []*Session, txs []*mtg.Transaction, compaction string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	query := "UPDATE system_calls SET state=?, withdrawal_traces=?, request_signer_at=?, updated_at=? WHERE id=? AND state=? AND withdrawal_traces IS NULL"
	_, err = tx.ExecContext(ctx, query, call.State, call.WithdrawalTraces, call.RequestSignerAt, req.CreatedAt, call.RequestId, common.RequestStateInitial)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}

	if sub != nil {
		err = s.writeSystemCall(ctx, tx, sub)
		if err != nil {
			return err
		}
	}

	for _, session := range sessions {
		err = s.writeSession(ctx, tx, session)
		if err != nil {
			return err
		}
	}

	err = s.finishRequest(ctx, tx, req, txs, compaction)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite3Store) RefundOutputsWithRequest(ctx context.Context, req *Request, call *SystemCall, os []*UserOutput, txs []*mtg.Transaction, compaction string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	var ids []string
	for _, tx := range txs {
		ids = append(ids, tx.TraceId)
	}
	query := "UPDATE system_calls SET state=?, refund_traces=?, updated_at=? WHERE id=? AND (state=? OR state=?) AND withdrawal_traces IS NULL"
	_, err = tx.ExecContext(ctx, query, common.RequestStateFailed, strings.Join(ids, ","), req.CreatedAt, call.RequestId, common.RequestStateInitial, common.RequestStateFailed)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}

	err = s.finishLockedUserOutputs(ctx, tx, req, call.RequestId, os, true)
	if err != nil {
		return err
	}

	err = s.failRequest(ctx, tx, req, txs, compaction)
	if err != nil {
		return err
	}
	if compaction == "" && len(txs) > 0 {
		err = s.writeNotifications(ctx, tx, txs)
		if err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *SQLite3Store) ConfirmSystemCallsWithRequest(ctx context.Context, req *Request, calls []*SystemCall, sub *SystemCall, session *Session, os []*UserOutput) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	for _, call := range calls {
		query := "UPDATE system_calls SET state=?, hash=?, updated_at=? WHERE id=? AND state=?"
		err = s.execOne(ctx, tx, query, call.State, call.Hash, req.CreatedAt, call.RequestId, common.RequestStatePending)
		if err != nil {
			return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
		}
	}

	if sub != nil && session != nil {
		err = s.writeSystemCall(ctx, tx, sub)
		if err != nil {
			return err
		}

		err = s.writeSession(ctx, tx, session)
		if err != nil {
			return err
		}
	}

	main := calls[len(calls)-1]
	err = s.finishLockedUserOutputs(ctx, tx, req, main.RequestId, os, false)
	if err != nil {
		return err
	}

	err = s.finishRequest(ctx, tx, req, nil, "")
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *SQLite3Store) ConfirmBurnRelatedSystemCallWithRequest(ctx context.Context, req *Request, call *SystemCall, deposits []*UnconfirmedDeposit, txs []*mtg.Transaction) error {
	switch call.Type {
	case CallTypePostProcess, CallTypeDeposit:
	default:
		panic(call.Type)
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	query := "UPDATE system_calls SET state=?, hash=?, refund_traces=?, updated_at=? WHERE id=? AND state=?"
	err = s.execOne(ctx, tx, query, call.State, call.Hash, call.RefundTraces, req.CreatedAt, call.RequestId, common.RequestStatePending)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}

	query = "UPDATE system_calls SET refund_traces=?, updated_at=? WHERE id=?"
	err = s.execOne(ctx, tx, query, call.RefundTraces, req.CreatedAt, call.Superior)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}

	for _, deposit := range deposits {
		err = s.handleFailedDepositByRequest(ctx, tx, deposit, req)
		if err != nil {
			return err
		}
	}

	err = s.finishRequest(ctx, tx, req, txs, "")
	if err != nil {
		return err
	}

	if len(txs) > 0 {
		err = s.writeNotifications(ctx, tx, txs)
		if err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *SQLite3Store) FailSystemCallWithRequest(ctx context.Context, req *Request, call *SystemCall, confirmed []*SystemCall, sub *SystemCall, session *Session, os []*UserOutput, txs []*mtg.Transaction, compaction string) error {
	// The store layer only accepts the already-validated transition value. It
	// should not infer failure or invent the Solana signature on its own.
	if call.State != common.RequestStateFailed || !call.Hash.Valid {
		return fmt.Errorf("invalid failed system call transition: %v", call)
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	// First attempt: move the failed call from Pending to Failed and persist the
	// failed Solana transaction signature. During compaction replay the call may
	// already be Failed, so this update is allowed to affect zero rows.
	query := "UPDATE system_calls SET state=?, hash=?, updated_at=? WHERE id=? AND state=?"
	_, err = tx.ExecContext(ctx, query, call.State, call.Hash, req.CreatedAt, call.RequestId, common.RequestStatePending)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}
	// Compatibility path for rows that were failed before hash persistence was
	// added. Existing hashes are never overwritten; validateConfirmCall has
	// already required a replayed failed call with a hash to match this signature.
	query = "UPDATE system_calls SET hash=?, updated_at=? WHERE id=? AND state=? AND hash IS NULL"
	_, err = tx.ExecContext(ctx, query, call.Hash, req.CreatedAt, call.RequestId, common.RequestStateFailed)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE failed system_calls hash %v", err)
	}

	// Persist successful records that precede the failed record in the same
	// ConfirmCall extra. This keeps [success:Prepare, fail:Main] explicit instead
	// of deriving Prepare success from the Main failure in the store layer.
	for _, confirmedCall := range confirmed {
		query = "UPDATE system_calls SET state=?, hash=?, updated_at=? WHERE id=? AND state=?"
		err = s.execOne(ctx, tx, query, confirmedCall.State, confirmedCall.Hash, req.CreatedAt, confirmedCall.RequestId, common.RequestStatePending)
		if err != nil {
			return fmt.Errorf("SQLite3Store UPDATE confirmed system_calls %v", err)
		}
	}

	// If Prepare failed, Main was not executed but must still leave the workflow
	// terminal. Its refund traces point to any Mixin refund transactions emitted
	// for external assets; no Solana hash is written because there is no Main
	// Solana transaction in this path.
	if call.Type == CallTypePrepare {
		var ids []string
		for _, tx := range txs {
			ids = append(ids, tx.TraceId)
		}
		query = "UPDATE system_calls SET state=?, refund_traces=?, updated_at=? WHERE superior_id=? AND call_type=? AND (state=? OR state=?)"
		err = s.execOne(ctx, tx, query, common.RequestStateFailed, strings.Join(ids, ","), req.CreatedAt, call.Superior, CallTypeMain, common.RequestStatePending, common.RequestStateFailed)
		if err != nil {
			return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
		}
	}

	// A failed Main/Prepare can require a cleanup PostProcess call and a matching
	// SignInput session. Both writes are existence-checked so replaying the same
	// compacted request does not duplicate signing work.
	if sub != nil {
		existed, err := s.checkExistence(ctx, tx, "SELECT id FROM system_calls WHERE id=?", sub.RequestId)
		if err != nil {
			return err
		}
		if !existed {
			err = s.writeSystemCall(ctx, tx, sub)
			if err != nil {
				return err
			}
		}

		existed, err = s.checkExistence(ctx, tx, "SELECT session_id FROM sessions WHERE session_id=?", session.Id)
		if err != nil {
			return err
		}
		if !existed {
			err = s.writeSession(ctx, tx, session)
			if err != nil {
				return err
			}
		}
	}

	ownerID := call.RequestId
	if call.Type == CallTypePrepare {
		ownerID = call.Superior
	}
	err = s.finishLockedUserOutputs(ctx, tx, req, ownerID, os, true)
	if err != nil {
		return err
	}

	// A non-empty compaction means the MTG emitted refund transactions that must
	// be replayed deterministically later, so the request remains Failed. Without
	// compaction, all required local state and sessions have been persisted.
	if compaction == "" {
		err = s.finishRequest(ctx, tx, req, txs, compaction)
	} else {
		err = s.failRequest(ctx, tx, req, txs, compaction)
	}
	if err != nil {
		return err
	}

	// Only terminal successful handling notifies emitted Mixin transactions here.
	// Compacted failures are replayed from action_results instead.
	if compaction == "" && len(txs) > 0 {
		err = s.writeNotifications(ctx, tx, txs)
		if err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *SQLite3Store) finishLockedUserOutputs(ctx context.Context, tx *sql.Tx, req *Request, callID string, outputs []*UserOutput, allowDone bool) error {
	state := common.RequestStatePending
	if allowDone {
		// Compaction can replay a refund after its inputs were finished.
		state = common.RequestStateDone
	}
	query := `UPDATE user_outputs
SET state=?, updated_at=CASE WHEN state=? THEN updated_at ELSE ? END
WHERE output_id=? AND signed_by=? AND state IN (?, ?)`
	for _, output := range outputs {
		err := s.execOne(ctx, tx, query, common.RequestStateDone, common.RequestStateDone, req.CreatedAt, output.OutputId, callID, common.RequestStatePending, state)
		if err != nil {
			return fmt.Errorf("finish output %s locked by call %s: %w", output.OutputId, callID, err)
		}
	}
	return nil
}

func (s *SQLite3Store) WriteSignSessionWithRequest(ctx context.Context, req *Request, call *SystemCall, sessions []*Session) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	query := "UPDATE system_calls SET request_signer_at=?, updated_at=? WHERE id=? AND state!=? AND signature IS NULL"
	err = s.execOne(ctx, tx, query, req.CreatedAt, req.CreatedAt, call.RequestId, common.RequestStateFailed)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}

	for _, session := range sessions {
		err = s.writeSession(ctx, tx, session)
		if err != nil {
			return err
		}
	}

	err = s.finishRequest(ctx, tx, req, nil, "")
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *SQLite3Store) AttachSystemCallSignatureWithRequest(ctx context.Context, req *Request, call *SystemCall, sid, signature string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer common.Rollback(tx)

	query := "UPDATE system_calls SET signature=?, updated_at=? WHERE id=? AND state!=? AND signature IS NULL"
	err = s.execOne(ctx, tx, query, signature, time.Now().UTC(), call.RequestId, common.RequestStateFailed)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE system_calls %v", err)
	}
	query = "UPDATE sessions SET state=?, updated_at=? WHERE session_id=?"
	err = s.execOne(ctx, tx, query, common.RequestStateDone, time.Now().UTC(), sid)
	if err != nil {
		return fmt.Errorf("SQLite3Store UPDATE sessions %v", err)
	}

	err = s.finishRequest(ctx, tx, req, nil, "")
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *SQLite3Store) ReadSystemCallByRequestId(ctx context.Context, rid string, state int64) (*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE id=?", strings.Join(systemCallCols, ","))
	values := []any{rid}
	if state > 0 {
		query += " AND state=?"
		values = append(values, state)
	}

	row := s.db.QueryRowContext(ctx, query, values...)

	return systemCallFromRow(row)
}

func (s *SQLite3Store) ReadInitialSystemCallBySuperior(ctx context.Context, rid string) (*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE superior_id=? AND state=? ORDER BY created_at ASC LIMIT 1", strings.Join(systemCallCols, ","))
	row := s.db.QueryRowContext(ctx, query, rid, common.RequestStateInitial)

	return systemCallFromRow(row)
}

func (s *SQLite3Store) ReadSystemCallByMessage(ctx context.Context, messageHash string) (*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE message_hash=?", strings.Join(systemCallCols, ","))
	row := s.db.QueryRowContext(ctx, query, messageHash)

	return systemCallFromRow(row)
}

func (s *SQLite3Store) ReadSystemCallByHash(ctx context.Context, hash string) (*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE hash=?", strings.Join(systemCallCols, ","))
	row := s.db.QueryRowContext(ctx, query, hash)

	return systemCallFromRow(row)
}

func (s *SQLite3Store) ListUnconfirmedSystemCalls(ctx context.Context) ([]*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE state=? AND withdrawal_traces IS NULL ORDER BY created_at ASC LIMIT 100", strings.Join(systemCallCols, ","))
	return s.listSystemCallsByQuery(ctx, query, common.RequestStateInitial)
}

// ListPendingWithdrawalCalls returns pending system calls that carry
// withdrawal trace IDs, ordered oldest-first so confirmed withdrawals are not skipped.
func (s *SQLite3Store) ListPendingWithdrawalCalls(ctx context.Context) ([]*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE state=? AND withdrawal_traces IS NOT NULL AND withdrawal_traces!='' ORDER BY created_at ASC", strings.Join(systemCallCols, ","))
	return s.listSystemCallsByQuery(ctx, query, common.RequestStatePending)
}

func (s *SQLite3Store) ListUnsignedCalls(ctx context.Context) ([]*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE state!=? AND withdrawal_traces IS NOT NULL AND signature IS NULL ORDER BY created_at ASC LIMIT 100", strings.Join(systemCallCols, ","))
	return s.listSystemCallsByQuery(ctx, query, common.RequestStateFailed)
}

func (s *SQLite3Store) ListSignedCalls(ctx context.Context) (map[string][]*SystemCall, error) {
	query := fmt.Sprintf(`SELECT %s FROM system_calls
WHERE state=? AND signature IS NOT NULL
AND NOT EXISTS (SELECT 1 FROM burn_system_calls WHERE call_id=system_calls.id AND state=?)
ORDER BY created_at ASC LIMIT 100`, strings.Join(systemCallCols, ","))
	calls, err := s.listSystemCallsByQuery(ctx, query, common.RequestStatePending, common.RequestStateFailed)
	if err != nil {
		return nil, err
	}

	callMap := make(map[string][]*SystemCall)
	subMap := make(map[string]*SystemCall)
	for _, call := range calls {
		switch call.Type {
		// could be sent directly
		case CallTypeDeposit, CallTypePostProcess:
			key := fmt.Sprintf("%s:%s", call.Type, call.RequestId)
			callMap[key] = append(callMap[key], call)
		// only fisrt main call could be sent at a time for the same user
		case CallTypeMain:
			key := fmt.Sprintf("%s:%s", call.Type, call.UserIdFromPublicPath())
			if len(callMap[key]) == 0 {
				callMap[key] = append(callMap[key], call)
			}
		// should be sent with its main call
		case CallTypePrepare:
			subMap[call.Superior] = call
		}
	}
	for key, cs := range callMap {
		c := cs[0]
		if c.Type != CallTypeMain {
			continue
		}
		prepare := subMap[c.Superior]
		if prepare != nil {
			callMap[key] = []*SystemCall{prepare, c}
		}
	}
	return callMap, nil
}

func (s *SQLite3Store) ListSubCalls(ctx context.Context, id string) ([]*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE id!=? AND superior_id=? ORDER BY created_at ASC LIMIT 2", strings.Join(systemCallCols, ","))
	return s.listSystemCallsByQuery(ctx, query, id, id)
}

func (s *SQLite3Store) listSystemCallsByQuery(ctx context.Context, query string, params ...any) ([]*SystemCall, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	rows, err := s.db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var calls []*SystemCall
	for rows.Next() {
		call, err := systemCallFromRow(rows)
		if err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, nil
}

func (s *SQLite3Store) CountUserSystemCallByState(ctx context.Context, state byte) (int, error) {
	query := "SELECT COUNT(*) FROM system_calls where call_type=? AND state=?"
	row := s.db.QueryRowContext(ctx, query, CallTypeMain, state)

	var count int
	err := row.Scan(&count)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return count, err
}

func (s *SQLite3Store) CheckUnfinishedSubCalls(ctx context.Context, call *SystemCall) (bool, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	query := "SELECT 1 FROM system_calls WHERE superior_id=? AND state=? AND call_type=? LIMIT 1"
	var exists int
	err := s.db.QueryRowContext(ctx, query, call.RequestId, common.RequestStatePending, CallTypePrepare).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (s *SQLite3Store) CheckUnfinishedPreviousMainCalls(ctx context.Context, call *SystemCall) (bool, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer common.Rollback(tx)

	return s.checkExistence(ctx, tx, "SELECT id FROM system_calls WHERE call_type=? AND public=? AND created_at<? AND (state=? OR state=?)",
		CallTypeMain, call.Public, call.CreatedAt, common.RequestStateInitial, common.RequestStatePending)
}

func (s *SQLite3Store) writeSystemCall(ctx context.Context, tx *sql.Tx, call *SystemCall) error {
	vals := []any{call.RequestId, call.Superior, call.RequestHash, call.Type, call.NonceAccount, call.Public, call.SkipPostProcess, call.MessageHash, call.Raw, call.State, call.WithdrawalTraces, call.Signature, call.RequestSignerAt, call.Hash, call.RefundTraces, call.CreatedAt, call.UpdatedAt}
	err := s.execOne(ctx, tx, buildInsertionSQL("system_calls", systemCallCols), vals...)
	if err != nil {
		return fmt.Errorf("INSERT system_calls %v", err)
	}
	return nil
}

func (s *SQLite3Store) ListFailedPrepareCalls(ctx context.Context) ([]*SystemCall, error) {
	query := fmt.Sprintf("SELECT %s FROM system_calls WHERE state=? AND call_type=? ORDER BY created_at ASC", strings.Join(systemCallCols, ","))
	return s.listSystemCallsByQuery(ctx, query, common.RequestStateFailed, CallTypePrepare)
}
