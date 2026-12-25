package solana

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"

	"github.com/MixinNetwork/bot-api-go-client/v4"
	"github.com/MixinNetwork/computer/store"
	mc "github.com/MixinNetwork/mixin/common"
	"github.com/MixinNetwork/mixin/crypto"
	"github.com/MixinNetwork/mixin/logger"
	"github.com/MixinNetwork/safe/common"
	"github.com/MixinNetwork/safe/mtg"
	"github.com/shopspring/decimal"
)

func (node *Node) readStorageExtraFromObserver(ctx context.Context, ref crypto.Hash) []byte {
	if common.CheckTestEnvironment(ctx) {
		val, err := node.store.ReadProperty(ctx, ref.String())
		if err != nil {
			panic(ref.String())
		}
		raw, err := base64.RawURLEncoding.DecodeString(val)
		if err != nil {
			panic(ref.String())
		}
		return raw
	}

	ver, err := node.group.ReadKernelTransactionUntilSufficient(ctx, ref.String())
	if err != nil {
		panic(ref.String())
	}

	return ver.Extra
}

func (node *Node) checkTransaction(ctx context.Context, act *mtg.Action, assetId string, receivers []string, threshold int, destination, tag, amount string, memo []byte, traceId string) string {
	if common.CheckTestEnvironment(ctx) {
		v := common.MarshalJSONOrPanic(map[string]any{
			"asset_id":    assetId,
			"amount":      amount,
			"receivers":   receivers,
			"threshold":   threshold,
			"destination": destination,
			"tag":         tag,
			"memo":        hex.EncodeToString(memo),
		})
		err := node.store.WriteProperty(ctx, traceId, string(v))
		if err != nil {
			panic(err)
		}
	}
	balance := act.CheckAssetBalanceAt(ctx, assetId)
	logger.Printf("group.CheckAssetBalanceAt(%s, %d) => %s %s %s", assetId, act.Sequence, traceId, amount, balance)
	amt := decimal.RequireFromString(amount)
	if balance.Cmp(amt) < 0 {
		return ""
	}

	if !common.CheckTestEnvironment(ctx) {
		da, err := node.store.ReadDeployedAsset(ctx, assetId)
		if err != nil {
			panic(err)
		}
		if da != nil {
			supply := node.RPCMintSupply(ctx, da.Address)
			reserve := node.getMtgAssetUnspentAndPendingBalance(ctx, da.AssetId)
			if reserve.Sub(amt).Cmp(supply) < 0 {
				panic(fmt.Errorf("invalid balance of mtg asset %s %s: %s %s %s", da.AssetId, da.Address, reserve, amt, supply))
			}
		}
	}

	nextId := common.UniqueId(node.group.GenesisId(), traceId)
	logger.Printf("node.checkTransaction(%s) => %s", traceId, nextId)
	return nextId
}

func (node *Node) buildWithdrawalTransaction(ctx context.Context, act *mtg.Action, assetId, amount string, memo []byte, destination, tag, traceId string) *mtg.Transaction {
	logger.Printf("node.buildTransactionWithReferences(%s, %s, %x, %s, %s, %s)", assetId, amount, memo, destination, tag, traceId)
	traceId = node.checkTransaction(ctx, act, assetId, nil, 0, destination, tag, amount, memo, traceId)
	if traceId == "" {
		return nil
	}

	return act.BuildWithdrawTransaction(ctx, traceId, assetId, amount, string(memo), destination, tag)
}

func (node *Node) buildTransaction(ctx context.Context, act *mtg.Action, opponentAppId, assetId string, receivers []string, threshold int, amount string, memo []byte, traceId string) *mtg.Transaction {
	logger.Printf("node.buildTransaction(%s, %s, %v, %d, %s, %x, %s)", opponentAppId, assetId, receivers, threshold, amount, memo, traceId)
	return node.buildTransactionWithReferences(ctx, act, opponentAppId, assetId, receivers, threshold, amount, memo, traceId, crypto.Hash{})
}

func (node *Node) buildTransactionWithReferences(ctx context.Context, act *mtg.Action, opponentAppId, assetId string, receivers []string, threshold int, amount string, memo []byte, traceId string, tx crypto.Hash) *mtg.Transaction {
	logger.Printf("node.buildTransactionWithReferences(%s, %v, %d, %s, %x, %s, %s)", assetId, receivers, threshold, amount, memo, traceId, tx)
	traceId = node.checkTransaction(ctx, act, assetId, receivers, threshold, "", "", amount, memo, traceId)
	if traceId == "" {
		return nil
	}

	if tx.HasValue() {
		return act.BuildTransactionWithReference(ctx, traceId, opponentAppId, assetId, amount, string(memo), receivers, threshold, tx)
	}
	return act.BuildTransaction(ctx, traceId, opponentAppId, assetId, amount, string(memo), receivers, threshold)
}

// confirmBurnRelatedSystemCallToGroup advances one queued observer burn call:
// closes it once MTG finishes the underlying system call, quarantines permanent
// on-chain mismatches so they stop retrying and unblock later same-asset burns,
// and submits the confirmation to MTG once unspent balance is sufficient.
func (node *Node) confirmBurnRelatedSystemCallToGroup(ctx context.Context, op *common.Operation, call *store.SystemCall) error {
	// The underlying system call has already reached a terminal consensus state;
	// mark the observer queue entry done to unblock subsequent burns.
	switch call.State {
	case common.RequestStateDone, common.RequestStateFailed:
		err := node.store.ConfirmPendingBurnSystemCall(ctx, call.RequestId)
		logger.Printf("store.ConfirmPendingBurnSystemCall(%s) => %v", call.RequestId, err)
		return err
	}

	// Verify the confirmed Solana transaction locally before sending to MTG.
	// Transient RPC errors return err to retry later; permanent mismatches move
	// burn_system_calls to Failed (while keeping system_calls Pending) so the
	// call stops retrying and does not block later burns for the same asset.
	reason, err := node.checkBurnSettlementForObserver(ctx, op, call)
	if err != nil {
		return err
	}
	if reason != "" {
		err = node.store.FailPendingBurnSystemCall(ctx, call, reason)
		logger.Printf("store.FailPendingBurnSystemCall(%s %s) => %v", call.RequestId, reason, err)
		return err
	}

	request, err := node.store.ReadRequest(ctx, op.Id)
	if err != nil {
		panic(err)
	}
	logger.Printf("store.ReadRequest(%s) => %v", op.Id, request)
	if request == nil {
		// Wait until MTG has enough unspent balance for the aggregated burn amounts.
		sufficient := node.checkSufficientBalanceForBurnSystemCall(ctx, call)
		if !sufficient {
			logger.Printf("store.checkSufficientBalanceForBurnSystemCall(%s)", call.RequestId)
			return nil
		}
		return node.sendObserverTransactionToGroup(ctx, op, nil)
	}

	switch request.State {
	case common.RequestStateInitial:
		return nil
	case common.RequestStateDone:
		err = node.store.ConfirmPendingBurnSystemCall(ctx, call.RequestId)
		logger.Printf("store.ConfirmPendingBurnSystemCall(%s) => %v", call.RequestId, err)
		if err != nil {
			return err
		}
	case common.RequestStateFailed:
		ar, _, err := node.store.ReadActionResult(ctx, request.Id, request.Id)
		if err != nil {
			return err
		}
		// Non-empty compaction means MTG is compacting UTXOs and will restore and
		// replay this same request automatically; keep waiting in the queue.
		if ar != nil && ar.Compaction != "" {
			return nil
		}
		// A failure without compaction will not be restored by MTG; quarantine
		// the observer burn entry to avoid blocking later burns for this asset.
		err = node.store.FailPendingBurnSystemCall(ctx, call, fmt.Sprintf("burn settlement %s: confirmation request %s failed without compaction", call.RequestId, request.Id))
		logger.Printf("store.FailPendingBurnSystemCall(%s) => %v", call.RequestId, err)
		return err
	}
	return nil
}

// checkBurnSettlementForObserver verifies the confirmed Solana transaction
// carried in op.Extra before sending or retrying a confirmation. It returns a
// non-empty mismatch reason for permanent settlement errors and a non-nil error
// only for transient RPC lookup failures that should be retried later.
func (node *Node) checkBurnSettlementForObserver(ctx context.Context, op *common.Operation, call *store.SystemCall) (string, error) {
	records, _, err := decodeConfirmCallRecords(op.Extra)
	if err != nil || len(records) != 1 || records[0].CallId != call.RequestId || records[0].Status != FlagConfirmCallSuccess {
		return fmt.Sprintf("burn settlement %s: invalid confirm call extra", call.RequestId), nil
	}
	signature := records[0].Signature.String()
	rpcTx, err := node.RPCGetTransaction(ctx, signature)
	if err != nil {
		return "", err
	}
	if rpcTx == nil || rpcTx.Meta == nil {
		return "", fmt.Errorf("RPCGetTransaction(%s) => nil", signature)
	}
	if rpcTx.Meta.Err != nil {
		return fmt.Sprintf("burn settlement %s: expected successful solana tx", signature), nil
	}
	_, _, err = node.verifyBurnSettlement(ctx, call, rpcTx, signature)
	if err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func (node *Node) sendObserverTransactionToGroup(ctx context.Context, op *common.Operation, references []crypto.Hash) error {
	logger.Printf("node.sendObserverTransactionToGroup(%v)", op)
	extra := encodeOperation(op)
	extra = node.signObserverExtra(extra)

	traceId := fmt.Sprintf("SESSION:%s:OBSERVER:%s", op.Id, string(node.id))
	return node.sendTransactionToGroupUntilSufficient(ctx, extra, "0.00000001", bot.XINAssetId, traceId, references)
}

func (node *Node) sendSignerTransactionToGroup(ctx context.Context, traceId string, op *common.Operation, references []crypto.Hash) error {
	logger.Printf("node.sendSignerTransactionToGroup(%s %v)", node.id, op)
	extra := encodeOperation(op)

	return node.sendTransactionToGroupUntilSufficient(ctx, extra, "1", node.conf.AssetId, traceId, references)
}

func (node *Node) sendTransactionToGroupUntilSufficient(ctx context.Context, memo []byte, amount, assetId, traceId string, references []crypto.Hash) error {
	receivers := node.GetMembers()
	threshold := node.conf.MTG.Genesis.Threshold
	amt := decimal.RequireFromString(amount)
	traceId = common.UniqueId(traceId, fmt.Sprintf("MTG:%v:%d", receivers, threshold))

	if common.CheckTestEnvironment(ctx) {
		return node.mtgQueueTestOutput(ctx, memo)
	}
	m := mtg.EncodeMixinExtraBase64(node.conf.AppId, memo)
	if len([]byte(m)) <= mc.ExtraSizeGeneralLimit {
		_, err := common.SendTransactionUntilSufficient(ctx, node.wallet, node.mixin, receivers, threshold, amt, traceId, assetId, m, references, node.conf.MTG.App.SpendPrivateKey)
		logger.Printf("node.SendTransactionUntilSufficient(%s) => %v", traceId, err)
		return err
	}
	if assetId != bot.XINAssetId {
		err := fmt.Errorf("node.sendTransactionToGroupUntilSufficient(%s, %s, %s) => %d", traceId, assetId, amount, len(memo))
		panic(err)
	}

	_, err := common.CreateObjectStorageUntilSufficient(ctx, node.wallet, node.mixin, []*bot.TransactionRecipient{{
		MixAddress: bot.NewUUIDMixAddress(node.conf.MTG.Genesis.Members, byte(node.conf.MTG.Genesis.Threshold)),
		Amount:     amount,
	}}, []byte(m), traceId, *node.SafeUser())
	logger.Printf("node.CreateObjectStorageUntilSufficient(%s) => %v", traceId, err)
	return err
}

func encodeOperation(op *common.Operation) []byte {
	extra := []byte{op.Type}
	extra = append(extra, op.Extra...)
	return extra
}

func decodeOperation(extra []byte) *common.Operation {
	return &common.Operation{
		Type:  extra[0],
		Extra: extra[1:],
	}
}
