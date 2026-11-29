package pycode

import (
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// Lang is the Python language plug-in.
type Lang struct{}

// Name returns "python".
func (Lang) Name() string { return "python" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return "body.py" }

// Lint applies the line-based body checks without a container.
func (Lang) Lint(body []byte) error { return lint(body) }

// Generate returns the Python project that runs body against the contract.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return Generate(c, body)
}

// Spec returns the container run settings for Python projects.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image:     "localhost/burrow-python:1",
		Script:    "python3 -B -s -P check.py || exit 97; exec python3 -B -s -P harness.py",
		Env:       []string{"PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1", "PYTHONIOENCODING=utf-8"},
		Timeout:   60 * time.Second,
		Memory:    "512m",
		TmpfsSize: "64m",
	}
}

// Conventions returns the run signature, the Fail rule and the allowed imports
// that a Python body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	data, err := buildData(c)
	if err != nil {
		return "", err
	}
	params := make([]string, len(data.Params))
	for i, p := range data.Params {
		params[i] = p + ": " + data.Annotations[i]
	}
	ret := "None"
	switch len(data.Outputs) {
	case 0:
	case 1:
		ret = data.Outputs[0]
	default:
		ret = "tuple[" + strings.Join(data.Outputs, ", ") + "]"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "def run(%s) -> %s:\n\n", strings.Join(params, ", "), ret)
	b.WriteString("Define run at the top level of the module; the parameter names are fixed. ")
	switch len(data.Outputs) {
	case 0:
		b.WriteString("It returns None.\n")
	case 1:
		b.WriteString("It returns the single output value.\n")
	default:
		fmt.Fprintf(&b, "It returns a tuple of %d values in this order.\n", len(data.Outputs))
	}
	b.WriteString("Values: bytes are Python bytes, optionals are None or a value, records are dicts keyed by the contract field names, int64 is a Python int (an int64 value must not be a bool), float64 a float.\n")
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
		b.WriteString("\nReport a contract failure with `raise Fail(FAIL_XXX)` using one of these constants, for example `raise Fail(" + data.Failures[0].Const + ")`:\n")
		for _, f := range data.Failures {
			fmt.Fprintf(&b, "    %s = %s\n", f.Const, f.Value)
		}
		b.WriteString("Fail and the FAIL_ constants are predefined; do not import or define them.\n")
	} else {
		b.WriteString("\nThe contract declares no failures; do not call Fail.\n")
	}
	b.WriteString("\nRules: standard library only, no print to stdout, no I/O. A body may import only these modules: " + strings.Join(allowedImports, ", ") + ".\n")
	b.WriteString("Note that any exception other than Fail counts as an error, not as a contract failure.\n")
	b.WriteString("Do not use the names " + strings.Join(forbiddenNames, ", ") + " or any __dunder__ attribute.\n")
	b.WriteString("Do not use these attribute names: " + strings.Join(forbiddenAttrs, ", ") + ", or any attribute starting with an underscore. Names imported with from-import are held to the same lists, and a star import is rejected.\n")
	b.WriteString("Annotations are not needed; leave them off. A string-literal annotation (a quoted type in a parameter, return or variable annotation) is rejected, so is typing.get_type_hints; plain names such as int or list[str] are fine.\n")
	return b.String(), nil
}

// recordNotes appends one line per record type found under t, listing its
// fields and their Python types. label names where the type sits.
func recordNotes(notes *[]string, label string, t contract.Type) {
	noun := "is a dict"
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
		noun = map[contract.Kind]string{contract.KindList: "items are dicts", contract.KindMap: "values are dicts", contract.KindOptional: "value is a dict"}[t.Kind]
	case contract.KindRecord:
	default:
		return
	}
	parts := make([]string, 0, len(rec.Fields))
	for _, f := range rec.Fields {
		ann, err := PyType(f.Type)
		if err != nil {
			return
		}
		parts = append(parts, f.Name+": "+ann)
	}
	if len(parts) == 0 {
		*notes = append(*notes, label+" "+noun+" with no keys: it is always the empty dict {} (the empty record)")
		return
	}
	*notes = append(*notes, label+" "+noun+" with keys: "+strings.Join(parts, ", "))
	for _, f := range rec.Fields {
		recordNotes(notes, label+"."+f.Name, f.Type)
	}
}
