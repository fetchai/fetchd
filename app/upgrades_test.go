package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"cosmossdk.io/log"
	"cosmossdk.io/math"
	"cosmossdk.io/store/metrics"
	"cosmossdk.io/store/rootmulti"
	storetypes "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/fetchai/cosmos-sdk-account-blacklisting/x/blacklist"
	blacklisttypes "github.com/fetchai/cosmos-sdk-account-blacklisting/x/blacklist/types"
)

// useBlacklistAdmin makes the v0.15.2 upgrade handler use the given
// administrator address for the duration of the test.
func useBlacklistAdmin(t *testing.T, admin string, chainID string) {
	t.Helper()
	original, exists := Admins[chainID]

	Admins[chainID] = []string{admin}
	t.Cleanup(func() {
		if exists {
			Admins[chainID] = original
		}
	})
}

// setupPreV0_15_2Chain returns a chain in the state in which a pre-v0.15.2
// chain halts for the v0.15.2 upgrade: no blacklist store, no blacklist module
// version, and the upgrade plan due at the next block. The app is restarted on
// that state the way the v0.15.2 binary is.
func setupPreV0_15_2Chain(t *testing.T, accounts ...testAccount) *testChain {
	t.Helper()
	c := setupChain(t, *blacklisttypes.DefaultGenesisState(), accounts...)
	plan := upgradetypes.Plan{Name: UpgradeNameV0_15_2, Height: c.height + 2}
	// Commit one more version of the state directly to the store (the app
	// refuses to run blocks while a plan it has a handler for is pending):
	// with all stores but the blacklist one, without the blacklist module
	// version, and with the upgrade scheduled.
	store := rootmulti.NewStore(c.db, log.NewNopLogger(), metrics.NewNoOpMetrics())
	upgradeKey := storetypes.NewKVStoreKey(upgradetypes.StoreKey)
	for _, key := range c.app.GetStoreKeys() {
		switch key.Name() {
		case blacklisttypes.StoreKey:
		case upgradetypes.StoreKey:
			store.MountStoreWithDB(upgradeKey, storetypes.StoreTypeIAVL, nil)
		default:
			store.MountStoreWithDB(storetypes.NewKVStoreKey(key.Name()), storetypes.StoreTypeIAVL, nil)
		}
	}
	require.NoError(t, store.LoadLatestVersion())
	upgradeStore := store.GetCommitKVStore(upgradeKey)
	upgradeStore.Set(upgradetypes.PlanKey(), c.app.AppCodec().MustMarshal(&plan))
	upgradeStore.Delete(append([]byte{upgradetypes.VersionMapByte}, blacklisttypes.ModuleName...))
	store.Commit()
	c.height++

	prefix := []byte("s/k:" + blacklisttypes.StoreKey + "/")
	it, err := c.db.Iterator(prefix, storetypes.PrefixEndBytes(prefix))
	require.NoError(t, err)
	var keys [][]byte
	for ; it.Valid(); it.Next() {
		keys = append(keys, it.Key())
	}
	require.NoError(t, it.Close())
	for _, key := range keys {
		require.NoError(t, c.db.Delete(key))
	}

	// Without the store upgrade, the app cannot load this state.
	func() {
		defer func() {
			err, _ := recover().(error)
			require.ErrorContains(t, err, "new stores should be added using StoreUpgrades")
		}()
		newTestApp(t, c.db, t.TempDir())
	}()

	// Restart the app like an upgrading node: the halted node left the plan
	// on disk, which makes the app mount the new store.
	require.NoError(t, c.app.UpgradeKeeper.DumpUpgradeInfoToDisk(plan.Height, plan))
	c.restart()
	require.Equal(t, c.height, c.app.LastBlockHeight())
	return c
}

// restart replaces the chain's app with a new instance loaded from the
// chain's database, like a node restart. The new instance gets its own home
// directory, as the wasm VM of the old one keeps its directory locked; the
// upgrade info left on disk by the old instance is carried over.
func (c *testChain) restart() {
	c.t.Helper()
	home := c.t.TempDir()
	if upgradeInfo, err := os.ReadFile(filepath.Join(c.home, "data", upgradetypes.UpgradeInfoFilename)); err == nil {
		require.NoError(c.t, os.Mkdir(filepath.Join(home, "data"), 0o755))
		require.NoError(c.t, os.WriteFile(filepath.Join(home, "data", upgradetypes.UpgradeInfoFilename), upgradeInfo, 0o600))
	}
	c.home = home
	c.app = newTestApp(c.t, c.db, home)
}

func TestV0_15_2Upgrade(t *testing.T) {
	admin, alice, bob := newTestAccount(), newTestAccount(), newTestAccount()
	c := setupPreV0_15_2Chain(t, admin, alice, bob)
	useBlacklistAdmin(t, admin.addr.String(), c.ctx().ChainID())

	// the upgrade block
	c.nextBlock()

	checkState := func(blacklisted ...string) {
		t.Helper()
		ctx := c.ctx()
		versions, err := c.app.UpgradeKeeper.GetModuleVersionMap(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(blacklist.ConsensusVersion), versions[blacklisttypes.ModuleName])
		// all modules are at their current version
		require.Equal(t, c.app.mm.GetVersionMap(), versions)

		genesis, err := c.app.BlacklistKeeper.ExportGenesis(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{admin.addr.String()}, genesis.Admins)
		require.ElementsMatch(t, blacklisted, genesis.BlacklistedAccounts)
	}
	checkState()
	_, err := c.app.UpgradeKeeper.GetUpgradePlan(c.ctx())
	require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound)
	// the existing state is preserved
	for _, acc := range []testAccount{admin, alice, bob} {
		require.Equal(t, math.NewInt(testBalance), c.balance(c.ctx(), acc.addr))
	}

	// the module is operational
	msgs := []sdk.Msg{blacklistMsg(admin.addr, alice.addr)}
	res := c.deliverTx(c.signTx(msgs, nil, nil, admin))
	require.Zero(t, res.Code, res.Log)
	res = c.deliverTx(c.signTx([]sdk.Msg{sendMsg(alice.addr, bob.addr, 10)}, nil, nil, alice))
	requireTxError(t, res, blacklisttypes.ErrBlacklisted)
	checkState(alice.addr.String())

	// the blacklist state survives a restart and is not initialized again
	c.restart()
	checkState(alice.addr.String())
	c.nextBlock()
	checkState(alice.addr.String())
}

func TestV0_15_2UpgradeFailsWithoutValidAdmin(t *testing.T) {
	c := setupPreV0_15_2Chain(t)
	// the administrator address placeholder has not been replaced
	useBlacklistAdmin(t, "<BLACKLIST_ADMIN_ADDRESS>", c.ctx().ChainID())

	_, err := c.finalizeBlock()
	require.ErrorContains(t, err, "failed to initialize the blacklist module")
	// nothing has been committed
	require.Equal(t, c.height, c.app.LastBlockHeight())
}

func TestV0_15_2UpgradeKeepsExistingBlacklistState(t *testing.T) {
	// a chain on which the blacklist module already exists
	s := setupBlacklist(t)
	ctx := s.ctx()
	s.blacklist(ctx, s.alice.addr, s.carol.addr)
	useBlacklistAdmin(t, s.bob.addr.String(), ctx.ChainID())

	plan := upgradetypes.Plan{Name: UpgradeNameV0_15_2, Height: ctx.BlockHeight()}
	require.NoError(t, s.app.UpgradeKeeper.ApplyUpgrade(ctx, plan))

	genesis, err := s.app.BlacklistKeeper.ExportGenesis(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{s.admin.addr.String()}, genesis.Admins)
	require.ElementsMatch(t, []string{s.alice.addr.String(), s.carol.addr.String()}, genesis.BlacklistedAccounts)
}
