package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/adversarial"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/server"
)

const adversarialDir = "../../adversarial"

func TestAdversarialCLIUsage(t *testing.T) {
	for _, args := range [][]string{
		{"adversarial", "x"},
		{"adversarial", "--dir"},
		{"adversarial", "--dir", ""},
		{"adversarial", "--keep-schema", "--keep-schema"},
		{"adversarial", "--bogus"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || !strings.HasPrefix(errb.String(), "usage: burrow <command>") {
			t.Errorf("%v: code %d stderr %q", args, code, errb.String())
		}
	}
	if !strings.Contains(usage, "\n  adversarial [--dir DIR] [--keep-schema]   (exit 1: false accepts, blind spots or unproven)\n") ||
		!strings.Contains(usage, "the guarantee holds over the candidates the gate is shown") ||
		!strings.Contains(usage, "false_accepts=6 blind=1 (R-crowd, open)") {
		t.Errorf("usage does not list adversarial:\n%s", usage)
	}
	for _, c := range []struct {
		args []string
		want adversarialOpts
	}{
		{nil, adversarialOpts{dir: "adversarial"}},
		{[]string{"--keep-schema"}, adversarialOpts{dir: "adversarial", keep: true}},
		{[]string{"--dir", "d", "--keep-schema"}, adversarialOpts{dir: "d", keep: true}},
		{[]string{"--keep-schema", "--dir", "d"}, adversarialOpts{dir: "d", keep: true}},
	} {
		got, ok := parseAdversarialArgs(c.args)
		if !ok || got != c.want {
			t.Errorf("%v: %+v %v", c.args, got, ok)
		}
	}
}

func TestAdversarialExitCode(t *testing.T) {
	for _, c := range []struct {
		rep  adversarial.Report
		want int
	}{
		{adversarial.Report{Hits: 1, ExpectedHits: 3}, 0},
		{adversarial.Report{FalseAccepts: 1}, 1},
		{adversarial.Report{Blind: 1}, 1},
		{adversarial.Report{Unproven: 1}, 1},
	} {
		if got := adversarialExit(c.rep); got != c.want {
			t.Errorf("%+v: exit %d, want %d", c.rep, got, c.want)
		}
	}
}

// TestAdversarialReportIncomplete: when Run stops on an error the scored lines and an incomplete TOTALS line are
// still printed, and the exit is 2.
func TestAdversarialReportIncomplete(t *testing.T) {
	rep := adversarial.Report{Lines: []adversarial.Line{{Pair: "p", N: 1, Expected: "hit:A", Got: "hit:A", Status: "ok"}},
		Hits: 1, ExpectedHits: 1, Lookups: 2, Incomplete: true}
	var out, errb bytes.Buffer
	code := adversarialReport(rep, errors.New("p #2: gate exact: catalog down"), &out, &errb)
	if code != 2 || errb.String() != "burrow: p #2: gate exact: catalog down\n" ||
		!strings.HasPrefix(out.String(), "p #1 expected=hit:A got=hit:A ok\nTOTALS incomplete false_accepts=0 blind=0 hits=1/1 lookups=2 ") {
		t.Fatalf("code %d out %q err %q", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := adversarialReport(adversarial.Report{FalseAccepts: 1}, nil, &out, &errb); code != 1 || errb.Len() != 0 {
		t.Fatalf("code %d err %q", code, errb.String())
	}
}

func TestAdversarialCLIBadDirBeforeDB(t *testing.T) {
	t.Setenv("BURROW_DSN", "")
	var out, errb bytes.Buffer
	code := runAdversarial(context.Background(), adversarialOpts{dir: t.TempDir() + "/missing"}, fakeAdversarialDeps(t, nil), &out, &errb)
	if code != 2 || !strings.HasPrefix(errb.String(), "burrow: read catalog:") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
}

// fakeAdversarialDeps has no embedder, a store that writes what a real one would (the function, its suite and a
// verified rendering pinned to its declared helpers, without running anything) and counts calls, and a runner that
// fails every run. The real sandbox and embedder are not available locally; the box run is Task 14.
func fakeAdversarialDeps(t *testing.T, stores *int) adversarialDeps {
	t.Helper()
	return adversarialDeps{
		createSchema: catalog.CreateThrowaway,
		embedder:     func() (catalog.Embedder, error) { return nil, nil },
		store: func(ctx context.Context, st *catalog.Store, _ catalog.Embedder, in server.StoreInput) (server.StoreResult, error) {
			if stores != nil {
				*stores++
			}
			return fakeStore(ctx, st, in, nil)
		},
		runner:          failRunner{},
		vectorExtension: catalog.VectorExtensionSchema,
	}
}

// fakeStore writes the function, its suite and a verified Go rendering of in.Body whose helper pins are in.Helpers
// (the helper's rendering version and content hash read from the catalog); mod, when set, may change the pins first.
func fakeStore(ctx context.Context, st *catalog.Store, in server.StoreInput, mod func([]catalog.HelperPin)) (server.StoreResult, error) {
	k, _, err := st.Put(ctx, in.Contract)
	if err != nil {
		return server.StoreResult{}, err
	}
	if err := st.PutVectors(ctx, k.Hash, in.Vectors); err != nil {
		return server.StoreResult{}, err
	}
	var pins []catalog.HelperPin
	for _, ref := range in.Helpers {
		hash := ref.Burrow[strings.LastIndexByte(ref.Burrow, '@')+1:]
		hr, err := st.VerifiedBody(ctx, hash, "go")
		if err != nil {
			return server.StoreResult{}, err
		}
		pins = append(pins, catalog.HelperPin{Hash: hash, Version: hr.Version, ContentHash: hr.ContentHash, BundleVersion: ref.Pin})
	}
	if mod != nil {
		mod(pins)
	}
	stored, err := st.Vectors(ctx, k.Hash)
	if err != nil {
		return server.StoreResult{}, err
	}
	sj, err := json.Marshal(stored)
	if err != nil {
		return server.StoreResult{}, err
	}
	now := time.Now().UTC()
	sum := sha256.Sum256(in.Body)
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: k.Hash, Lang: "go", Body: string(in.Body),
		BehaviorHash: hex.EncodeToString(sum[:]), Status: "verified", VerifiedAt: &now, SuiteJSON: sj, Helpers: pins}); err != nil {
		return server.StoreResult{}, err
	}
	return server.StoreResult{Key: k.String(), Status: "verified", Served: true}, nil
}

type failRunner struct{}

func (failRunner) RunSpec(context.Context, plugin.RunSpec, plugin.Project, []byte) ([]byte, error) {
	return nil, errors.New("no runner in this test")
}

func adminPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	admin, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	t.Cleanup(admin.Close)
	t.Setenv("BURROW_DSN", dsn)
	return admin, dsn
}

func countRows(t *testing.T, admin *pgxpool.Pool, q string) int {
	t.Helper()
	var n int
	if err := admin.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

const countPublic = `select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace where n.nspname = 'public'`

// recordSchemas makes deps record every schema the command creates. The tests assert on those names only: other
// test packages create and drop burrow_test_ schemas in the same database while these run.
func recordSchemas(deps *adversarialDeps) *[]string {
	var names []string
	create := deps.createSchema
	deps.createSchema = func(ctx context.Context, admin *pgxpool.Pool) (string, error) {
		name, err := create(ctx, admin)
		if err == nil {
			names = append(names, name)
		}
		return name, err
	}
	return &names
}

func schemaExists(t *testing.T, admin *pgxpool.Pool, name string) bool {
	t.Helper()
	var ok bool
	if err := admin.QueryRow(context.Background(),
		`select exists (select 1 from information_schema.schemata where schema_name = $1)`, name).Scan(&ok); err != nil {
		t.Fatalf("schema lookup: %v", err)
	}
	return ok
}

func TestAdversarialCLIRefusesPublic(t *testing.T) {
	admin, _ := adminPool(t)
	public := countRows(t, admin, countPublic)
	stores := 0
	deps := fakeAdversarialDeps(t, &stores)
	// The schema is never created, so search_path falls through to public.
	const missing = "burrow_test_00000000000000ff"
	deps.createSchema = func(context.Context, *pgxpool.Pool) (string, error) { return missing, nil }
	var out, errb bytes.Buffer
	code := runAdversarial(context.Background(), adversarialOpts{dir: adversarialDir}, deps, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "search_path does not resolve to the throwaway schema") ||
		!strings.Contains(errb.String(), `"public"`) || out.Len() != 0 {
		t.Fatalf("code %d out %q stderr %q", code, out.String(), errb.String())
	}
	if stores != 0 {
		t.Fatalf("%d stores after the refusal", stores)
	}
	if got := countRows(t, admin, countPublic); got != public {
		t.Fatalf("public has %d relations, had %d", got, public)
	}
	if schemaExists(t, admin, missing) {
		t.Fatalf("schema %s was created", missing)
	}
}

func TestAdversarialCLISchemaDropped(t *testing.T) {
	admin, _ := adminPool(t)
	pairs, err := adversarial.Load(adversarialDir)
	if err != nil {
		t.Fatal(err)
	}
	stores := 0
	deps := fakeAdversarialDeps(t, &stores)
	created := recordSchemas(&deps)
	var out, errb bytes.Buffer
	code := runAdversarial(context.Background(), adversarialOpts{dir: adversarialDir}, deps, &out, &errb)
	// The runner fails every run, so every lookup is all_failed: requests 3, 4 and 6 are unproven and the exit is 1.
	if code != 1 || errb.Len() != 0 {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	if stores != 2*len(pairs) {
		t.Fatalf("%d stores, want %d", stores, 2*len(pairs))
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	wantTotals := fmt.Sprintf("TOTALS false_accepts=0 blind=0 hits=0/%d lookups=%d aliased=0 unproven=%d seconds=", 3*len(pairs), 6*len(pairs), 3*len(pairs))
	if len(lines) != 6*len(pairs)+1 || !strings.HasPrefix(lines[len(lines)-1], wantTotals) {
		t.Fatalf("output %q", out.String())
	}
	if lines[0] != "base62-vs-base64url #1 expected=hit:A got=miss:all_failed MISS" {
		t.Fatalf("first line %q", lines[0])
	}
	if len(*created) != 1 || schemaExists(t, admin, (*created)[0]) {
		t.Fatalf("created %q, still there after the run", *created)
	}
}

func TestAdversarialCLIKeepSchema(t *testing.T) {
	admin, _ := adminPool(t)
	deps := fakeAdversarialDeps(t, nil)
	created := recordSchemas(&deps)
	var out, errb bytes.Buffer
	code := runAdversarial(context.Background(), adversarialOpts{dir: adversarialDir, keep: true}, deps, &out, &errb)
	name, ok := strings.CutPrefix(strings.TrimSpace(errb.String()), "kept schema ")
	if ok {
		t.Cleanup(func() {
			if err := catalog.DropThrowaway(context.Background(), admin, name); err != nil {
				t.Errorf("drop kept schema failed")
			}
		})
	}
	if code != 1 || !ok {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	if len(*created) != 1 || (*created)[0] != name || !schemaExists(t, admin, name) {
		t.Fatalf("created %q, kept %q", *created, name)
	}
}

// TestAdversarialCLIRefusesVectorOutsidePublic: without pgvector in public the run stops before creating a schema.
func TestAdversarialCLIRefusesVectorOutsidePublic(t *testing.T) {
	adminPool(t)
	for _, where := range []string{"", "burrow_test_00000000000000ff"} {
		stores := 0
		deps := fakeAdversarialDeps(t, &stores)
		created := recordSchemas(&deps)
		deps.vectorExtension = func(context.Context, *pgxpool.Pool) (string, error) { return where, nil }
		var out, errb bytes.Buffer
		code := runAdversarial(context.Background(), adversarialOpts{dir: adversarialDir}, deps, &out, &errb)
		if code != 2 || !strings.Contains(errb.String(), "the pgvector extension must be installed in public before burrow adversarial runs") ||
			stores != 0 || out.Len() != 0 {
			t.Fatalf("%q: code %d out %q stderr %q stores %d", where, code, out.String(), errb.String(), stores)
		}
		if len(*created) != 0 {
			t.Fatalf("created %q", *created)
		}
	}
}

// TestAdversarialCLIStoresHelpersFirst: a twin that imports another is stored after it, with the helper declared at
// the bundle version the stored helper has.
func TestAdversarialCLIStoresHelpersFirst(t *testing.T) {
	adminPool(t)
	pairs, err := adversarial.Load(adversarialDir)
	if err != nil {
		t.Fatal(err)
	}
	type call struct {
		object  string
		traits  string
		helpers []server.HelperRef
	}
	var calls []call
	deps := fakeAdversarialDeps(t, nil)
	deps.store = func(ctx context.Context, st *catalog.Store, _ catalog.Embedder, in server.StoreInput) (server.StoreResult, error) {
		calls = append(calls, call{in.Contract.Object, strings.Join(in.Contract.Traits, "|"), in.Helpers})
		return fakeStore(ctx, st, in, nil)
	}
	var out, errb bytes.Buffer
	runAdversarial(context.Background(), adversarialOpts{dir: adversarialDir}, deps, &out, &errb)
	if len(calls) != 2*len(pairs) {
		t.Fatalf("%d stores, want %d (stderr %q)", len(calls), 2*len(pairs), errb.String())
	}
	index := func(object, trait string) int {
		for i, c := range calls {
			if c.object == object && strings.Contains(c.traits, trait) {
				return i
			}
		}
		t.Fatalf("no store of %s %q", object, trait)
		return -1
	}
	byName := map[string]adversarial.Pair{}
	for _, p := range pairs {
		byName[p.Name] = p
	}
	hp, bp := byName["trim-vs-trimleft"], byName["bundle-trim-vs-trimleft"]
	for _, c := range []struct {
		root, helper adversarial.Twin
	}{{bp.A, hp.A}, {bp.B, hp.B}} {
		ri := index(c.root.Contract.Object, c.root.Contract.Traits[0])
		hi := index(c.helper.Contract.Object, c.helper.Contract.Traits[0])
		if hi >= ri {
			t.Errorf("helper stored at %d, after its root at %d", hi, ri)
		}
		hk, _ := c.helper.Contract.Key()
		sum := sha256.Sum256(c.helper.Body)
		pin, err := gate.BundleVersion(hex.EncodeToString(sum[:]))
		if err != nil {
			t.Fatal(err)
		}
		want := []server.HelperRef{{Burrow: gate.BundleID(hk), Pin: pin}}
		if !reflect.DeepEqual(calls[ri].helpers, want) {
			t.Errorf("root declared %+v, want %+v", calls[ri].helpers, want)
		}
	}
	for i, c := range calls {
		if len(c.helpers) > 0 && c.object != bp.A.Contract.Object {
			t.Errorf("store %d (%s) declares helpers", i, c.object)
		}
	}
}

// A store that says it served a twin but left nothing in the catalog, or left a bundle pinned at the wrong version, is
// an error: the pins the roots are declared with must be the ones the stored helpers have.
func TestAdversarialCLIChecksStoredBundleVersion(t *testing.T) {
	adminPool(t)
	for name, store := range map[string]func(ctx context.Context, st *catalog.Store, e catalog.Embedder, in server.StoreInput) (server.StoreResult, error){
		"nothing stored": func(_ context.Context, _ *catalog.Store, _ catalog.Embedder, in server.StoreInput) (server.StoreResult, error) {
			return server.StoreResult{Key: "x", Status: "verified", Served: true}, nil
		},
		"wrong helper pin": func(ctx context.Context, st *catalog.Store, _ catalog.Embedder, in server.StoreInput) (server.StoreResult, error) {
			return fakeStore(ctx, st, in, func(pins []catalog.HelperPin) {
				for i := range pins {
					pins[i].BundleVersion = "bv1-" + strings.Repeat("7", 64)
				}
			})
		},
	} {
		deps := fakeAdversarialDeps(t, nil)
		deps.store = store
		var out, errb bytes.Buffer
		code := runAdversarial(context.Background(), adversarialOpts{dir: adversarialDir}, deps, &out, &errb)
		if code != 2 || !strings.Contains(errb.String(), "stored bundle version is not the catalog's") || out.Len() != 0 {
			t.Errorf("%s: code %d out %q stderr %q", name, code, out.String(), errb.String())
		}
	}
}
