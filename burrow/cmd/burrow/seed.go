package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/seed"
)

// seedOpts is a parsed "burrow seed" command line.
type seedOpts struct {
	mode       string // "check", "conventions" or "brief"
	complete   bool
	vectorsDir string
	root       string   // check and brief: library root; conventions: the function directory
	role       string   // brief only
	paths      []string // brief only
}

// parseSeedArgs reads the arguments after "seed". Each flag may appear once.
func parseSeedArgs(args []string) (seedOpts, bool) {
	if len(args) == 0 {
		return seedOpts{}, false
	}
	var o seedOpts
	switch args[0] {
	case "--conventions":
		if len(args) != 2 || args[1] == "" {
			return seedOpts{}, false
		}
		return seedOpts{mode: "conventions", root: args[1]}, true
	case "--brief":
		if len(args) < 4 || !slices.Contains([]string{"author", "implementer", "adjudicator"}, args[1]) || args[2] == "" {
			return seedOpts{}, false
		}
		for _, p := range args[3:] {
			if p == "" || strings.HasPrefix(p, "-") {
				return seedOpts{}, false
			}
		}
		return seedOpts{mode: "brief", role: args[1], root: args[2], paths: args[3:]}, true
	case "--check":
		o.mode = "check"
		rest := args[1:]
		seenVec := false
		for len(rest) > 0 {
			switch rest[0] {
			case "--complete":
				if o.complete {
					return seedOpts{}, false
				}
				o.complete = true
				rest = rest[1:]
			case "--vectors-dir":
				if seenVec || len(rest) < 2 || rest[1] == "" || strings.HasPrefix(rest[1], "-") {
					return seedOpts{}, false
				}
				seenVec = true
				o.vectorsDir = rest[1]
				rest = rest[2:]
			default:
				if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") {
					return seedOpts{}, false
				}
				o.root = rest[0]
				return o, true
			}
		}
	}
	return seedOpts{}, false
}

// seedCommand runs a parsed seed command. It needs no database.
func seedCommand(o seedOpts) (string, error) {
	switch o.mode {
	case "check":
		return seedCheck(o)
	case "conventions":
		return seedConventions(o.root)
	}
	return seedBrief(o)
}

// seedCheck loads the catalog and every entry and prints one line each. The
// error is non-nil when any line is a fail, or incomplete with --complete.
func seedCheck(o seedOpts) (string, error) {
	cat, err := seed.LoadCatalog(filepath.Join(o.root, "catalog.json"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	bad := 0
	for _, e := range seed.CheckCatalog(cat) {
		fmt.Fprintf(&b, "fail catalog: %v\n", e)
		bad++
	}
	for _, e := range seed.CheckLedger(filepath.Join(o.root, "ledger.jsonl")) {
		fmt.Fprintf(&b, "fail ledger: %v\n", e)
		bad++
	}
	entries, err := seed.LoadEntries(o.root, cat, o.vectorsDir)
	if err != nil {
		return b.String(), err
	}
	for _, e := range entries {
		if e.Dropped != "" {
			fmt.Fprintf(&b, "dropped %s\n", e.Path)
			continue
		}
		if errs := seed.Check(e, false); len(errs) > 0 {
			fmt.Fprintf(&b, "fail %s: %s\n", e.Path, strings.TrimPrefix(errs[0].Error(), e.Path+": "))
			bad++
			continue
		}
		var missing []string
		for _, f := range []struct {
			data []byte
			name string
		}{{e.Contract, "contract.json"}, {e.Vectors, "vectors.json"}, {e.Body, "body.go.txt"}, {e.Mutant, "mutant.go.txt"}} {
			if f.data == nil {
				missing = append(missing, f.name)
			}
		}
		if len(missing) > 0 {
			fmt.Fprintf(&b, "incomplete %s missing %s\n", e.Path, strings.Join(missing, " "))
			if o.complete {
				bad++
			}
			continue
		}
		c, err := contract.Load(bytes.NewReader(e.Contract))
		if err != nil {
			fmt.Fprintf(&b, "fail %s: contract: %v\n", e.Path, err)
			bad++
			continue
		}
		k, err := c.Key()
		if err != nil {
			fmt.Fprintf(&b, "fail %s: key: %v\n", e.Path, err)
			bad++
			continue
		}
		fmt.Fprintf(&b, "ok %s\n", k)
	}
	if bad > 0 {
		return b.String(), fmt.Errorf("seed check: %d problems", bad)
	}
	return b.String(), nil
}

// seedConventions prints the generated-body conventions for the contract in dir.
func seedConventions(dir string) (string, error) {
	c, err := loadContract(filepath.Join(dir, "contract.json"))
	if err != nil {
		return "", err
	}
	return gocode.GeneratedConventions(c)
}

// seedBrief prints the brief for o.role over o.paths. Each role opens only its
// own files: the author reads the catalog only, the implementer the catalog and
// contract.json (never vectors.json, body.go.txt or mutant.go.txt), the
// adjudicator everything.
func seedBrief(o seedOpts) (string, error) {
	cat, err := seed.LoadCatalog(filepath.Join(o.root, "catalog.json"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, p := range o.paths {
		idx := slices.IndexFunc(cat.Functions, func(f seed.Function) bool { return f.Path == p })
		if idx < 0 {
			return "", fmt.Errorf("%s is not in the catalog", p)
		}
		row, err := briefRow(cat.Functions[idx])
		if err != nil {
			return "", err
		}
		dir := filepath.Join(o.root, filepath.FromSlash(p))
		if i > 0 {
			b.WriteString("\n========\n\n")
		}
		switch o.role {
		case "author":
			b.WriteString(fillBrief(briefAuthor, map[string]string{
				"%CONTRACT%": filepath.ToSlash(filepath.Join(o.root, p, "contract.json")),
				"%VECTORS%":  seedStaging + "/" + p + "/vectors.json",
				"%ROW%":      string(row),
			}))
			b.WriteString(namingScheme() + "\n" + briefVectorRules)
		case "implementer":
			raw, c, err := readContract(dir)
			if err != nil {
				return "", fmt.Errorf("%s: %w", p, err)
			}
			conv, err := gocode.GeneratedConventions(c)
			if err != nil {
				return "", fmt.Errorf("%s: %w", p, err)
			}
			b.WriteString(fillBrief(briefImplementer, map[string]string{
				"%STAGING%":     seedStaging,
				"%BODY%":        filepath.ToSlash(filepath.Join(o.root, p, "body.go.txt")),
				"%MUTANT%":      filepath.ToSlash(filepath.Join(o.root, p, "mutant.go.txt")),
				"%PATH%":        p,
				"%CONTRACT%":    raw,
				"%SPEC%":        cat.Functions[idx].Spec,
				"%CONVENTIONS%": conv,
			}))
		case "adjudicator":
			raw, _, err := readContract(dir)
			if err != nil {
				return "", fmt.Errorf("%s: %w", p, err)
			}
			failing, err := readFailing(p)
			if err != nil {
				return "", err
			}
			files := map[string]string{"%CONTRACT%": raw, "%PATH%": p, "%ROW%": string(row), "%FAILING%": failing}
			for ph, name := range map[string]string{"%VECTORS%": "vectors.json", "%BODY%": "body.go.txt", "%MUTANT%": "mutant.go.txt"} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					return "", fmt.Errorf("%s: %w", p, err)
				}
				files[ph] = string(data)
			}
			b.WriteString(fillBrief(briefAdjudicator, files))
		}
	}
	return b.String(), nil
}

// readContract returns the raw text and the decoded contract of dir/contract.json.
func readContract(dir string) (string, contract.Contract, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "contract.json"))
	if err != nil {
		return "", contract.Contract{}, err
	}
	c, err := contract.Load(bytes.NewReader(raw))
	if err != nil {
		return "", contract.Contract{}, errors.New("contract.json: " + err.Error())
	}
	return string(raw), c, nil
}

// fillBrief replaces every placeholder in a single pass, so substituted file
// text is never searched for placeholders itself.
func fillBrief(tmpl string, vals map[string]string) string {
	args := make([]string, 0, 2*len(vals))
	for k, v := range vals {
		args = append(args, k, v)
	}
	return strings.NewReplacer(args...).Replace(tmpl)
}
