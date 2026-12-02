package tscode

import (
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// directivePattern matches the comment directives that would switch off the
// lint plug-in or the type check, or pull in other code or types:
// deno-lint-ignore(-file), @ts-nocheck, @ts-ignore, @ts-expect-error,
// /// <reference ...>, @deno-types and @jsx pragmas. It is an extended regular
// expression for grep as well as a Go regexp.
const directivePattern = `deno-lint-ignore|@ts-|<reference|@deno-types|@jsx`

// harnessCmd runs the harness with no permissions (no network, files, env,
// subprocesses or FFI), no remote or npm modules, a fixed Math.random seed and
// no code generation from strings (eval and new Function throw).
const harnessCmd = "deno run -q --no-prompt --no-config --no-lock --no-remote --no-npm --seed=0 " +
	"--v8-flags=--disallow-code-generation-from-strings,--max-old-space-size=384 harness.js"

// Script returns the shell script that runs a generated project. It scans the
// body for directives (deno lint honors deno-lint-ignore even for plug-in rules,
// so the scan must come first), runs the lint plug-in over the syntax tree,
// type-checks run against the contract (in strict mode for TypeScript, as checked
// JavaScript otherwise), and then execs the harness. Any refusal exits 97 with
// the reason on stderr.
func (d Dialect) Script() string {
	f := d.bodyFile
	return "if grep -q -E '" + directivePattern + "' " + f + "; then grep -n -o -E '" + directivePattern +
		"' " + f + " | sed 's/^\\([0-9]*\\):\\(.*\\)$/" + f + ":\\1: directive not allowed: \\2/' >&2; exit 97; fi; " +
		"{ deno lint --config deno.json " + f + " && deno check -q --config deno.json --no-remote --no-npm sig.ts; } 1>&2 || exit 97; " +
		"exec " + harnessCmd
}

// Env returns the container environment of a generated project.
func (Dialect) Env() []string {
	return []string{"DENO_DIR=/tmp/deno", "DENO_NO_UPDATE_CHECK=1", "DENO_NO_PROMPT=1", "NO_COLOR=1"}
}

// Lang is the TypeScript language plug-in. Bodies run on Deno.
type Lang struct{}

// Name returns "typescript".
func (Lang) Name() string { return "typescript" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return "body.ts" }

// Lint applies the line-based body checks without a container.
func (Lang) Lint(body []byte) error { return TypeScript.Lint(body) }

// Generate returns the TypeScript project that runs body against the contract.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return Generate(c, body)
}

// Spec returns the container run settings for TypeScript projects.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image:     "localhost/burrow-typescript:1",
		Script:    TypeScript.Script(),
		Env:       TypeScript.Env(),
		Timeout:   60 * time.Second,
		Memory:    "512m",
		TmpfsSize: "128m",
	}
}

// Conventions returns the run signature, the Fail rule and the language rules
// that a TypeScript body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	return TypeScript.Conventions(c)
}

// Conventions returns the run signature, the Fail rule and the language rules
// that a body of this dialect must follow for the contract.
func (d Dialect) Conventions(c contract.Contract) (string, error) {
	data, err := d.buildData(c)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if d.typed {
		fmt.Fprintf(&b, "export function run(%s): %s\n\n", data.SigParams, data.SigReturn)
	} else {
		fmt.Fprintf(&b, "export function run(%s)\n\n", strings.Join(data.Params, ", "))
		fmt.Fprintf(&b, "The body is plain JavaScript: no type annotations and no other TypeScript syntax. For reference only, in TypeScript notation the signature is run(%s): %s.\n",
			data.SigParams, returnType(data.Outputs))
	}
	b.WriteString("Define run exactly once, as a top-level exported function declaration; the parameter names are fixed and take no defaults. ")
	switch len(data.Outputs) {
	case 0:
		b.WriteString("It returns nothing.\n")
	case 1:
		b.WriteString("It returns the single output value.\n")
	default:
		fmt.Fprintf(&b, "It returns an array (tuple) of %d values in this order.\n", len(data.Outputs))
	}
	b.WriteString("Values: int64 and float64 are numbers (an int64 must be an integer of magnitude at most 2^53), bytes are Uint8Array, optionals are null or a value, maps are plain objects, records are plain objects keyed by the contract field names.\n")
	var notes []string
	for i, in := range c.Inputs {
		if t, err := contract.ParseType(in.Type); err == nil {
			recordNotes(&notes, data.Params[i], t)
		}
	}
	for i, o := range c.Outputs {
		if t, err := contract.ParseType(o); err == nil {
			recordNotes(&notes, fmt.Sprintf("output %d", i), t)
		}
	}
	for _, n := range notes {
		b.WriteString(n + "\n")
	}
	if len(data.Failures) > 0 {
		b.WriteString("\nReport a contract failure with `throw Fail(FAIL_XXX)` using one of these constants, for example `throw Fail(" + data.Failures[0].Const + ")`:\n")
		for _, f := range data.Failures {
			fmt.Fprintf(&b, "    %s = %s\n", f.Const, f.Value)
		}
		b.WriteString("Fail, Failure and the FAIL_ constants are predefined globals; do not import or declare them.\n")
	} else {
		b.WriteString("\nThe contract declares no failures; do not call Fail.\n")
	}
	b.WriteString("\nRules: no imports and no exports other than run, no I/O; console output goes to stderr. ")
	b.WriteString("Available globals are the ECMAScript built-ins plus console, TextEncoder, TextDecoder, atob and btoa. ")
	b.WriteString("The body is deterministic: there is no clock (no Date, Temporal, Intl or performance) and no randomness (no Math.random or crypto).\n")
	b.WriteString("Do not use the names " + strings.Join(forbiddenNames, ", ") + ", or any name starting with __.\n")
	b.WriteString("Do not use these property names: " + strings.Join(forbiddenAttrs, ", ") + ", or any starting with __ (a class constructor is fine).\n")
	if d.typed {
		b.WriteString("Do not use async, await, the type any, declare, namespace, or directive comments (deno-lint-ignore, @ts-nocheck, @ts-ignore, @ts-expect-error, /// <reference>, @deno-types).\n")
		b.WriteString("The body is type-checked in strict mode against the signature above. Any exception other than Fail counts as an error, not as a contract failure.\n")
	} else {
		b.WriteString("Do not use async, await, or directive comments (deno-lint-ignore, @ts-nocheck, @ts-ignore, @ts-expect-error, /// <reference>, @deno-types).\n")
		b.WriteString("The body is checked as JavaScript by the TypeScript compiler, with types inferred, against the signature above: an undefined name or a value of the wrong type is refused. Any exception other than Fail counts as an error, not as a contract failure.\n")
	}
	return b.String(), nil
}

// recordNotes appends one line per record type found under t, listing its
// fields and their TypeScript types. label names where the type sits.
func recordNotes(notes *[]string, label string, t contract.Type) {
	noun := "is an object"
	rec := t
	switch t.Kind {
	case contract.KindList, contract.KindMap, contract.KindOptional:
		if t.Elem == nil {
			return
		}
		rec = *t.Elem
		if rec.Kind != contract.KindRecord {
			recordNotes(notes, label, rec)
			return
		}
		noun = map[contract.Kind]string{contract.KindList: "items are objects", contract.KindMap: "values are objects", contract.KindOptional: "value is an object"}[t.Kind]
	case contract.KindRecord:
	default:
		return
	}
	parts := make([]string, 0, len(rec.Fields))
	for _, f := range rec.Fields {
		ts, err := TSType(f.Type)
		if err != nil {
			return
		}
		parts = append(parts, f.Name+": "+ts)
	}
	if len(parts) == 0 {
		*notes = append(*notes, label+" "+noun+" with no keys: it is always the empty object {} (the empty record)")
		return
	}
	*notes = append(*notes, label+" "+noun+" with keys: "+strings.Join(parts, ", "))
	for _, f := range rec.Fields {
		recordNotes(notes, label+"."+f.Name, f.Type)
	}
}
