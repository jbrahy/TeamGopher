package verify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

// forgedBody prints a results document from a package variable initializer, which runs
// before the harness takes over os.Stdout, so it reaches the real stdout ahead of the
// genuine document. The single-document rule catches this naive forgery; a body that also
// reads the nonce from stdin and exits 0 can still fake a pass, because the container, not
// the nonce, is the boundary and trust rests on who generates and reviews bodies.
const forgedBody = `package main

import "fmt"

var _ = func() int {
	fmt.Print("{\"nonce\":\"forged\",\"results\":[{\"output\":[true]}]}\n")
	return 0
}()

func Run(in In) (Out, error) { return Out{R0: true}, nil }
`

// silentBody dies before the harness writes any results.
const silentBody = `package main

var _ = func() int { panic("no results for you") }()

func Run(in In) (Out, error) { return Out{R0: true}, nil }
`

// examplesDir is where the hmac example files live; BURROW_EXAMPLES_DIR
// overrides it for the box, where tests run from another directory.
func examplesDir() string {
	if d := os.Getenv("BURROW_EXAMPLES_DIR"); d != "" {
		return d
	}
	return filepath.Join("..", "examples")
}

func readExample(t *testing.T, name string) []byte {
	t.Helper()
	return readExampleIn(t, "hmac", name)
}

func readExampleIn(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(examplesDir(), dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// e2eStore is dbStore, skipped unless the sandbox tests are enabled too.
func e2eStore(t *testing.T) (*catalog.Store, *pgxpool.Pool, string) {
	t.Helper()
	return e2eStoreFor(t, "hmac")
}

// e2eStoreFor is e2eStore for the example in examples/<dir>.
func e2eStoreFor(t *testing.T, dir string) (*catalog.Store, *pgxpool.Pool, string) {
	t.Helper()
	if os.Getenv("BURROW_SANDBOX_TESTS") != "1" {
		t.Skip("needs BURROW_SANDBOX_TESTS=1")
	}
	return dbStoreFor(t, dir)
}

// dbStore returns a migrated store in a throwaway schema holding the hmac
// function and its vectors. It skips unless BURROW_TEST_DSN is set.
func dbStore(t *testing.T) (*catalog.Store, *pgxpool.Pool, string) {
	t.Helper()
	return dbStoreFor(t, "hmac")
}

// dbStoreFor is dbStore for the example in examples/<dir>.
func dbStoreFor(t *testing.T, dir string) (*catalog.Store, *pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	schema := "burrow_test_" + hex.EncodeToString(buf)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		admin.Close()
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect test pool failed")
	}
	t.Cleanup(pool.Close)
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := catalog.NewStore(pool)
	c, err := contract.Load(strings.NewReader(string(readExampleIn(t, dir, "contract.json"))))
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	suite, err := vector.Load(strings.NewReader(string(readExampleIn(t, dir, "vectors.json"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := suite.Validate(c); err != nil {
		t.Fatal(err)
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	return st, pool, key.Hash
}

func TestEndToEndVerifyAndCandidate(t *testing.T) {
	st, _, hash := e2eStore(t)
	ctx := context.Background()
	good := readExample(t, "body.go.txt")
	buggy := readExample(t, "body_buggy.go.txt")

	out, err := Verify(ctx, st, sandbox.Runner{}, hash, good)
	if err != nil {
		t.Fatalf("verify good body: %v", err)
	}
	if out.Status != "verified" || out.Version != 1 || len(out.BehaviorHash) != 64 || len(out.Failing) != 0 {
		t.Fatalf("outcome = %+v", out)
	}
	r, err := st.VerifiedBody(ctx, hash, "go")
	if err != nil || r.Version != 1 || r.Body != string(good) || r.BehaviorHash != out.BehaviorHash {
		t.Fatalf("verified body = %+v, %v", r, err)
	}

	out, err = Verify(ctx, st, sandbox.Runner{}, hash, buggy)
	var f *Failures
	if !errors.As(err, &f) {
		t.Fatalf("buggy body err = %v, want *Failures", err)
	}
	if out.Status != "candidate" || out.Version != 2 || len(out.Failing) == 0 {
		t.Fatalf("outcome = %+v", out)
	}
	msg := err.Error()
	for _, want := range []string{"rfc4231 case 1 valid", "empty key is invalid input", "expected output [true]", "actual output [false]", "expected failure invalid_input"} {
		if !strings.Contains(msg, want) {
			t.Errorf("failure text missing %q:\n%s", want, msg)
		}
	}
	r, err = st.VerifiedBody(ctx, hash, "go")
	if err != nil || r.Version != 1 || r.Body != string(good) {
		t.Fatalf("after candidate, verified body = v%d, %v", r.Version, err)
	}
}

// e2eExample verifies the hand-written body of examples/<dir> (it must pass every
// vector) and then a copy with one character changed (it must be a candidate).
func e2eExample(t *testing.T, dir, from, to string) {
	st, _, hash := e2eStoreFor(t, dir)
	ctx := context.Background()
	good := readExampleIn(t, dir, "body.go.txt")
	if strings.Count(string(good), from) != 1 {
		t.Fatalf("%s: mutation target %q must occur exactly once", dir, from)
	}
	bad := []byte(strings.Replace(string(good), from, to, 1))

	out, err := Verify(ctx, st, sandbox.Runner{}, hash, good)
	if err != nil {
		t.Fatalf("verify %s body: %v", dir, err)
	}
	if out.Status != "verified" || out.Version != 1 || len(out.BehaviorHash) != 64 || len(out.Failing) != 0 {
		t.Fatalf("outcome = %+v", out)
	}
	out, err = Verify(ctx, st, sandbox.Runner{}, hash, bad)
	var f *Failures
	if !errors.As(err, &f) {
		t.Fatalf("mutated %s body err = %v, want *Failures", dir, err)
	}
	if out.Status != "candidate" || out.Version != 2 || len(out.Failing) == 0 {
		t.Fatalf("mutated outcome = %+v", out)
	}
	r, err := st.VerifiedBody(ctx, hash, "go")
	if err != nil || r.Version != 1 || r.Body != string(good) {
		t.Fatalf("after candidate, verified body = v%d, %v", r.Version, err)
	}
}

func TestEndToEndSlugify(t *testing.T) { e2eExample(t, "slugify", "'-'", "'_'") }

func TestEndToEndClamp(t *testing.T) { e2eExample(t, "clamp", "in.Low > in.High", "in.Low >= in.High") }

func TestEndToEndBuggyOnlyIsNotVerified(t *testing.T) {
	st, _, hash := e2eStore(t)
	ctx := context.Background()
	if _, err := Verify(ctx, st, sandbox.Runner{}, hash, readExample(t, "body_buggy.go.txt")); err == nil {
		t.Fatal("buggy body verified")
	}
	if _, err := st.VerifiedBody(ctx, hash, "go"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestEndToEndRejectsForgedAndMissingResults(t *testing.T) {
	st, pool, hash := e2eStore(t)
	ctx := context.Background()
	for _, tc := range []struct{ name, body, want string }{
		{"forged", forgedBody, "parse results: harness output has trailing data"},
		{"silent", silentBody, "run sandbox: harness exit"},
	} {
		out, err := Verify(ctx, st, sandbox.Runner{}, hash, []byte(tc.body))
		if err == nil {
			t.Fatalf("%s: verified, outcome %+v", tc.name, out)
		}
		var f *Failures
		if errors.As(err, &f) {
			t.Fatalf("%s: got *Failures, want a run error: %v", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from renderings`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("renderings stored = %d, err %v; want 0", n, err)
	}
}

// noPodman fails any attempt to start a container: a test using it proves the
// sandbox was never reached.
var noPodman = sandbox.Runner{Podman: "/nonexistent/burrow-test-podman"}

func TestVerifyRefusesUntrustedStoredVectors(t *testing.T) {
	st, pool, hash := dbStore(t)
	ctx := context.Background()
	body := readExample(t, "body.go.txt")
	tests := []struct{ name, vectors, want string }{
		{"wrong input count", `[{"name":"a","category":"failure","input":["aw=="],"expect":{"failure":"invalid_input"}}]`, "stored vectors invalid"},
		{"bad base64", `[{"name":"a","category":"failure","input":["!","aw==","aw=="],"expect":{"failure":"invalid_input"}}]`, "stored vectors invalid"},
		{"jsonb null", `null`, "stored vectors are empty"},
		{"empty array", `[]`, "stored vectors are empty"},
	}
	for _, tt := range tests {
		if _, err := pool.Exec(ctx, `update test_vectors set vectors = $1::jsonb where intent_hash = $2`, tt.vectors, hash); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(ctx, st, noPodman, hash, body)
		if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "podman") {
			t.Errorf("%s: err = %v, want %q and no podman error", tt.name, err, tt.want)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from renderings`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("renderings stored = %d, err %v; want 0", n, err)
	}
}

func TestVerifyBodyTooLarge(t *testing.T) {
	// A nil store proves the check runs before anything is loaded.
	big := []byte("package main\n// " + strings.Repeat("x", catalog.MaxBodyBytes))
	_, err := Verify(context.Background(), nil, noPodman, strings.Repeat("a", 64), big)
	if err == nil || err.Error() != "body too large" {
		t.Fatalf("err = %v, want body too large", err)
	}
}

// An order-dependent body passes the suite in suite order but not when the
// vectors run in reverse, so Repeat refuses it (needs the sandbox).
func TestEndToEndRepeatRefusesOrderDependentBody(t *testing.T) {
	st, pool, hash := e2eStoreFor(t, "trim")
	ctx := context.Background()
	suite, err := st.Vectors(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	if err := json.Unmarshal(suite[len(suite)-1].Input[0], &last); err != nil {
		t.Fatal(err)
	}
	body := []byte("package main\n\nimport \"strings\"\n\nvar prev string\nvar seen bool\n\n" +
		"func Run(in In) (Out, error) {\n\tout := strings.TrimSpace(in.Text)\n" +
		"\tif seen && prev == " + strconv.Quote(last) + " {\n\t\tout += \"!\"\n\t}\n" +
		"\tprev, seen = in.Text, true\n\treturn Out{R0: out}, nil\n}\n")
	if _, err := VerifyLang(ctx, st, sandbox.Runner{}, gocode.Lang{}, hash, body, Options{}); err != nil {
		t.Fatalf("without Repeat the body passes in suite order: %v", err)
	}
	if _, err := pool.Exec(ctx, `delete from renderings`); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLang(ctx, st, sandbox.Runner{}, gocode.Lang{}, hash, body, Options{Repeat: true}); !errors.Is(err, ErrNondeterministic) {
		t.Fatalf("with Repeat: %v", err)
	}
	// a stateless body still passes with Repeat
	good := readExampleIn(t, "trim", "body.go.txt")
	if _, err := VerifyLang(ctx, st, sandbox.Runner{}, gocode.Lang{}, hash, good, Options{Repeat: true}); err != nil {
		t.Fatalf("stateless body with Repeat: %v", err)
	}
}
