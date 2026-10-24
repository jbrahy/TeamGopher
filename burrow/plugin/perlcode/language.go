package perlcode

import (
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// Lang is the Perl language plug-in.
type Lang struct{}

// Name returns "perl".
func (Lang) Name() string { return "perl" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return "body.pl" }

// Lint applies the Go side of the body checks without a container.
func (Lang) Lint(body []byte) error { return lint(body) }

// Generate returns the Perl project that runs body against the contract.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return Generate(c, body)
}

// Spec returns the container run settings for Perl projects. check.pl runs
// first and only reads the text: perl -c executes use statements, so it runs
// only on a body that passed the lint. Both exit 97 on failure. The hash seed
// and key perturbation are pinned so that hash order is deterministic.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image: "localhost/burrow-perl:1",
		Script: `out=$(perl -I/work check.pl 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; ` +
			`out=$(perl -I/work -c body.pl 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; ` +
			`exec perl -I/work harness.pl`,
		Env:       []string{"PERL_HASH_SEED=0", "PERL_PERTURB_KEYS=0"},
		Timeout:   60 * time.Second,
		Memory:    "512m",
		TmpfsSize: "64m",
	}
}

// Conventions returns the run signature, the fail rule and the allowed
// constructs that a Perl body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	data, err := buildData(c)
	if err != nil {
		return "", err
	}
	params := make([]string, len(data.Params))
	for i, p := range data.Params {
		params[i] = "$" + p
	}
	var b strings.Builder
	if len(params) == 0 {
		b.WriteString("sub run {\n    ...\n}\n\n")
	} else {
		fmt.Fprintf(&b, "sub run {\n    my (%s) = @_;\n    ...\n}\n\n", strings.Join(params, ", "))
	}
	b.WriteString("The body is Perl source without a package statement, a shebang or a trailing 1;. It must define sub run exactly once, at the top level, and read its arguments from @_ in this order. ")
	switch len(data.Outputs) {
	case 0:
		b.WriteString("It returns nothing.\n")
	case 1:
		fmt.Fprintf(&b, "It returns the single output value (%s) with return.\n", data.Outputs[0])
	default:
		fmt.Fprintf(&b, "It returns a flat list of %d values in this order with return (not an array ref).\n", len(data.Outputs))
	}
	b.WriteString("strict, warnings and utf8 are already on. Values: strings are character strings (decoded UTF-8), bytes are byte strings, int64 is an integer scalar (a Math::BigInt result must be converted with ->bstr first), float64 a number, bool is true or false (return 1, 0 or '' for a bool), optionals are undef or a value, lists are array refs, maps are hash refs with string keys, records are hash refs with exactly the contract field names (an optional field may be undef or left out of an output). An undef for a list, map or bytes output is encoded as [], {} or an empty string. A JSON true or false input arrives as 1 or ''.\n")
	var notes []string
	for i, in := range c.Inputs {
		if t, err := contract.ParseType(in.Type); err == nil {
			recordNotes(&notes, "$"+data.Params[i], t)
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
		b.WriteString("\nReport a contract failure with `die fail(FAIL_XXX);` using one of these constants, for example `die fail(" + data.Failures[0].Const + ");`:\n")
		for _, f := range data.Failures {
			fmt.Fprintf(&b, "    use constant %s => %s;\n", f.Const, f.Value)
		}
		b.WriteString("fail and the FAIL_ constants are predefined; do not declare them, and do not declare a sub named fail.\n")
	} else {
		b.WriteString("\nThe contract declares no failures; do not call fail.\n")
	}
	b.WriteString("\nRules: core Perl only, no output, no I/O, no process control. use and require are allowed only for these modules: " + strings.Join(allowedModules, ", ") + ". For SHA-256 and HMAC use Digest::SHA (for example use Digest::SHA qw(hmac_sha256);). ")
	b.WriteString("The text of the body is checked word by word, so these words must not appear anywhere in it, not even in comments or strings (a name after a sigil or an arrow, such as $link or ->close, is fine, and so is a word before =>): " + strings.Join(callNames, ", ") + ", " + strings.Join(forbiddenSpecial, ", ") + ", and no. ")
	b.WriteString("The words use and require may appear only in a module statement for an allowed module; the words eval and do only as a block (eval { ... }, do { ... }); string eval, do FILE, backticks, BEGIN/END blocks and s///ee are not allowed. ")
	b.WriteString("Do not use symbolic references or the symbol table (&$name, &{...}, \\&$name, *glob, %main::), dynamic method names ($obj->$name), ->" + strings.Join(methodNames, ", ->") + ", $0, $^X, readline or glob angle brackets (<$fh>, <*.c>), or qualified names outside " + strings.Join(allowedRoots, ", ") + ". ")
	b.WriteString("Any die other than fail counts as an error, not as a contract failure; warnings go to stderr and do not change the result.\n")
	return b.String(), nil
}

// recordNotes appends one line per record type found under t, listing its
// fields and their Perl types. label names where the type sits.
func recordNotes(notes *[]string, label string, t contract.Type) {
	noun := "is a hash ref"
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
		noun = map[contract.Kind]string{contract.KindList: "items are hash refs", contract.KindMap: "values are hash refs", contract.KindOptional: "value is a hash ref"}[t.Kind]
	case contract.KindRecord:
	default:
		return
	}
	parts := make([]string, 0, len(rec.Fields))
	for _, f := range rec.Fields {
		typ, err := PerlType(f.Type)
		if err != nil {
			return
		}
		parts = append(parts, f.Name+": "+typ)
	}
	*notes = append(*notes, label+" "+noun+" with keys: "+strings.Join(parts, ", "))
	for _, f := range rec.Fields {
		recordNotes(notes, label+"."+f.Name, f.Type)
	}
}
