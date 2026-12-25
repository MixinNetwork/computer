package solana

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	solanaApp "github.com/MixinNetwork/computer/apps/solana"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/stretchr/testify/require"
)

func TestDepositWithClosedAddressTable(t *testing.T) {
	// Mainnet slot 472633209. The second table was closed at slot 480654774.
	const signature = "4x6hFGqh65WAoXnK99Cy76h2S1GB7H7vs613d2fqVyNSwcLDP7KskA55v52MG3hTgkZw9xyQdF7k3hYY5GzFwF7B"
	const receiver = "5V5UAFrqstCWtf8jh1BLJMLyKQ54oL5fW4ruMCZ3b6qY"
	const mint = "CvJmpFKM3jT7o3K5yumJNB1ffmz19XWGZXT4KtmDB6x8"
	endpoint := os.Getenv("SOLANARPC")
	if endpoint == "" {
		endpoint = testRpcEndpoint
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client := solanaApp.NewClient(endpoint)
	result, err := client.RPCGetTransaction(ctx, signature)
	require.NoError(t, err)
	require.NotNil(t, result, "RPC did not return mainnet transaction %s", signature)
	require.NotNil(t, result.Transaction)
	require.NotNil(t, result.Meta)
	require.Nil(t, result.Meta.Err)
	tx, err := result.Transaction.GetTransaction()
	require.NoError(t, err)
	require.Equal(t, signature, tx.Signatures[0].String())
	lookups := tx.Message.GetAddressTableLookups()
	require.Len(t, lookups, 2)
	require.Equal(t, "G7tjf992UtkEgu7XfYdiQ5DNcvMK1cN4BaWznyYiTM7t", lookups[1].AccountKey.String())
	_, err = tx.AccountMetaList()
	require.ErrorIs(t, err, solana.ErrAddressTablesNotSet)

	loaded := result.Meta.LoadedAddresses
	wantKeys := slices.Concat(tx.Message.AccountKeys, loaded.Writable, loaded.ReadOnly)
	err = resolveConfirmedAddressLookups(tx, result.Meta)
	require.NoError(t, err)
	require.NoError(t, tx.VerifySignatures())
	require.Equal(t, wantKeys, tx.Message.AccountKeys)

	transfers, err := solanaApp.ExtractTransfersFromTransaction(t.Context(), tx, result.Meta, nil)
	require.NoError(t, err)
	var deposits []*solanaApp.Transfer
	for _, transfer := range transfers {
		if transfer.Receiver == receiver {
			deposits = append(deposits, transfer)
		}
	}
	require.Len(t, deposits, 1)
	require.Equal(t, mint, deposits[0].TokenAddress)
	require.EqualValues(t, 80139, deposits[0].Value.Uint64())

	// Balance processing also receives unresolved transactions directly from RPC.
	tx, err = result.Transaction.GetTransaction()
	require.NoError(t, err)
	changes, err := buildUserBalanceChangesFromMeta(tx, result.Meta, solana.MPK(receiver))
	require.NoError(t, err)
	require.Contains(t, changes, mint)
	require.Equal(t, "0.00080139", changes[mint].Amount.String())
}

func TestConfirmedAddressLookups(t *testing.T) {
	ctx := context.Background()
	sender, receiver := solana.PublicKey{1}, solana.PublicKey{2}
	data, err := system.NewTransferInstruction(80139, sender, receiver).Build().Data()
	require.NoError(t, err)
	tx := &solana.Transaction{Signatures: make([]solana.Signature, 1)}
	msg := &tx.Message
	msg.Header.NumRequiredSignatures = 1
	msg.Header.NumReadonlyUnsignedAccounts = 1
	msg.AccountKeys = solana.PublicKeySlice{sender, solana.SystemProgramID}
	msg.Instructions = []solana.CompiledInstruction{{ProgramIDIndex: 1, Accounts: []uint16{0, 3}, Data: data}}
	msg.AddAddressTableLookup(solana.MessageAddressTableLookup{
		AccountKey: solana.PublicKey{10}, WritableIndexes: []uint8{255}, ReadonlyIndexes: []uint8{1},
	})
	msg.AddAddressTableLookup(solana.MessageAddressTableLookup{
		AccountKey: solana.PublicKey{11}, WritableIndexes: []uint8{7}, ReadonlyIndexes: []uint8{9, 2},
	})
	meta := &rpc.TransactionMeta{LoadedAddresses: rpc.LoadedAddresses{
		Writable: solana.PublicKeySlice{{3}, receiver},
		ReadOnly: solana.PublicKeySlice{{4}, {5}, {6}},
	}}
	before, err := msg.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, resolveConfirmedAddressLookups(tx, meta))
	require.NoError(t, resolveConfirmedAddressLookups(tx, meta))
	after, err := msg.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, solana.PublicKeySlice{sender, solana.SystemProgramID, {3}, receiver, {4}, {5}, {6}}, msg.AccountKeys)
	accounts, err := tx.AccountMetaList()
	require.NoError(t, err)
	require.True(t, accounts[3].IsWritable)
	require.False(t, accounts[4].IsWritable)
	transfers, err := solanaApp.ExtractTransfersFromTransaction(ctx, tx, meta, nil)
	require.NoError(t, err)
	require.Len(t, transfers, 1)
	require.Equal(t, receiver.String(), transfers[0].Receiver)
	require.EqualValues(t, 80139, transfers[0].Value.Uint64())
}

func TestIncompleteLoadedAddresses(t *testing.T) {
	tx := new(solana.Transaction)
	msg := &tx.Message
	require.NoError(t, resolveConfirmedAddressLookups(tx, nil))
	msg.AddAddressTableLookup(solana.MessageAddressTableLookup{
		AccountKey: solana.PublicKey{10}, WritableIndexes: []uint8{7}, ReadonlyIndexes: []uint8{2},
	})
	for _, meta := range []*rpc.TransactionMeta{
		nil,
		{},
		{LoadedAddresses: rpc.LoadedAddresses{Writable: solana.PublicKeySlice{{1}}}},
		{LoadedAddresses: rpc.LoadedAddresses{ReadOnly: solana.PublicKeySlice{{1}, {2}}}},
	} {
		err := resolveConfirmedAddressLookups(tx, meta)
		require.ErrorIs(t, err, errInvalidAddressLookup)
	}
	require.False(t, msg.IsResolved())
	require.Nil(t, msg.GetAddressTables())
}
