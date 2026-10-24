package rustcode

import (
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// Lang is the Rust language plug-in.
type Lang struct{}

// Name returns "rust".
func (Lang) Name() string { return "rust" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return "body.rs" }

// Lint applies the Go side of the body checks without a container.
func (Lang) Lint(body []byte) error { return lint(body) }

// Generate returns the Rust project that runs body against the contract.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return Generate(c, body)
}

// Spec returns the container run settings for Rust projects: rustc compiles
// main.rs (which includes body.rs) and a compile failure exits 97.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image:     "localhost/burrow-rust:1",
		Script:    "rustc --edition 2021 -C opt-level=1 -C debuginfo=0 -C panic=unwind -o /tmp/h main.rs || exit 97; exec /tmp/h",
		Env:       []string{"TMPDIR=/tmp"},
		Timeout:   180 * time.Second,
		Memory:    "768m",
		TmpfsSize: "256m",
	}
}

// Conventions returns the run signature, the record structs, the fail rule and
// the allowed constructs that a Rust body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	data, err := buildData(c)
	if err != nil {
		return "", err
	}
	params := make([]string, len(data.Params))
	for i, p := range data.Params {
		params[i] = p + ": " + data.Types[i]
	}
	var b strings.Builder
	if data.Structs != "" {
		b.WriteString("The record structs already exist (do not declare them):\n\n" + data.Structs)
	}
	fmt.Fprintf(&b, "pub fn run(%s) -> Result<%s, BurrowError>\n\n", strings.Join(params, ", "), data.RetType)
	b.WriteString("The body is Rust source for one file that is included into the program: it must define pub fn run exactly as above (arguments in this order, taken by value). ")
	switch len(data.OutTypes) {
	case 0:
		b.WriteString("On success return Ok(()).\n")
	case 1:
		b.WriteString("On success return Ok(value) with the single output value.\n")
	default:
		fmt.Fprintf(&b, "On success return Ok((...)): return a tuple of the %d output values in this order.\n", len(data.OutTypes))
	}
	b.WriteString("Types: string is String, int64 is i64, float64 is f64 (NaN and infinity cannot be returned), bool is bool, bytes is Vec<u8>, lists are Vec<T>, maps are std::collections::BTreeMap<String, V>, optionals are Option<T>, records are the Rec structs above (a field that is a Rust keyword is written r#name). The names BurrowError, fail, J, FAIL_ constants, and every name that starts with burrow_ or Rec are already defined: do not declare them.\n")
	if len(data.Failures) > 0 {
		b.WriteString("\nReport a contract failure with `return Err(fail(FAIL_XXX));` using one of these constants, for example `return Err(fail(" + data.Failures[0].Const + "));`:\n")
		for _, f := range data.Failures {
			fmt.Fprintf(&b, "    pub const %s: &str = %s;\n", f.Const, f.Value)
		}
		b.WriteString("pub enum BurrowError { Fail(&'static str), Other(String) } is predefined; Err(BurrowError::Other(text)) is an error, not a contract failure, and so is a panic.\n")
	} else {
		b.WriteString("\nThe contract declares no failures; do not call fail. pub enum BurrowError { Fail(&'static str), Other(String) } is predefined; Err(BurrowError::Other(text)) is an error, and so is a panic.\n")
	}
	b.WriteString("\nRules: Rust standard library only (edition 2021, no crates, no serde), no output, no I/O, no process control, no unsafe code. ")
	b.WriteString("Write no comments at all and no string literal that contains a banned token: the body is checked as raw text, so a banned token is rejected even inside a comment or a string. ")
	b.WriteString("Do not declare a main function, a module or an inner attribute. Use `use` statements for anything you import from std (for example use std::collections::BTreeMap;).\n")
	b.WriteString("These words are not allowed anywhere: " + quoteJoin(forbiddenWords) + ".\n")
	b.WriteString("These tokens are not allowed anywhere, however they are spaced (white space is ignored when matching): " + quoteJoin(forbiddenTokens) + ".\n")
	b.WriteString("These module names are not allowed before :: (so std::{fs} style imports are rejected too): " + strings.Join(withColons(forbiddenModules), ", ") + ".\n")
	b.WriteString("For SHA-256 and HMAC there is no crate: write the hash by hand with u32 wrapping arithmetic. Compare secrets in constant time by XOR-folding the bytes.\n")
	return b.String(), nil
}

func quoteJoin(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = `"` + s + `"`
	}
	return strings.Join(q, ", ")
}

func withColons(items []string) []string {
	out := make([]string, len(items))
	for i, s := range items {
		out[i] = s + "::"
	}
	return out
}
