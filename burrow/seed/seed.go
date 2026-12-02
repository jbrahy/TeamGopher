// Package seed holds the format and the gates of the seed library: the catalog
// of functions, the controlled vocabulary, the loader for the library tree and
// the ledger of authoring events.
package seed

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

// maxFileBytes caps every file the package reads.
const maxFileBytes = 1 << 20

// Input is one named, typed input of a catalog function.
type Input struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Function is one catalog row: the fixed signature, the spec line and the
// authoring metadata of a library function.
type Function struct {
	Path        string   `json:"path"`
	Verb        string   `json:"verb"`
	Object      string   `json:"object"`
	Inputs      []Input  `json:"inputs"`
	Outputs     []string `json:"outputs"`
	Failures    []string `json:"failures"`
	Spec        string   `json:"spec"`
	Batch       int      `json:"batch"`
	Tier        string   `json:"tier"`
	Calibration bool     `json:"calibration"`
	Dropped     string   `json:"dropped"`
}

// Catalog is the list of library functions, version 1.
type Catalog struct {
	Version   int        `json:"version"`
	Functions []Function `json:"functions"`
}

// LoadCatalog reads a catalog, rejecting unknown fields, trailing data and
// any version other than 1.
func LoadCatalog(path string) (Catalog, error) {
	b, err := readCapped(path)
	if err != nil {
		return Catalog{}, fmt.Errorf("read catalog: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Catalog
	if err := dec.Decode(&c); err != nil {
		return Catalog{}, fmt.Errorf("decode catalog: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Catalog{}, errors.New("decode catalog: unexpected data after json object")
	}
	if c.Version != 1 {
		return Catalog{}, fmt.Errorf("catalog version %d is not 1", c.Version)
	}
	return c, nil
}

// Entry is a catalog row plus the raw bytes of its library files. A nil slice
// means the file does not exist; an empty file is a non-nil empty slice.
type Entry struct {
	Function
	Contract []byte
	Vectors  []byte
	Body     []byte
	Mutant   []byte
}

// LoadEntries reads the files of every catalog function from root/<path>.
// When vectorsDir is not empty, vectors.json is read from vectorsDir/<path>
// instead (the staging area). Missing files are not an error here.
func LoadEntries(root string, cat Catalog, vectorsDir string) ([]Entry, error) {
	out := make([]Entry, 0, len(cat.Functions))
	for _, f := range cat.Functions {
		if !filepath.IsLocal(filepath.FromSlash(f.Path)) {
			return nil, fmt.Errorf("catalog path %q is not a relative path inside the root", f.Path)
		}
		dir := filepath.Join(root, filepath.FromSlash(f.Path))
		vdir := dir
		if vectorsDir != "" {
			vdir = filepath.Join(vectorsDir, filepath.FromSlash(f.Path))
		}
		if err := noSymlinks(root, f.Path); err != nil {
			return nil, err
		}
		if vectorsDir != "" {
			if err := noSymlinks(vectorsDir, f.Path); err != nil {
				return nil, err
			}
		}
		e := Entry{Function: f}
		var err error
		for _, r := range []struct {
			dst  *[]byte
			path string
		}{
			{&e.Contract, filepath.Join(dir, "contract.json")},
			{&e.Vectors, filepath.Join(vdir, "vectors.json")},
			{&e.Body, filepath.Join(dir, "body.go.txt")},
			{&e.Mutant, filepath.Join(dir, "mutant.go.txt")},
		} {
			if *r.dst, err = readOptional(r.path); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// noSymlinks rejects a symlink at any directory level of rel below base. A
// level that does not exist is fine: the files under it are simply missing.
func noSymlinks(base, rel string) error {
	cur := base
	for _, seg := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("%s is not a plain directory", cur)
		}
	}
	return nil
}

// readOptional reads a regular file of at most maxFileBytes. A missing file
// gives nil; a symlink, a non-regular file or an oversize file is an error.
func readOptional(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return readCapped(path)
}

func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(b) > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxFileBytes)
	}
	return b, nil
}

var (
	snakeCase = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	aspect    = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
)

// CheckCatalog returns every rule violation of the catalog: version, unique
// paths, batch and tier ranges, spec text, vocabulary, input names, failure
// kinds, the calibration cap and the path-to-key agreement.
func CheckCatalog(cat Catalog) []error {
	var errs []error
	if cat.Version != 1 {
		errs = append(errs, fmt.Errorf("catalog version %d is not 1", cat.Version))
	}
	seen := map[string]bool{}
	cal := 0
	for _, f := range cat.Functions {
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("%s: %s", f.Path, fmt.Sprintf(format, args...)))
		}
		if seen[f.Path] {
			bad("duplicate path")
		}
		seen[f.Path] = true
		if f.Batch < 1 || f.Batch > 48 {
			bad("batch %d is outside 1 to 48", f.Batch)
		}
		if f.Tier != "opus" && f.Tier != "sonnet" {
			bad("tier %q is not opus or sonnet", f.Tier)
		}
		if strings.TrimSpace(f.Spec) == "" {
			bad("spec is empty")
		}
		if strings.Contains(f.Spec, "\u2014") {
			bad("spec contains an em dash")
		}
		if f.Calibration {
			cal++
		}
		if !slices.Contains(Verbs, f.Verb) {
			bad("verb %q is not in the vocabulary", f.Verb)
		}
		objectOK := false
		parts := strings.Split(f.Object, ".")
		switch {
		case len(parts) != 2:
			bad("object %q must have exactly two segments", f.Object)
		case !slices.Contains(Domains, parts[0]):
			bad("object %q has unknown domain %q", f.Object, parts[0])
		case !aspect.MatchString(parts[1]):
			bad("object %q aspect must be PascalCase", f.Object)
		default:
			objectOK = true
		}
		for _, in := range f.Inputs {
			if !snakeCase.MatchString(in.Name) {
				bad("input name %q is not snake_case", in.Name)
			}
			if _, err := contract.ParseType(in.Type); err != nil {
				bad("input %q type: %v", in.Name, err)
			}
		}
		for _, o := range f.Outputs {
			if _, err := contract.ParseType(o); err != nil {
				bad("output type: %v", err)
			}
		}
		if f.Verb == "Validate" && len(f.Failures) > 0 {
			bad("predicate (verb Validate) must declare no failures")
		}
		for _, fl := range f.Failures {
			if fl != "invalid_input" {
				bad("failure %q is not invalid_input", fl)
			}
		}
		if objectOK && slices.Contains(Verbs, f.Verb) {
			k, err := contract.Contract{Verb: f.Verb, Object: f.Object}.Key()
			switch {
			case err != nil:
				bad("key: %v", err)
			case !strings.HasSuffix(k.Path, "/"+strings.ToLower(f.Verb)):
				bad("verb %q is not canonical (the key path uses %q)", f.Verb, k.Path)
			case k.Path != f.Path:
				bad("path does not match verb and object (key path %q)", k.Path)
			}
		}
	}
	if cal > 3 {
		errs = append(errs, fmt.Errorf("%d calibration rows, at most 3 allowed", cal))
	}
	return errs
}

// Check returns every rule violation of one entry: the contract against the
// catalog row, the vector rules, and the body and mutant rules. Missing files
// are errors only when complete is true.
func Check(e Entry, complete bool) []error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", e.Path, fmt.Sprintf(format, args...)))
	}
	if complete {
		for _, m := range []struct {
			data []byte
			name string
		}{{e.Contract, "contract.json"}, {e.Vectors, "vectors.json"}, {e.Body, "body.go.txt"}, {e.Mutant, "mutant.go.txt"}} {
			if m.data == nil {
				add("missing %s", m.name)
			}
		}
	}
	var c contract.Contract
	haveContract := false
	if e.Contract != nil {
		var err error
		if c, err = contract.Load(bytes.NewReader(e.Contract)); err != nil {
			add("contract: %v", err)
		} else {
			haveContract = true
			for _, msg := range checkContract(e, c) {
				add("%s", msg)
			}
		}
	}
	if e.Vectors != nil && haveContract {
		for _, msg := range checkVectors(e, c) {
			add("%s", msg)
		}
	}
	if e.Body != nil {
		if err := gocode.LintGenerated(e.Body); err != nil {
			add("body: %v", err)
		}
	}
	if e.Mutant != nil {
		if err := gocode.LintGenerated(e.Mutant); err != nil {
			add("mutant: %v", err)
		}
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{"body", e.Body}, {"mutant", e.Mutant}} {
		for _, v := range packageVars(f.data) {
			add("%s: %s: package-level var declaration not allowed (use const, type or func)", f.name, v)
		}
	}
	if e.Body != nil && e.Mutant != nil {
		if n := diffLines(string(e.Body), string(e.Mutant)); n < 1 || n > 3 {
			add("mutant differs in %d lines, need 1 to 3", n)
		}
	}
	return errs
}

func checkContract(e Entry, c contract.Contract) []string {
	var out []string
	if c.Verb != e.Verb {
		out = append(out, fmt.Sprintf("contract verb %q differs from catalog %q", c.Verb, e.Verb))
	}
	if c.Object != e.Object {
		out = append(out, fmt.Sprintf("contract object %q differs from catalog %q", c.Object, e.Object))
	}
	if len(c.Inputs) != len(e.Inputs) {
		out = append(out, fmt.Sprintf("contract has %d inputs, catalog has %d", len(c.Inputs), len(e.Inputs)))
	} else {
		for i, in := range c.Inputs {
			if in.Name != e.Inputs[i].Name || canonType(in.Type) != canonType(e.Inputs[i].Type) {
				out = append(out, fmt.Sprintf("contract input %d is %s %s, catalog has %s %s", i, in.Name, in.Type,
					e.Inputs[i].Name, e.Inputs[i].Type))
			}
		}
	}
	if len(c.Outputs) != len(e.Outputs) {
		out = append(out, fmt.Sprintf("contract has %d outputs, catalog has %d", len(c.Outputs), len(e.Outputs)))
	} else {
		for i, o := range c.Outputs {
			if canonType(o) != canonType(e.Outputs[i]) {
				out = append(out, fmt.Sprintf("contract output %d is %s, catalog has %s", i, o, e.Outputs[i]))
			}
		}
	}
	if !slices.Equal(c.Failures, e.Failures) && (len(c.Failures) != 0 || len(e.Failures) != 0) {
		out = append(out, fmt.Sprintf("contract failures %v differ from catalog %v", c.Failures, e.Failures))
	}
	if len(c.Effects) != 0 {
		out = append(out, fmt.Sprintf("contract effects %v must be empty", c.Effects))
	}
	if n := len(c.Traits); n < 1 || n > 5 {
		out = append(out, fmt.Sprintf("contract has %d traits, need 1 to 5", n))
	}
	for _, t := range c.Traits {
		if t != strings.ToLower(t) {
			out = append(out, fmt.Sprintf("trait %q must be lowercase", t))
		}
		if n := len(strings.Fields(t)); n > 8 {
			out = append(out, fmt.Sprintf("trait %q has %d words, at most 8", t, n))
		}
	}
	if k, err := c.Key(); err != nil {
		out = append(out, fmt.Sprintf("key: %v", err))
	} else if k.Path != e.Path {
		out = append(out, fmt.Sprintf("contract key path %q differs from directory %q", k.Path, e.Path))
	}
	return out
}

func canonType(s string) string {
	t, err := contract.ParseType(s)
	if err != nil {
		return s
	}
	return t.String()
}

func checkVectors(e Entry, c contract.Contract) []string {
	s, err := vector.Load(bytes.NewReader(e.Vectors))
	if err != nil {
		return []string{"vectors.json: not a valid vector list (bad json, unknown field or wrong structure)"}
	}
	if err := s.Validate(c); err != nil {
		// Validation messages can quote a vector value, so name the vector only.
		for i, v := range s {
			if v.Validate(c) != nil {
				return []string{fmt.Sprintf("vectors.json: vectors[%d] %q does not match the contract", i, v.Name)}
			}
		}
		return []string{fmt.Sprintf("vectors.json: %v", err)}
	}
	var out []string
	if len(s) < 6 || len(s) > 30 {
		out = append(out, fmt.Sprintf("vectors.json: %d vectors, need 6 to 30", len(s)))
	}
	counts := map[string]int{}
	for _, v := range s {
		counts[v.Category]++
	}
	if counts["happy"] < 1 {
		out = append(out, "vectors.json: no happy vector")
	}
	if counts["edge"] < 1 {
		out = append(out, "vectors.json: no edge vector")
	}
	if len(c.Failures) > 0 && counts["failure"] < 2 {
		out = append(out, fmt.Sprintf("vectors.json: %d failure vectors, need at least 2 because the contract declares failures", counts["failure"]))
	}
	if hasStringInput(c) && !hasNonASCIIInput(c, s) {
		out = append(out, "vectors.json: no vector with a non-ascii input string")
	}
	return out
}

func hasStringInput(c contract.Contract) bool {
	for _, in := range c.Inputs {
		if t, err := contract.ParseType(in.Type); err == nil && containsString(t) {
			return true
		}
	}
	return false
}

func containsString(t contract.Type) bool {
	if t.Kind == contract.KindString {
		return true
	}
	for _, sub := range []*contract.Type{t.Elem, t.Key} {
		if sub != nil && containsString(*sub) {
			return true
		}
	}
	for _, f := range t.Fields {
		if containsString(f.Type) {
			return true
		}
	}
	return false
}

func hasNonASCIIInput(c contract.Contract, s vector.Suite) bool {
	for _, v := range s {
		for j, raw := range v.Input {
			if j >= len(c.Inputs) {
				continue
			}
			if t, err := contract.ParseType(c.Inputs[j].Type); err != nil || !containsString(t) {
				continue
			}
			var x any
			if json.Unmarshal(raw, &x) == nil && anyNonASCII(x) {
				return true
			}
		}
	}
	return false
}

func anyNonASCII(x any) bool {
	switch v := x.(type) {
	case string:
		return slices.ContainsFunc([]rune(v), func(r rune) bool { return r > unicode.MaxASCII })
	case []any:
		return slices.ContainsFunc(v, anyNonASCII)
	case map[string]any:
		for k, e := range v {
			if anyNonASCII(k) || anyNonASCII(e) {
				return true
			}
		}
	}
	return false
}

// diffLines returns how many lines differ between a and b: the larger of the
// lines only in a and the lines only in b, from a longest common subsequence
// over lines.
func diffLines(a, b string) int {
	x, y := codeLines(a), codeLines(b)
	prev := make([]int, len(y)+1)
	cur := make([]int, len(y)+1)
	for i := range x {
		for j := range y {
			switch {
			case x[i] == y[j]:
				cur[j+1] = prev[j] + 1
			case prev[j+1] >= cur[j]:
				cur[j+1] = prev[j+1]
			default:
				cur[j+1] = cur[j]
			}
		}
		prev, cur = cur, prev
	}
	lcs := prev[len(y)]
	return max(len(x)-lcs, len(y)-lcs)
}

// codeLines splits s into lines, dropping blank lines and comment-only lines
// and trimming indentation, so cosmetic edits never count as a difference.
func codeLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "//") {
			continue
		}
		out = append(out, l)
	}
	return out
}

// LedgerLine is one event in library/ledger.jsonl.
type LedgerLine struct {
	Time    string `json:"time"`
	Path    string `json:"path"`
	Batch   int    `json:"batch"`
	Event   string `json:"event"`
	Role    string `json:"role"`
	Model   string `json:"model"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	// SHA256 is EntryDigest of the entry; local_pass and mutant_killed lines
	// carry it, and the seeder refuses an entry whose proof does not match.
	SHA256 string `json:"sha256,omitempty"`
}

// CheckLedger returns every violation in the ledger file: each line must
// decode strictly, carry known events, roles and models, an RFC 3339 time,
// and adjudicated and dropped lines must carry their verdict and reason.
func CheckLedger(path string) []error {
	f, err := os.Open(path)
	if err != nil {
		return []error{fmt.Errorf("ledger: %w", err)}
	}
	defer f.Close()
	var errs []error
	sc := bufio.NewScanner(io.LimitReader(f, 16*maxFileBytes))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	n := 0
	for sc.Scan() {
		n++
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("ledger line %d: %s", n, fmt.Sprintf(format, args...)))
		}
		dec := json.NewDecoder(strings.NewReader(sc.Text()))
		dec.DisallowUnknownFields()
		var l LedgerLine
		if err := dec.Decode(&l); err != nil {
			bad("decode: %v", err)
			continue
		}
		if _, err := dec.Token(); err != io.EOF {
			bad("decode: unexpected data after json object")
			continue
		}
		if _, err := time.Parse(time.RFC3339, l.Time); err != nil {
			bad("time %q is not RFC 3339", l.Time)
		}
		if !slices.Contains(Events, l.Event) {
			bad("event %q is not known", l.Event)
		}
		if !slices.Contains(Roles, l.Role) {
			bad("role %q is not known", l.Role)
		}
		if !slices.Contains(Models, l.Model) {
			bad("model %q is not known", l.Model)
		}
		if l.Verdict != "" && !slices.Contains(Verdicts, l.Verdict) {
			bad("verdict %q is not one of %v", l.Verdict, Verdicts)
		}
		if l.Event == "adjudicated" {
			if l.Verdict == "" {
				bad("adjudicated line has no verdict, need one of %v", Verdicts)
			}
			if strings.TrimSpace(l.Reason) == "" {
				bad("adjudicated line has no reason")
			}
		}
		if l.SHA256 != "" && !sha256RE.MatchString(l.SHA256) {
			bad("sha256 must be 64 lowercase hex characters")
		}
		if l.Event == "dropped" && strings.TrimSpace(l.Reason) == "" {
			bad("dropped line has no reason")
		}
	}
	if err := sc.Err(); err != nil {
		errs = append(errs, fmt.Errorf("ledger: %w", err))
	}
	return errs
}
