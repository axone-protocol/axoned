package util

import (
	"context"
	"errors"
	"strings"

	"github.com/axone-protocol/prolog/v4"
	"github.com/axone-protocol/prolog/v4/engine"
	"github.com/samber/lo"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/axone-protocol/axoned/v15/x/logic/meter"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
)

const (
	defaultEnvCap = uint64(50)
)

// QueryInterpreter interprets a query and returns the solutions up to the given limit.
func QueryInterpreter(
	ctx context.Context, i *prolog.Interpreter, query string, solutionsLimit uint64,
) (_ *types.Answer, err error) {
	defer RecoverVariableLimit(&err)

	p := engine.NewParser(&i.VM, strings.NewReader(query))
	t, err := p.Term()
	if err != nil {
		if limitErr := AsLimitExceededError(ctx, err); limitErr != nil {
			return nil, limitErr
		}
		return nil, errorsmod.Wrapf(types.ErrInvalidArgument, "error executing query: %v", err.Error())
	}

	var env *engine.Env
	count := uint64(0)
	envs := make([]*engine.Env, 0, min(solutionsLimit, defaultEnvCap))
	_, callErr := engine.Call(&i.VM, t, func(env *engine.Env) *engine.Promise {
		if count < solutionsLimit {
			envs = append(envs, env)
		}
		count++
		return engine.Bool(count > solutionsLimit)
	}, env).Force(ctx)

	if limitErr := AsLimitExceededError(ctx, callErr); limitErr != nil {
		return nil, limitErr
	}

	vars := parsedVarsToVars(p.Vars)
	results, err := envsToResults(ctx, envs, p.Vars, i)
	if err != nil {
		if limitErr := AsLimitExceededError(ctx, err); limitErr != nil {
			return nil, limitErr
		}
		return nil, errorsmod.Wrapf(types.ErrInvalidArgument, "error executing query: %v", err.Error())
	}

	switch {
	case callErr == nil:
	case uint64(len(results)) >= solutionsLimit:
		// The error belongs to the look-ahead and counts as one more solution.
		count++
	default:
		if limitErr := queryGasError(ctx, callErr); limitErr != nil {
			return nil, limitErr
		}
		results = append(results, types.Result{Error: callErr.Error()})
	}

	return &types.Answer{
		HasMore:   count > solutionsLimit,
		Variables: vars,
		Results:   results,
	}, nil
}

func queryGasError(ctx context.Context, callErr error) error {
	sdkCtx, ok := ctx.(sdk.Context)
	if !ok {
		sdkCtx, ok = ctx.Value(sdk.SdkContextKey).(sdk.Context)
	}
	if ok && sdkCtx.GasMeter().IsOutOfGas() {
		return meter.OutOfGasError(sdkCtx.GasMeter(), callErr.Error())
	}
	return nil
}

func parsedVarsToVars(vars []engine.ParsedVariable) []string {
	return lo.Map(vars, func(v engine.ParsedVariable, _ int) string {
		return v.Name.String()
	})
}

func envsToResults(
	ctx context.Context, envs []*engine.Env, vars []engine.ParsedVariable, i *prolog.Interpreter,
) ([]types.Result, error) {
	results := make([]types.Result, 0, len(envs))
	for _, rEnv := range envs {
		substitutions := make([]types.Substitution, 0, len(vars))
		for _, v := range vars {
			if !isBound(v, rEnv) {
				// skip parsed variables that are not bound (singletons variables or other)
				continue
			}

			substitution, err := scanExpression(ctx, i, v, rEnv)
			if err != nil {
				return results, err
			}
			substitutions = append(substitutions, substitution)
		}
		results = append(results, types.Result{Substitutions: substitutions})
	}
	return results, nil
}

func scanExpression(ctx context.Context, i *prolog.Interpreter, v engine.ParsedVariable, env *engine.Env) (types.Substitution, error) {
	var expression strings.Builder
	stream := i.NewOutputTextStream(&expression)
	options := engine.List(engine.NewAtom("quoted").Apply(engine.NewAtom("true")))
	write := engine.Delay(func(context.Context) *engine.Promise {
		return engine.WriteTerm(&i.VM, stream, v.Variable, options, engine.Success, env)
	})
	if _, err := write.Force(ctx); err != nil {
		return types.Substitution{}, err
	}
	return types.Substitution{Variable: v.Name.String(), Expression: expression.String()}, nil
}

// isBound returns true if the given parsed variable is bound in the given environment.
func isBound(v engine.ParsedVariable, env *engine.Env) bool {
	_, ok := env.Resolve(v.Variable).(engine.Variable)

	return !ok
}

// RecoverVariableLimit converts the VM's synchronous parser/compiler panic into a module error.
func RecoverVariableLimit(err *error) {
	if r := recover(); r != nil {
		if cause, ok := r.(error); !ok || !errors.Is(cause, engine.ErrMaxVariables) {
			panic(r)
		}

		*err = errorsmod.Wrap(types.ErrLimitExceeded, engine.ErrMaxVariables.Error())
	}
}

// AsLimitExceededError rewrites VM metering exceptions into module limit exceeded errors.
func AsLimitExceededError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, types.ErrLimitExceeded) {
		return err
	}

	var ex engine.Exception
	if !errors.As(err, &ex) {
		return nil
	}

	term, ok := ex.Term().(engine.Compound)
	if !ok || term.Functor() != engine.Atom("error") {
		return nil
	}
	switch term.Arity() {
	case 1:
		if message, ok := exceptionArgument(term.Arg(0), engine.AtomPanicError); ok {
			return errorsmod.Wrap(types.ErrLimitExceeded, message)
		}
	case 2:
		if resource, ok := exceptionArgument(term.Arg(0), engine.Atom("resource_error")); ok {
			if resource == "memory" {
				return errorsmod.Wrap(types.ErrLimitExceeded, "Prolog term allocation limit exceeded")
			}
			if descriptor, ok := meterDescriptor(resource); ok {
				return meter.OutOfGasError(sdk.UnwrapSDKContext(ctx).GasMeter(), descriptor)
			}
		}
	}

	return nil
}

func exceptionArgument(term engine.Term, functor engine.Atom) (string, bool) {
	compound, ok := term.(engine.Compound)
	if !ok || compound.Functor() != functor || compound.Arity() != 1 {
		return "", false
	}
	arg, ok := compound.Arg(0).(engine.Atom)
	return arg.String(), ok
}

func meterDescriptor(resource string) (string, bool) {
	switch strings.ToLower(resource) {
	case "instruction":
		return "Instruction", true
	case "arith_node":
		return "ArithNode", true
	case "compare_step":
		return "CompareStep", true
	case "copy_node":
		return "CopyNode", true
	case "list_cell":
		return "ListCell", true
	case "unify_step":
		return "UnifyStep", true
	case "term_cell":
		return "TermCell", true
	default:
		return "", false
	}
}
