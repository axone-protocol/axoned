package util

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/axone-protocol/prolog/v4"
	"github.com/axone-protocol/prolog/v4/engine"
	dbm "github.com/cosmos/cosmos-db"

	. "github.com/smartystreets/goconvey/convey"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/store/v2"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/axone-protocol/axoned/v15/x/logic/meter"
	"github.com/axone-protocol/axoned/v15/x/logic/types"
)

func TestQueryInterpreterGasExhaustedWhileRendering(t *testing.T) {
	run := func(gasMeter storetypes.GasMeter) (*types.Answer, error) {
		ctx := newSDKContextWithGasMeter(gasMeter)
		i := prolog.New(strings.NewReader(""), io.Discard)
		budget := meter.NewVMMeter(gasMeter, 1, 1, 1, nil)
		i.InstallMeter(budget.Charge)
		return QueryInterpreter(ctx, i, "X = ok.", 1)
	}

	unlimited := storetypes.NewInfiniteGasMeter()
	got, err := run(unlimited)
	if err != nil || got == nil || len(got.Results) != 1 || len(got.Results[0].Substitutions) != 1 ||
		got.Results[0].Substitutions[0] != (types.Substitution{Variable: "X", Expression: "ok"}) {
		t.Fatalf("expected a complete result with an unlimited gas meter; got %v, %v", got, err)
	}

	got, err = run(storetypes.NewGasMeter(unlimited.GasConsumed() - 1))
	if got != nil || !errors.Is(err, types.ErrLimitExceeded) || !strings.Contains(err.Error(), "<ListCell>") {
		t.Fatalf("expected a gas failure during rendering with no partial result; got %v, %v", got, err)
	}
}

func TestQueryInterpreterKeepsOrdinaryErrorInAnswerWithoutSDKContext(t *testing.T) {
	i := prolog.New(strings.NewReader(""), io.Discard)
	got, err := QueryInterpreter(t.Context(), i, "throw(not_found).", 1)
	if err != nil || got == nil || got.HasMore || len(got.Results) != 1 || got.Results[0].Error != "not_found" {
		t.Fatalf("expected one Prolog error rather than a failed request; got %v, %v", got, err)
	}
}

func TestRecoverVariableLimitPreservesUnexpectedPanic(t *testing.T) {
	cause := errors.New("unexpected interpreter panic")
	defer func() {
		if got, ok := recover().(error); !ok || !errors.Is(got, cause) {
			t.Fatalf("expected original panic %v, got %v", cause, got)
		}
	}()

	var err error
	func() {
		defer RecoverVariableLimit(&err)
		panic(cause)
	}()
}

func TestAsLimitExceededError(t *testing.T) {
	Convey("Given a context with a finite gas meter", t, func() {
		gasMeter := storetypes.NewGasMeter(100)
		gasMeter.ConsumeGas(17, "seed")
		ctx := newSDKContextWithGasMeter(gasMeter)
		var vm engine.VM

		testCases := []struct {
			name          string
			err           error
			expectedError string
			expectSameErr bool
		}{
			{
				name: "nil error",
				err:  nil,
			},
			{
				name:          "already normalized error",
				err:           errorsmod.Wrapf(types.ErrLimitExceeded, "already normalized"),
				expectedError: "already normalized: limit exceeded",
				expectSameErr: true,
			},
			{
				name: "non prolog error",
				err:  errors.New("boom"),
			},
			{
				name: "meter resource error",
				err: engine.NewException(
					engine.Atom("error").Apply(
						engine.Atom("resource_error").Apply(engine.Atom("instruction")),
						engine.Atom("root"),
					),
					nil,
				),
				expectedError: "out of gas: logic <Instruction> (17/100): limit exceeded",
			},
			{
				name: "term allocation limit",
				err: engine.NewException(
					engine.Atom("error").Apply(
						engine.Atom("resource_error").Apply(engine.Atom("memory")),
						engine.Atom("root"),
					),
					nil,
				),
				expectedError: "Prolog term allocation limit exceeded: limit exceeded",
			},
			{
				name: "error with a non-atomic resource",
				err: engine.NewException(
					engine.Atom("error").Apply(
						engine.Atom("resource_error").Apply(vm.NewVariable()),
						engine.Atom("root"),
					),
					vm.NewEnv(),
				),
			},
			{
				name: "a thrown atom is not a limit error",
				err:  engine.NewException(engine.Atom("memory"), nil),
			},
			{
				name: "panic error",
				err: engine.NewException(
					engine.Atom("error").Apply(
						engine.AtomPanicError.Apply(engine.Atom("maximum number of variables reached")),
					),
					nil,
				),
				expectedError: "maximum number of variables reached: limit exceeded",
			},
			{
				name: "unknown resource error with context",
				err: engine.NewException(
					engine.Atom("error").Apply(
						engine.Atom("resource_error").Apply(engine.Atom("foo")),
						engine.Atom("root"),
					),
					nil,
				),
			},
			{
				name: "unrecognized prolog exception",
				err: engine.NewException(
					engine.Atom("error").Apply(engine.Atom("unexpected")),
					nil,
				),
			},
		}

		for _, tc := range testCases {
			Convey(fmt.Sprintf("When normalizing %s", tc.name), func() {
				got := AsLimitExceededError(ctx, tc.err)

				if tc.err == nil || (tc.expectedError == "" && !tc.expectSameErr) {
					Convey("Then no limit exceeded error should be returned", func() {
						So(got, ShouldBeNil)
					})

					return
				}

				Convey("Then a consistent result should be returned", func() {
					So(got, ShouldNotBeNil)
					So(errors.Is(got, types.ErrLimitExceeded), ShouldBeTrue)
					So(got.Error(), ShouldEqual, tc.expectedError)
				})

				if tc.expectSameErr {
					Convey("And the original error should be preserved", func() {
						So(got, ShouldEqual, tc.err)
					})
				}
			})
		}
	})
}

func TestMeterDescriptor(t *testing.T) {
	Convey("Given VM meter resource descriptors", t, func() {
		testCases := []struct {
			resource string
			expected string
			ok       bool
		}{
			{resource: "instruction", expected: "Instruction", ok: true},
			{resource: "arith_node", expected: "ArithNode", ok: true},
			{resource: "compare_step", expected: "CompareStep", ok: true},
			{resource: "copy_node", expected: "CopyNode", ok: true},
			{resource: "list_cell", expected: "ListCell", ok: true},
			{resource: "unify_step", expected: "UnifyStep", ok: true},
			{resource: "term_cell", expected: "TermCell", ok: true},
			{resource: "custom", expected: "", ok: false},
		}

		for _, tc := range testCases {
			Convey(fmt.Sprintf("When converting %s", tc.resource), func() {
				Convey("Then the descriptor should match expectations", func() {
					actual, ok := meterDescriptor(tc.resource)

					So(ok, ShouldEqual, tc.ok)
					So(actual, ShouldEqual, tc.expected)
				})
			})
		}
	})
}

func newSDKContextWithGasMeter(gasMeter storetypes.GasMeter) sdk.Context {
	db := dbm.NewMemDB()
	stateStore := store.NewCommitMultiStore(db, log.NewNopLogger())

	return sdk.NewContext(stateStore, cmtproto.Header{}, false, log.NewNopLogger()).WithGasMeter(gasMeter)
}
