package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/cometbft/cometbft/abci/types"

	"cosmossdk.io/math"
	"cosmossdk.io/x/feegrant"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/CosmWasm/wasmd/x/wasm/keeper/testdata"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/query"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	protocolpooltypes "github.com/cosmos/cosmos-sdk/x/protocolpool/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	liquidtypes "github.com/cosmos/gaia/v27/x/liquid/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v10/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v10/modules/core/04-channel/types"
	tokenfactorykeeper "github.com/strangelove-ventures/tokenfactory/x/tokenfactory/keeper"
	tokenfactorytypes "github.com/strangelove-ventures/tokenfactory/x/tokenfactory/types"

	blacklistkeeper "github.com/fetchai/cosmos-sdk-account-blacklisting/x/blacklist/keeper"
	blacklisttypes "github.com/fetchai/cosmos-sdk-account-blacklisting/x/blacklist/types"
)

// blacklistSuite is a test chain with a blacklist admin and three funded
// accounts.
type blacklistSuite struct {
	*testChain
	admin, alice, bob, carol testAccount
}

func setupBlacklist(t *testing.T) *blacklistSuite {
	t.Helper()
	s := &blacklistSuite{
		admin: newTestAccount(),
		alice: newTestAccount(),
		bob:   newTestAccount(),
		carol: newTestAccount(),
	}
	genesis := blacklisttypes.GenesisState{Admins: []string{s.admin.addr.String()}}
	s.testChain = setupChain(t, genesis, s.admin, s.alice, s.bob, s.carol)
	return s
}

func addrStrings(addrs []sdk.AccAddress) []string {
	res := make([]string, len(addrs))
	for i, addr := range addrs {
		res[i] = addr.String()
	}
	return res
}

func blacklistMsg(admin sdk.AccAddress, addrs ...sdk.AccAddress) *blacklisttypes.MsgBlacklistAccounts {
	return &blacklisttypes.MsgBlacklistAccounts{Admin: admin.String(), Addresses: addrStrings(addrs)}
}

func unblacklistMsg(admin sdk.AccAddress, addrs ...sdk.AccAddress) *blacklisttypes.MsgUnblacklistAccounts {
	return &blacklisttypes.MsgUnblacklistAccounts{Admin: admin.String(), Addresses: addrStrings(addrs)}
}

func sendMsg(from, to sdk.AccAddress, amount int64) *banktypes.MsgSend {
	return banktypes.NewMsgSend(from, to, testCoins(amount))
}

func execMsg(grantee sdk.AccAddress, msgs ...sdk.Msg) *authz.MsgExec {
	msg := authz.NewMsgExec(grantee, msgs)
	return &msg
}

// blacklist blacklists the accounts, as the admin.
func (s *blacklistSuite) blacklist(ctx sdk.Context, addrs ...sdk.AccAddress) {
	s.t.Helper()
	require.NoError(s.t, s.exec(ctx, blacklistMsg(s.admin.addr, addrs...)))
}

// unblacklist removes the accounts from the blacklist, as the admin.
func (s *blacklistSuite) unblacklist(ctx sdk.Context, addrs ...sdk.AccAddress) {
	s.t.Helper()
	require.NoError(s.t, s.exec(ctx, unblacklistMsg(s.admin.addr, addrs...)))
}

func (s *blacklistSuite) blacklisted(ctx sdk.Context, addr sdk.AccAddress) bool {
	s.t.Helper()
	res, err := blacklistkeeper.NewQueryServerImpl(s.app.BlacklistKeeper).
		Account(ctx, &blacklisttypes.QueryAccountRequest{Address: addr.String()})
	require.NoError(s.t, err)
	return res.Blacklisted
}

// grant gives grantee a generic authorization to execute messages of the type
// of msg for granter.
func (s *blacklistSuite) grant(ctx sdk.Context, granter, grantee sdk.AccAddress, msg sdk.Msg) {
	s.t.Helper()
	authorization := authz.NewGenericAuthorization(sdk.MsgTypeURL(msg))
	require.NoError(s.t, s.app.AuthzKeeper.SaveGrant(ctx, grantee, granter, authorization, nil))
}

func (s *blacklistSuite) sequence(acc testAccount) uint64 {
	return s.app.AccountKeeper.GetAccount(s.ctx(), acc.addr).GetSequence()
}

// reflectContract deploys a contract owned by owner that dispatches any
// message its owner sends to it, and returns its address.
func (s *blacklistSuite) reflectContract(ctx sdk.Context, owner sdk.AccAddress, funds sdk.Coins) sdk.AccAddress {
	s.t.Helper()
	contractKeeper := wasmkeeper.NewDefaultPermissionKeeper(&s.app.WasmKeeper)
	codeID, _, err := contractKeeper.Create(ctx, owner, testdata.ReflectContractWasm(), nil)
	require.NoError(s.t, err)
	contract, _, err := contractKeeper.Instantiate(ctx, codeID, owner, nil, []byte(`{}`), "reflect", funds)
	require.NoError(s.t, err)
	return contract
}

// reflectMsg is a call of a reflect contract that makes it dispatch the given
// CosmWasm messages.
func (s *blacklistSuite) reflectMsg(sender, contract sdk.AccAddress, cosmosMsgs ...map[string]any) *wasmtypes.MsgExecuteContract {
	s.t.Helper()
	msg, err := json.Marshal(map[string]any{"reflect_msg": map[string]any{"msgs": cosmosMsgs}})
	require.NoError(s.t, err)
	return &wasmtypes.MsgExecuteContract{Sender: sender.String(), Contract: contract.String(), Msg: msg}
}

// wasmAnyMsg is the CosmWasm message dispatching the given SDK message.
func (s *blacklistSuite) wasmAnyMsg(msg sdk.Msg) map[string]any {
	s.t.Helper()
	bz, err := s.app.AppCodec().Marshal(msg)
	require.NoError(s.t, err)
	return map[string]any{"any": map[string]any{"type_url": sdk.MsgTypeURL(msg), "value": bz}}
}

func wasmBankMsg(kind string, fields map[string]any) map[string]any {
	fields["amount"] = []any{map[string]any{"denom": testDenom, "amount": "10"}}
	return map[string]any{"bank": map[string]any{kind: fields}}
}

func TestBlacklistAdministration(t *testing.T) {
	s := setupBlacklist(t)
	ctx := s.ctx()
	admin, alice, bob, carol := s.admin.addr, s.alice.addr, s.bob.addr, s.carol.addr
	gov := authtypes.NewModuleAddress(govtypes.ModuleName)
	noAccount := newTestAccount().addr // no account exists at this address
	querier := blacklistkeeper.NewQueryServerImpl(s.app.BlacklistKeeper)
	requireBlacklist := func(expected ...sdk.AccAddress) {
		t.Helper()
		res, err := querier.Accounts(ctx, &blacklisttypes.QueryAccountsRequest{})
		require.NoError(t, err)
		require.ElementsMatch(t, addrStrings(expected), res.Addresses)
	}

	// only admins may blacklist: not other accounts, and not governance
	for _, sender := range []sdk.AccAddress{bob, alice, gov} {
		require.ErrorIs(t, s.exec(ctx, blacklistMsg(sender, alice)), sdkerrors.ErrUnauthorized)
	}
	requireBlacklist()

	// invalid requests
	require.ErrorIs(t, s.exec(ctx, blacklistMsg(admin)), sdkerrors.ErrInvalidRequest)
	invalid := &blacklisttypes.MsgBlacklistAccounts{Admin: admin.String(), Addresses: []string{alice.String(), "invalid"}}
	require.ErrorIs(t, s.exec(ctx, invalid), sdkerrors.ErrInvalidAddress)
	invalid.Addresses = []string{alice.String(), ""}
	require.ErrorIs(t, s.exec(ctx, invalid), sdkerrors.ErrInvalidAddress)
	require.ErrorIs(t, s.exec(ctx, blacklistMsg(admin, alice, bob, alice)), sdkerrors.ErrInvalidRequest)
	requireBlacklist()

	// the admin blacklists an existing account and an address without account
	msg := blacklistMsg(admin, alice, noAccount)
	res, err := s.app.MsgServiceRouter().Handler(msg)(ctx, msg)
	require.NoError(t, err)
	require.Len(t, res.Events, 2)
	for i, addr := range []sdk.AccAddress{alice, noAccount} {
		require.Equal(t, blacklisttypes.EventTypeBlacklistAccount, res.Events[i].Type)
		require.Equal(t, addr.String(), res.Events[i].Attributes[0].Value)
		require.Equal(t, admin.String(), res.Events[i].Attributes[1].Value)
	}
	requireBlacklist(alice, noAccount)

	// A message that fails for one account blacklists none of them.
	require.ErrorIs(t, s.exec(ctx, blacklistMsg(admin, bob, alice, carol)), blacklisttypes.ErrAlreadyBlacklisted)
	// ... also through the handler alone, without the caller discarding the
	// state changes of the failed message
	_, err = blacklistkeeper.NewMsgServerImpl(s.app.BlacklistKeeper).BlacklistAccounts(ctx, blacklistMsg(admin, bob, alice, carol))
	require.ErrorIs(t, err, blacklisttypes.ErrAlreadyBlacklisted)
	requireBlacklist(alice, noAccount)

	// queries
	require.True(t, s.blacklisted(ctx, alice))
	require.True(t, s.blacklisted(ctx, noAccount))
	require.False(t, s.blacklisted(ctx, bob))
	_, err = querier.Account(ctx, &blacklisttypes.QueryAccountRequest{Address: "invalid"})
	require.Error(t, err)
	page, err := querier.Accounts(ctx, &blacklisttypes.QueryAccountsRequest{Pagination: &query.PageRequest{Limit: 1}})
	require.NoError(t, err)
	require.Len(t, page.Addresses, 1)
	require.NotEmpty(t, page.Pagination.NextKey)
	admins, err := querier.Admins(ctx, &blacklisttypes.QueryAdminsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{admin.String()}, admins.Admins)

	// protected addresses cannot be blacklisted
	onChainModuleAcc := authtypes.NewEmptyModuleAccount("not-in-macc-perms")
	s.app.AccountKeeper.SetAccount(ctx, s.app.AccountKeeper.NewAccount(ctx, onChainModuleAcc))
	s.app.IBCKeeper.ChannelKeeper.SetChannel(ctx, ibctransfertypes.PortID, "channel-0", channeltypes.Channel{State: channeltypes.OPEN})
	for name, addr := range map[string]sdk.AccAddress{
		"governance":              gov,
		"module account":          authtypes.NewModuleAddress(stakingtypes.BondedPoolName),
		"fee collector":           authtypes.NewModuleAddress(authtypes.FeeCollectorName),
		"on-chain module account": onChainModuleAcc.GetAddress(),
		"admin":                   admin,
		"IBC transfer escrow":     ibctransfertypes.GetEscrowAddress(ibctransfertypes.PortID, "channel-0"),
	} {
		require.ErrorIs(t, s.exec(ctx, blacklistMsg(admin, bob, addr)), blacklisttypes.ErrProtectedAddress, name)
	}
	requireBlacklist(alice, noAccount)

	// only admins may unblacklist
	for _, sender := range []sdk.AccAddress{bob, gov} {
		require.ErrorIs(t, s.exec(ctx, unblacklistMsg(sender, alice)), sdkerrors.ErrUnauthorized)
	}
	// ... and a blacklisted account cannot execute any message at all
	require.ErrorIs(t, s.exec(ctx, unblacklistMsg(alice, alice)), blacklisttypes.ErrBlacklisted)
	// invalid requests
	require.ErrorIs(t, s.exec(ctx, unblacklistMsg(admin)), sdkerrors.ErrInvalidRequest)
	require.ErrorIs(t, s.exec(ctx, unblacklistMsg(admin, alice, alice)), sdkerrors.ErrInvalidRequest)
	// a message that fails for one account unblacklists none of them
	require.ErrorIs(t, s.exec(ctx, unblacklistMsg(admin, alice, bob)), blacklisttypes.ErrNotBlacklisted)
	requireBlacklist(alice, noAccount)

	unblacklist := unblacklistMsg(admin, noAccount, alice)
	res, err = s.app.MsgServiceRouter().Handler(unblacklist)(ctx, unblacklist)
	require.NoError(t, err)
	require.Len(t, res.Events, 2)
	require.Equal(t, blacklisttypes.EventTypeUnblacklistAccount, res.Events[0].Type)
	require.Equal(t, noAccount.String(), res.Events[0].Attributes[0].Value)
	requireBlacklist()
	require.ErrorIs(t, s.exec(ctx, unblacklistMsg(admin, alice)), blacklisttypes.ErrNotBlacklisted)
}

// The admins are fixed by the genesis state: no message changes them, and
// nobody else can manage the blacklist.
func TestBlacklistAdminsAreFixed(t *testing.T) {
	// the module has exactly two messages
	alice := newTestAccount()
	c := setupChain(t, *blacklisttypes.DefaultGenesisState(), alice)
	router := c.app.MsgServiceRouter()
	require.NotNil(t, router.HandlerByTypeURL(sdk.MsgTypeURL(&blacklisttypes.MsgBlacklistAccounts{})))
	require.NotNil(t, router.HandlerByTypeURL(sdk.MsgTypeURL(&blacklisttypes.MsgUnblacklistAccounts{})))
	require.Nil(t, router.HandlerByTypeURL("/fetchai.blacklist.v1.MsgUpdateParams"))

	// on a chain without admins, nobody can blacklist: not even governance
	gov := authtypes.NewModuleAddress(govtypes.ModuleName)
	target := newTestAccount().addr
	for _, sender := range []sdk.AccAddress{alice.addr, gov} {
		require.ErrorIs(t, c.exec(c.ctx(), blacklistMsg(sender, target)), sdkerrors.ErrUnauthorized)
	}

	// SetAdmins, for upgrade handlers, does not accept a blacklisted, an
	// invalid or a repeated admin, and leaves the admins as they were
	s := setupBlacklist(t)
	ctx := s.ctx()
	s.blacklist(ctx, s.alice.addr)
	keeper := s.app.BlacklistKeeper
	adminAddr, aliceAddr, bobAddr, carolAddr := s.admin.addr.String(), s.alice.addr.String(), s.bob.addr.String(), s.carol.addr.String()
	require.ErrorIs(t, keeper.SetAdmins(ctx, []string{bobAddr, aliceAddr}), blacklisttypes.ErrBlacklisted)
	require.Error(t, keeper.SetAdmins(ctx, []string{bobAddr, "invalid"}))
	require.Error(t, keeper.SetAdmins(ctx, []string{bobAddr, bobAddr}))
	admins, err := keeper.GetAdmins(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{adminAddr}, admins)

	// it replaces the admins: the new ones take over
	require.NoError(t, keeper.SetAdmins(ctx, []string{bobAddr, carolAddr}))
	admins, err = keeper.GetAdmins(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{bobAddr, carolAddr}, admins)
	// the admins query is paginated
	querier := blacklistkeeper.NewQueryServerImpl(keeper)
	all, err := querier.Admins(ctx, &blacklisttypes.QueryAdminsRequest{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{bobAddr, carolAddr}, all.Admins)
	first, err := querier.Admins(ctx, &blacklisttypes.QueryAdminsRequest{Pagination: &query.PageRequest{Limit: 1}})
	require.NoError(t, err)
	require.Len(t, first.Admins, 1)
	require.NotEmpty(t, first.Pagination.NextKey)
	second, err := querier.Admins(ctx, &blacklisttypes.QueryAdminsRequest{Pagination: &query.PageRequest{Key: first.Pagination.NextKey}})
	require.NoError(t, err)
	require.Empty(t, second.Pagination.NextKey)
	require.ElementsMatch(t, []string{bobAddr, carolAddr}, append(first.Admins, second.Admins...))
	require.ErrorIs(t, s.exec(ctx, unblacklistMsg(s.admin.addr, s.alice.addr)), sdkerrors.ErrUnauthorized)
	require.NoError(t, s.exec(ctx, blacklistMsg(s.bob.addr, s.admin.addr)))
	require.NoError(t, s.exec(ctx, unblacklistMsg(s.carol.addr, s.alice.addr)))
	// ... and are protected from blacklisting
	require.ErrorIs(t, s.exec(ctx, blacklistMsg(s.bob.addr, s.carol.addr)), blacklisttypes.ErrProtectedAddress)
}

// No funds can be sent from a blacklisted account, whatever initiates the
// transfer. It still receives funds.
func TestBlacklistedAccountCannotSendFunds(t *testing.T) {
	s := setupBlacklist(t)
	ctx := s.ctx()
	alice, bob, carol := s.alice.addr, s.bob.addr, s.carol.addr
	bank := s.app.BankKeeper
	s.grant(ctx, alice, bob, &banktypes.MsgSend{}) // given before alice is blacklisted

	s.blacklist(ctx, alice)
	// blacklisting does not touch the balance
	require.Equal(t, math.NewInt(testBalance), s.balance(ctx, alice))

	// messages moving her funds are rejected
	aliceInput := banktypes.NewInput(alice, testCoins(10))
	bobOutput := []banktypes.Output{banktypes.NewOutput(bob, testCoins(10))}
	for _, msg := range []sdk.Msg{
		sendMsg(alice, bob, 10),
		banktypes.NewMsgMultiSend(aliceInput, bobOutput),
		&protocolpooltypes.MsgFundCommunityPool{Amount: testCoins(10), Depositor: alice.String()},
		// somebody else using a grant given by alice
		execMsg(bob, sendMsg(alice, bob, 10)),
	} {
		require.ErrorIs(t, s.exec(ctx, msg), blacklisttypes.ErrBlacklisted, sdk.MsgTypeURL(msg))
	}
	// ... and so are the transfers not going through a message of hers: the
	// bank module itself rejects them
	require.ErrorIs(t, bank.SendCoins(ctx, alice, bob, testCoins(10)), blacklisttypes.ErrBlacklisted)
	require.ErrorIs(t, bank.InputOutputCoins(ctx, aliceInput, bobOutput), blacklisttypes.ErrBlacklisted)
	require.ErrorIs(t, bank.SendCoinsFromAccountToModule(ctx, alice, govtypes.ModuleName, testCoins(10)), blacklisttypes.ErrBlacklisted)
	require.Equal(t, math.NewInt(testBalance), s.balance(ctx, alice))

	// incoming transfers still work: from other accounts, from modules, and
	// refunds from an IBC transfer escrow account
	require.NoError(t, s.exec(ctx, sendMsg(bob, alice, 10)))
	require.NoError(t, s.exec(ctx, banktypes.NewMsgMultiSend(
		banktypes.NewInput(bob, testCoins(10)),
		[]banktypes.Output{banktypes.NewOutput(alice, testCoins(5)), banktypes.NewOutput(carol, testCoins(5))},
	)))
	require.NoError(t, bank.MintCoins(ctx, minttypes.ModuleName, testCoins(7)))
	require.NoError(t, bank.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, alice, testCoins(7)))
	escrow := ibctransfertypes.GetEscrowAddress(ibctransfertypes.PortID, "channel-0")
	require.NoError(t, bank.SendCoins(ctx, bob, escrow, testCoins(3)))
	require.NoError(t, bank.SendCoins(ctx, escrow, alice, testCoins(3)))
	require.Equal(t, math.NewInt(testBalance+10+5+7+3), s.balance(ctx, alice))

	// unblacklisting restores the account, and the grant
	s.unblacklist(ctx, alice)
	require.NoError(t, s.exec(ctx, sendMsg(alice, bob, 10)))
	require.NoError(t, s.exec(ctx, execMsg(bob, sendMsg(alice, bob, 10))))
}

// The transactions of a blacklisted account are rejected by the ante handler,
// before any fee is paid.
func TestBlacklistedAccountCannotTransact(t *testing.T) {
	s := setupBlacklist(t)
	alice, bob, carol := s.alice, s.bob, s.carol
	val := s.valAddr.String()
	fee := testCoins(1000)
	stake := func(amount int64) sdk.Coin { return sdk.NewInt64Coin(testDenom, amount) }
	balance := func(acc testAccount) math.Int { return s.balance(s.ctx(), acc.addr) }
	deliver := func(feeGranter sdk.AccAddress, signer testAccount, msgs ...sdk.Msg) *abci.ExecTxResult {
		t.Helper()
		return s.deliverTx(s.signTx(msgs, fee, feeGranter, signer))
	}

	// fee allowances set up, and a delegation made, before alice is blacklisted
	ctx := s.ctx()
	require.NoError(t, s.app.FeeGrantKeeper.GrantAllowance(ctx, bob.addr, alice.addr, &feegrant.BasicAllowance{}))
	require.NoError(t, s.app.FeeGrantKeeper.GrantAllowance(ctx, alice.addr, carol.addr, &feegrant.BasicAllowance{}))
	require.NoError(t, s.exec(ctx, stakingtypes.NewMsgDelegate(alice.addr.String(), val, stake(20000))))
	s.blacklist(ctx, alice.addr)
	s.nextBlock()
	require.True(t, s.blacklisted(s.ctx(), alice.addr))
	aliceBalance, bobBalance, carolBalance := balance(alice), balance(bob), balance(carol)
	requireNothingCharged := func() {
		t.Helper()
		require.Equal(t, aliceBalance, balance(alice))
		require.Equal(t, bobBalance, balance(bob))
		require.Equal(t, carolBalance, balance(carol))
		require.Zero(t, s.sequence(alice))
		require.Zero(t, s.sequence(carol))
	}

	// she cannot execute any transaction, whatever its messages
	createValidator, err := stakingtypes.NewMsgCreateValidator(
		sdk.ValAddress(alice.addr).String(), ed25519.GenPrivKey().PubKey(), stake(5000),
		stakingtypes.Description{Moniker: "alice"}, stakingtypes.NewCommissionRates(math.LegacyZeroDec(), math.LegacyOneDec(), math.LegacyZeroDec()), math.OneInt(),
	)
	require.NoError(t, err)
	grant, err := authz.NewMsgGrant(alice.addr, bob.addr, authz.NewGenericAuthorization(sdk.MsgTypeURL(&banktypes.MsgSend{})), nil)
	require.NoError(t, err)
	for _, msg := range []sdk.Msg{
		sendMsg(alice.addr, bob.addr, 10),
		stakingtypes.NewMsgDelegate(alice.addr.String(), val, stake(1000)),
		stakingtypes.NewMsgUndelegate(alice.addr.String(), val, stake(1000)),
		createValidator,
		distrtypes.NewMsgWithdrawDelegatorReward(alice.addr.String(), val),
		distrtypes.NewMsgSetWithdrawAddress(alice.addr, bob.addr),
		grant,
	} {
		requireTxError(t, deliver(nil, alice, msg), blacklisttypes.ErrBlacklisted)
		// ... also not when somebody else pays the fee, or without a fee
		requireTxError(t, deliver(bob.addr, alice, msg), blacklisttypes.ErrBlacklisted)
		requireTxError(t, s.deliverTx(s.signTx([]sdk.Msg{msg}, nil, nil, alice)), blacklisttypes.ErrBlacklisted)
	}
	// a transaction she signs together with somebody else is rejected too
	res := s.deliverTx(s.signTx([]sdk.Msg{sendMsg(bob.addr, carol.addr, 10), sendMsg(alice.addr, carol.addr, 10)}, fee, nil, bob, alice))
	requireTxError(t, res, blacklisttypes.ErrBlacklisted)
	// CheckTx rejects her transactions as well: they do not enter the mempool
	checkRes, err := s.app.CheckTx(&abci.RequestCheckTx{Tx: s.signTx([]sdk.Msg{sendMsg(alice.addr, bob.addr, 10)}, fee, nil, alice)})
	require.NoError(t, err)
	require.Equal(t, blacklisttypes.ErrBlacklisted.ABCICode(), checkRes.Code, checkRes.Log)
	require.Equal(t, blacklisttypes.ModuleName, checkRes.Codespace)
	// nobody can spend her fee allowance
	requireTxError(t, deliver(alice.addr, carol, sendMsg(carol.addr, bob.addr, 10)), blacklisttypes.ErrBlacklisted)
	requireNothingCharged()
	require.Zero(t, s.sequence(bob))

	// other accounts transact normally, and can send funds to her
	res = deliver(nil, carol, sendMsg(carol.addr, alice.addr, 10))
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, aliceBalance.AddRaw(10), balance(alice))

	// unblacklisting restores the account
	res = s.deliverTx(s.signTx([]sdk.Msg{unblacklistMsg(s.admin.addr, alice.addr)}, fee, nil, s.admin))
	require.Zero(t, res.Code, res.Log)
	res = deliver(nil, alice, sendMsg(alice.addr, bob.addr, 10))
	require.Zero(t, res.Code, res.Log)
	res = deliver(alice.addr, carol, sendMsg(carol.addr, bob.addr, 10))
	require.Zero(t, res.Code, res.Log)
}

// Nobody can execute messages for a blacklisted account using its grants.
// The ante handler does not look into the messages: they are rejected by the
// message handlers when they are executed.
func TestBlacklistedAccountGrants(t *testing.T) {
	s := setupBlacklist(t)
	alice, bob, carol := s.alice, s.bob, s.carol
	val := s.valAddr.String()
	fee := testCoins(1000)
	balance := func(acc testAccount) math.Int { return s.balance(s.ctx(), acc.addr) }
	deliver := func(signer testAccount, msgs ...sdk.Msg) *abci.ExecTxResult {
		t.Helper()
		return s.deliverTx(s.signTx(msgs, fee, nil, signer))
	}

	ctx := s.ctx()
	send := sendMsg(alice.addr, bob.addr, 10)
	granted := []sdk.Msg{
		send,
		stakingtypes.NewMsgDelegate(alice.addr.String(), val, sdk.NewInt64Coin(testDenom, 1000)),
		distrtypes.NewMsgWithdrawDelegatorReward(alice.addr.String(), val),
		distrtypes.NewMsgSetWithdrawAddress(alice.addr, bob.addr),
	}
	for _, msg := range granted {
		s.grant(ctx, alice.addr, bob.addr, msg)
	}
	s.grant(ctx, bob.addr, carol.addr, &authz.MsgExec{})
	s.nextBlock()

	// the grants work while alice is not blacklisted
	res := deliver(bob, execMsg(bob.addr, granted[:3]...))
	require.Zero(t, res.Code, res.Log)

	s.blacklist(s.ctx(), alice.addr)
	s.nextBlock()
	aliceBalance, bobBalance, carolBalance := balance(alice), balance(bob), balance(carol)

	for _, msg := range granted {
		// the message handler rejects the message, whoever executes it
		require.ErrorIs(t, s.exec(s.ctx(), msg), blacklisttypes.ErrBlacklisted)
		requireTxError(t, deliver(bob, execMsg(bob.addr, msg)), blacklisttypes.ErrBlacklisted)
	}
	// ... also when nested deeper, or combined with unrelated messages
	requireTxError(t, deliver(carol, execMsg(carol.addr, execMsg(bob.addr, send))), blacklisttypes.ErrBlacklisted)
	requireTxError(t, deliver(bob, sendMsg(bob.addr, carol.addr, 10), execMsg(bob.addr, send)), blacklisttypes.ErrBlacklisted)

	// These transactions fail when they are executed: nothing happens to
	// alice, and whoever sent them has paid the fee.
	require.Equal(t, aliceBalance, balance(alice))
	require.Equal(t, bobBalance.Sub(fee[0].Amount.MulRaw(int64(len(granted)+1))), balance(bob))
	require.Equal(t, carolBalance.Sub(fee[0].Amount), balance(carol))
	withdrawAddr, err := s.app.DistrKeeper.GetDelegatorWithdrawAddr(s.ctx(), alice.addr)
	require.NoError(t, err)
	require.Equal(t, alice.addr, withdrawAddr)

	// the grants are not revoked: they work again once she is unblacklisted
	s.unblacklist(s.ctx(), alice.addr)
	res = deliver(bob, execMsg(bob.addr, send))
	require.Zero(t, res.Code, res.Log)
}

// The ante handler checks the signers before the transaction is executed,
// the message handlers when each message is executed: against the blacklist
// as it is at that point.
func TestBlacklistChangesWithinTransaction(t *testing.T) {
	s := setupBlacklist(t)
	admin, alice, bob, carol := s.admin, s.alice, s.bob, s.carol
	fee := testCoins(1000)
	s.blacklist(s.ctx(), alice.addr)
	s.nextBlock()

	// an account unblacklisted by a transaction cannot sign that transaction
	res := s.deliverTx(s.signTx(
		[]sdk.Msg{unblacklistMsg(admin.addr, alice.addr), sendMsg(alice.addr, bob.addr, 10)},
		fee, nil, admin, alice,
	))
	requireTxError(t, res, blacklisttypes.ErrBlacklisted)
	require.True(t, s.blacklisted(s.ctx(), alice.addr))

	// An account blacklisted by a transaction is blocked for the rest of that
	// transaction. The transaction fails as a whole, so the account is not
	// blacklisted in the end.
	bobBalance := s.balance(s.ctx(), bob.addr)
	res = s.deliverTx(s.signTx(
		[]sdk.Msg{blacklistMsg(admin.addr, bob.addr), sendMsg(bob.addr, carol.addr, 10)},
		fee, nil, admin, bob,
	))
	requireTxError(t, res, blacklisttypes.ErrBlacklisted)
	require.False(t, s.blacklisted(s.ctx(), bob.addr))
	require.Equal(t, bobBalance, s.balance(s.ctx(), bob.addr))

	// Likewise for a grant: a transaction cannot blacklist an account and
	// then execute a message for it.
	send := sendMsg(bob.addr, carol.addr, 10)
	s.grant(s.ctx(), bob.addr, carol.addr, send)
	res = s.deliverTx(s.signTx(
		[]sdk.Msg{blacklistMsg(admin.addr, bob.addr), execMsg(carol.addr, send)},
		fee, nil, admin, carol,
	))
	requireTxError(t, res, blacklisttypes.ErrBlacklisted)
	require.Equal(t, bobBalance, s.balance(s.ctx(), bob.addr))

	// in the other order, the grant is used and the account blacklisted
	res = s.deliverTx(s.signTx(
		[]sdk.Msg{execMsg(carol.addr, send), blacklistMsg(admin.addr, bob.addr)},
		fee, nil, carol, admin,
	))
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, bobBalance.SubRaw(10), s.balance(s.ctx(), bob.addr))
	require.True(t, s.blacklisted(s.ctx(), bob.addr))
	requireTxError(t, s.deliverTx(s.signTx([]sdk.Msg{send}, fee, nil, bob)), blacklisttypes.ErrBlacklisted)
}

// Messages dispatched by a contract are not part of the transaction, so the
// ante handler does not see them. The message handlers do.
func TestBlacklistCosmWasm(t *testing.T) {
	s := setupBlacklist(t)
	alice, bob := s.alice, s.bob
	val := s.valAddr.String()
	fee := testCoins(1000)
	balance := func(addr sdk.AccAddress) math.Int { return s.balance(s.ctx(), addr) }
	deliver := func(signer testAccount, msg sdk.Msg) *abci.ExecTxResult {
		t.Helper()
		return s.deliverTx(s.signTx([]sdk.Msg{msg}, fee, nil, signer))
	}
	requireDelegated := func(expected bool) {
		t.Helper()
		_, err := s.app.StakingKeeper.GetDelegation(s.ctx(), alice.addr, s.valAddr)
		if expected {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, stakingtypes.ErrNoDelegation)
		}
	}

	// bob owns a contract that dispatches any message he sends to it; alice
	// lets the contract send and delegate her funds
	ctx := s.ctx()
	contract := s.reflectContract(ctx, bob.addr, testCoins(1000))
	send := sendMsg(alice.addr, bob.addr, 10)
	delegate := stakingtypes.NewMsgDelegate(alice.addr.String(), val, sdk.NewInt64Coin(testDenom, 1000))
	s.grant(ctx, alice.addr, contract, send)
	s.grant(ctx, alice.addr, contract, delegate)
	s.nextBlock()
	// useGrant is a call of the contract that makes it execute msg for alice
	useGrant := func(sender testAccount, msg sdk.Msg) sdk.Msg {
		return s.reflectMsg(sender.addr, contract, s.wasmAnyMsg(execMsg(contract, msg)))
	}
	sendOwnFunds := s.reflectMsg(bob.addr, contract, wasmBankMsg("send", map[string]any{"to_address": bob.addr.String()}))
	burnOwnFunds := s.reflectMsg(bob.addr, contract, wasmBankMsg("burn", map[string]any{}))

	// the contract uses the grant while alice is not blacklisted
	aliceBalance := balance(alice.addr)
	res := deliver(bob, useGrant(bob, send))
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, aliceBalance.SubRaw(10), balance(alice.addr))

	s.blacklist(s.ctx(), alice.addr)
	s.nextBlock()
	aliceBalance, bobBalance := balance(alice.addr), balance(bob.addr)

	// alice cannot call the contract: rejected by the ante handler
	requireTxError(t, deliver(alice, useGrant(alice, send)), blacklisttypes.ErrBlacklisted)
	// When bob calls it, the transaction has no blacklisted signer and passes
	// the ante handler. It fails when the contract executes a message for
	// alice, whether that moves her funds through a bank transfer or not.
	requireTxError(t, deliver(bob, useGrant(bob, send)), blacklisttypes.ErrBlacklisted)
	requireTxError(t, deliver(bob, useGrant(bob, delegate)), blacklisttypes.ErrBlacklisted)
	require.Equal(t, aliceBalance, balance(alice.addr))
	requireDelegated(false)
	// bob has paid the fee of his two transactions
	require.Equal(t, bobBalance.Sub(fee[0].Amount.MulRaw(2)), balance(bob.addr))

	// the grants are not revoked: they work again once alice is unblacklisted
	s.unblacklist(s.ctx(), alice.addr)
	res = deliver(bob, useGrant(bob, delegate))
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, aliceBalance.SubRaw(1000), balance(alice.addr))
	requireDelegated(true)

	// A blacklisted contract can still be called and still receives funds,
	// but it cannot dispatch messages, being their signer: it cannot send or
	// burn its funds, or use a grant.
	contractBalance := balance(contract)
	res = deliver(bob, sendOwnFunds)
	require.Zero(t, res.Code, res.Log)
	res = deliver(bob, burnOwnFunds)
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, contractBalance.SubRaw(20), balance(contract))
	s.blacklist(s.ctx(), contract)
	s.nextBlock()
	requireTxError(t, deliver(bob, sendOwnFunds), blacklisttypes.ErrBlacklisted)
	requireTxError(t, deliver(bob, burnOwnFunds), blacklisttypes.ErrBlacklisted)
	requireTxError(t, deliver(bob, useGrant(bob, send)), blacklisttypes.ErrBlacklisted)
	changeOwner, err := json.Marshal(map[string]any{"change_owner": map[string]any{"owner": bob.addr.String()}})
	require.NoError(t, err)
	res = deliver(bob, &wasmtypes.MsgExecuteContract{Sender: bob.addr.String(), Contract: contract.String(), Msg: changeOwner})
	require.Zero(t, res.Code, res.Log)
	res = deliver(bob, sendMsg(bob.addr, contract, 20))
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, contractBalance, balance(contract))
}

// What a blacklisted account staked before stays in place, and the automatic
// protocol operations on it keep working.
func TestBlacklistStaking(t *testing.T) {
	s := setupBlacklist(t)
	ctx := s.ctx()
	alice, val := s.alice.addr.String(), s.valAddr.String()
	stake := func(amount int64) sdk.Coin { return sdk.NewInt64Coin(testDenom, amount) }

	// alice delegates and starts unbonding before she is blacklisted
	require.NoError(t, s.exec(ctx, stakingtypes.NewMsgDelegate(alice, val, stake(2_000_000))))
	require.NoError(t, s.exec(ctx, stakingtypes.NewMsgUndelegate(alice, val, stake(1_000_000))))
	delegation, err := s.app.StakingKeeper.GetDelegation(ctx, s.alice.addr, s.valAddr)
	require.NoError(t, err)
	s.blacklist(ctx, s.alice.addr)

	// she cannot change her staking position any more
	for _, msg := range []sdk.Msg{
		stakingtypes.NewMsgDelegate(alice, val, stake(1_000_000)),
		stakingtypes.NewMsgUndelegate(alice, val, stake(500_000)),
		stakingtypes.NewMsgCancelUnbondingDelegation(alice, val, ctx.BlockHeight(), stake(500_000)),
		distrtypes.NewMsgWithdrawDelegatorReward(alice, val),
		distrtypes.NewMsgSetWithdrawAddress(s.alice.addr, s.bob.addr),
		&liquidtypes.MsgTokenizeShares{
			DelegatorAddress: alice, ValidatorAddress: val, Amount: stake(1_000_000), TokenizedShareOwner: s.bob.addr.String(),
		},
	} {
		require.ErrorIs(t, s.exec(ctx, msg), blacklisttypes.ErrBlacklisted, sdk.MsgTypeURL(msg))
	}
	current, err := s.app.StakingKeeper.GetDelegation(ctx, s.alice.addr, s.valAddr)
	require.NoError(t, err)
	require.Equal(t, delegation, current)

	// slashing keeps working for a validator with a blacklisted delegator
	validator, err := s.app.StakingKeeper.GetValidator(ctx, s.valAddr)
	require.NoError(t, err)
	power := validator.GetConsensusPower(s.app.StakingKeeper.PowerReduction(ctx))
	_, err = s.app.StakingKeeper.Slash(ctx, s.consAddr, ctx.BlockHeight(), power, math.LegacyNewDecWithPrec(1, 1))
	require.NoError(t, err)
	slashed, err := s.app.StakingKeeper.GetValidator(ctx, s.valAddr)
	require.NoError(t, err)
	require.True(t, slashed.Tokens.LT(validator.Tokens))

	// the unbonding started before the blacklisting completes and pays out
	before := s.balance(ctx, s.alice.addr)
	unbondingTime, err := s.app.StakingKeeper.UnbondingTime(ctx)
	require.NoError(t, err)
	later := ctx.WithBlockHeight(ctx.BlockHeight() + 1).WithBlockTime(ctx.BlockTime().Add(unbondingTime + time.Hour))
	_, err = s.app.StakingKeeper.EndBlocker(later)
	require.NoError(t, err)
	_, err = s.app.StakingKeeper.GetUnbondingDelegation(later, s.alice.addr, s.valAddr)
	require.ErrorIs(t, err, stakingtypes.ErrNoUnbondingDelegation)
	require.True(t, s.balance(later, s.alice.addr).GT(before))
}

func TestBlacklistTokenfactory(t *testing.T) {
	s := setupBlacklist(t)
	ctx := s.ctx()
	alice := s.alice.addr

	// alice creates and mints a denom before she is blacklisted
	require.NoError(t, s.exec(ctx, tokenfactorytypes.NewMsgCreateDenom(alice.String(), "token")))
	denom, err := tokenfactorytypes.GetTokenDenom(alice.String(), "token")
	require.NoError(t, err)
	require.NoError(t, s.exec(ctx, tokenfactorytypes.NewMsgMint(alice.String(), sdk.NewInt64Coin(denom, 100))))
	s.blacklist(ctx, alice)

	burn := tokenfactorytypes.NewMsgBurn(alice.String(), sdk.NewInt64Coin(denom, 10))
	require.ErrorIs(t, s.exec(ctx, burn), blacklisttypes.ErrBlacklisted)
	// The CosmWasm tokenfactory bindings call the Msg server directly, not
	// through the message handlers. Burning takes the tokens out of the
	// account through a bank transfer, which the bank module rejects.
	_, err = tokenfactorykeeper.NewMsgServerImpl(s.app.TokenFactoryKeeper).Burn(ctx, burn)
	require.ErrorIs(t, err, blacklisttypes.ErrBlacklisted)
	require.Equal(t, math.NewInt(100), s.app.BankKeeper.GetBalance(ctx, alice, denom).Amount)
}

func TestBlacklistGenesis(t *testing.T) {
	// the default genesis has no admins and an empty blacklist
	fresh := setupChain(t, *blacklisttypes.DefaultGenesisState())
	defaultGenesis, err := fresh.app.BlacklistKeeper.ExportGenesis(fresh.ctx())
	require.NoError(t, err)
	require.Equal(t, blacklisttypes.GenesisState{}, *defaultGenesis)

	s := setupBlacklist(t)
	noAccount := newTestAccount().addr
	s.blacklist(s.ctx(), s.alice.addr, noAccount)
	s.nextBlock()

	// export
	exported, err := s.app.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	var appState GenesisState
	require.NoError(t, json.Unmarshal(exported.AppState, &appState))
	var genesis blacklisttypes.GenesisState
	s.app.AppCodec().MustUnmarshalJSON(appState[blacklisttypes.ModuleName], &genesis)
	require.Equal(t, []string{s.admin.addr.String()}, genesis.Admins)
	require.ElementsMatch(t, []string{s.alice.addr.String(), noAccount.String()}, genesis.BlacklistedAccounts)

	// import
	imported := setupChain(t, genesis, s.admin, s.alice, s.bob)
	ctx := imported.ctx()
	reexported, err := imported.app.BlacklistKeeper.ExportGenesis(ctx)
	require.NoError(t, err)
	require.Equal(t, genesis, *reexported)
	require.ErrorIs(t, imported.app.BankKeeper.SendCoins(ctx, s.alice.addr, s.bob.addr, testCoins(10)), blacklisttypes.ErrBlacklisted)
	require.ErrorIs(t, imported.exec(ctx, sendMsg(s.alice.addr, s.bob.addr, 10)), blacklisttypes.ErrBlacklisted)
	res := imported.deliverTx(imported.signTx([]sdk.Msg{sendMsg(s.alice.addr, s.bob.addr, 10)}, nil, nil, s.alice))
	requireTxError(t, res, blacklisttypes.ErrBlacklisted)
	// the admin of the genesis state manages the blacklist
	res = imported.deliverTx(imported.signTx([]sdk.Msg{unblacklistMsg(s.admin.addr, s.alice.addr)}, nil, nil, s.admin))
	require.Zero(t, res.Code, res.Log)

	// a genesis state blacklisting a protected address is rejected
	cacheCtx, _ := imported.ctx().CacheContext()
	invalid := blacklisttypes.GenesisState{BlacklistedAccounts: []string{authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String()}}
	require.ErrorIs(t, imported.app.BlacklistKeeper.InitGenesis(cacheCtx, invalid), blacklisttypes.ErrProtectedAddress)
}
