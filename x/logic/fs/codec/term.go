package codec

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	goprolog "github.com/axone-protocol/prolog/v4"
	"github.com/axone-protocol/prolog/v4/engine"
)

func parseCodecTerm(payload []byte, charge engine.MeterFunc) (engine.Term, *engine.Env, error) {
	interpreter := goprolog.New(strings.NewReader(""), io.Discard)
	// Keep the codec dialect independent of user-defined operators and flags.
	interpreter.InstallMeter(charge)
	parser := engine.NewParser(&interpreter.VM, bytes.NewReader(payload))
	term, err := parser.Term()
	if err != nil {
		return nil, nil, err
	}
	if parser.More() {
		return nil, nil, fmt.Errorf("unexpected trailing term")
	}
	return term, interpreter.NewEnv(), nil
}
