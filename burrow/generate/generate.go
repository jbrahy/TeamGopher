// Package generate asks the chat model to write a Go function body from a
// contract and, in the proposer, to propose test vectors for one. A proposed
// suite is kept only if it has at least MinVectors accepted vectors including
// a success vector (and a failure vector when the contract lists failures).
package generate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

// PromptVersion identifies the writer prompt and response format.
const PromptVersion = "g1"

// CallTimeout is the hard stop for one model call. The effective limit is the
// smaller of this and the Chat limit; Write refuses a Chat whose limit is
// below it, so build one with New.
const CallTimeout = 300 * time.Second

// MaxCodeBytes is the largest body accepted.
const MaxCodeBytes = 64 << 10

// callTimeout is a variable so tests can shorten it.
var callTimeout = CallTimeout

// ErrGenerator is wrapped by every Write failure.
var ErrGenerator = errors.New("generator failed")

// ErrProposer is wrapped by every Propose failure.
var ErrProposer = errors.New("proposer failed")

// Failure kinds, each wrapped together with ErrGenerator or ErrProposer.
var (
	// ErrTransport is a network or HTTP failure, a non-200 status or an empty choice list.
	ErrTransport = errors.New("model transport failure")
	// ErrBadAnswer is a model answer that is unparsable or breaks the rules.
	ErrBadAnswer = errors.New("model answer rejected")
	// ErrTimeout is a deadline or response header timeout.
	ErrTimeout = errors.New("model call timed out")
	// ErrCanceled is a canceled caller context.
	ErrCanceled = errors.New("model call canceled")
	// ErrTooLarge is an input over its size cap.
	ErrTooLarge = errors.New("model input too large")
)

// Class names the failure of err for storage in an error_class column:
// "<op>_<kind>" with op generator or proposer and kind transport, parse,
// timeout, canceled or too_large, or "<op>_error" for anything else. An error
// that wraps neither ErrGenerator nor ErrProposer is named for the generator.
func Class(err error) string {
	op := "generator"
	if errors.Is(err, ErrProposer) && !errors.Is(err, ErrGenerator) {
		op = "proposer"
	}
	switch {
	case errors.Is(err, ErrTooLarge):
		return op + "_too_large"
	case errors.Is(err, ErrTimeout):
		return op + "_timeout"
	case errors.Is(err, ErrCanceled):
		return op + "_canceled"
	case errors.Is(err, ErrTransport):
		return op + "_transport"
	case errors.Is(err, ErrBadAnswer):
		return op + "_parse"
	}
	return op + "_error"
}

func tooLarge(op error, field string) error {
	return fmt.Errorf("%w: %w: %s", op, ErrTooLarge, field)
}

// wrapChatError classifies a failure from the chat client under op.
func wrapChatError(op, err error) error {
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %w: %w", op, ErrCanceled, err)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return fmt.Errorf("%w: %w: %w", op, ErrTimeout, err)
	}
	return fmt.Errorf("%w: %w: %w", op, ErrTransport, err)
}
