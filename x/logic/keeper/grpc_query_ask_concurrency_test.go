package keeper_test

import (
	"context"
	"fmt"
	"io/fs"
	"sync"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/axone-protocol/axoned/v15/x/logic"
	logicfs "github.com/axone-protocol/axoned/v15/x/logic/fs"
	"github.com/axone-protocol/axoned/v15/x/logic/keeper"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
)

func TestGRPCAskConcurrentDicts(t *testing.T) {
	const program = `
dict_get(K, D, V) :- D =.. [dict, _ | KVs], kv_get(KVs, K, V).
kv_get([K, V | _], K, V) :- !.
kv_get([_, _ | T], K, V) :- kv_get(T, K, V).
r(a, un). r(b, deux). r(c, trois). r(d, quatre). r(e, cinq).
decide(Case, V) :- dict_get(k, Case, K), r(K, V), !.
decide(_, incomplet).`

	encCfg := moduletestutil.MakeTestEncodingConfig(logic.AppModuleBasic{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_test")).Ctx
	k := keeper.NewKeeper(
		encCfg.Codec, encCfg.InterfaceRegistry, key, key,
		authtypes.NewModuleAddress(govtypes.ModuleName), nil, nil, nil, nil,
		func(ctx context.Context) (fs.FS, error) { return logicfs.NewVFS(ctx, nil, nil) },
	)
	if err := k.SetParams(ctx, types.DefaultParams()); err != nil {
		t.Fatal(err)
	}

	keys := [...]string{"a", "b", "c", "d", "e"}
	want := [...]string{"un", "deux", "trois", "quatre", "cinq"}
	ask := func(t *testing.T, i int) {
		t.Helper()
		query := fmt.Sprintf("decide(ctx{k: %s, x: 1}, V).", keys[i])
		requestCtx := ctx.WithContext(t.Context()).WithGasMeter(storetypes.NewInfiniteGasMeter())
		response, err := k.Ask(requestCtx, &types.QueryAskRequest{Program: program, Query: query, Limit: 1})
		if err != nil {
			t.Errorf("Ask(%s): %v", query, err)
			return
		}
		results := response.GetAnswer().GetResults()
		expected := types.Substitution{Variable: "V", Expression: want[i]}
		if len(results) != 1 || results[0].Error != "" ||
			len(results[0].Substitutions) != 1 || results[0].Substitutions[0] != expected {
			t.Errorf("Ask(%s): want V = %s, got %+v", query, want[i], results)
		}
	}

	if !t.Run("serial", func(t *testing.T) {
		for i := range keys {
			ask(t, i)
		}
	}) {
		return
	}

	for range 40 {
		start := make(chan struct{})
		var batch sync.WaitGroup
		for i := range 2 * len(keys) {
			batch.Go(func() {
				<-start
				ask(t, i%len(keys))
			})
		}
		close(start)
		batch.Wait()
	}
}
