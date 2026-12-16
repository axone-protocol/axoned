package meter

import (
	"context"
	"fmt"
	"math"

	"github.com/axone-protocol/prolog/v4/engine"

	errorsmod "cosmossdk.io/errors"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"

	"github.com/axone-protocol/axoned/v15/x/logic/types"
)

const (
	defaultCoeff = uint64(1)
	// maxTermCells is a cumulative logical limit, independent of the SDK gas limit.
	maxTermCells = uint64(1_000_000)
)

// VMMeter shares an invocation's gas and term-cell budgets with its auxiliary parsers.
type VMMeter struct {
	gasMeter     storetypes.GasMeter
	computeCoeff uint64
	memoryCoeff  uint64
	unifyCoeff   uint64
	remaining    uint64
	refusal      engine.Term
	err          error
	cancel       context.CancelFunc
}

// NewVMMeter returns a meter for one sequential logic invocation.
func NewVMMeter(gasMeter storetypes.GasMeter, computeCoeff, memoryCoeff, unifyCoeff uint64, cancel context.CancelFunc) *VMMeter {
	return &VMMeter{
		gasMeter:     gasMeter,
		computeCoeff: nonZeroOrOne(computeCoeff),
		memoryCoeff:  nonZeroOrOne(memoryCoeff),
		unifyCoeff:   nonZeroOrOne(unifyCoeff),
		remaining:    maxTermCells,
		cancel:       cancel,
	}
}

// Err reports a budget refusal even if the Prolog program caught the exception.
func (m *VMMeter) Err() error {
	return m.err
}

// Charge accounts for VM work before the operation proceeds.
func (m *VMMeter) Charge(kind engine.MeterKind, units uint64) (formal engine.Term) {
	if m.err != nil {
		return m.refusal
	}
	if kind == engine.MeterTermCell && units > m.remaining {
		err := errorsmod.Wrapf(types.ErrLimitExceeded, "Prolog term-cell quota (%d)", maxTermCells)
		return m.refuse(err, "memory")
	}

	coeff, descriptor, resource := coeffForKind(kind, m.computeCoeff, m.memoryCoeff, m.unifyCoeff)
	consumed, overflow := multiplyUint64Overflow(coeff, units)
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
				formal = m.refuseGas(descriptor, resource)
			default:
				panic(r)
			}
		}
	}()

	if overflow {
		m.gasMeter.ConsumeGas(math.MaxUint64, descriptor)
		return m.refuseGas(descriptor, resource)
	}

	m.gasMeter.ConsumeGas(consumed, descriptor)
	if kind == engine.MeterTermCell {
		m.remaining -= units
	}
	return nil
}

func (m *VMMeter) refuseGas(descriptor, resource string) engine.Term {
	return m.refuse(OutOfGasError(m.gasMeter, descriptor), resource)
}

func (m *VMMeter) refuse(err error, resource string) engine.Term {
	m.err = err
	m.refusal = engine.Atom("resource_error").Apply(engine.Atom(resource))
	if m.cancel != nil {
		// Stop the trampoline before Prolog can handle the exception and continue.
		m.cancel()
	}
	return m.refusal
}

// OutOfGasError reports the SDK gas counter at the point of refusal.
func OutOfGasError(gasMeter storetypes.GasMeter, descriptor string) error {
	return errorsmod.Wrapf(
		types.ErrLimitExceeded, "out of gas: %s <%s> (%d/%d)",
		types.ModuleName, descriptor, gasMeter.GasConsumed(), gasMeter.Limit(),
	)
}

func coeffForKind(kind engine.MeterKind, computeCoeff, memoryCoeff, unifyCoeff uint64) (uint64, string, string) {
	switch kind {
	case engine.MeterInstruction:
		return computeCoeff, "Instruction", "instruction"
	case engine.MeterArithNode:
		return computeCoeff, "ArithNode", "arith_node"
	case engine.MeterCompareStep:
		return computeCoeff, "CompareStep", "compare_step"
	case engine.MeterCopyNode:
		return memoryCoeff, "CopyNode", "copy_node"
	case engine.MeterListCell:
		return memoryCoeff, "ListCell", "list_cell"
	case engine.MeterTermCell:
		return memoryCoeff, "TermCell", "term_cell"
	case engine.MeterUnifyStep:
		return unifyCoeff, "UnifyStep", "unify_step"
	default:
		panic(fmt.Sprintf("unsupported prolog meter kind: %d", kind))
	}
}

func nonZeroOrOne(v uint64) uint64 {
	if v == 0 {
		return defaultCoeff
	}

	return v
}
