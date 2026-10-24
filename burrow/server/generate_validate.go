package server

import (
	"regexp"
	"unicode"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/contract"
)

// ValidateGenerate checks a generate request the way StartGenerate does,
// before anything is written. Every failure wraps ErrInvalid. The command
// line uses it so both entry points share one set of rules.
func ValidateGenerate(in GenerateInput) error { return validateGenerate(in) }

// The contract's words reach the model: input names and the failure kinds are
// written into the conventions and the proposer's signature text, which the
// system prompts tell the model to follow. They must be plain identifiers, so
// a name cannot carry an instruction. The other fields are held to one
// printable line.
var (
	inputNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	wordRE      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	objectRE    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)*$`)
)

const maxPromptFieldChars = 200

// plainLine reports whether s is one printable line of at most
// maxPromptFieldChars characters.
func plainLine(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxPromptFieldChars {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// checkPromptSafe rejects contract text that could act as an instruction to
// the model. c has already passed Validate.
func checkPromptSafe(c contract.Contract) error {
	if !wordRE.MatchString(c.Verb) {
		return invalidf("contract: verb must match %s", wordRE)
	}
	if len(c.Object) > 128 || !objectRE.MatchString(c.Object) {
		return invalidf("contract: object must be dotted identifiers of at most 128 characters")
	}
	for i, in := range c.Inputs {
		if !inputNameRE.MatchString(in.Name) {
			return invalidf("contract: inputs[%d] name must match %s", i, inputNameRE)
		}
		if !plainLine(in.Type) {
			return invalidf("contract: inputs[%d] type must be one printable line of at most %d characters", i, maxPromptFieldChars)
		}
	}
	for i, o := range c.Outputs {
		if !plainLine(o) {
			return invalidf("contract: outputs[%d] must be one printable line of at most %d characters", i, maxPromptFieldChars)
		}
	}
	for i, f := range c.Failures {
		if !wordRE.MatchString(f) {
			return invalidf("contract: failures[%d] must match %s", i, wordRE)
		}
	}
	for i, t := range c.Traits {
		if !plainLine(t) {
			return invalidf("contract: traits[%d] must be one printable line of at most %d characters", i, maxPromptFieldChars)
		}
	}
	return nil
}
