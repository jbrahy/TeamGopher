package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

// fakeScript stands in for podman. For "run" it records the nonce from the
// harness request on stdin and prints run<N>.json from its own directory, with
// @NONCE@ replaced by this run's nonce and @FIRST@ by the first run's nonce. A
// missing run<N>.json makes the run fail. Anything else (the cleanup "rm")
// succeeds.
const fakeScript = `#!/bin/sh
dir=$(dirname "$0")
[ "$1" = run ] || exit 0
in=$(cat)
nonce=$(printf '%s' "$in" | sed -n 's/.*"nonce":"\([0-9a-f]*\)".*/\1/p')
printf '%s\n' "$in" >> "$dir/stdin"
echo "$nonce" >> "$dir/nonces"
n=$(wc -l < "$dir/nonces" | tr -d ' ')
f="$dir/run$n.json"
[ -f "$f" ] || { echo "no scenario for run $n" >&2; exit 1; }
first=$(sed -n 1p "$dir/nonces")
sed -e "s/@NONCE@/$nonce/" -e "s/@FIRST@/$first/" "$f"
`

// fakeBox is a sandbox.Runner backed by fakeScript.
type fakeBox struct {
	dir    string
	runner sandbox.Runner
}

func newFakeBox(t *testing.T) *fakeBox {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "podman")
	if err := os.WriteFile(script, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return &fakeBox{dir: dir, runner: sandbox.Runner{Podman: script, LockPath: filepath.Join(dir, "lock")}}
}

// scenario sets what run n prints.
func (b *fakeBox) scenario(t *testing.T, n int, out string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, fmt.Sprintf("run%d.json", n)), []byte(out+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// nonces returns the nonce of every run so far.
func (b *fakeBox) nonces(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "nonces"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// passDoc is a results document in which every vector gets exactly its expected result.
func passDoc(t *testing.T, suite vector.Suite, nonce string) string {
	t.Helper()
	return resultsDoc(t, suite, nonce, -1)
}

// resultsDoc is passDoc with the result at index wrong replaced by a failure no
// vector expects (-1 for none).
func resultsDoc(t *testing.T, suite vector.Suite, nonce string, wrong int) string {
	t.Helper()
	return resultsDocOrder(t, suite, nonce, wrong, false)
}

// passDocRev is the results document of a second run: the harness was sent the
// vectors in reverse order, so it answers in reverse order.
func passDocRev(t *testing.T, suite vector.Suite, nonce string) string {
	t.Helper()
	return resultsDocOrder(t, suite, nonce, -1, true)
}

// resultsDocOrder is resultsDoc with the results listed in reverse order when
// reversed is set; wrong is an index in suite order either way.
func resultsDocOrder(t *testing.T, suite vector.Suite, nonce string, wrong int, reversed bool) string {
	t.Helper()
	res := make([]plugin.Result, len(suite))
	for i, v := range suite {
		res[i] = plugin.Result{Output: v.Expect.Output, Failure: v.Expect.Failure}
	}
	if wrong >= 0 {
		res[wrong] = plugin.Result{Failure: "burrow_test_unexpected"}
	}
	if reversed {
		slices.Reverse(res)
	}
	b, err := json.Marshal(struct {
		Nonce   string          `json:"nonce"`
		Results []plugin.Result `json:"results"`
	}{nonce, res})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func renderingCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `select count(*) from renderings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVerifyRepeat(t *testing.T) {
	ctx := context.Background()
	body := readExample(t, "body.go.txt")

	tests := []struct {
		name     string
		repeat   bool
		scenario func(t *testing.T, b *fakeBox, suite vector.Suite)
		runs     int
		wantErr  func(error) bool
		stored   int
	}{
		{
			name: "repeat happy path stores once", repeat: true, runs: 2, stored: 1,
			scenario: func(t *testing.T, b *fakeBox, s vector.Suite) {
				b.scenario(t, 1, passDoc(t, s, "@NONCE@"))
				b.scenario(t, 2, passDocRev(t, s, "@NONCE@"))
			},
		},
		{
			name: "repeat off runs once", repeat: false, runs: 1, stored: 1,
			scenario: func(t *testing.T, b *fakeBox, s vector.Suite) {
				b.scenario(t, 1, passDoc(t, s, "@NONCE@"))
			},
		},
		{
			name: "second run failing vectors", repeat: true, runs: 2, stored: 0,
			scenario: func(t *testing.T, b *fakeBox, s vector.Suite) {
				b.scenario(t, 1, passDoc(t, s, "@NONCE@"))
				b.scenario(t, 2, resultsDocOrder(t, s, "@NONCE@", 0, true))
			},
			wantErr: func(err error) bool { return errors.Is(err, ErrNondeterministic) },
		},
		{
			// a body that carries state from call to call answers the reversed
			// run with results that, put back in suite order, differ
			name: "order dependent body", repeat: true, runs: 2, stored: 0,
			scenario: func(t *testing.T, b *fakeBox, s vector.Suite) {
				b.scenario(t, 1, passDoc(t, s, "@NONCE@"))
				b.scenario(t, 2, passDoc(t, s, "@NONCE@"))
			},
			wantErr: func(err error) bool { return errors.Is(err, ErrNondeterministic) },
		},
		{
			name: "second run garbage output", repeat: true, runs: 2, stored: 0,
			scenario: func(t *testing.T, b *fakeBox, s vector.Suite) {
				b.scenario(t, 1, passDoc(t, s, "@NONCE@"))
				b.scenario(t, 2, "this is not json")
			},
			wantErr: func(err error) bool { return err != nil && strings.Contains(err.Error(), "parse results") },
		},
		{
			name: "second run error", repeat: true, runs: 2, stored: 0,
			scenario: func(t *testing.T, b *fakeBox, s vector.Suite) {
				b.scenario(t, 1, passDoc(t, s, "@NONCE@"))
			},
			wantErr: func(err error) bool { return err != nil && strings.Contains(err.Error(), "run sandbox") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, pool, hash := dbStore(t)
			suite, err := st.Vectors(ctx, hash)
			if err != nil {
				t.Fatal(err)
			}
			box := newFakeBox(t)
			tt.scenario(t, box, suite)
			out, err := VerifyLang(ctx, st, box.runner, gocode.Lang{}, hash, body, Options{Repeat: tt.repeat})
			if tt.wantErr == nil {
				if err != nil || out.Status != "verified" || out.Version != 1 {
					t.Fatalf("outcome %+v, err %v", out, err)
				}
			} else if !tt.wantErr(err) {
				t.Fatalf("err = %v", err)
			}
			if got := len(box.nonces(t)); got != tt.runs {
				t.Errorf("sandbox runs = %d, want %d", got, tt.runs)
			}
			if got := renderingCount(t, pool); got != tt.stored {
				t.Errorf("renderings stored = %d, want %d", got, tt.stored)
			}
		})
	}
}

// Each run of the suite carries its own nonce, and a second run that answers
// with the first run's nonce is refused with nothing stored.
func TestVerifyRepeatUsesFreshNonce(t *testing.T) {
	ctx := context.Background()
	body := readExample(t, "body.go.txt")

	t.Run("two runs, two nonces", func(t *testing.T) {
		st, _, hash := dbStore(t)
		suite, _ := st.Vectors(ctx, hash)
		box := newFakeBox(t)
		box.scenario(t, 1, passDoc(t, suite, "@NONCE@"))
		box.scenario(t, 2, passDocRev(t, suite, "@NONCE@"))
		if _, err := VerifyLang(ctx, st, box.runner, gocode.Lang{}, hash, body, Options{Repeat: true}); err != nil {
			t.Fatal(err)
		}
		n := box.nonces(t)
		if len(n) != 2 || n[0] == "" || n[0] == n[1] {
			t.Fatalf("nonces = %q, want two different non-empty values", n)
		}
	})

	t.Run("replayed nonce refused", func(t *testing.T) {
		st, pool, hash := dbStore(t)
		suite, _ := st.Vectors(ctx, hash)
		box := newFakeBox(t)
		box.scenario(t, 1, passDoc(t, suite, "@NONCE@"))
		box.scenario(t, 2, passDocRev(t, suite, "@FIRST@"))
		_, err := VerifyLang(ctx, st, box.runner, gocode.Lang{}, hash, body, Options{Repeat: true})
		if err == nil || !strings.Contains(err.Error(), "nonce mismatch") {
			t.Fatalf("err = %v, want nonce mismatch", err)
		}
		n := box.nonces(t)
		if len(n) != 2 || n[0] == n[1] {
			t.Fatalf("nonces = %q, want two different values", n)
		}
		if got := renderingCount(t, pool); got != 0 {
			t.Fatalf("renderings stored = %d, want 0", got)
		}
	})
}

// The second run is sent the vectors in reverse order.
func TestVerifyRepeatSendsReversedVectors(t *testing.T) {
	ctx := context.Background()
	st, _, hash := dbStore(t)
	suite, _ := st.Vectors(ctx, hash)
	if len(suite) < 2 {
		t.Skip("needs two vectors")
	}
	box := newFakeBox(t)
	box.scenario(t, 1, passDoc(t, suite, "@NONCE@"))
	box.scenario(t, 2, passDocRev(t, suite, "@NONCE@"))
	if _, err := VerifyLang(ctx, st, box.runner, gocode.Lang{}, hash, readExample(t, "body.go.txt"), Options{Repeat: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(box.dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d runs recorded", len(lines))
	}
	inputs := func(line string) []string {
		var req struct {
			Vectors []struct {
				Input []json.RawMessage `json:"input"`
			} `json:"vectors"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, v := range req.Vectors {
			b, _ := json.Marshal(v.Input)
			out = append(out, string(b))
		}
		return out
	}
	fwd, rev := inputs(lines[0]), inputs(lines[1])
	if len(fwd) != len(suite) || len(rev) != len(suite) {
		t.Fatalf("counts %d %d, want %d", len(fwd), len(rev), len(suite))
	}
	slices.Reverse(rev)
	if !slices.Equal(fwd, rev) {
		t.Fatalf("second run is not the first in reverse:\n%v\n%v", fwd, rev)
	}
	if fwd[0] == fwd[len(fwd)-1] {
		t.Fatal("first and last vector are equal; the test cannot tell the orders apart")
	}
}
