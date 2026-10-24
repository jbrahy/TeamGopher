// Package plugin defines the language abstraction: how a body in some
// language becomes a buildable project and how that project is run.
package plugin

import (
	"errors"
	"time"

	"github.com/TeamGopher/burrow/contract"
)

// CompileExit is the exit status a RunSpec script uses for a compile or lint failure.
const CompileExit = 97

// Project is a buildable project keyed by file name.
type Project struct{ Files map[string][]byte }

// RunSpec describes the container run for a language.
type RunSpec struct {
	Image     string        // e.g. localhost/burrow-go:1
	Script    string        // run by sh -c; exits 97 on a compile or lint failure
	Env       []string      // KEY=VALUE, each passed as -e
	Timeout   time.Duration // compile plus run
	Memory    string        // podman --memory, e.g. 512m
	TmpfsSize string        // size of the /tmp tmpfs, e.g. 256m
}

// Language turns a body into a runnable project and describes how to run it.
type Language interface {
	Name() string
	BodyFile() string
	// Lint checks body against the language's rules and returns the raw
	// body error, not wrapped in ErrInput.
	Lint(body []byte) error
	// Generate runs Lint and wraps a body or contract failure so that it
	// matches ErrInput (and ErrContract when the contract is at fault).
	Generate(c contract.Contract, body []byte) (Project, error)
	Spec() RunSpec
	Conventions(c contract.Contract) (string, error)
}

// ErrInput is matched by errors.Is for a Generate failure caused by its
// inputs: a contract with effects or unsupported types, or a body that breaks
// the rules.
var ErrInput = errors.New("invalid generator input")

// ErrContract is also matched when the contract, not the body, is at fault.
var ErrContract = errors.New("invalid contract for generator")

type inputError struct {
	err      error
	contract bool
}

func (e inputError) Error() string { return e.err.Error() }
func (e inputError) Unwrap() error { return e.err }
func (e inputError) Is(target error) bool {
	return target == ErrInput || (e.contract && target == ErrContract)
}

// InputError wraps err so it matches ErrInput, and also ErrContract when
// contract is true. The error text is err's.
func InputError(err error, contract bool) error { return inputError{err, contract} }
