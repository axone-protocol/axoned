package keeper_test

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	. "github.com/smartystreets/goconvey/convey"

	coreheader "cosmossdk.io/core/header"

	"github.com/cosmos/cosmos-sdk/baseapp"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/axone-protocol/axoned/v15/x/logic"
	logicfs "github.com/axone-protocol/axoned/v15/x/logic/fs"
	logicembeddedfs "github.com/axone-protocol/axoned/v15/x/logic/fs/embedded"
	logicsysheader "github.com/axone-protocol/axoned/v15/x/logic/fs/sys/header"
	logicvfs "github.com/axone-protocol/axoned/v15/x/logic/fs/vfs"
	"github.com/axone-protocol/axoned/v15/x/logic/keeper"
	logiclib "github.com/axone-protocol/axoned/v15/x/logic/lib"
	logictestutil "github.com/axone-protocol/axoned/v15/x/logic/testutil"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
	logicwasm "github.com/axone-protocol/axoned/v15/x/logic/wasm"
)

func TestWasmAskGasBoundary(t *testing.T) {
	encCfg := moduletestutil.MakeTestEncodingConfig(logic.AppModuleBasic{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_test")).Ctx
	wasmKeeper := logictestutil.NewMockWasmKeeper(gomock.NewController(t))
	var k *keeper.Keeper
	k = keeper.NewKeeper(
		encCfg.Codec, encCfg.InterfaceRegistry, key, key,
		authtypes.NewModuleAddress(govtypes.ModuleName), nil, nil, nil, nil,
		func(ctx gocontext.Context) (fs.FS, error) { return logicfs.NewVFS(ctx, wasmKeeper, k) },
	)
	if err := k.SetParams(ctx, types.DefaultParams()); err != nil {
		t.Fatal(err)
	}
	querier := logicwasm.MakeLogicQuerier(k)
	addr := authtypes.NewModuleAddress("logic-callback")
	wasmKeeper.EXPECT().QuerySmart(gomock.Any(), addr, []byte("{}")).
		DoAndReturn(func(ctx gocontext.Context, _ sdk.AccAddress, _ []byte) ([]byte, error) {
			return querier.Ask(sdk.UnwrapSDKContext(ctx), logicwasm.AskQuery{Query: "X = inner."})
		}).Times(3)
	query := logicwasm.AskQuery{
		Program: testProgramFatherAliceJohn,
		Query:   fmt.Sprintf("consult('/v1/lib/wasm.pl'), wasm_query('%s', [123,125], _), %s", addr, testQueryFatherBobX),
		Limit:   1,
	}
	raw, err := querier.Ask(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()), query)
	if err != nil {
		t.Fatal(err)
	}
	var answer logicwasm.AskResponse
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatal(err)
	}
	if answer.GasUsed == 0 || answer.Answer == nil || !answer.Answer.HasMore ||
		len(answer.Answer.Results) != 1 || len(answer.Answer.Results[0].Substitutions) != 1 ||
		answer.Answer.Results[0].Substitutions[0] != (logicwasm.Substitution{Variable: "X", Expression: "alice"}) {
		t.Fatalf("unexpected Wasm answer: %s", raw)
	}

	exact, err := querier.Ask(ctx.WithGasMeter(storetypes.NewGasMeter(answer.GasUsed)), query)
	if err != nil || string(exact) != string(raw) {
		t.Fatalf("at exact gas limit: %s, %v", exact, err)
	}
	if _, err := querier.Ask(ctx.WithGasMeter(storetypes.NewGasMeter(answer.GasUsed-1)), query); !errors.Is(err, types.ErrLimitExceeded) {
		t.Fatalf("below exact gas limit: %v", err)
	}
}

const (
	testProgramFoo             = "foo."
	testProgramFatherAlice     = "father(bob, alice)."
	testQueryFatherBobX        = "father(bob, X)."
	testExpressionAlice        = "alice"
	testProgramFatherAliceJohn = "father(bob, alice). father(bob, john)."
	testProgramBlockHeight     = "block_height(X) :- header_info(Header), X = Header.height."
	testQueryBlockHeight       = "consult('/v1/lib/chain.pl'), block_height(X)."
	testQueryFooX              = "foo(X)."
	testExpressionBob          = "bob"
	testResourceErrorProgram   = `
				foo(a1).
				foo(a2).
				foo(a3) :- throw(error(resource_error(foo))).
				foo(a4).
				`
	testResourceError = "error(resource_error(foo))"
)

func TestGRPCAsk(t *testing.T) {
	emptySolution := types.Result{}
	Convey("Given a test cases", t, func() {
		cases := []struct {
			program        string
			query          string
			limit          uint64
			maxResultCount uint64
			maxSize        uint64
			maxGas         uint64
			maxVariables   uint64
			computeCoeff   uint64
			memoryCoeff    uint64
			unifyCoeff     uint64
			ioCoeff        uint64
			expectedAnswer *types.Answer
			expectedError  string
			limitExceeded  bool
		}{
			{
				program: testProgramFoo,
				query:   testProgramFoo,
				expectedAnswer: &types.Answer{
					Results: []types.Result{emptySolution},
				},
			},
			{
				program:        testProgramFatherAlice,
				query:          "father(bob, john).",
				expectedAnswer: &types.Answer{},
			},
			{
				program: testProgramFatherAlice,
				query:   testQueryFatherBobX,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program: `father("bob", "alice").`,
				query:   `father("bob", X).`,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: "[a,l,i,c,e]",
					}}}},
				},
			},
			{
				program: testProgramFatherAliceJohn,
				query:   testQueryFatherBobX,
				expectedAnswer: &types.Answer{
					HasMore:   true,
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program:        testProgramFatherAliceJohn,
				query:          testQueryFatherBobX,
				maxResultCount: 5,
				expectedAnswer: &types.Answer{
					HasMore:   true,
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program:        testProgramFatherAliceJohn,
				query:          testQueryFatherBobX,
				limit:          2,
				maxResultCount: 5,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: testExpressionAlice,
					}}}, {Substitutions: []types.Substitution{{
						Variable: "X", Expression: "john",
					}}}},
				},
			},
			{
				program:        testProgramFatherAliceJohn,
				query:          testQueryFatherBobX,
				limit:          2,
				maxResultCount: 1,
				expectedAnswer: &types.Answer{
					HasMore:   true,
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program:       testProgramFatherAliceJohn,
				query:         testQueryFatherBobX,
				maxSize:       5,
				expectedError: "request size: 53 > MaxSize: 5: limit exceeded",
			},
			{
				program: testProgramFatherAliceJohn,
				query:   testQueryFatherBobX,
				maxSize: 0,
				expectedAnswer: &types.Answer{
					HasMore:   true,
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program: testProgramBlockHeight,
				query:   testQueryBlockHeight,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: "0",
					}}}},
				},
			},
			{
				program:       testProgramBlockHeight,
				query:         testQueryBlockHeight,
				maxGas:        1000,
				limitExceeded: true,
			},
			{
				program:       testProgramBlockHeight,
				query:         testQueryBlockHeight,
				maxGas:        3000,
				computeCoeff:  10000,
				limitExceeded: true,
			},
			{
				program:       "recursionOfDeath :- recursionOfDeath.",
				query:         "recursionOfDeath.",
				maxGas:        3000,
				limitExceeded: true,
			},
			{
				program:       "backtrackOfDeath :- repeat, fail.",
				query:         "backtrackOfDeath.",
				maxGas:        3014,
				limitExceeded: true,
			},
			{
				program:       "p(X).",
				query:         "p(a).",
				maxVariables:  1,
				limitExceeded: true,
			},
			{
				query:         "p(X).",
				maxVariables:  1,
				limitExceeded: true,
			},
			{
				query:         "catch(length(_, 1000001), _, true).",
				limitExceeded: true,
			},
			{
				query:         "length(List, 100000).",
				maxVariables:  1000,
				expectedError: "maximum number of variables reached: limit exceeded",
			},
			{
				program:       "l(L) :- length(L, 1). l(L) :- length(L, 1000).",
				query:         "l(L).",
				limit:         2,
				maxVariables:  1000,
				expectedError: "maximum number of variables reached: limit exceeded",
			},
			{
				program: "father(bob, 'élodie').",
				query:   testQueryFatherBobX,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: "élodie",
					}}}},
				},
			},
			{
				program: "foo(foo(bar)).",
				query:   testQueryFooX,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "X", Expression: "foo(bar)",
					}}}},
				},
			},
			{
				program: testProgramFatherAlice,
				query:   "father(A, B).",
				expectedAnswer: &types.Answer{
					Variables: []string{"A", "B"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "A", Expression: testExpressionBob,
					}, {
						Variable: "B", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program: testProgramFatherAlice,
				query:   "father(B, A).",
				expectedAnswer: &types.Answer{
					Variables: []string{"B", "A"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "B", Expression: testExpressionBob,
					}, {
						Variable: "A", Expression: testExpressionAlice,
					}}}},
				},
			},
			{
				program: "father(bob, X) :- true.",
				query:   "father(B, X).",
				expectedAnswer: &types.Answer{
					Variables: []string{"B", "X"},
					Results: []types.Result{{Substitutions: []types.Substitution{{
						Variable: "B", Expression: testExpressionBob,
					}}}},
				},
			},
			{
				program: testProgramFatherAlice,
				query:   "father(bob, X, O).",
				expectedAnswer: &types.Answer{
					Variables: []string{"X", "O"},
					Results:   []types.Result{{Error: "error(existence_error(procedure,father/3),root)"}},
				},
			},
			{
				program:       "father°(bob, alice).",
				query:         testQueryFatherBobX,
				expectedError: "error compiling query: unexpected token: invalid(°): invalid argument",
			},
			{
				program:       testProgramFatherAlice,
				query:         "father°(bob, X).",
				expectedError: "error executing query: unexpected token: invalid(°): invalid argument",
			},
			{
				program:       `father("bob", "alice").`,
				query:         `father("bob"", X).`,
				expectedError: "error executing query: EOF: invalid argument",
			},
			{
				program:        testResourceErrorProgram,
				query:          testQueryFooX,
				maxResultCount: 1,
				expectedAnswer: &types.Answer{
					HasMore:   true,
					Variables: []string{"X"},
					Results: []types.Result{
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a1"}}},
					},
				},
			},
			{
				program:        testResourceErrorProgram,
				query:          testQueryFooX,
				limit:          2,
				maxResultCount: 3,
				expectedAnswer: &types.Answer{
					HasMore:   true,
					Variables: []string{"X"},
					Results: []types.Result{
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a1"}}},
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a2"}}},
					},
				},
			},
			{
				program:        testResourceErrorProgram,
				query:          testQueryFooX,
				limit:          3,
				maxResultCount: 5,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a1"}}},
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a2"}}},
						{Error: testResourceError},
					},
				},
			},
			{
				program:        testResourceErrorProgram,
				query:          testQueryFooX,
				limit:          5,
				maxResultCount: 5,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a1"}}},
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a2"}}},
						{Error: testResourceError},
					},
				},
			},
			{
				program:        testResourceErrorProgram,
				query:          testQueryFooX,
				limit:          5,
				maxResultCount: 0,
				expectedAnswer: &types.Answer{
					Variables: []string{"X"},
					Results: []types.Result{
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a1"}}},
						{Substitutions: []types.Substitution{{Variable: "X", Expression: "a2"}}},
						{Error: testResourceError},
					},
				},
			},
		}

		for nc, tc := range cases {
			Convey(
				fmt.Sprintf("Given test case #%d with program: %v and query: %v", nc, tc.program, tc.query),
				func() {
					encCfg := moduletestutil.MakeTestEncodingConfig(logic.AppModuleBasic{})
					key := storetypes.NewKVStoreKey(types.StoreKey)
					testCtx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_test"))
					testCtx.Ctx = testCtx.Ctx.WithHeaderInfo(coreheader.Info{
						Height:  0,
						Hash:    nil,
						Time:    time.Unix(0, 0).UTC(),
						ChainID: "axone-testchain-1",
						AppHash: nil,
					})

					// gomock initializations
					ctrl := gomock.NewController(t)
					accountKeeper := logictestutil.NewMockAccountKeeper(ctrl)
					authQueryService := logictestutil.NewMockAuthQueryService(ctrl)
					bankKeeper := logictestutil.NewMockBankKeeper(ctrl)
					pathFS := logicvfs.New()
					So(pathFS.Mount("/v1/lib", logicembeddedfs.NewFS(logiclib.Files)), ShouldBeNil)
					So(pathFS.Mount("/v1/run/header", logicsysheader.NewFS(testCtx.Ctx)), ShouldBeNil)

					logicKeeper := keeper.NewKeeper(encCfg.Codec,
						encCfg.InterfaceRegistry,
						key,
						key,
						authtypes.NewModuleAddress(govtypes.ModuleName),
						accountKeeper,
						authQueryService, bankKeeper, nil, func(_ gocontext.Context) (fs.FS, error) {
							return pathFS, nil
						})

					params := types.DefaultParams()
					params.Limits.MaxResultCount = tc.maxResultCount
					params.Limits.MaxSize = tc.maxSize
					params.Limits.MaxVariables = tc.maxVariables

					params.GasPolicy.ComputeCoeff = tc.computeCoeff
					params.GasPolicy.MemoryCoeff = tc.memoryCoeff
					params.GasPolicy.UnifyCoeff = tc.unifyCoeff
					params.GasPolicy.IoCoeff = tc.ioCoeff
					err := logicKeeper.SetParams(testCtx.Ctx, params)

					So(err, ShouldBeNil)

					if tc.maxGas != 0 {
						testCtx.Ctx = testCtx.Ctx.WithGasMeter(storetypes.NewGasMeter(tc.maxGas))
					} else {
						testCtx.Ctx = testCtx.Ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
					}

					Convey("and given a query with program and query to grpc", func() {
						queryHelper := baseapp.NewQueryServerTestHelper(testCtx.Ctx, encCfg.InterfaceRegistry)
						types.RegisterQueryServiceServer(queryHelper, logicKeeper)

						queryClient := types.NewQueryServiceClient(queryHelper)

						query := types.QueryAskRequest{
							Program: tc.program,
							Query:   tc.query,
							Limit:   tc.limit,
						}

						Convey("when the grpc query ask is called", func() {
							result, err := queryClient.Ask(gocontext.Background(), &query)

							Convey("Then it should return the expected answer", func() {
								switch {
								case tc.limitExceeded:
									So(errors.Is(err, types.ErrLimitExceeded), ShouldBeTrue)
									So(result, ShouldBeNil)
								case tc.expectedError != "":
									So(err, ShouldNotBeNil)
									So(err.Error(), ShouldEqual, tc.expectedError)
									So(result, ShouldBeNil)
								default:
									So(err, ShouldBeNil)
									So(result, ShouldNotBeNil)
									So(result.Answer, ShouldResemble, tc.expectedAnswer)
								}
							})
						})
					})
				},
			)
		}
	})

	Convey("Given a keeper", t, func() {
		encCfg := moduletestutil.MakeTestEncodingConfig(logic.AppModuleBasic{})
		key := storetypes.NewKVStoreKey(types.StoreKey)
		testCtx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_test"))

		logicKeeper := keeper.NewKeeper(
			encCfg.Codec,
			encCfg.InterfaceRegistry,
			key,
			key,
			authtypes.NewModuleAddress(govtypes.ModuleName),
			nil,
			nil,
			nil,
			nil,
			nil,
		)

		Convey("When the query ask is called with a nil query", func() {
			response, err := logicKeeper.Ask(testCtx.Ctx, nil)

			Convey("Then it should return an error", func() {
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldEqual, "request is nil: invalid argument")
				So(response, ShouldBeNil)
			})
		})
	})
}
