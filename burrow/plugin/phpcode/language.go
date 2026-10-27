package phpcode

import (
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// Lang is the PHP language plug-in.
type Lang struct{}

// Name returns "php".
func (Lang) Name() string { return "php" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return "body.php" }

// Lint applies the Go side of the body checks without a container.
func (Lang) Lint(body []byte) error { return lint(body) }

// Generate returns the PHP project that runs body against the contract.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return Generate(c, body)
}

// Spec returns the container run settings for PHP projects. php -l catches
// syntax errors, check.php (run without the burrow.ini function bans, it only
// reads the body) the lint rules; both exit 97.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image: "localhost/burrow-php:1",
		Script: `out=$(php -n -l body.php 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; ` +
			`out=$(php -n check.php 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; ` +
			`exec php -n -c /usr/local/etc/php/burrow.ini harness.php`,
		Timeout:   60 * time.Second,
		Memory:    "512m",
		TmpfsSize: "64m",
	}
}

// Conventions returns the run signature, the fail rule and the allowed
// functions that a PHP body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	data, err := buildData(c)
	if err != nil {
		return "", err
	}
	params := make([]string, len(data.Params))
	for i, p := range data.Params {
		params[i] = data.ParamTypes[i] + " $" + p
	}
	ret := "void"
	switch len(data.Outputs) {
	case 0:
	case 1:
		ret = data.Outputs[0]
	default:
		ret = "array"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "function run(%s): %s\n\n", strings.Join(params, ", "), ret)
	b.WriteString("The body must start with <?php and declare run once, at the top level (not in a namespace or a condition); the parameter names are fixed, with no defaults, no variadics and no references. ")
	switch len(data.Outputs) {
	case 0:
		b.WriteString("It returns nothing.\n")
	case 1:
		b.WriteString("It returns the single output value.\n")
	default:
		fmt.Fprintf(&b, "It returns a list (an array for which array_is_list is true) of %d values in this order.\n", len(data.Outputs))
	}
	b.WriteString("Values: bytes are PHP binary strings, strings are valid UTF-8, optionals are null or a value, lists are PHP lists (array_is_list must be true), maps are arrays with string keys (a key that looks like an integer arrives as an int; an empty map is encoded as {}), records are arrays keyed by the contract field names (exactly those keys; an optional field may be null or left out of an output), int64 is an int (never a float or a bool), float64 a float (an int is accepted on output), bool a bool. A null for a list, map or bytes output is encoded as [], {} or an empty string.\n")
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
		b.WriteString("\nReport a contract failure with `throw fail(FAIL_XXX);` using one of these constants, for example `throw fail(" + data.Failures[0].Const + ");`:\n")
		for _, f := range data.Failures {
			fmt.Fprintf(&b, "    const %s = %s;\n", f.Const, f.Value)
		}
		b.WriteString("fail and the FAIL_ constants are predefined; do not declare them, and do not declare a function, method or class named fail, BurrowFailure, BurrowHarness or burrow_load_body, not even conditionally.\n")
	} else {
		b.WriteString("\nThe contract declares no failures; do not call fail.\n")
	}
	b.WriteString("\nRules: core PHP only (string and array functions, math, ctype, mb_*, hash, hash_hmac, hash_equals, crc32, json_*, preg_*, base64_*, bin2hex, pack, unpack), no output, no exit, no I/O. ")
	b.WriteString("Do not use echo, print, exit, die, include, require, eval, global or namespace, backticks or ?>, and no use statements (use function, use const and imports); a use clause on a closure is fine. Do not call a closure or a callable string through a variable ($f(...), $o->{'m'}(...)); closures can be passed to array_map, usort and similar. ")
	b.WriteString("Do not use variable variables ($$name or ${...}), anonymous classes, the Reflection classes, Closure, or any name starting with two underscores except __construct and __toString (__halt_compiler is rejected). ")
	b.WriteString("Also rejected as names: call, bindTo, fromCallable, STDIN, STDOUT, STDERR, BurrowHarness, burrow_load_body.\n")
	b.WriteString("Do not use the variables " + strings.Join(varDisplay(forbiddenVars), ", ") + ".\n")
	b.WriteString("Do not use the functions " + strings.Join(callNames, ", ") + ", or any function starting with " + strings.Join(prefixStars(callPrefixes), ", ") + ".\n")
	b.WriteString("Do not use the classes " + strings.Join(forbiddenClasses, ", ") + ".\n")
	b.WriteString("A string literal (a fixed string, escapes decoded, case ignored) may not be exactly one of these function names: " + strings.Join(literalCalls, ", ") +
		"; nor exactly one of the class names above, a name starting with Reflection, or Class::method of those; nor contain a scheme such as php:// or file://.\n")
	b.WriteString("Note that any exception other than fail counts as an error, not as a contract failure; PHP warnings, notices and deprecations raised while run executes are errors too.\n")
	return b.String(), nil
}

// varDisplay writes the forbidden variables as PHP spells them: superglobals in upper case.
func varDisplay(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		if n == "globals" || strings.HasPrefix(n, "_") {
			n = strings.ToUpper(n)
		}
		out[i] = "$" + n
	}
	return out
}

func prefixStars(prefixes []string) []string {
	out := make([]string, len(prefixes))
	for i, p := range prefixes {
		out[i] = p + "*"
	}
	return out
}

// recordNotes appends one line per record type found under t, listing its
// fields and their PHP types. label names where the type sits.
func recordNotes(notes *[]string, label string, t contract.Type) {
	noun := "is an array"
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
		noun = map[contract.Kind]string{contract.KindList: "items are arrays", contract.KindMap: "values are arrays", contract.KindOptional: "value is an array"}[t.Kind]
	case contract.KindRecord:
	default:
		return
	}
	parts := make([]string, 0, len(rec.Fields))
	for _, f := range rec.Fields {
		typ, err := PhpType(f.Type)
		if err != nil {
			return
		}
		parts = append(parts, f.Name+": "+typ)
	}
	if len(parts) == 0 {
		*notes = append(*notes, label+" "+noun+" with no keys: an empty array() comes in, and a returned empty array is encoded as {} (the empty record)")
		return
	}
	*notes = append(*notes, label+" "+noun+" with keys: "+strings.Join(parts, ", "))
	for _, f := range rec.Fields {
		recordNotes(notes, label+"."+f.Name, f.Type)
	}
}
