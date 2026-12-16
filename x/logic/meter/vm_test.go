package meter

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/axone-protocol/prolog/v4/engine"
	"go.uber.org/mock/gomock"

	. "github.com/smartystreets/goconvey/convey"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"

	"github.com/axone-protocol/axoned/v15/x/logic/testutil"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
)

func TestVMMeter(t *testing.T) {
	Convey("Given a VM meter backed by an SDK gas meter", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockGasMeter := testutil.NewMockGasMeter(ctrl)
		sut := NewVMMeter(mockGasMeter, 2, 3, 4, nil)

		Convey("it uses the compute coefficient for compute kinds", func() {
			mockGasMeter.EXPECT().ConsumeGas(uint64(10), "Instruction").Times(1)
			sut.Charge(engine.MeterInstruction, 5)

			mockGasMeter.EXPECT().ConsumeGas(uint64(12), "ArithNode").Times(1)
			sut.Charge(engine.MeterArithNode, 6)

			mockGasMeter.EXPECT().ConsumeGas(uint64(14), "CompareStep").Times(1)
			sut.Charge(engine.MeterCompareStep, 7)
		})

		Convey("it uses the memory coefficient for memory kinds", func() {
			mockGasMeter.EXPECT().ConsumeGas(uint64(15), "CopyNode").Times(1)
			sut.Charge(engine.MeterCopyNode, 5)

			mockGasMeter.EXPECT().ConsumeGas(uint64(18), "ListCell").Times(1)
			sut.Charge(engine.MeterListCell, 6)

			mockGasMeter.EXPECT().ConsumeGas(uint64(21), "TermCell").Times(1)
			sut.Charge(engine.MeterTermCell, 7)
		})

		Convey("it uses the unify coefficient for unify kinds", func() {
			mockGasMeter.EXPECT().ConsumeGas(uint64(20), "UnifyStep").Times(1)
			sut.Charge(engine.MeterUnifyStep, 5)
		})
	})

	Convey("Given a VM meter with zero-valued coefficients", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockGasMeter := testutil.NewMockGasMeter(ctrl)
		sut := NewVMMeter(mockGasMeter, 0, 0, 0, nil)

		Convey("it defaults all coefficients to one", func() {
			mockGasMeter.EXPECT().ConsumeGas(uint64(5), "Instruction").Times(1)
			sut.Charge(engine.MeterInstruction, 5)

			mockGasMeter.EXPECT().ConsumeGas(uint64(6), "ListCell").Times(1)
			sut.Charge(engine.MeterListCell, 6)

			mockGasMeter.EXPECT().ConsumeGas(uint64(7), "UnifyStep").Times(1)
			sut.Charge(engine.MeterUnifyStep, 7)
		})
	})

	Convey("Given a VM meter multiplication overflow", t, func() {
		gasMeter := storetypes.NewInfiniteGasMeter()
		sut := NewVMMeter(gasMeter, math.MaxUint64, 1, 1, nil)

		Convey("it saturates the gas charge and denies the operation even without an SDK gas limit", func() {
			formal := sut.Charge(engine.MeterInstruction, 2)
			So(matchesTerm(formal, engine.Atom("resource_error").Apply(engine.Atom("instruction"))), ShouldBeTrue)
			So(gasMeter.GasConsumed(), ShouldEqual, uint64(math.MaxUint64))
		})
	})

	Convey("Given a VM meter hitting the SDK gas limit", t, func() {
		gasMeter := storetypes.NewGasMeter(10)
		sut := NewVMMeter(gasMeter, 2, 1, 1, nil)

		Convey("it converts the out-of-gas panic into a Prolog resource_error", func() {
			formal := sut.Charge(engine.MeterInstruction, 6)

			So(matchesTerm(formal, engine.NewAtom("resource_error").Apply(engine.NewAtom("instruction"))), ShouldBeTrue)
		})
	})

	Convey("Given a VM meter saturation on a non-empty gas meter", t, func() {
		gasMeter := storetypes.NewGasMeter(math.MaxUint64)
		gasMeter.ConsumeGas(1, "seed")
		sut := NewVMMeter(gasMeter, math.MaxUint64, 1, 1, nil)

		Convey("it converts the gas overflow panic into a Prolog resource_error", func() {
			formal := sut.Charge(engine.MeterInstruction, 2)

			So(matchesTerm(formal, engine.NewAtom("resource_error").Apply(engine.NewAtom("instruction"))), ShouldBeTrue)
		})
	})
}

func TestTermCellQuota(t *testing.T) {
	Convey("A finite term-cell quota also applies to an unlimited gas meter", t, func() {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gasMeter := storetypes.NewInfiniteGasMeter()
		budget := NewVMMeter(gasMeter, 1, 2, 1, cancel)

		So(budget.Charge(engine.MeterTermCell, maxTermCells-1), ShouldBeNil)
		So(budget.Charge(engine.MeterTermCell, 1), ShouldBeNil)
		So(ctx.Err(), ShouldBeNil)

		formal := budget.Charge(engine.MeterTermCell, 1)
		So(matchesTerm(formal, engine.Atom("resource_error").Apply(engine.Atom("memory"))), ShouldBeTrue)
		So(errors.Is(budget.Err(), types.ErrLimitExceeded), ShouldBeTrue)
		So(errors.Is(ctx.Err(), context.Canceled), ShouldBeTrue)

		So(matchesTerm(budget.Charge(engine.MeterInstruction, 1), formal), ShouldBeTrue)
		So(gasMeter.GasConsumed(), ShouldEqual, 2*maxTermCells)
	})
}

func TestVMMeterDoesNotConvertUnexpectedPanics(t *testing.T) {
	ctrl := gomock.NewController(t)
	gasMeter := testutil.NewMockGasMeter(ctrl)
	cause := errors.New("gas meter fault")
	gasMeter.EXPECT().ConsumeGas(uint64(1), "Instruction").
		Do(func(uint64, string) { panic(cause) })
	budget := NewVMMeter(gasMeter, 1, 1, 1, nil)

	defer func() {
		if got, ok := recover().(error); !ok || !errors.Is(got, cause) {
			t.Fatalf("expected original panic %v, got %v", cause, got)
		}
	}()
	budget.Charge(engine.MeterInstruction, 1)
}

func matchesTerm(actual, expected engine.Term) bool {
	_, ok := (*engine.Env)(nil).Unify(actual, expected)

	return ok
}
