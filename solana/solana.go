package solana

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	solanaApp "github.com/MixinNetwork/computer/apps/solana"
	"github.com/MixinNetwork/computer/store"
	"github.com/MixinNetwork/mixin/crypto"
	"github.com/MixinNetwork/mixin/logger"
	"github.com/MixinNetwork/safe/apps/ethereum"
	"github.com/MixinNetwork/safe/common"
	"github.com/gagliardetto/solana-go"
	lookup "github.com/gagliardetto/solana-go/programs/address-lookup-table"
	tokenAta "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gofrs/uuid/v5"
	"github.com/shopspring/decimal"
)

const (
	SolanaBlockDelay    = 1
	SolanaTxRetry       = 10
	SolanaMinimumHeight = 442271000

	// Fixed cleanup policy shared by observers and validators during replay.
	// Dust is the Mixin processing minimum; rent protects the source balance.
	solanaCleanupDustLamports uint64 = 100_000
	solanaCleanupRentLamports uint64 = 650_240
)

var errInvalidAddressLookup = errors.New("invalid address lookup")

func isSOLCleanupDust(assetID string, lamports decimal.Decimal) bool {
	return assetID == solanaApp.SolanaChainBase &&
		lamports.Cmp(decimal.NewFromUint64(solanaCleanupDustLamports)) < 0
}

func isSOLCleanupRentUnsafe(balance, amount uint64) (bool, error) {
	if amount > balance {
		return false, fmt.Errorf("SOL cleanup exceeds balance: %d %d", amount, balance)
	}
	remaining := balance - amount
	return remaining != 0 && remaining < solanaCleanupRentLamports, nil
}

// Use confirmed transaction metadata so replay never depends on a live balance.
// A nil balance means the source account is absent from the transaction.
func (node *Node) cleanupSOLBalance(ctx context.Context, call *store.SystemCall, tx *solana.Transaction, meta *rpc.TransactionMeta, source solana.PublicKey) (*uint64, error) {
	if tx == nil || meta == nil {
		if call == nil || !call.Hash.Valid || call.Hash.String == "" {
			return nil, fmt.Errorf("missing confirmed cleanup transaction")
		}
		result, err := node.RPCGetTransaction(ctx, call.Hash.String)
		if err != nil {
			return nil, err
		}
		if result == nil || result.Meta == nil {
			return nil, fmt.Errorf("missing cleanup transaction metadata: %s", call.Hash.String)
		}
		tx, err = result.Transaction.GetTransaction()
		if err != nil {
			return nil, err
		}
		meta = result.Meta
	}
	err := resolveConfirmedAddressLookups(tx, meta)
	if err != nil {
		return nil, err
	}
	accounts, err := tx.AccountMetaList()
	if err != nil {
		return nil, err
	}
	for index, account := range accounts {
		if account.PublicKey != source {
			continue
		}
		if index >= len(meta.PostBalances) {
			return nil, fmt.Errorf("missing cleanup source balance: %s", source)
		}
		return &meta.PostBalances[index], nil
	}
	return nil, nil
}

func (node *Node) addressLookupTableLoop(ctx context.Context) {
	for {
		time.Sleep(time.Minute)
		accounts := []string{node.SolanaPayer().String()}
		users, err := node.store.ListNewUsersAfter(ctx, node.ReadPropertyAsTime(ctx, store.UserAltTimeKey))
		if err != nil {
			panic(err)
		}
		for _, u := range users {
			accounts = append(accounts, u.ChainAddress)
		}

		das, err := node.store.ListDeployedAssets(ctx)
		if err != nil {
			panic(err)
		}
		for _, asset := range das {
			as, err := solanaApp.GetRaydiumPoolKeysUntilSufficient(ctx, asset.Address)
			if err != nil {
				panic(err)
			}
			accounts = append(accounts, asset.Address)
			accounts = append(accounts, as...)
		}

		err = node.ExtendLookupTable(ctx, accounts)
		if err != nil {
			panic(err)
		}
		if len(users) > 0 {
			err = node.writeRequestTime(ctx, store.UserAltTimeKey, users[len(users)-1].CreatedAt)
			if err != nil {
				panic(err)
			}
		}
	}
}

func (node *Node) ExtendLookupTable(ctx context.Context, as []string) error {
	am := make(map[string]int)
	for _, a := range as {
		am[a] = 1
	}
	as = slices.Collect(maps.Keys(am))
	if len(as) == 0 {
		return nil
	}
	accounts, err := node.store.FilterExistedAddressLookupTable(ctx, as)
	if err != nil {
		panic(err)
	}
	if len(accounts) == 0 {
		return nil
	}

	var start int
	for start < len(accounts) {
		var alt string
		table, err := node.getAvailableALT(ctx)
		if err != nil {
			panic(err)
		}
		batch := store.ExtendTableSize
		if table != nil {
			batch = int(min(store.ExtendTableSize, table.Space))
			alt = table.Table
		}
		end := min(start+int(batch), len(accounts))
		as := accounts[start:end]

		logger.Printf("solana.ExtendLookupTables(%d %d %d)", len(accounts), start, end)
		tx, alt, err := node.solana.ExtendLookupTables(ctx, node.conf.SolanaKey, alt, as)
		if err != nil {
			panic(err)
		}
		_, err = node.SendTransactionUtilConfirm(ctx, tx, nil)
		if err != nil {
			panic(err)
		}
		err = node.store.WriteAddressLookupTables(ctx, alt, as)
		if err != nil {
			panic(err)
		}

		start = end
		time.Sleep(time.Second)
	}

	return nil
}

func (node *Node) solanaRPCBlocksLoop(ctx context.Context) {
	for {
		time.Sleep(time.Millisecond * 300)
		checkpoint, err := node.readSolanaBlockCheckpoint(ctx)
		if err != nil {
			panic(err)
		}
		height, err := node.solana.RPCGetConfirmedHeight(ctx)
		if err != nil {
			logger.Printf("solana.RPCGetBlockHeight => %v", err)
			time.Sleep(time.Second)
			continue
		}
		batch := min(int64(height)-checkpoint, 30)
		if batch < 3 {
			continue
		}

		last := min(checkpoint+batch, int64(height)+1-SolanaBlockDelay)
		err = node.solanaReadBlocks(ctx, checkpoint, last)
		if errors.Is(err, store.ErrNoSpareNonceAccount) {
			logger.Printf("deposit scanner waiting for a spare nonce at block %d", checkpoint+1)
			continue
		}
		if err != nil {
			panic(err)
		}
	}
}

// A partial batch keeps its old checkpoint. Completed blocks are cached by
// solanaReadBlock, so retries resume the unfinished work without skipping it.
func (node *Node) solanaReadBlocks(ctx context.Context, checkpoint, last int64) error {
	errs := make([]error, last-checkpoint)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			current := checkpoint + int64(i) + 1
			errs[i] = node.solanaReadBlock(ctx, current)
			logger.Printf("node.solanaReadBlock(%d) => %v", current, errs[i])
		})
	}
	wg.Wait()

	var retryErr error
	for _, err := range errs {
		if errors.Is(err, store.ErrNoSpareNonceAccount) {
			retryErr = err
		} else if err != nil {
			return err
		}
	}
	if retryErr != nil {
		return retryErr
	}
	return node.writeBlockCheckpoint(ctx, last)
}

func (node *Node) solanaReadBlock(ctx context.Context, checkpoint int64) error {
	key := fmt.Sprintf("block:%d", checkpoint)
	val, err := node.store.ReadCache(ctx, key)
	if err != nil || val != "" {
		return err
	}

	block, err := node.solana.RPCGetBlockByHeight(ctx, uint64(checkpoint))
	if err != nil {
		if strings.Contains(err.Error(), "was skipped, or missing") {
			// solana blockchain may actually skip some blocks, e.g. 332487888
			return nil
		}
		return err
	}

	for _, tx := range block.Transactions {
		err = node.solanaProcessTransaction(ctx, tx.MustGetTransaction(), tx.Meta)
		if err != nil {
			return err
		}
	}

	return node.store.WriteCache(ctx, key, "processed")
}

func (node *Node) solanaProcessTransaction(ctx context.Context, tx *solana.Transaction, meta *rpc.TransactionMeta) error {
	if meta.Err != nil {
		return nil
	}
	internal := node.checkInternalAccountsFromMeta(ctx, tx, meta)
	if !internal {
		return nil
	}

	hash := tx.Signatures[0]
	msg, err := tx.Message.MarshalBinary()
	if err != nil {
		panic(err)
	}
	msgHash := crypto.Sha256Hash(msg).String()
	call, err := node.store.ReadSystemCallByMessage(ctx, msgHash)
	if err != nil {
		panic(err)
	}
	var exception *solana.PublicKey
	if call != nil {
		user := node.getUserSolanaPublicKeyFromCall(ctx, call)
		exception = &user
	}

	err = resolveConfirmedAddressLookups(tx, meta)
	if err != nil {
		return fmt.Errorf("resolve deposit transaction %s: %w", hash, err)
	}
	// all balance changes from the creator account of a system call is handled in processSuccessedCall
	// only process deposits to other user accounts here
	transfers, err := solanaApp.ExtractTransfersFromTransaction(ctx, tx, meta, exception)
	if err != nil {
		panic(err)
	}
	tsMap, err := node.buildSolanaDepositTransfers(ctx, tx, meta, transfers)
	if err != nil {
		return fmt.Errorf("build solana deposit transfers for %s: %w", hash, err)
	}
	for user, ts := range tsMap {
		err = node.solanaProcessDepositTransaction(ctx, hash, user, ts)
		if err != nil {
			logger.Printf("node.solanaProcessDepositTransaction(%s) => %v", hash, err)
			return err
		}
	}
	return nil
}

func (node *Node) buildSolanaDepositTransfers(ctx context.Context, tx *solana.Transaction, meta *rpc.TransactionMeta, transfers []*solanaApp.Transfer) (map[string][]*solanaApp.TokenTransfer, error) {
	amounts, err := node.solanaDepositAmounts(ctx, tx, meta, transfers)
	if err != nil {
		return nil, err
	}
	tsMap := make(map[string][]*solanaApp.TokenTransfer)
	for _, transfer := range transfers {
		key := fmt.Sprintf("%s:%s", transfer.Receiver, transfer.TokenAddress)
		total, ok := amounts[key]
		if !ok {
			continue
		}

		isSolAsset := true
		decimal := uint8(solanaApp.SolanaDecimal)
		amount := transfer.Value.Uint64()
		if transfer.TokenAddress == solanaApp.SolanaEmptyAddress {
			// Emit one native SOL transfer for the eligible total, in the
			// position of its first occurrence in the incoming transfers.
			amount = total.Uint64()
			delete(amounts, key)
		} else {
			da, err := node.store.ReadDeployedAssetByAddress(ctx, transfer.TokenAddress)
			if err != nil {
				panic(err)
			}
			if da != nil {
				isSolAsset = false
			}

			asset, err := node.RPCGetAsset(ctx, transfer.TokenAddress)
			if err != nil {
				return nil, fmt.Errorf("deposit mint %s: %w", transfer.TokenAddress, err)
			}
			if asset == nil {
				return nil, fmt.Errorf("deposit mint %s: %w", transfer.TokenAddress, rpc.ErrNotFound)
			}
			decimal = uint8(asset.Decimals)
		}
		tsMap[transfer.Receiver] = append(tsMap[transfer.Receiver], &solanaApp.TokenTransfer{
			SolanaAsset: isSolAsset,
			AssetId:     transfer.AssetId,
			ChainId:     solanaApp.SolanaChainBase,
			Mint:        solana.MustPublicKeyFromBase58(transfer.TokenAddress),
			Destination: node.SolanaDepositEntry(),
			Amount:      amount,
			Decimals:    decimal,
		})
	}
	return tsMap, nil
}

func (node *Node) solanaProcessDepositTransaction(ctx context.Context, depositHash solana.Signature, user string, ts []*solanaApp.TokenTransfer) error {
	id := common.UniqueId(depositHash.String(), user)
	cid := common.UniqueId(id, "deposit")
	// An earlier attempt may have submitted this user's deposit before the
	// block ran out of nonces. Do not reserve another nonce once the call exists.
	call, err := node.store.ReadSystemCallByRequestId(ctx, cid, 0)
	if err != nil || call != nil {
		return err
	}
	extra := solana.MustPublicKeyFromBase58(user).Bytes()
	extra = append(extra, depositHash[:]...)

	ts, err = node.checkTransfers(ctx, ts)
	if err != nil {
		panic(err)
	}
	if len(ts) == 0 {
		return nil
	}
	ts = mergeDepositBurnTransfers(ts)

	nonce, err := node.store.ReserveNonceAccountForCall(ctx, cid)
	if err != nil {
		return err
	}
	tx, err := node.solana.TransferOrBurnTokens(ctx, node.SolanaPayer(), solana.MustPublicKeyFromBase58(user), nonce.Account(), ts)
	if err != nil {
		return err
	}
	data, err := tx.MarshalBinary()
	if err != nil {
		panic(err)
	}
	extra = attachSystemCall(extra, cid, data)

	return node.sendObserverTransactionToGroup(ctx, &common.Operation{
		Id:    id,
		Type:  OperationTypeDeposit,
		Extra: extra,
	}, nil)
}

// Each deposit call is already scoped to one recipient. Merge bridge burns by
// mint, preserving the order of the first occurrence and all Solana-side transfers.
func mergeDepositBurnTransfers(transfers []*solanaApp.TokenTransfer) []*solanaApp.TokenTransfer {
	merged := make([]*solanaApp.TokenTransfer, 0, len(transfers))
	burns := make(map[solana.PublicKey]*solanaApp.TokenTransfer)
	for _, transfer := range transfers {
		if transfer.SolanaAsset {
			merged = append(merged, transfer)
			continue
		}
		if burn := burns[transfer.Mint]; burn != nil {
			burn.Amount += transfer.Amount
			continue
		}
		burn := *transfer
		burns[transfer.Mint] = &burn
		merged = append(merged, &burn)
	}
	return merged
}

func (node *Node) InitializeAccount(ctx context.Context, account string) error {
	tx, err := node.solana.InitializeAccount(ctx, node.conf.SolanaKey, account)
	if err != nil {
		return err
	}
	_, err = node.SendTransactionUtilConfirm(ctx, tx, nil)
	return err
}

func (node *Node) CreateMintTransaction(ctx context.Context, asset string) (string, *solana.Transaction, *solanaApp.DeployedAsset, error) {
	tid := fmt.Sprintf("GROUP:%s:OBSERVER:%s:MEMBERS:%v:%d", node.group.GenesisId(), node.id, node.GetMembers(), node.conf.MTG.Genesis.Threshold)
	var da *solanaApp.DeployedAsset
	if common.CheckTestEnvironment(ctx) {
		tid = common.UniqueId(tid, common.SafeLitecoinChainId)
		ltc, err := common.SafeReadAssetUntilSufficient(ctx, common.SafeLitecoinChainId, node.SafeUser())
		if err != nil {
			panic(err)
		}
		id := fmt.Sprintf("MEMBERS:%v:%d", node.GetMembers(), node.conf.MTG.Genesis.Threshold)
		id = common.UniqueId(id, common.SafeLitecoinChainId)
		seed := crypto.Sha256Hash(uuid.Must(uuid.FromString(id)).Bytes())
		key := solanaApp.PrivateKeyFromSeed(seed[:])
		da = &solanaApp.DeployedAsset{
			AssetId:    ltc.AssetID,
			Address:    "EFShFtXaMF1n1f6k3oYRd81tufEXzUuxYM6vkKrChVs8",
			Uri:        "https://uploads.mixin.one/mixin/attachments/1739005826-2dc1afa3f3327f4d29cbb02e3b41cf57d4842f3c444e8e829871699ac43d21b2",
			PrivateKey: &key,
			Asset:      ltc,
		}
	} else {
		na, err := common.SafeReadAssetUntilSufficient(ctx, asset, node.SafeUser())
		if err != nil {
			return "", nil, nil, err
		}
		uri, err := node.checkExternalAssetUri(ctx, na)
		if err != nil {
			return "", nil, nil, err
		}
		tid = common.UniqueId(tid, fmt.Sprintf("metadata-%s", asset))
		id := common.UniqueId(node.group.GenesisId(), tid)
		id = common.UniqueId(id, node.SafeUser().SpendPrivateKey)
		seed := crypto.Sha256Hash([]byte(id))
		key := solanaApp.PrivateKeyFromSeed(seed[:])
		da = &solanaApp.DeployedAsset{
			AssetId:    asset,
			Address:    key.PublicKey().String(),
			Uri:        uri,
			Asset:      na,
			PrivateKey: &key,
		}
	}

	// Account funding must use current rent rather than the node's cached quote.
	rent, err := node.solana.RPCGetMinimumBalanceForRentExemption(ctx, solanaApp.MintSize)
	if err != nil {
		return "", nil, nil, err
	}
	tx, err := node.solana.CreateMints(ctx, node.SolanaPayer(), node.getMTGAddress(ctx), []*solanaApp.DeployedAsset{da}, rent)
	if err != nil {
		return "", nil, nil, err
	}
	return tid, tx, da, nil
}

func (node *Node) CreateNonceAccount(ctx context.Context, index int) (string, string, error) {
	id := fmt.Sprintf("OBSERVER:%s:MEMBERS:%v:%d", node.id, node.GetMembers(), node.conf.MTG.Genesis.Threshold)
	id = common.UniqueId(id, fmt.Sprintf("computer nonce account: %d", index))
	seed := crypto.Sha256Hash(uuid.Must(uuid.FromString(id)).Bytes())
	nonce := solanaApp.PrivateKeyFromSeed(seed[:])

	acc, err := node.solana.RPCGetAccount(ctx, nonce.PublicKey())
	if err != nil {
		return "", "", err
	}
	if acc == nil {
		// Account funding must use current rent rather than the node's cached quote.
		rent, err := node.solana.RPCGetMinimumBalanceForRentExemption(ctx, solanaApp.NonceAccountSize)
		if err != nil {
			panic(err)
		}
		tx, err := node.solana.CreateNonceAccount(ctx, node.conf.SolanaKey, nonce.String(), rent)
		if err != nil {
			return "", "", err
		}
		_, err = node.SendTransactionUtilConfirm(ctx, tx, nil)
		if err != nil {
			return "", "", err
		}
	}

	for {
		hash, err := node.solana.GetNonceAccountHash(ctx, nonce.PublicKey())
		if err != nil {
			return "", "", err
		}
		if hash == nil {
			time.Sleep(time.Millisecond * 300)
			continue
		}
		return nonce.PublicKey().String(), hash.String(), nil
	}
}

func (node *Node) CreatePrepareTransaction(ctx context.Context, call *store.SystemCall, nonce *store.NonceAccount, fee *store.UserOutput) (*solana.Transaction, error) {
	os, err := node.getLockedSystemCallOutputs(ctx, call, common.RequestStatePending)
	if err != nil {
		return nil, fmt.Errorf("read locked outputs for %s: %w", call.RequestId, err)
	}
	if len(os) == 0 && fee == nil {
		return nil, nil
	}

	mtg := node.getMTGAddress(ctx)
	user, err := node.store.ReadUser(ctx, call.UserIdFromPublicPath())
	if err != nil || user == nil {
		return nil, fmt.Errorf("store.ReadUser(%s) => %s %v", call.UserIdFromPublicPath(), user, err)
	}
	destination := solana.MustPublicKeyFromBase58(user.ChainAddress)
	assets := node.GetSystemCallRelatedAsset(ctx, os)
	var transfers []*solanaApp.TokenTransfer
	for _, asset := range assets {
		amount := asset.Amount.Mul(decimal.New(1, int32(asset.Decimal)))
		mint := solana.MustPublicKeyFromBase58(asset.Address)
		transfers = append(transfers, &solanaApp.TokenTransfer{
			SolanaAsset: asset.Solana,
			AssetId:     asset.AssetId,
			ChainId:     asset.ChainId,
			Mint:        mint,
			Destination: destination,
			Amount:      amount.BigInt().Uint64(),
			Decimals:    uint8(asset.Decimal),
			Fee:         asset.Fee,
		})
	}
	if fee != nil {
		amount := decimal.RequireFromString(fee.Amount).Mul(decimal.New(1, int32(fee.Asset.Precision)))
		mint := solana.MustPublicKeyFromBase58(fee.Asset.AssetKey)
		transfers = append(transfers, &solanaApp.TokenTransfer{
			SolanaAsset: true,
			AssetId:     fee.AssetId,
			ChainId:     fee.ChainId,
			Mint:        mint,
			Destination: destination,
			Amount:      amount.BigInt().Uint64(),
			Decimals:    uint8(fee.Asset.Precision),
			Fee:         true,
		})
	}
	if len(transfers) == 0 {
		return nil, nil
	}

	node.sortSolanaTransfers(transfers)
	return node.solana.TransferOrMintTokens(ctx, node.SolanaPayer(), mtg, nonce.Account(), transfers, "")
}

func (node *Node) CreatePostProcessTransaction(ctx context.Context, call *store.SystemCall, nonce *store.NonceAccount, tx *solana.Transaction, meta *rpc.TransactionMeta) *solana.Transaction {
	return node.createPostProcessTransaction(ctx, call, nonce, tx, meta, nil)
}

func (node *Node) createPostProcessTransaction(ctx context.Context, call *store.SystemCall, nonce *store.NonceAccount, source *solana.Transaction, meta *rpc.TransactionMeta, comparison *solana.Transaction) *solana.Transaction {
	os, err := node.getLockedSystemCallOutputs(ctx, call, systemCallReferenceOutputStateValue(call.State))
	if err != nil {
		panic(fmt.Errorf("read locked outputs for %s: %w", call.RequestId, err))
	}

	ras := node.GetSystemCallRelatedAsset(ctx, os)
	assets := make(map[string]*ReferencedTxAsset)
	for _, a := range ras {
		if assets[a.Address] != nil {
			assets[a.Address].Amount = assets[a.Address].Amount.Add(a.Amount)
			continue
		}
		assets[a.Address] = a
	}

	user := node.getUserSolanaPublicKeyFromCall(ctx, call)
	if source != nil && meta != nil {
		changes, err := buildUserBalanceChangesFromMeta(source, meta, user)
		if err != nil {
			panic(err)
		}
		for address, change := range changes {
			old := assets[address]
			if old != nil {
				assets[address].Amount = assets[address].Amount.Add(change.Amount)
				continue
			}
			// skip assets with a decrease or no change in amount
			if !change.Amount.IsPositive() {
				continue
			}

			da, err := node.store.ReadDeployedAssetByAddress(ctx, address)
			if err != nil {
				panic(fmt.Errorf("store.ReadDeployedAssetByAddress(%s) => %v %v", address, da, err))
			}
			isSolAsset := true
			chainId := solanaApp.SolanaChainBase
			assetId := ethereum.BuildChainAssetId(solanaApp.SolanaChainBase, address)
			if address == solanaApp.SolanaEmptyAddress {
				assetId = solanaApp.SolanaChainBase
			}
			if da != nil {
				isSolAsset = false
				assetId = da.AssetId
				chainId = da.ChainId
			}
			assets[address] = &ReferencedTxAsset{
				Solana:  isSolAsset,
				Address: address,
				Decimal: int(change.Decimals),
				Amount:  change.Amount,
				AssetId: assetId,
				ChainId: chainId,
			}
		}
	}

	transfers := node.buildPostProcessTransfers(ctx, call, source, meta, user, assets)
	if len(transfers) == 0 {
		return nil
	}

	node.sortSolanaTransfers(transfers)
	err = node.checkMintsUntilSufficient(ctx, transfers)
	if err != nil {
		panic(err)
	}
	transfers, err = node.checkTransfers(ctx, transfers)
	if err != nil {
		panic(err)
	}
	if len(transfers) == 0 {
		return nil
	}

	if comparison == nil {
		tx, err := node.solana.TransferOrBurnTokens(ctx, node.SolanaPayer(), user, nonce.Account(), transfers)
		if err != nil {
			panic(err)
		}
		return tx
	}
	builder, err := node.solana.NewTransferOrBurnTokensBuilder(ctx, node.SolanaPayer(), user, nonce.Account(), transfers)
	if err != nil {
		panic(err)
	}
	tx, err := buildCleanupTransactionForComparison(builder, comparison)
	if err != nil {
		panic(err)
	}
	return tx
}

// Select cleanup movements before constructing a transaction. Missing Main
// source accounts suppress native SOL only; token cleanup is independent.
func (node *Node) buildPostProcessTransfers(ctx context.Context, call *store.SystemCall, tx *solana.Transaction, meta *rpc.TransactionMeta, user solana.PublicKey, assets map[string]*ReferencedTxAsset) []*solanaApp.TokenTransfer {
	var transfers []*solanaApp.TokenTransfer
	for _, asset := range assets {
		dust := decimal.RequireFromString("0.00000001")
		if asset.Amount.Cmp(dust) < 0 {
			logger.Printf("skip referenced asset in post-process: %v", asset)
			continue
		}
		amount := asset.Amount.Mul(decimal.New(1, int32(asset.Decimal)))
		if !amount.BigInt().IsUint64() {
			continue
		}
		if isSOLCleanupDust(asset.AssetId, amount) {
			logger.Printf("skip SOL transfer in post-process: %v", asset)
			continue
		}
		if asset.AssetId == solanaApp.SolanaChainBase {
			balance, err := node.cleanupSOLBalance(ctx, call, tx, meta, user)
			if err != nil {
				panic(err)
			}
			if balance == nil {
				logger.Printf("skip SOL cleanup absent from Main: %s", call.RequestId)
				continue
			}
			unsafe, err := isSOLCleanupRentUnsafe(*balance, amount.BigInt().Uint64())
			if err != nil {
				panic(err)
			}
			if unsafe {
				logger.Printf("skip SOL cleanup leaving insufficient rent: %s", call.RequestId)
				continue
			}
		}
		transfers = append(transfers, &solanaApp.TokenTransfer{
			SolanaAsset: asset.Solana,
			AssetId:     asset.AssetId,
			ChainId:     asset.ChainId,
			Mint:        solana.MustPublicKeyFromBase58(asset.Address),
			Destination: solana.MustPublicKeyFromBase58(node.conf.SolanaDepositEntry),
			Amount:      amount.BigInt().Uint64(),
			Decimals:    uint8(asset.Decimal),
		})
	}
	return transfers
}

func (node *Node) CreateRefundWithdrawalTransaction(ctx context.Context, prepare, call *store.SystemCall, nonce *store.NonceAccount) *solana.Transaction {
	return node.createRefundWithdrawalTransaction(ctx, prepare, call, nonce, nil)
}

func (node *Node) createRefundWithdrawalTransaction(ctx context.Context, prepare, call *store.SystemCall, nonce *store.NonceAccount, comparison *solana.Transaction) *solana.Transaction {
	transfers := node.buildRefundWithdrawalTransfers(ctx, prepare, call)
	if len(transfers) == 0 {
		return nil
	}

	if comparison == nil {
		tx, err := node.solana.TransferOrMintTokens(ctx, node.SolanaPayer(), node.getMTGAddress(ctx), nonce.Account(), transfers, prepare.RequestId)
		if err != nil {
			panic(err)
		}
		return tx
	}
	builder, err := node.solana.NewTransferOrMintTokensBuilder(ctx, node.SolanaPayer(), node.getMTGAddress(ctx), nonce.Account(), transfers, prepare.RequestId)
	if err != nil {
		panic(err)
	}
	tx, err := buildCleanupTransactionForComparison(builder, comparison)
	if err != nil {
		panic(err)
	}
	return tx
}

// buildCleanupTransactionForComparison compiles rebuilt cleanup instructions
// with the version and inline v1 configuration already committed to by the
// transaction under review. It intentionally performs no simulation or fee
// lookup; those values can change between creation and verification.
func buildCleanupTransactionForComparison(builder *solana.TransactionBuilder, comparison *solana.Transaction) (*solana.Transaction, error) {
	if comparison == nil {
		return nil, fmt.Errorf("nil cleanup comparison transaction")
	}
	switch version := comparison.Message.GetVersion(); version {
	case solana.MessageVersionLegacy:
		builder.SetVersion(solana.MessageVersionLegacy)
	case solana.MessageVersionV0:
		builder.SetVersion(solana.MessageVersionV0)
	case solana.MessageVersionV1:
		builder.SetTransactionConfig(comparison.Message.TransactionConfig)
	default:
		return nil, fmt.Errorf("unsupported cleanup transaction version: %d", version)
	}

	tx, err := builder.Build()
	if err != nil {
		return nil, fmt.Errorf("build cleanup comparison transaction: %w", err)
	}
	if err := solanaApp.ValidateTransaction(tx); err != nil {
		return nil, err
	}
	return tx, nil
}

func (node *Node) buildRefundWithdrawalTransfers(ctx context.Context, prepare, call *store.SystemCall) []*solanaApp.TokenTransfer {
	withdrawals := call.GetWithdrawalIds()
	// the failure of prepare call means that only Solana assets are withdrawn
	// the mint of external assets is failed so no need to burn
	if len(withdrawals) == 0 {
		return nil
	}

	os, err := node.getLockedSystemCallOutputs(ctx, call, systemCallReferenceOutputStateValue(prepare.State))
	if err != nil {
		panic(fmt.Errorf("read locked outputs for %s: %w", call.RequestId, err))
	}
	ras := node.GetSystemCallRelatedAsset(ctx, os)
	assets := make(map[string]*ReferencedTxAsset)
	for _, a := range ras {
		if !a.Solana {
			continue
		}
		if assets[a.Address] != nil {
			assets[a.Address].Amount = assets[a.Address].Amount.Add(a.Amount)
			continue
		}
		assets[a.Address] = a
	}

	var transfers []*solanaApp.TokenTransfer
	for _, asset := range assets {
		amount := asset.Amount.Mul(decimal.New(1, int32(asset.Decimal)))
		if !amount.BigInt().IsUint64() {
			continue
		}
		if isSOLCleanupDust(asset.AssetId, amount) {
			logger.Printf("skip SOL transfer in refund-withdrawal: %v", asset)
			continue
		}
		if asset.AssetId == solanaApp.SolanaChainBase {
			balance, err := node.cleanupSOLBalance(ctx, prepare, nil, nil, node.getMTGAddress(ctx))
			if err != nil {
				panic(err)
			}
			if balance == nil {
				panic(fmt.Errorf("missing refund source balance: %s", prepare.RequestId))
			}
			unsafe, err := isSOLCleanupRentUnsafe(*balance, amount.BigInt().Uint64())
			if err != nil {
				panic(err)
			}
			if unsafe {
				logger.Printf("skip SOL refund leaving insufficient rent: %s", prepare.RequestId)
				continue
			}
		}
		transfers = append(transfers, &solanaApp.TokenTransfer{
			SolanaAsset: asset.Solana,
			AssetId:     asset.AssetId,
			ChainId:     asset.ChainId,
			Mint:        solana.MPK(asset.Address),
			Destination: solana.MPK(node.conf.SolanaDepositEntry),
			Amount:      amount.BigInt().Uint64(),
			Decimals:    uint8(asset.Decimal),
		})
	}
	if len(transfers) == 0 {
		return nil
	}

	node.sortSolanaTransfers(transfers)
	return transfers
}

type BalanceChange struct {
	Owner    solana.PublicKey
	Amount   decimal.Decimal
	Decimals uint8
}

// Replay the addresses loaded at execution because a table may have since closed.
func resolveConfirmedAddressLookups(tx *solana.Transaction, meta *rpc.TransactionMeta) error {
	msg := &tx.Message
	if msg.IsResolved() || msg.NumLookups() == 0 {
		return nil
	}
	if meta == nil {
		return fmt.Errorf("%w: missing transaction metadata", errInvalidAddressLookup)
	}
	writable, readonly := meta.LoadedAddresses.Writable, meta.LoadedAddresses.ReadOnly
	wantWritable := msg.NumWritableLookups()
	wantReadonly := msg.NumLookups() - wantWritable
	if len(writable) != wantWritable || len(readonly) != wantReadonly {
		return fmt.Errorf("%w: loaded addresses: got %d writable and %d readonly, want %d and %d",
			errInvalidAddressLookup, len(writable), len(readonly), wantWritable, wantReadonly)
	}

	// ResolveLookupsWith alone leaves solana-go's AccountMetaList unavailable.
	// Restore the referenced slots from the two ordered lists across all tables.
	tables := make(map[solana.PublicKey]solana.PublicKeySlice)
	for _, ref := range msg.GetAddressTableLookups() {
		table := tables[ref.AccountKey]
		if table == nil {
			table = make(solana.PublicKeySlice, lookup.LOOKUP_TABLE_MAX_ADDRESSES)
			tables[ref.AccountKey] = table
		}
		for _, index := range ref.WritableIndexes {
			table[index], writable = writable[0], writable[1:]
		}
		for _, index := range ref.ReadonlyIndexes {
			table[index], readonly = readonly[0], readonly[1:]
		}
	}
	return resolveAddressTables(msg, tables)
}

// Unconfirmed transactions have no execution metadata and require live tables.
func (node *Node) processTransactionWithAddressLookups(ctx context.Context, txx *solana.Transaction) error {
	if txx.Message.IsResolved() {
		return nil
	}

	if !txx.Message.IsVersioned() {
		// tx is not versioned, ignore
		return nil
	}

	tblKeys := txx.Message.GetAddressTableLookups().GetTableIDs()
	if len(tblKeys) == 0 {
		return nil
	}
	numLookups := txx.Message.GetAddressTableLookups().NumLookups()
	if numLookups == 0 {
		return nil
	}

	resolutions := make(map[solana.PublicKey]solana.PublicKeySlice)
	infos, err := node.RPCGetMultipleAccounts(ctx, tblKeys)
	if err != nil {
		return fmt.Errorf("node.RPCGetMultipleAccounts() => %v", err)
	}
	for index, info := range infos.Value {
		if info == nil {
			return fmt.Errorf("%w: get account info %s: %w", errInvalidAddressLookup, tblKeys[index], rpc.ErrNotFound)
		}
		key := tblKeys[index]
		tableContent, err := lookup.DecodeAddressLookupTableState(info.Data.GetBinary())
		if err != nil {
			return fmt.Errorf("%w: decode address lookup table state: %s %v", errInvalidAddressLookup, key, err)
		}

		resolutions[key] = tableContent.Addresses
	}

	return resolveAddressTables(&txx.Message, resolutions)
}

func resolveAddressTables(msg *solana.Message, tables map[solana.PublicKey]solana.PublicKeySlice) error {
	err := msg.SetAddressTables(tables)
	if err != nil {
		return fmt.Errorf("%w: set address tables: %v", errInvalidAddressLookup, err)
	}

	err = msg.ResolveLookups()
	if err != nil {
		return fmt.Errorf("%w: resolve lookups: %v", errInvalidAddressLookup, err)
	}

	return nil
}

func buildUserBalanceChangesFromMeta(tx *solana.Transaction, meta *rpc.TransactionMeta, user solana.PublicKey) (map[string]*BalanceChange, error) {
	if meta == nil {
		return nil, fmt.Errorf("missing confirmed transaction metadata")
	}
	err := resolveConfirmedAddressLookups(tx, meta)
	if err != nil {
		return nil, err
	}
	accounts, err := tx.AccountMetaList()
	if err != nil {
		return nil, err
	}

	changes := make(map[string]*BalanceChange)
	for index, account := range accounts {
		if !account.PublicKey.Equals(user) {
			continue
		}
		if index >= len(meta.PreBalances) || index >= len(meta.PostBalances) {
			return nil, fmt.Errorf("missing confirmed user balance: %s", user)
		}
		change := decimal.NewFromUint64(meta.PostBalances[index]).Sub(decimal.NewFromUint64(meta.PreBalances[index]))
		change = change.Div(decimal.New(1, solanaApp.SolanaDecimal))
		changes[solanaApp.SolanaEmptyAddress] = &BalanceChange{
			Amount:   change,
			Decimals: solanaApp.SolanaDecimal,
		}
		break
	}

	preMap := buildBalanceMap(meta.PreTokenBalances, &user)
	postMap := buildBalanceMap(meta.PostTokenBalances, &user)
	for address, tb := range preMap {
		post := postMap[address]
		if post == nil {
			changes[address] = &BalanceChange{
				Owner:    tb.Owner,
				Amount:   tb.Amount.Neg(),
				Decimals: tb.Decimals,
			}
			continue
		}
		if tb.Amount.Equal(post.Amount) {
			continue
		}
		amount := post.Amount.Sub(tb.Amount)
		changes[address] = &BalanceChange{
			Owner:    tb.Owner,
			Amount:   amount,
			Decimals: tb.Decimals,
		}
	}
	for address, c := range postMap {
		// Unchanged balances have no changes entry, but were already handled above.
		// Only balances absent from preMap should count in full as new income.
		if preMap[address] != nil {
			continue
		}
		changes[address] = c
	}
	return changes, nil
}

func (node *Node) checkInternalAccountsFromMeta(ctx context.Context, tx *solana.Transaction, meta *rpc.TransactionMeta) bool {
	var accounts []string

	al := len(tx.Message.AccountKeys)
	for index, post := range meta.PostBalances {
		if index >= al {
			continue
		}
		increase := decimal.NewFromUint64(post).Sub(decimal.NewFromUint64(meta.PreBalances[index]))
		if !increase.IsPositive() {
			continue
		}
		accounts = append(accounts, tx.Message.AccountKeys[index].String())
	}

	for _, acc := range meta.LoadedAddresses.Writable {
		accounts = append(accounts, acc.String())
	}

	changes := make(map[string]*BalanceChange)
	preMap := buildBalanceMap(meta.PreTokenBalances, nil)
	postMap := buildBalanceMap(meta.PostTokenBalances, nil)
	for key, tb := range preMap {
		post := postMap[key]
		if post == nil {
			changes[key] = &BalanceChange{
				Owner:    tb.Owner,
				Amount:   tb.Amount.Neg(),
				Decimals: tb.Decimals,
			}
			continue
		}
		amount := post.Amount.Sub(tb.Amount)
		changes[key] = &BalanceChange{
			Owner:    tb.Owner,
			Amount:   amount,
			Decimals: tb.Decimals,
		}
	}
	for key, c := range postMap {
		if changes[key] != nil {
			continue
		}
		changes[key] = c
	}
	for _, c := range changes {
		if !c.Amount.IsPositive() || slices.Contains(accounts, c.Owner.String()) {
			continue
		}
		accounts = append(accounts, c.Owner.String())
	}

	c, err := node.store.CheckInternalAccounts(ctx, accounts)
	if err != nil {
		panic(err)
	}

	return c > 0
}

func buildBalanceMap(balances []rpc.TokenBalance, owner *solana.PublicKey) map[string]*BalanceChange {
	bm := make(map[string]*BalanceChange)
	for _, tb := range balances {
		if owner != nil && !tb.Owner.Equals(*owner) {
			continue
		}
		key := tb.Mint.String()
		if owner == nil {
			key = fmt.Sprintf("%s:%s", tb.Owner.String(), tb.Mint.String())
		}
		// Use raw units for settlement; UI amounts may include Token-2022 scaling or interest.
		amount := decimal.RequireFromString(tb.UiTokenAmount.Amount).Shift(-int32(tb.UiTokenAmount.Decimals))
		// One owner can hold the same mint in multiple token accounts, so sum their balances.
		if old := bm[key]; old != nil {
			old.Amount = old.Amount.Add(amount)
			continue
		}
		bm[key] = &BalanceChange{
			Owner:    *tb.Owner,
			Amount:   amount,
			Decimals: tb.UiTokenAmount.Decimals,
		}
	}
	return bm
}

func (node *Node) VerifySubSystemCall(ctx context.Context, tx *solana.Transaction, groupDepositEntry, user solana.PublicKey) error {
	return node.verifySubSystemCall(ctx, tx, groupDepositEntry, user, true)
}

func (node *Node) verifySubSystemCall(_ context.Context, tx *solana.Transaction, groupDepositEntry, user solana.PublicKey, allowMint bool) error {
	for index, ix := range tx.Message.Instructions {
		accounts, err := ix.ResolveInstructionAccounts(&tx.Message)
		if err != nil {
			panic(err)
		}

		if index == 0 {
			_, err := solanaApp.DecodeNonceAdvance(accounts, ix.Data)
			if err != nil {
				return fmt.Errorf("invalid nonce advance instruction: %v", err)
			}
			continue
		}

		programKey, err := tx.Message.Program(ix.ProgramIDIndex)
		if err != nil {
			panic(err)
		}
		switch programKey {
		case system.ProgramID:
			if _, ok := solanaApp.DecodeCreateAccount(accounts, ix.Data); ok {
				return fmt.Errorf("create account is not allowed in subsystem call")
			}
			if transfer, ok := solanaApp.DecodeSystemTransfer(accounts, ix.Data); ok {
				recipient := transfer.GetRecipientAccount().PublicKey
				if !recipient.Equals(groupDepositEntry) && !recipient.Equals(user) {
					return fmt.Errorf("invalid system transfer recipient: %s", recipient.String())
				}
				continue
			}
			return fmt.Errorf("invalid system program instruction: %d", index)
		case solana.TokenProgramID, solana.Token2022ProgramID:
			if mint, ok := solanaApp.DecodeTokenMintTo(accounts, ix.Data); ok {
				if !allowMint {
					return fmt.Errorf("mint to is not allowed in post-process call")
				}
				to := mint.GetDestinationAccount().PublicKey
				token := mint.GetMintAccount().PublicKey
				ata := solanaApp.FindAssociatedTokenAddress(user, token, programKey)
				if !to.Equals(ata) {
					return fmt.Errorf("invalid mint to destination: %s", to.String())
				}
				continue
			}
			if transfer, ok := solanaApp.DecodeTokenTransferChecked(accounts, ix.Data); ok {
				recipient := transfer.GetDestinationAccount().PublicKey
				token := transfer.GetMintAccount().PublicKey
				entryAta := solanaApp.FindAssociatedTokenAddress(groupDepositEntry, token, programKey)
				userAta := solanaApp.FindAssociatedTokenAddress(user, token, programKey)
				if !recipient.Equals(entryAta) && !recipient.Equals(userAta) {
					return fmt.Errorf("invalid token transfer recipient: %s", recipient.String())
				}
				continue
			}
			if burn, ok := solanaApp.DecodeTokenBurn(accounts, ix.Data); ok {
				owner := burn.GetOwnerAccount().PublicKey
				if !owner.Equals(user) {
					return fmt.Errorf("invalid token burn owners: %s", owner.String())
				}
				continue
			}
			return fmt.Errorf("invalid token program instruction: %d", index)
		case tokenAta.ProgramID, solana.ComputeBudget, solana.MemoProgramID:
		default:
			return fmt.Errorf("invalid program key: %s", programKey.String())
		}
	}
	return nil
}

// VerifySubSystemCallEnvelope restricts signers to the payer and the expected
// authority. Some payer-funded prepare calls do not use the authority at all.
func (node *Node) VerifySubSystemCallEnvelope(tx *solana.Transaction, authority solana.PublicKey, authorityRequired bool) error {
	payer := node.SolanaPayer()
	if len(tx.Message.AccountKeys) == 0 || tx.Message.AccountKeys[0] != payer {
		return fmt.Errorf("invalid subsystem fee payer")
	}
	expectedSigners := solana.PublicKeySlice{payer}
	if authority != payer {
		if tx.IsSigner(authority) {
			expectedSigners = append(expectedSigners, authority)
		} else if authorityRequired {
			return fmt.Errorf("missing subsystem authority signer: %s", authority)
		}
	}
	if !slices.Equal(tx.Message.Signers(), expectedSigners) {
		return fmt.Errorf("invalid subsystem signers: %v", tx.Message.Signers())
	}
	if len(tx.Message.Instructions) == 0 {
		return fmt.Errorf("subsystem transaction has no nonce advance")
	}
	ix := tx.Message.Instructions[0]
	program, err := tx.Message.Program(ix.ProgramIDIndex)
	if err != nil {
		return err
	}
	if program != system.ProgramID {
		return fmt.Errorf("invalid nonce advance program: %s", program)
	}
	accounts, err := ix.ResolveInstructionAccounts(&tx.Message)
	if err != nil {
		return err
	}
	advance, err := solanaApp.DecodeNonceAdvance(accounts, ix.Data)
	if err != nil {
		return err
	}
	if advance.GetNonceAuthorityAccount().PublicKey != payer {
		return fmt.Errorf("invalid nonce authority: %s", advance.GetNonceAuthorityAccount().PublicKey)
	}
	if advance.GetSysVarRecentBlockHashesPubkeyAccount().PublicKey != solana.SysVarRecentBlockHashesPubkey {
		return fmt.Errorf("invalid nonce recent blockhashes sysvar")
	}
	return nil
}

// solanaDepositAmounts is shared by the scanner and deposit call validation.
// Apply the native SOL policy only after totaling eligible transfers per receiver.
func (node *Node) solanaDepositAmounts(ctx context.Context, tx *solana.Transaction, meta *rpc.TransactionMeta, transfers []*solanaApp.Transfer) (map[string]*big.Int, error) {
	mtgAddress := node.getMTGAddress(ctx).String()

	changes := make(map[string]*big.Int)
	for _, t := range transfers {
		if t.Receiver == solanaApp.SolanaEmptyAddress ||
			t.Sender == node.SolanaPayer().String() ||
			t.Sender == mtgAddress ||
			t.Receiver == mtgAddress {
			continue
		}

		user, err := node.store.ReadUserByChainAddress(ctx, t.Receiver)
		logger.Verbosef("store.ReadUserByAddress(%s) => %v %v", t.Receiver, user, err)
		if err != nil {
			return nil, err
		} else if user == nil {
			continue
		}

		key := fmt.Sprintf("%s:%s", t.Receiver, t.TokenAddress)
		total := changes[key]
		if total != nil {
			changes[key] = new(big.Int).Add(total, t.Value)
		} else {
			changes[key] = t.Value
		}
	}
	for key, total := range changes {
		receiver, nativeSOL := strings.CutSuffix(key, ":"+solanaApp.SolanaEmptyAddress)
		if !nativeSOL {
			continue
		}
		if !total.IsUint64() || isSOLCleanupDust(solanaApp.SolanaChainBase, decimal.NewFromBigInt(total, 0)) {
			delete(changes, key)
			continue
		}
		balance, err := node.cleanupSOLBalance(ctx, nil, tx, meta, solana.MPK(receiver))
		if err != nil {
			return nil, err
		}
		// An incoming transfer may have been spent within the same transaction.
		if balance == nil || *balance < total.Uint64() {
			delete(changes, key)
			continue
		}
		rentUnsafe, err := isSOLCleanupRentUnsafe(*balance, total.Uint64())
		if err != nil {
			return nil, err
		}
		if rentUnsafe {
			delete(changes, key)
		}
	}
	return changes, nil
}

func (node *Node) getUserSolanaPublicKeyFromCall(ctx context.Context, c *store.SystemCall) solana.PublicKey {
	data := common.DecodeHexOrPanic(c.Public)
	if len(data) != 16 {
		panic(fmt.Errorf("invalid public of system call: %s %s", c.RequestId, c.Public))
	}
	fp, path := hex.EncodeToString(data[:8]), data[8:]
	_, share, err := node.store.ReadKeyByFingerprint(ctx, fp)
	if err != nil {
		panic(err)
	}
	pub, _ := node.deriveByPath(share, path)
	return solana.PublicKeyFromBytes(pub)
}

func (node *Node) getAvailableALT(ctx context.Context) (*solanaApp.LookupTableStats, error) {
	tables, err := node.store.ListAddressLookupTable(ctx)
	if err != nil {
		return nil, err
	}
	for _, table := range tables {
		if table.Space == 0 {
			continue
		}
		return &table, nil
	}
	return nil, nil
}

func (node *Node) SolanaPayer() solana.PublicKey {
	return solana.MustPrivateKeyFromBase58(node.conf.SolanaKey).PublicKey()
}

func (node *Node) getMTGAddress(ctx context.Context) solana.PublicKey {
	key, err := node.store.ReadFirstPublicKey(ctx)
	if err != nil || key == "" {
		panic(fmt.Errorf("store.ReadFirstPublicKey() => %s %v", key, err))
	}
	return solana.PublicKeyFromBytes(common.DecodeHexOrPanic(key))
}

func (node *Node) SolanaDepositEntry() solana.PublicKey {
	return solana.MustPublicKeyFromBase58(node.conf.SolanaDepositEntry)
}

func (node *Node) sortSolanaTransfers(transfers []*solanaApp.TokenTransfer) {
	sort.Slice(transfers, func(i, j int) bool {
		if transfers[i].AssetId != transfers[j].AssetId {
			return transfers[i].AssetId > transfers[j].AssetId
		}
		return transfers[i].Amount > transfers[j].Amount
	})
}

func (node *Node) checkTransfers(ctx context.Context, transfers []*solanaApp.TokenTransfer) ([]*solanaApp.TokenTransfer, error) {
	var ts []*solanaApp.TokenTransfer
	for _, t := range transfers {
		isNFT, err := node.RPCCheckNFT(ctx, t.Mint.String())
		if err != nil {
			logger.Printf("solana.RPCCheckNFT(%s) => %v", t.Mint.String(), err)
			return nil, err
		} else if isNFT {
			logger.Printf("skip NFT: %s", t.Mint.String())
			continue
		}
		ts = append(ts, t)
	}
	return ts, nil
}
