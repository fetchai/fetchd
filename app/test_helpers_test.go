package app

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/log"
	"cosmossdk.io/math"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/testutil/mock"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

	blacklisttypes "github.com/fetchai/cosmos-sdk-account-blacklisting/x/blacklist/types"
)

const (
	testChainID = "fetchd-test"
	// testBalance is the genesis balance of every test account.
	testBalance = 1_000_000_000
)

var testDenom = sdk.DefaultBondDenom

func TestMain(m *testing.M) {
	SetConfig()
	os.Exit(m.Run())
}

type testAccount struct {
	priv cryptotypes.PrivKey
	addr sdk.AccAddress
}

func newTestAccount() testAccount {
	priv := secp256k1.GenPrivKey()
	return testAccount{priv: priv, addr: sdk.AccAddress(priv.PubKey().Address())}
}

func testCoins(amount int64) sdk.Coins {
	return sdk.NewCoins(sdk.NewInt64Coin(testDenom, amount))
}

// testChain is a single-validator chain running the fetchd app in-process.
type testChain struct {
	t   *testing.T
	app *App
	db  dbm.DB
	// home is the app's home directory.
	home string

	valAddr  sdk.ValAddress
	consAddr sdk.ConsAddress

	height int64
	time   time.Time
}

// newTestApp creates a fetchd app on top of db, loading its latest state.
func newTestApp(t *testing.T, db dbm.DB, home string) *App {
	return New(
		log.NewNopLogger(), db, nil, true, map[int64]bool{}, 0,
		simtestutil.NewAppOptionsWithFlagHome(home), nil,
		baseapp.SetChainID(testChainID),
	)
}

// setupChain starts a chain whose genesis holds the given blacklist state, one
// validator and the given accounts, each funded with testBalance.
func setupChain(t *testing.T, blacklistGenesis blacklisttypes.GenesisState, accounts ...testAccount) *testChain {
	t.Helper()
	db, home := dbm.NewMemDB(), t.TempDir()
	app := newTestApp(t, db, home)

	pubKey, err := mock.NewPV().GetPubKey()
	require.NoError(t, err)
	validator := cmttypes.NewValidator(pubKey, 1)

	// the first genesis account is the validator's delegator
	genAccs := []authtypes.GenesisAccount{authtypes.NewBaseAccountWithAddress(newTestAccount().addr)}
	var balances []banktypes.Balance
	for _, acc := range accounts {
		genAccs = append(genAccs, authtypes.NewBaseAccountWithAddress(acc.addr))
		balances = append(balances, banktypes.Balance{Address: acc.addr.String(), Coins: testCoins(testBalance)})
	}

	genesis := app.DefaultGenesis()
	genesis[blacklisttypes.ModuleName] = app.AppCodec().MustMarshalJSON(&blacklistGenesis)
	genesis, err = simtestutil.GenesisStateWithValSet(
		app.AppCodec(), genesis, cmttypes.NewValidatorSet([]*cmttypes.Validator{validator}), genAccs, balances...,
	)
	require.NoError(t, err)
	appState, err := json.Marshal(genesis)
	require.NoError(t, err)

	c := &testChain{
		t:        t,
		app:      app,
		db:       db,
		home:     home,
		valAddr:  sdk.ValAddress(validator.Address),
		consAddr: sdk.ConsAddress(validator.Address),
		time:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	_, err = app.InitChain(&abci.RequestInitChain{
		ChainId:         testChainID,
		Time:            c.time,
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   appState,
	})
	require.NoError(t, err)
	c.nextBlock()
	return c
}

// nextBlock runs and commits the next block with the given transactions.
func (c *testChain) nextBlock(txs ...[]byte) *abci.ResponseFinalizeBlock {
	c.t.Helper()
	res, err := c.finalizeBlock(txs...)
	require.NoError(c.t, err)
	return res
}

func (c *testChain) finalizeBlock(txs ...[]byte) (*abci.ResponseFinalizeBlock, error) {
	res, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: c.height + 1,
		Time:   c.time.Add(5 * time.Second),
		Txs:    txs,
	})
	if err != nil {
		return nil, err
	}
	c.height++
	c.time = c.time.Add(5 * time.Second)
	_, err = c.app.Commit()
	return res, err
}

// ctx returns a context for the next block that writes straight to the
// chain state: changes are picked up by, and committed with, the next block.
func (c *testChain) ctx() sdk.Context {
	return c.app.NewUncachedContext(false, cmtproto.Header{
		ChainID: testChainID,
		Height:  c.height + 1,
		Time:    c.time.Add(5 * time.Second),
	})
}

// exec executes msg through the app's message router, exactly like a message
// of a transaction, a nested message or a message dispatched by a contract.
// State changes are discarded if the message fails.
func (c *testChain) exec(ctx sdk.Context, msg sdk.Msg) error {
	c.t.Helper()
	handler := c.app.MsgServiceRouter().Handler(msg)
	require.NotNil(c.t, handler, "no handler for %T", msg)
	cacheCtx, write := ctx.CacheContext()
	if _, err := handler(cacheCtx, msg); err != nil {
		return err
	}
	write()
	return nil
}

func (c *testChain) balance(ctx sdk.Context, addr sdk.AccAddress) math.Int {
	return c.app.BankKeeper.GetBalance(ctx, addr, testDenom).Amount
}

// signTx builds a transaction signed by the given accounts, which must be
// listed in the order of the transaction's signers.
func (c *testChain) signTx(msgs []sdk.Msg, fee sdk.Coins, feeGranter sdk.AccAddress, signers ...testAccount) []byte {
	c.t.Helper()
	txConfig := c.app.TxConfig()
	builder := txConfig.NewTxBuilder()
	require.NoError(c.t, builder.SetMsgs(msgs...))
	builder.SetFeeAmount(fee)
	builder.SetFeeGranter(feeGranter)
	builder.SetGasLimit(5_000_000)

	ctx := c.ctx()
	const signMode = signing.SignMode_SIGN_MODE_DIRECT
	sigs := make([]signing.SignatureV2, len(signers))
	signerData := make([]authsigning.SignerData, len(signers))
	for i, signer := range signers {
		acc := c.app.AccountKeeper.GetAccount(ctx, signer.addr)
		require.NotNil(c.t, acc)
		sigs[i] = signing.SignatureV2{
			PubKey:   signer.priv.PubKey(),
			Data:     &signing.SingleSignatureData{SignMode: signMode},
			Sequence: acc.GetSequence(),
		}
		signerData[i] = authsigning.SignerData{
			Address:       signer.addr.String(),
			ChainID:       testChainID,
			AccountNumber: acc.GetAccountNumber(),
			Sequence:      acc.GetSequence(),
			PubKey:        signer.priv.PubKey(),
		}
	}
	require.NoError(c.t, builder.SetSignatures(sigs...))
	for i, signer := range signers {
		sig, err := clienttx.SignWithPrivKey(ctx, signMode, signerData[i], builder, signer.priv, txConfig, signerData[i].Sequence)
		require.NoError(c.t, err)
		sigs[i] = sig
	}
	require.NoError(c.t, builder.SetSignatures(sigs...))

	bz, err := txConfig.TxEncoder()(builder.GetTx())
	require.NoError(c.t, err)
	return bz
}

// deliverTx runs a block with the single transaction and returns its result.
func (c *testChain) deliverTx(tx []byte) *abci.ExecTxResult {
	c.t.Helper()
	res := c.nextBlock(tx)
	require.Len(c.t, res.TxResults, 1)
	return res.TxResults[0]
}

// requireTxError asserts that the transaction failed with the given error.
func requireTxError(t *testing.T, res *abci.ExecTxResult, expected *errorsmod.Error) {
	t.Helper()
	require.Equal(t, expected.Codespace(), res.Codespace, res.Log)
	require.Equal(t, expected.ABCICode(), res.Code, res.Log)
}
