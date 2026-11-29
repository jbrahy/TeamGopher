package acceptcheck

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

var qopts = Options{Bins: []string{"example-server"}, Env: []string{"TEST_DATABASE_URL", "STUDIO_FAKE_NOW"}}

func has(fs []Finding, want Finding) bool {
	for _, f := range fs {
		if f == want {
			return true
		}
	}
	return false
}

// The 22 root tests the planner wrote for the real Example Studio brief.
func TestQualityRealRehearsalCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id   string
		cmd  string
		want []Finding // each must be present; nil means the command is accepted
	}{
		{"C1", `test -z "$(gofmt -l .)" && go vet ./...`, nil},
		{"C2", `grep -E '^\tgithub.com/jackc/pgx/v5|^\tgolang.org/x/crypto' go.mod | wc -l | grep -q '^2$' || (echo "Unexpected deps" && exit 1)`, nil},
		{"C3", `grep -r 'gorm\|entgo\|sqlx' internal/ || echo "No ORM found"`, []Finding{FindMasked}},
		{"C4", `grep -r 'SELECT\|INSERT\|UPDATE\|DELETE' internal/ --include='*.go' | grep -v 'company_id' | head -1 || true`, []Finding{FindMasked}},
		{"C5", `grep 'argon2' internal/auth/crypto.go | grep -E '64|3|4'`, nil},
		{"C6", `grep -r 'password\|token\|email' internal/httpapi/middleware.go | grep -v 'sanitize\|mask\|filter' || true`, []Finding{FindMasked}},
		{"C7", `grep -r 'time.Second.*60\|Timeout.*60' internal/example/ llm/`, nil},
		{"C8", `grep -r 'offset\|LIMIT.*OFFSET' internal/ || echo "No offset found"`, []Finding{FindMasked}},
		{"C9", `find internal/httpapi -name '*.go' -exec wc -l {} + | awk '$1 > 60 {print $2}'`, []Finding{FindPrintOnly}},
		{"C10", `find internal -name '*_test.go' | head -5`, []Finding{FindPrintOnly}},
		{"A1", `go build ./...`, nil},
		{"A2", `go vet ./...`, nil},
		{"A3", `unset TEST_DATABASE_URL; go test ./...`, nil},
		{"A4", `go test -tags integration ./...`, nil},
		{"A5", `example-server migrate up && example-server seed-templates && example-server migrate up && example-server seed-templates`, nil},
		{"A6", `example-server serve & sleep 2; curl -s localhost:8080/healthz`, []Finding{FindCurlUnasserted}},
		{"A7", `curl -s localhost:8080/v1/openapi.json | jq '.paths | length'`, []Finding{FindCurlUnasserted, FindJqUnasserted}},
		{"A8", `example-server fake-llm & example-server serve & sleep 3; STUDIO_LLM_BASE_URL=http://localhost:9000 curl -s localhost:8080/v1/auth/signup ... (simulate flow) ... && echo 'E2E OK'`, []Finding{FindPlaceholder, FindSuccessEcho, FindCurlUnasserted}},
		{"A9", `curl -s localhost:8080/v1/examples/{id}/pnl/variance | jq '.revenue_variance != 0'`, []Finding{FindPlaceholder, FindJqUnasserted, FindCurlUnasserted}},
		{"A10", `curl -s 'localhost:8080/v1/examples/{id}/ownership?as_of=2023-01-01' | jq '.holders | map(.percentage) | add == 100.0'`, []Finding{FindPlaceholder, FindJqUnasserted}},
		{"A11", `STUDIO_FAKE_NOW=2023-12-05 example-server reminder-job && curl -s localhost:8080/v1/accountability | jq '.overdue_tasks > 0'`, []Finding{FindJqUnasserted, FindCurlUnasserted}},
		{"A12", `curl -s -o /dev/null -w '%{http_code}' localhost:8080/v1/examples/{other_company_id}/example_id`, []Finding{FindPlaceholder, FindCurlUnasserted}},
	}
	if len(cases) != 22 {
		t.Fatalf("%d cases, want 22", len(cases))
	}
	for _, c := range cases {
		got := Quality(c.cmd, qopts)
		if c.want == nil {
			if len(got) != 0 {
				t.Errorf("%s: want accepted, got %v", c.id, got)
			}
			continue
		}
		if len(got) == 0 {
			t.Errorf("%s: want %v, got none", c.id, c.want)
		}
		for _, w := range c.want {
			if !has(got, w) {
				t.Errorf("%s: want finding %s, got %v", c.id, w, got)
			}
		}
	}
}

func TestQualityGoodRewritesAreAccepted(t *testing.T) {
	t.Parallel()
	good := []string{
		`curl -fsS "$GM_ACCEPTANCE_URL/healthz" | grep -qx ok`,
		`curl -fsS "$GM_ACCEPTANCE_URL/v1/openapi.json" | jq -e '.paths | length >= 90'`,
		`test "$(curl -s -o /dev/null -w '%{http_code}' "$GM_ACCEPTANCE_URL/v1/examples/none/example_id")" = 404`,
		`[ "$(curl -s -o /dev/null -w '%{http_code}' "$GM_ACCEPTANCE_URL/x")" = 404 ]`,
		"code=$(curl -s -o /dev/null -w '%{http_code}' \"$GM_ACCEPTANCE_URL/x\")\ntest \"$code\" = 404",
		`curl --fail-with-body -s "$GM_ACCEPTANCE_URL/x" > /dev/null`,
		`curl -fsS "$GM_ACCEPTANCE_URL/x" | jq -er '.ok'`,
		`test "$(curl -fsS "$GM_ACCEPTANCE_URL/x" | jq -r .name)" = Bob`,
		`go build ./... && go vet ./...`,
		`go test ./acceptance -run '^TestA8$' -count=1 -v`,
		`go test -tags integration ./...`,
		`unset TEST_DATABASE_URL; go test ./...`,
		`example-server migrate up && example-server seed-templates`,
		`! grep -rq 'gorm' internal/`,
		`test -z "$(grep -rl 'gorm' internal/)"`,
		`STUDIO_FAKE_NOW=2023-12-05 example-server reminder-job`,
		`grep -rq argon2 internal/auth && go vet ./...`,
		`go vet ./... || exit 1`,
		`kill -0 $$ 2>/dev/null || [ 1 -ge 300 ]`,
		`test -f go.mod || { echo missing; exit 1; }`,
		"example-server serve &\npid=$!\nsleep 1\ncurl -fsS \"$GM_ACCEPTANCE_URL/healthz\" | grep -qx ok\nrc=$?\nkill $pid\nexit $rc",
		`sh -c 'go vet ./...'`,
		`awk 'END { exit (NR > 3) ? 0 : 1 }' go.mod`,
		`test "$TEST_DATABASE_URL" = x && go vet ./...`,
		`STUDIO_FAKE_NOW=${STUDIO_FAKE_NOW:-2023-12-05} example-server reminder-job`,
		`find internal -name '*.go' -exec gofmt -l {} +  | grep -c . | grep -qx 0`,
	}
	for _, cmd := range good {
		if got := Quality(cmd, qopts); len(got) != 0 {
			t.Errorf("%q: got %v", cmd, got)
		}
	}
}

func TestQualityMaskingConstructs(t *testing.T) {
	t.Parallel()
	bad := map[string]string{
		"or true":         `go vet ./... || true`,
		"or colon":        `go vet ./... || :`,
		"or echo":         `go vet ./... || echo skipped`,
		"or exit 0":       `go vet ./... || exit 0`,
		"semicolon true":  `go vet ./...; true`,
		"semicolon colon": "go vet ./...\n:",
		"stderr or":       `go vet ./... 2>/dev/null || echo bad`,
		"set plus e":      `set +e; go vet ./...`,
		"echo after semi": `go vet ./...; echo done`,
		"in sh -c":        `sh -c 'go vet ./... || true'`,
		"group echo only": `go vet ./... || { echo bad; }`,
	}
	for name, cmd := range bad {
		if got := Quality(cmd, qopts); !has(got, FindMasked) {
			t.Errorf("%s: %q got %v", name, cmd, got)
		}
	}
}

func TestQualityPlaceholders(t *testing.T) {
	t.Parallel()
	bad := map[string]string{
		"braces id":    `curl -fsS "$GM_ACCEPTANCE_URL/v/{id}/x" | grep -q ok`,
		"braces dots":  `curl -fsS "$GM_ACCEPTANCE_URL/v" -d '{...}' | grep -q ok`,
		"angle id":     `curl -fsS "$GM_ACCEPTANCE_URL/v/<id>/x" | grep -q ok`,
		"dots arg":     `example-server migrate ... `,
		"todo":         `go vet ./... # TODO more`,
		"simulate":     `go vet ./... && (simulate the flow)`,
		"dollar var":   `curl -fsS "$GM_ACCEPTANCE_URL/v/$ID" | grep -q ok`,
		"dollar brace": `curl -fsS "$GM_ACCEPTANCE_URL/v/${EXAMPLE_ID}" | grep -q ok`,
	}
	for name, cmd := range bad {
		got := Quality(cmd, qopts)
		if !has(got, FindPlaceholder) && !has(got, FindUndefinedVar) {
			t.Errorf("%s: %q got %v", name, cmd, got)
		}
	}
	ok := []string{
		`id=$(example-server mk) && curl -fsS "$GM_ACCEPTANCE_URL/v/$id" | grep -q ok`,
		`for i in 1 2; do curl -fsS "$GM_ACCEPTANCE_URL/v/$i" | grep -q ok || exit 1; done`,
		`go test ./...`,
		`go vet ./...`,
		`curl -fsS "$GM_ACCEPTANCE_URL/x" | jq -e '. as $x | $x.a == 1'`,
		`awk '$1 > 60 { exit 1 }' go.mod`,
		`curl -fsS "$GM_ACCEPTANCE_URL/x" | grep -q '{"ok":true}'`,
		`test "$HOME" != ""`,
		`test -n "$STUDIO_FAKE_NOW" && go vet ./...`,
		`test -n "$UNDECLARED_SECRET" || exit 1; go vet ./...`,
		`id=1; curl -fsS "$GM_ACCEPTANCE_BIN/../x" | grep -q ok`,
	}
	for _, cmd := range ok {
		if got := Quality(cmd, qopts); len(got) != 0 {
			t.Errorf("%q: got %v", cmd, got)
		}
	}
}

func TestQualityCurlAndJqAndPrintOnly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cmd  string
		want Finding
	}{
		{`curl -s "$GM_ACCEPTANCE_URL/x"`, FindCurlUnasserted},
		{`curl -s "$GM_ACCEPTANCE_URL/x" | head -1`, FindCurlUnasserted},
		{`curl -s "$GM_ACCEPTANCE_URL/x" | jq .a`, FindJqUnasserted},
		{`curl -fsS "$GM_ACCEPTANCE_URL/x" | jq '.a == 1'`, FindJqUnasserted},
		{`echo hello`, FindPrintOnly},
		{`printf ok`, FindPrintOnly},
		{`cat go.mod`, FindPrintOnly},
		{`ls internal`, FindPrintOnly},
		{`find internal -name '*.go'`, FindPrintOnly},
		{`go vet ./... && echo 'ALL OK'`, ""},
		{`cat go.mod && echo 'ALL OK'`, FindSuccessEcho},
		{`curl -s "$GM_ACCEPTANCE_URL/x" && echo PASS`, FindSuccessEcho},
		{`echo "$(curl -s "$GM_ACCEPTANCE_URL/x")"`, FindCurlUnasserted},
		{`example-server serve &`, FindPrintOnly},
		{"example-server serve &\nsleep 1", FindPrintOnly},
	}
	for _, c := range cases {
		got := Quality(c.cmd, qopts)
		if c.want == "" {
			if len(got) != 0 {
				t.Errorf("%q: got %v", c.cmd, got)
			}
			continue
		}
		if !has(got, c.want) {
			t.Errorf("%q: want %s, got %v", c.cmd, c.want, got)
		}
	}
	if got := Quality(`find internal -name '*.go' -exec test -s {} \;`, qopts); has(got, FindPrintOnly) {
		t.Errorf("find -exec counted as print only: %v", got)
	}
}

func TestQualityFindingsAreFixedAndSortedAndQuoteNothing(t *testing.T) {
	t.Parallel()
	vocab := map[Finding]bool{FindMasked: true, FindSuccessEcho: true, FindPlaceholder: true, FindUndefinedVar: true,
		FindCurlUnasserted: true, FindJqUnasserted: true, FindPrintOnly: true}
	got := Quality(`curl -s "$GM_ACCEPTANCE_URL/SECRETWORD/{id}" | jq .a || true`, qopts)
	if len(got) < 3 {
		t.Fatalf("got %v", got)
	}
	names := FindingNames(got)
	if !sort.StringsAreSorted(names) {
		t.Errorf("not sorted: %v", names)
	}
	for _, f := range got {
		if !vocab[f] {
			t.Errorf("finding %q is outside the vocabulary", f)
		}
		if strings.Contains(string(f), "SECRETWORD") {
			t.Error("a finding quotes the command")
		}
	}
	if !reflect.DeepEqual(names, FindingNames(Quality(`curl -s "$GM_ACCEPTANCE_URL/SECRETWORD/{id}" | jq .a || true`, qopts))) {
		t.Error("not deterministic")
	}
}

func TestInvertedGofmtCheckIsRefused(t *testing.T) {
	t.Parallel()
	got := Quality(`gofmt -l . | grep -q . || (go vet ./... && exit 0 || exit 1)`, qopts)
	if !has(got, FindInvertedCheck) {
		t.Fatalf("want inverted_check, got %v", got)
	}
}

func TestGofmtTestZIsClean(t *testing.T) {
	t.Parallel()
	if got := Quality(`test -z "$(gofmt -l .)"`, qopts); len(got) != 0 {
		t.Fatalf("want none, got %v", got)
	}
}

func TestStatusMaskedByAndIsRefused(t *testing.T) {
	t.Parallel()
	got := Quality(`hello a b > /dev/null && test $(echo $? -eq 2)`, Options{Bins: []string{"hello"}})
	if !has(got, FindStatusMasked) || !has(got, FindPrintSubstitutionTest) {
		t.Fatalf("want status_masked and print_substitution_test, got %v", got)
	}
}

func TestStatusCapturedAfterSemicolonIsClean(t *testing.T) {
	t.Parallel()
	cmd := `out=$(mktemp "$TMPDIR/out.XXXXXX"); err=$(mktemp "$TMPDIR/err.XXXXXX"); hello a b >"$out" 2>"$err"; status=$?; test "$status" -eq 2 && test ! -s "$out"`
	if got := Quality(cmd, Options{Bins: []string{"hello"}}); len(got) != 0 {
		t.Fatalf("want none, got %v", got)
	}
}

// macOS mktemp ignores TMPDIR: only a template under $TMPDIR (or -p "$TMPDIR")
// lands where the run's sandbox allows a write.
func TestQualityMktemp(t *testing.T) {
	t.Parallel()
	o := Options{Bins: []string{"hello"}}
	cases := []struct {
		cmd  string
		want bool
	}{
		{`out=$(mktemp); hello >"$out"`, true},
		{`d=$(mktemp -d)`, true},
		{`out=$(mktemp -t x)`, true},
		{`sh -c 'out=$(mktemp); hello >"$out"'`, true},
		{`out=$(mktemp "$TMPDIR/out.XXXXXX")`, false},
		{`out=$(mktemp ${TMPDIR}/o.XXXXXX)`, false},
		{`d=$(mktemp -d "$TMPDIR/d.XXXXXX")`, false},
		{`mktemp -p "$TMPDIR" o.XXXXXX`, false},
		{`mktemp -p ${TMPDIR} o.XXXXXX`, false},
	}
	for _, c := range cases {
		if got := has(Quality(c.cmd, o), FindTempOutsideTmpdir); got != c.want {
			t.Errorf("%s: mktemp_outside_tmpdir = %v, want %v", c.cmd, got, c.want)
		}
	}
	a4 := `out=$(mktemp); err=$(mktemp); hello >"$out" 2>"$err"; status=$?; test "$status" -eq 0 && grep -qx 'Hello, World!' "$out" && test ! -s "$err"`
	if got := Quality(a4, o); !reflect.DeepEqual(got, []Finding{FindTempOutsideTmpdir}) {
		t.Errorf("A4 = %v, want [mktemp_outside_tmpdir]", got)
	}
	fixed := `out=$(mktemp "$TMPDIR/out.XXXXXX"); err=$(mktemp "$TMPDIR/err.XXXXXX"); hello >"$out" 2>"$err"; status=$?; test "$status" -eq 0 && grep -qx 'Hello, World!' "$out" && test ! -s "$err"`
	if got := Quality(fixed, o); got != nil {
		t.Errorf("corrected A4 = %v, want nil", got)
	}
}

func TestStatusMaskedInsideAssignmentSubstitution(t *testing.T) {
	t.Parallel()
	o := Options{Bins: []string{"hello"}}
	cases := []struct {
		cmd  string
		want bool
	}{
		{`output=$(hello a b 2>&1) && echo "$output" | grep -q 'usage' && [ $? -eq 2 ] || exit 1`, true},
		{`out=$(hello a b 2>&1); status=$?; test "$status" -eq 2`, false},
		{`name=$(cat file) && hello "$name"`, false},
		{`out=$(hello) && echo "$out" | grep -q Hello`, false},
	}
	for _, c := range cases {
		if got := has(Quality(c.cmd, o), FindStatusMasked); got != c.want {
			t.Errorf("%q: status_masked = %v, want %v", c.cmd, got, c.want)
		}
	}
}

// hello run r004: an exact-line grep whose pattern is a regular expression, a
// grep -c over several files piped into a number check, and a placeholder word.
func TestQualityGrepFormsAndPlaceholderWords(t *testing.T) {
	t.Parallel()
	o := Options{Bins: []string{"hello"}}
	cases := []struct {
		cmd  string
		want Finding
		has  bool
	}{
		{`grep -qx 'usage: hello [NAME]' "$err"`, FindGrepRegexExact, true},
		{`grep -xq 'usage: hello [NAME]' "$err"`, FindGrepRegexExact, true},
		{`grep -q -x 'a.b' "$err"`, FindGrepRegexExact, true},
		{`grep -qx -e 'a*' "$err"`, FindGrepRegexExact, true},
		{`grep -qxF 'usage: hello [NAME]' "$err"`, FindGrepRegexExact, false},
		{`grep -qx --fixed-strings 'usage: hello [NAME]' "$err"`, FindGrepRegexExact, false},
		{`grep -qx 'Hello, World!' "$out"`, FindGrepRegexExact, false},
		{`grep -q 'usage: hello [NAME]' "$err"`, FindGrepRegexExact, false},
		{`grep -qxE 'mean: [0-9]+(\.[0-9]+)?' "$out"`, FindGrepRegexExact, false},
		{`grep -qx -P 'a.b' "$out"`, FindGrepRegexExact, false},
		{`grep -qx --extended-regexp 'a.b' "$out"`, FindGrepRegexExact, false},
		{`grep -qx --perl-regexp 'a.b' "$out"`, FindGrepRegexExact, false},
		{`egrep -qx 'a.b' "$out"`, FindGrepRegexExact, false},
		{`grep -cE 'func (Greeting|Run|main)' a.go b.go c.go | grep -q '3'`, FindGrepCountPerFile, true},
		{`grep -c -E func a.go b.go | grep -qx 3`, FindGrepCountPerFile, true},
		{`cat a.go b.go | grep -cE 'func' | grep -qx 3`, FindGrepCountPerFile, false},
		{`grep -c func a.go`, FindGrepCountPerFile, false},
		{`grep -c func a.go | grep -qx 3`, FindGrepCountPerFile, false},
		{`grep -c func a.go b.go`, FindGrepCountPerFile, false},
		{`grep -ch PAT a b | awk '{s+=$1} END {exit s!=3}'`, FindGrepCountPerFile, false},
		{`grep -c --no-filename PAT a b | awk '{s+=$1} END {exit s!=3}'`, FindGrepCountPerFile, false},
		{`hello | grep -q 'expected_output_here' || exit 1`, FindPlaceholder, true},
		{`hello | grep -q your_name`, FindPlaceholder, true},
		{`hello | grep -q REPLACE_ME`, FindPlaceholder, true},
		{`hello | grep -qx 'Hello, World!'`, FindPlaceholder, false},
	}
	for _, c := range cases {
		if got := has(Quality(c.cmd, o), c.want); got != c.has {
			t.Errorf("%s: %s = %v, want %v", c.cmd, c.want, got, c.has)
		}
	}
	runs := []struct {
		id   string
		cmd  string
		want Finding
	}{
		{"A6", `out=$(mktemp "$TMPDIR/out.XXXXXX"); err=$(mktemp "$TMPDIR/err.XXXXXX"); hello a b >"$out" 2>"$err"; status=$?; test "$status" -eq 2 && test ! -s "$out" && grep -qx 'usage: hello [NAME]' "$err"`, FindGrepRegexExact},
		{"C3", `grep -cE 'func (Greeting|Run|main)' cmd/hello/main.go internal/greet/greet.go internal/cli/cli.go | grep -v '0$' | grep -q '3'`, FindGrepCountPerFile},
		{"C5", `hello | grep -q 'expected_output_here' || exit 1`, FindPlaceholder},
	}
	for _, r := range runs {
		if got := Quality(r.cmd, o); !has(got, r.want) {
			t.Errorf("%s: want %s, got %v", r.id, r.want, got)
		}
	}
	fixed := `out=$(mktemp "$TMPDIR/out.XXXXXX"); err=$(mktemp "$TMPDIR/err.XXXXXX"); hello a b >"$out" 2>"$err"; status=$?; test "$status" -eq 2 && test ! -s "$out" && grep -qxF 'usage: hello [NAME]' "$err"`
	if got := Quality(fixed, o); got != nil {
		t.Errorf("corrected A6 = %v, want nil", got)
	}
}

// A command the shell cannot parse is refused alone: it exits 2 before running anything.
func TestQualitySyntaxError(t *testing.T) {
	t.Parallel()
	c2 := "test ! -n \"$(go list -m all | grep -v 'go.golang.org/\" | grep -v \"^$ | grep -v \"^module\")\""
	cases := []struct {
		name string
		cmd  string
		want []Finding
	}{
		{"unterminated quote inside substitution", c2, []Finding{FindSyntax}},
		{"unterminated double quote", `echo "unterminated`, []Finding{FindSyntax}},
		{"unterminated substitution", `x=$(echo a`, []Finding{FindSyntax}},
		{"unterminated quote in sh -c body", `sh -c 'echo "oops'`, []Finding{FindSyntax}},
		{"dependency check parses", `test "$(go list -m all | wc -l)" -eq 1`, nil},
		{"existing finding unchanged", `grep -r 'gorm' internal/ || echo "No ORM found"`, []Finding{FindMasked}},
	}
	for _, c := range cases {
		got := Quality(c.cmd, qopts)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: Quality(%q) = %v, want %v", c.name, c.cmd, got, c.want)
		}
	}
}

// Root tests run under /bin/sh: bash forms, an empty-line grep for empty
// output and an enumerated version list are refused by name.
func TestQualityShellFormsVersionsAndEmptyOutput(t *testing.T) {
	t.Parallel()
	o := Options{Bins: []string{"hello"}}
	a4 := `out=$(mktemp "$TMPDIR/out.XXXXXX"); err=$(mktemp "$TMPDIR/err.XXXXXX"); hello >"$out" 2>"$err"; status=$?; test "$status" -eq 0 && cmp -s "$out" <(printf 'Hello, World!\n') && test ! -s "$err"`
	cases := []struct {
		cmd  string
		want Finding
		has  bool
	}{
		{a4, FindBashOnly, true},
		{`diff <(echo a) <(echo a)`, FindBashOnly, true},
		{`echo '<(' | grep -c x`, FindBashOnly, false},
		{`[[ -s go.mod ]] && go vet ./...`, FindBashOnly, true},
		{`go vet ./... &>/dev/null`, FindBashOnly, true},
		{`go vet ./... |& grep -q x`, FindBashOnly, true},
		{`hello | grep -qxF $'Hello, World!'`, FindBashOnly, true},
		{`test "$((1 + 1))" -eq 2 && go vet ./...`, FindBashOnly, false},
		{`hello | grep -q "^[[:upper:]]"`, FindBashOnly, false},
		{`gofmt -l . | grep -q '^$'`, FindEmptyLineGrep, true},
		{`grep -q '^$' file`, FindEmptyLineGrep, false},
		{`test "$(csvstat f | grep -v '^$' | wc -l)" -eq 3`, FindEmptyLineGrep, false},
		{`csvstat f | grep --invert-match '^$' | wc -l`, FindEmptyLineGrep, false},
		{`csvstat f | grep -cv '^$'`, FindEmptyLineGrep, false},
		{`go version | grep -qE 'go1\.(22|23|24)'`, FindVersionEnumerated, true},
		{`go version | grep -qE 'go1\.(2[2-9]|[3-9][0-9])'`, FindVersionEnumerated, false},
	}
	for _, c := range cases {
		if got := has(Quality(c.cmd, o), c.want); got != c.has {
			t.Errorf("%s: %s = %v, want %v (%v)", c.cmd, c.want, got, c.has, Quality(c.cmd, o))
		}
	}
	for _, cmd := range []string{
		`test "$(cat "$out")" = 'x' && test "$(wc -l <"$out")" -eq 1`,
		`test -z "$(gofmt -l .)"`,
		`test "$(go env GOVERSION | cut -d. -f2)" -ge 22`,
	} {
		if got := Quality(cmd, o); got != nil {
			t.Errorf("%s = %v, want nil", cmd, got)
		}
	}
}

// The greps a command negates with !: patterns and paths as written.
func TestNegatedGreps(t *testing.T) {
	t.Parallel()
	c4 := `! grep -rq 'init(' internal/ && go vet ./... && ! grep -rq 'os\.Args' cmd/hello main.go`
	want := []NegatedGrep{{Patterns: []string{"init("}, Paths: []string{"internal/"}}, {Patterns: []string{`os\.Args`}, Paths: []string{"cmd/hello", "main.go"}}}
	if got := NegatedGreps(c4); !reflect.DeepEqual(got, want) {
		t.Errorf("greps = %+v", got)
	}
	// Every -e pattern, and whether the grep reads extended expressions.
	multi := `! grep -rq -e x -e 'os\.Args' . && ! grep -rqE 'a|b' cmd/ && ! egrep -q c d && ! grep -q --regexp=y --extended-regexp z`
	wantMulti := []NegatedGrep{
		{Patterns: []string{"x", `os\.Args`}, Paths: []string{"."}},
		{Patterns: []string{"a|b"}, Extended: true, Paths: []string{"cmd/"}},
		{Patterns: []string{"c"}, Extended: true, Paths: []string{"d"}},
		{Patterns: []string{"y"}, Extended: true, Paths: []string{"z"}},
	}
	if got := NegatedGreps(multi); !reflect.DeepEqual(got, wantMulti) {
		t.Errorf("multi greps = %+v", got)
	}
	if got := NegatedGreps(`grep -rq 'os\.Args' cmd/hello`); got != nil {
		t.Errorf("unnegated grep = %+v, want nil", got)
	}
}
