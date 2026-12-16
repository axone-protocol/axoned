package predicate_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"

	"dario.cat/mergo"
	"github.com/cucumber/godog"
	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/smartystreets/goconvey/convey/reporting"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/yaml"

	. "github.com/smartystreets/goconvey/convey"

	coreheader "cosmossdk.io/core/header"
	"cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/baseapp"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/axone-protocol/axoned/v15/x/logic"
	logicfs "github.com/axone-protocol/axoned/v15/x/logic/fs"
	"github.com/axone-protocol/axoned/v15/x/logic/keeper"
	logictestutil "github.com/axone-protocol/axoned/v15/x/logic/testutil"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
)

var key = storetypes.NewKVStoreKey(types.StoreKey)

func TestFeatures(t *testing.T) {
	suite := godog.TestSuite{
		ScenarioInitializer: initializeScenario(t),
		Options: &godog.Options{
			Format:      "pretty",
			Paths:       []string{"features"},
			TestingT:    t,
			Concurrency: 1,
		},
	}
	if suite.Run() != 0 {
		t.Fatal("Test failed")
	}
}

type testCase struct {
	ctx                 sdktestutil.TestContext
	accountKeeper       *logictestutil.MockAccountKeeper
	authQueryService    *logictestutil.MockAuthQueryService
	bankKeeper          *logictestutil.MockBankKeeper
	stakingQueryService *featureStakingQueryService
	wasmKeeper          *logictestutil.MockWasmKeeper
	publishedLibs       []publishedLib
	params              types.Params
	request             types.QueryAskRequest
	got                 *types.QueryAskResponse
	queryErr            error
}

type featureStakingQueryService struct {
	delegatorAddress string
	delegations      []stakingtypes.DelegationResponse
	validators       []stakingtypes.Validator
	bondDenom        string
}

func (s *featureStakingQueryService) DelegatorDelegations(
	_ context.Context, request *stakingtypes.QueryDelegatorDelegationsRequest,
) (*stakingtypes.QueryDelegatorDelegationsResponse, error) {
	if request.DelegatorAddr != s.delegatorAddress {
		return nil, fmt.Errorf("unexpected delegator address %s", request.DelegatorAddr)
	}
	return &stakingtypes.QueryDelegatorDelegationsResponse{DelegationResponses: s.delegations}, nil
}

func (*featureStakingQueryService) DelegatorUnbondingDelegations(
	context.Context, *stakingtypes.QueryDelegatorUnbondingDelegationsRequest,
) (*stakingtypes.QueryDelegatorUnbondingDelegationsResponse, error) {
	return nil, errors.New("unexpected unbonding delegations query")
}

func (*featureStakingQueryService) Redelegations(
	context.Context, *stakingtypes.QueryRedelegationsRequest,
) (*stakingtypes.QueryRedelegationsResponse, error) {
	return nil, errors.New("unexpected redelegations query")
}

func (s *featureStakingQueryService) Params(
	context.Context, *stakingtypes.QueryParamsRequest,
) (*stakingtypes.QueryParamsResponse, error) {
	if s.bondDenom == "" {
		return nil, errors.New("unexpected staking params query")
	}
	return &stakingtypes.QueryParamsResponse{Params: stakingtypes.Params{BondDenom: s.bondDenom}}, nil
}

func (s *featureStakingQueryService) Validators(
	_ context.Context, request *stakingtypes.QueryValidatorsRequest,
) (*stakingtypes.QueryValidatorsResponse, error) {
	var validators []stakingtypes.Validator
	for _, validator := range s.validators {
		if validator.Status.String() == request.Status {
			validators = append(validators, validator)
		}
	}
	return &stakingtypes.QueryValidatorsResponse{Validators: validators}, nil
}

type publishedLib struct {
	publisher sdk.AccAddress
	programID []byte
	program   types.StoredProgram
}

type SmartContractConfiguration struct {
	Message  string `json:"message" yaml:"message"`
	Response string `json:"response" yaml:"response"`
	Error    string `json:"error" yaml:"error"`
}

type testCaseCtxKey struct{}

func testCaseToContext(ctx context.Context, tc testCase) context.Context {
	return context.WithValue(ctx, testCaseCtxKey{}, &tc)
}

func testCaseFromContext(ctx context.Context) *testCase {
	tc, _ := ctx.Value(testCaseCtxKey{}).(*testCase)

	return tc
}

func givenABlockWithTheFollowingHeader(ctx context.Context, headerConfig *godog.DocString) error {
	tc := testCaseFromContext(ctx)

	header := tc.ctx.Ctx.BlockHeader()

	if err := parseDocStringYaml(headerConfig, &header); err != nil {
		return err
	}

	tc.ctx.Ctx = tc.ctx.Ctx.WithBlockHeader(header)
	tc.ctx.Ctx = tc.ctx.Ctx.WithHeaderInfo(coreheader.Info{
		Height:  header.Height,
		Time:    header.Time,
		ChainID: header.ChainID,
		AppHash: header.AppHash,
	})

	return nil
}

func givenTheModuleConfiguration(ctx context.Context, configuration *godog.DocString) error {
	params := types.Params{}
	if err := json.Unmarshal([]byte(configuration.Content), &params); err != nil {
		return err
	}

	x := testCaseFromContext(ctx).params
	mergedParams := x
	if err := mergo.Merge(&mergedParams, params, mergo.WithOverride); err != nil {
		return err
	}

	testCaseFromContext(ctx).params = mergedParams

	return nil
}

func givenTheQueryGasLimit(ctx context.Context, limit uint64) {
	tc := testCaseFromContext(ctx)
	tc.ctx.Ctx = tc.ctx.Ctx.WithGasMeter(storetypes.NewGasMeter(limit))
}

func givenTheProgram(ctx context.Context, program *godog.DocString) error {
	testCaseFromContext(ctx).request.Program = program.Content

	return nil
}

func givenTheUserPrologLibraryPublishedBy(ctx context.Context, publisher string, program *godog.DocString) error {
	publisherAddr, err := sdk.AccAddressFromBech32(publisher)
	if err != nil {
		return err
	}

	source := program.Content
	programID := sha256.Sum256([]byte(source))
	tc := testCaseFromContext(ctx)
	tc.publishedLibs = append(tc.publishedLibs, publishedLib{
		publisher: publisherAddr,
		programID: programID[:],
		program: types.StoredProgram{
			Source:     source,
			CreatedAt:  tc.ctx.Ctx.BlockTime().Unix(),
			SourceSize: uint64(len(source)),
		},
	})

	return nil
}

func givenASmartContractWithAddress(ctx context.Context, address string, configuration *godog.DocString) error {
	smartContractConfiguration := &SmartContractConfiguration{}
	if err := parseDocStringYaml(configuration, smartContractConfiguration); err != nil {
		return err
	}

	contractAddr, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		return err
	}
	messageWant := map[string]any{}
	if err := json.Unmarshal([]byte(smartContractConfiguration.Message), &messageWant); err != nil {
		return err
	}

	wasmKeeper := testCaseFromContext(ctx).wasmKeeper
	wasmKeeper.EXPECT().
		QuerySmart(gomock.Any(), contractAddr, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ []byte, messageBytes []byte) ([]byte, error) {
			message := map[string]any{}
			if err := json.Unmarshal(messageBytes, &message); err != nil {
				return nil, err
			}

			if reflect.DeepEqual(message, messageWant) {
				if smartContractConfiguration.Error != "" {
					return nil, errors.New(smartContractConfiguration.Error)
				}

				return []byte(smartContractConfiguration.Response), nil
			}

			return nil, fmt.Errorf("unexpected message: %v", message)
		}).
		AnyTimes()

	return nil
}

func givenTheQuery(ctx context.Context, query *godog.DocString) error {
	testCaseFromContext(ctx).request.Query = query.Content

	return nil
}

func givenTheAccountHasTheFollowingBalances(ctx context.Context, address string, balancesTable *godog.Table) error {
	addr, coins, err := addressAndCoinsFromBalancesTable(address, balancesTable)
	if err != nil {
		return err
	}

	bankKeeper := testCaseFromContext(ctx).bankKeeper
	bankKeeper.EXPECT().
		GetAllBalances(gomock.Any(), addr).
		Return(coins).
		AnyTimes()

	return nil
}

func givenTheAccountHasTheFollowingSpendableBalances(ctx context.Context, address string, balancesTable *godog.Table) error {
	addr, coins, err := addressAndCoinsFromBalancesTable(address, balancesTable)
	if err != nil {
		return err
	}

	bankKeeper := testCaseFromContext(ctx).bankKeeper
	bankKeeper.EXPECT().
		SpendableCoins(gomock.Any(), addr).
		Return(coins).
		AnyTimes()

	return nil
}

func givenTheAccountHasTheFollowingLockedBalances(ctx context.Context, address string, balancesTable *godog.Table) error {
	addr, coins, err := addressAndCoinsFromBalancesTable(address, balancesTable)
	if err != nil {
		return err
	}

	bankKeeper := testCaseFromContext(ctx).bankKeeper
	bankKeeper.EXPECT().
		LockedCoins(gomock.Any(), addr).
		Return(coins).
		AnyTimes()

	return nil
}

func givenTheAccountHasTheFollowingStakingDelegations(ctx context.Context, address string, table *godog.Table) error {
	if _, err := sdk.AccAddressFromBech32(address); err != nil {
		return fmt.Errorf("invalid delegator address %s: %w", address, err)
	}
	if len(table.Rows) < 1 {
		return fmt.Errorf("delegations table must have at least a header row")
	}

	delegations := make([]stakingtypes.DelegationResponse, 0, len(table.Rows)-1)
	for i := 1; i < len(table.Rows); i++ {
		row := table.Rows[i]
		if len(row.Cells) != 3 {
			return fmt.Errorf("row %d must contain validator, denom, and amount", i)
		}
		amount, ok := math.NewIntFromString(row.Cells[2].Value)
		if !ok || amount.IsNegative() {
			return fmt.Errorf("row %d has invalid amount %s", i, row.Cells[2].Value)
		}
		delegations = append(delegations, stakingtypes.DelegationResponse{
			Delegation: stakingtypes.Delegation{ValidatorAddress: row.Cells[0].Value},
			Balance:    sdk.NewCoin(row.Cells[1].Value, amount),
		})
	}

	service := testCaseFromContext(ctx).stakingQueryService
	service.delegatorAddress = address
	service.delegations = delegations

	return nil
}

func givenTheStakingValidators(ctx context.Context, table *godog.Table) error {
	service := testCaseFromContext(ctx).stakingQueryService
	for i, row := range table.Rows[1:] {
		if len(row.Cells) != 3 {
			return fmt.Errorf("validator row %d must contain operator, status, and jailed", i)
		}
		status, ok := stakingtypes.BondStatus_value["BOND_STATUS_"+strings.ToUpper(row.Cells[1].Value)]
		if !ok || status == int32(stakingtypes.Unspecified) {
			return fmt.Errorf("invalid validator status %s", row.Cells[1].Value)
		}
		service.validators = append(service.validators, stakingtypes.Validator{
			OperatorAddress: row.Cells[0].Value,
			Status:          stakingtypes.BondStatus(status),
			Jailed:          row.Cells[2].Value == "true",
		})
	}
	return nil
}

func givenTheStakingBondDenom(ctx context.Context, denom string) error {
	testCaseFromContext(ctx).stakingQueryService.bondDenom = denom
	return nil
}

func theLogicalAnswerWeGetIs(ctx context.Context, want *godog.DocString) error {
	wantAnswer := &types.QueryAskResponse{}
	if err := parseDocStringYaml(want, wantAnswer); err != nil {
		return err
	}
	return assert(testCaseFromContext(ctx).got.Answer, ShouldResemble, wantAnswer.Answer)
}

func runQuery(ctx context.Context) error {
	tc := testCaseFromContext(ctx)

	tc.wasmKeeper.EXPECT().
		QuerySmart(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, contractAddr []byte, _ []byte) ([]byte, error) {
			return nil, fmt.Errorf("not existing contract: %s", contractAddr)
		}).
		AnyTimes()

	queryClient, err := newQueryClient(ctx)
	if err != nil {
		return err
	}

	tc.got, tc.queryErr = queryClient.Ask(context.Background(), &tc.request)
	return nil
}

func runQueryLimitedToNSolutions(ctx context.Context, n uint64) error {
	testCaseFromContext(ctx).request.Limit = n
	return runQuery(ctx)
}

func whenTheQueryIsRun(ctx context.Context) error {
	if err := runQuery(ctx); err != nil {
		return err
	}
	return testCaseFromContext(ctx).queryErr
}

func whenTheQueryIsRunLimitedToNSolutions(ctx context.Context, n uint64) error {
	if err := runQueryLimitedToNSolutions(ctx, n); err != nil {
		return err
	}
	return testCaseFromContext(ctx).queryErr
}

func theQueryIsRejected(ctx context.Context, category, detail string) error {
	tc := testCaseFromContext(ctx)
	want := types.ErrInvalidArgument
	if category == "limit exceeded" {
		want = types.ErrLimitExceeded
	}
	if tc.queryErr == nil {
		return fmt.Errorf("expected %s containing %q; query succeeded", category, detail)
	}
	if tc.got != nil || !errors.Is(tc.queryErr, want) || !strings.Contains(tc.queryErr.Error(), detail) {
		return fmt.Errorf("expected no answer and %s containing %q, got answer %v and error %w", category, detail, tc.got, tc.queryErr)
	}
	return nil
}

func theAnswerWeGetIs(ctx context.Context, want *godog.DocString) error {
	got := testCaseFromContext(ctx).got
	wantAnswer := &types.QueryAskResponse{}
	if err := parseDocStringYaml(want, wantAnswer); err != nil {
		return err
	}

	return assert(got, ShouldResemble, wantAnswer)
}

func assert(actual any, assertion Assertion, expected ...any) error {
	msg := assertion(actual, expected...)
	if msg == "" {
		return nil
	}

	failureView := reporting.FailureView{}
	if err := json.Unmarshal([]byte(msg), &failureView); err != nil {
		return err
	}
	sb := strings.Builder{}
	sb.WriteString("assertion failed\n\u001B[0m")
	fmt.Fprintf(&sb, "Actual:\n%s\n", failureView.Actual)
	fmt.Fprintf(&sb, "Expected:\n%s\n", failureView.Expected)
	sb.WriteString("Diff:\n")

	dmp := diffmatchpatch.New()
	diffs := dmp.DiffMain(failureView.Actual, failureView.Expected, false)
	sb.WriteString(dmp.DiffPrettyText(diffs))

	return errors.New(sb.String())
}

func initializeScenario(t *testing.T) func(ctx *godog.ScenarioContext) {
	sdk.GetConfig().SetBech32PrefixForAccount("axone", "axonepub")

	return func(ctx *godog.ScenarioContext) {
		ctx.Before(func(ctx context.Context, _ *godog.Scenario) (context.Context, error) {
			testCtx := sdktestutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_test"))
			ctrl := gomock.NewController(t)
			accountKeeper := logictestutil.NewMockAccountKeeper(ctrl)
			bankKeeper := logictestutil.NewMockBankKeeper(ctrl)
			stakingQueryService := &featureStakingQueryService{}
			wasmKeeper := logictestutil.NewMockWasmKeeper(ctrl)

			header := testCtx.Ctx.BlockHeader()
			header.ChainID = "axone-testchain-1"
			header.Height = 42
			header.Time = time.Date(2024, 4, 10, 10, 44, 27, 0, time.UTC)
			testCtx.Ctx = testCtx.Ctx.WithBlockHeader(header)
			testCtx.Ctx = testCtx.Ctx.WithHeaderInfo(coreheader.Info{
				Height:  header.Height,
				Time:    header.Time,
				ChainID: header.ChainID,
				AppHash: header.AppHash,
			})

			tc := testCase{
				ctx:                 testCtx,
				accountKeeper:       accountKeeper,
				bankKeeper:          bankKeeper,
				stakingQueryService: stakingQueryService,
				wasmKeeper:          wasmKeeper,
				params:              logicKeeperParams(),
			}

			return testCaseToContext(ctx, tc), nil
		})

		ctx.Given(`the module configuration:`, givenTheModuleConfiguration)
		ctx.Given(`^the query has a gas limit of (\d+)$`, givenTheQueryGasLimit)
		ctx.Given(`a block with the following header:`, givenABlockWithTheFollowingHeader)
		ctx.Given(`the CosmWasm smart contract "([^"]+)" and the behavior:`, givenASmartContractWithAddress)
		ctx.Given(`the account "([^"]+)" has the following balances:`, givenTheAccountHasTheFollowingBalances)
		ctx.Given(`the account "([^"]+)" has the following spendable balances:`, givenTheAccountHasTheFollowingSpendableBalances)
		ctx.Given(`the account "([^"]+)" has the following locked balances:`, givenTheAccountHasTheFollowingLockedBalances)
		ctx.Given(`the account "([^"]+)" has the following staking delegations:`, givenTheAccountHasTheFollowingStakingDelegations)
		ctx.Given(`the staking validators:`, givenTheStakingValidators)
		ctx.Given(`the staking bond denomination is "([^"]+)"`, givenTheStakingBondDenom)
		ctx.Given(`the query:`, givenTheQuery)
		ctx.Given(`the program:`, givenTheProgram)
		ctx.Given(`the user Prolog library published by "([^"]+)" is:`, givenTheUserPrologLibraryPublishedBy)
		ctx.When(`^the query is run$`, whenTheQueryIsRun)
		ctx.When(`^the query is run \(limited to (\d+) solutions\)$`, whenTheQueryIsRunLimitedToNSolutions)
		ctx.When(`^the query is attempted$`, runQuery)
		ctx.When(`^the query is attempted \(limited to (\d+) solutions\)$`, runQueryLimitedToNSolutions)
		ctx.Then(`^the query is rejected with (invalid argument|limit exceeded): "([^"]+)"$`, theQueryIsRejected)
		ctx.Then(`the answer we get is:`, theAnswerWeGetIs)
		ctx.Then(`the logical answer we get is:`, theLogicalAnswerWeGetIs)
	}
}

func newQueryClient(ctx context.Context) (types.QueryServiceClient, error) {
	tc := testCaseFromContext(ctx)

	encCfg := moduletestutil.MakeTestEncodingConfig(logic.AppModuleBasic{})
	var logicKeeper *keeper.Keeper
	logicKeeper = keeper.NewKeeper(
		encCfg.Codec,
		encCfg.InterfaceRegistry,
		key,
		key,
		authtypes.NewModuleAddress(govtypes.ModuleName),
		tc.accountKeeper,
		tc.authQueryService,
		tc.bankKeeper,
		tc.stakingQueryService,
		func(ctx context.Context) (fs.FS, error) {
			return logicfs.NewVFS(
				ctx,
				tc.wasmKeeper,
				logicKeeper,
				logicfs.Mount{
					Path: "/v1/dev/echo",
					FS:   newEchoDeviceFS(),
				},
			)
		},
	)

	if err := logicKeeper.SetParams(tc.ctx.Ctx, tc.params); err != nil {
		return nil, err
	}
	for _, lib := range tc.publishedLibs {
		if err := logicKeeper.SetStoredProgram(tc.ctx.Ctx, lib.programID, lib.program); err != nil {
			return nil, err
		}
		if err := logicKeeper.SetProgramPublication(tc.ctx.Ctx, lib.publisher, lib.programID, types.ProgramPublication{
			PublishedAt: tc.ctx.Ctx.BlockTime().Unix(),
		}); err != nil {
			return nil, err
		}
	}

	queryHelper := baseapp.NewQueryServerTestHelper(tc.ctx.Ctx, encCfg.InterfaceRegistry)
	types.RegisterQueryServiceServer(queryHelper, logicKeeper)
	queryClient := types.NewQueryServiceClient(queryHelper)
	return queryClient, nil
}

func logicKeeperParams() types.Params {
	params := types.DefaultParams()
	limits := params.Limits
	limits.MaxResultCount = 10
	params.Limits = limits
	return params
}

func parseDocStringYaml(docString *godog.DocString, v any) error {
	const yamlMediaType = "yaml"
	if strings.TrimSpace(docString.MediaType) != yamlMediaType {
		return fmt.Errorf("unsupported media type: %s. Want %s", docString.MediaType, yamlMediaType)
	}

	if err := yaml.UnmarshalStrict([]byte(docString.Content), v); err != nil {
		return err
	}

	return nil
}

func addressAndCoinsFromBalancesTable(address string, balancesTable *godog.Table) (sdk.AccAddress, sdk.Coins, error) {
	if len(balancesTable.Rows) < 1 {
		return nil, nil, fmt.Errorf("balances table must have at least a header row")
	}

	addr, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid address %s: %w", address, err)
	}

	coins := sdk.NewCoins()
	for i := 1; i < len(balancesTable.Rows); i++ {
		row := balancesTable.Rows[i]
		if len(row.Cells) != 2 {
			return nil, nil, fmt.Errorf("each balance row must have exactly 2 cells (denom, amount)")
		}

		denom := row.Cells[0].Value
		amountStr := row.Cells[1].Value

		if denom == "" || amountStr == "" {
			return nil, nil, fmt.Errorf("row %d: denom and amount must both be set", i)
		}

		amount, ok := math.NewIntFromString(amountStr)
		if !ok {
			return nil, nil, fmt.Errorf("row %d: invalid amount %s", i, amountStr)
		}

		if err := sdk.ValidateDenom(denom); err != nil {
			return nil, nil, fmt.Errorf("row %d: invalid denom %s: %w", i, denom, err)
		}

		if amount.IsNegative() {
			return nil, nil, fmt.Errorf("row %d: amount must be non-negative, got %s", i, amountStr)
		}

		coins = coins.Add(sdk.NewCoin(denom, amount))
	}

	return addr, coins.Sort(), nil
}
