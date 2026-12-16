package keeper

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/axone-protocol/prolog/v4"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"

	logicsource "github.com/axone-protocol/axoned/v15/x/logic/fs/source"
	"github.com/axone-protocol/axoned/v15/x/logic/interpreter"
	"github.com/axone-protocol/axoned/v15/x/logic/interpreter/bootstrap"
	"github.com/axone-protocol/axoned/v15/x/logic/meter"
	prolog2 "github.com/axone-protocol/axoned/v15/x/logic/prolog"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
	"github.com/axone-protocol/axoned/v15/x/logic/util"
)

// writerStringer is an interface that combines io.Writer with capabilities of fmt.Stringer.
type writerStringer interface {
	io.Writer
	fmt.Stringer
}

type invocation struct {
	*prolog.Interpreter
	output fmt.Stringer
	budget *meter.VMMeter
	ctx    context.Context
	cancel context.CancelFunc
}

func (i *invocation) compile(program string) (err error) {
	defer util.RecoverVariableLimit(&err)
	err = i.ExecContext(i.ctx, program)
	if limitErr := i.budget.Err(); limitErr != nil {
		return limitErr
	}
	return err
}

func (k Keeper) enhanceContext(ctx context.Context) context.Context {
	return sdk.UnwrapSDKContext(ctx).
		WithValue(types.InterfaceRegistryContextKey, k.interfaceRegistry).
		WithValue(types.AuthKeeperContextKey, k.authKeeper).
		WithValue(types.AuthQueryServiceContextKey, k.authQueryService).
		WithValue(types.BankKeeperContextKey, k.bankKeeper).
		WithValue(types.StakingQueryServiceContextKey, k.stakingQueryService)
}

func (k Keeper) execute(
	ctx context.Context, params types.Params, program, query string, solutionsLimit uint64,
) (*types.QueryAskResponse, error) {
	ctx = k.enhanceContext(ctx)
	sdkCtx := sdk.UnwrapSDKContext(ctx)

	i, err := k.newInterpreter(ctx, params)
	if err != nil {
		if limitErr := util.AsLimitExceededError(ctx, err); limitErr != nil {
			return nil, limitErr
		}
		return nil, errorsmod.Wrapf(types.ErrInternal, "error creating interpreter: %v", err.Error())
	}
	defer i.cancel()
	if err := i.compile(program); err != nil {
		if limitErr := util.AsLimitExceededError(ctx, err); limitErr != nil {
			return nil, limitErr
		}
		return nil, errorsmod.Wrapf(types.ErrInvalidArgument, "error compiling query: %v", err.Error())
	}

	limit := calculateSolutionLimit(solutionsLimit, params.GetLimits().MaxResultCount)
	answer, err := util.QueryInterpreter(i.ctx, i.Interpreter, query, limit)
	if limitErr := i.budget.Err(); limitErr != nil {
		return nil, limitErr
	}
	if err != nil {
		return nil, err
	}

	return &types.QueryAskResponse{
		Height:     uint64(prolog2.ResolveHeaderInfo(sdkCtx).Height), //nolint:gosec // disable G115
		GasUsed:    sdkCtx.GasMeter().GasConsumed(),
		Answer:     answer,
		UserOutput: i.output.String(),
	}, nil
}

// newInterpreter creates a fresh VM and a budget shared with the invocation's VFS.
func (k Keeper) newInterpreter(ctx context.Context, params types.Params) (*invocation, error) {
	var loadedSourcesInterpreter *prolog.Interpreter
	sdkctx := sdk.UnwrapSDKContext(ctx)
	runCtx, cancel := context.WithCancel(sdkctx.Context())
	policy := params.GetGasPolicy()
	budget := meter.NewVMMeter(sdkctx.GasMeter(), policy.ComputeCoeff, policy.MemoryCoeff, policy.UnifyCoeff, cancel)
	ctx = sdkctx.WithContext(runCtx).
		WithValue(types.IOCoeffContextKey, policy.IoCoeff).
		WithValue(types.VMMeterContextKey, budget).
		WithValue(types.SourceFilesProviderContextKey, logicsource.FilesProvider(func() []string {
			if loadedSourcesInterpreter == nil {
				return nil
			}
			return loadedSourcesInterpreter.LoadedSources()
		}))

	var userOutputBuffer writerStringer
	limits := params.GetLimits()
	if limits.MaxUserOutputSize > 0 {
		userOutputBuffer = util.NewBoundedBufferMust(int(limits.MaxUserOutputSize)) //nolint:gosec // disable G115
	} else {
		userOutputBuffer = new(strings.Builder)
	}

	fsProvider, err := k.fsProvider(ctx)
	if err != nil {
		cancel()
		return nil, errorsmod.Wrapf(types.ErrInternal, "error getting filesystem: %v", err.Error())
	}

	options := []interpreter.Option{
		interpreter.WithHooks(telemetryPredicateCallCounterHookFn(), telemetryPredicateDurationHookFn()),
		interpreter.WithPredicates(ctx, interpreter.RegistryNames),
		// Bootstrap is part of the kernel space and must not affect user-space gas accounting.
		interpreter.WithBootstrap(ctx, bootstrap.Bootstrap()),
		interpreter.WithMeter(budget.Charge),
		interpreter.WithFS(fsProvider),
		interpreter.WithUserOutputWriter(userOutputBuffer),
		interpreter.WithMaxVariables(limits.MaxVariables),
	}

	i, err := interpreter.New(options...)
	if err != nil {
		cancel()
		return nil, err
	}
	loadedSourcesInterpreter = i

	return &invocation{Interpreter: i, output: userOutputBuffer, budget: budget, ctx: ctx, cancel: cancel}, nil
}

// calculateSolutionLimit returns the final number of solutions to be returned based on the given number of solutions and the
// maximum result count.
func calculateSolutionLimit(nbSolutions uint64, maxResultCount uint64) uint64 {
	nbSolutions = max(nbSolutions, 1)
	if maxResultCount == 0 {
		return nbSolutions
	}

	return min(nbSolutions, maxResultCount)
}
