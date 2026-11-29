package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantOut    string
		wantErrSub string
	}{
		{"success", []string{"key", "../../contract/testdata/retry_a.json"}, 0, "http/request/retry@", ""},
		{"no args", nil, 2, "", "usage: burrow <command>"},
		{"unknown subcommand", []string{"nope", "x"}, 2, "", "usage: burrow <command>"},
		{"missing file arg", []string{"key"}, 2, "", "usage: burrow <command>"},
		{"nonexistent file", []string{"key", "does-not-exist.json"}, 1, "", "burrow: "},
		{"invalid file", []string{"key", "main_test.go"}, 1, "", "burrow: "},
		{"store missing file arg", []string{"store"}, 2, "", "  store <contract.json>"},
		{"find missing file arg", []string{"find"}, 2, "", "  find <contract.json>"},
		{"migrate extra arg", []string{"migrate", "x"}, 2, "", "  migrate"},
		{"usage lists key", nil, 2, "", "  key <contract.json>"},
		{"vectors missing arg", []string{"vectors", "k"}, 2, "", "  vectors [--replace] <key> <vectors.json>"},
		{"vectors replace missing arg", []string{"vectors", "--replace", "k"}, 2, "", "  vectors [--replace] <key> <vectors.json>"},
		{"vectors replace extra arg", []string{"vectors", "--replace", "k", "v.json", "x"}, 2, "", "usage: burrow <command>"},
		{"vectors four args without flag", []string{"vectors", "k", "v.json", "x"}, 2, "", "usage: burrow <command>"},
		{"verify missing arg", []string{"verify", "k"}, 2, "", "  verify [--lang L] [--helpers <helpers.json>] <key> <body>"},
		{"verify lang three args", []string{"verify", "--lang", "go"}, 2, "", "usage: burrow <command>"},
		{"verify lang four args", []string{"verify", "--lang", "go", "k"}, 2, "", "usage: burrow <command>"},
		{"verify lang six args", []string{"verify", "--lang", "go", "k", "b", "x"}, 2, "", "usage: burrow <command>"},
		{"verify lang empty", []string{"verify", "--lang", "", "k", "b"}, 2, "", "usage: burrow <command>"},
		{"get missing arg", []string{"get", "k"}, 2, "", "  get <key> <lang>"},
		{"verdicts bad flag", []string{"verdicts", "--nope"}, 2, "", "  verdicts [--clear] [--verifier NAME]"},
		{"verdicts verifier without name", []string{"verdicts", "--verifier"}, 2, "", "usage: burrow <command>"},
		{"verdicts bad name", []string{"verdicts", "--verifier", "Bad Name"}, 2, "", "usage: burrow <command>"},
		{"verdicts repeated clear", []string{"verdicts", "--clear", "--clear"}, 2, "", "usage: burrow <command>"},
		{"verdicts positional", []string{"verdicts", "x"}, 2, "", "usage: burrow <command>"},
		{"get extra arg", []string{"get", "k", "go", "x"}, 2, "", "  get <key> <lang>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run(tt.args, &out, &errb)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, errb.String())
			}
			if !strings.HasPrefix(out.String(), tt.wantOut) {
				t.Errorf("stdout = %q, want prefix %q", out.String(), tt.wantOut)
			}
			if tt.wantCode != 0 && out.Len() != 0 {
				t.Errorf("stdout = %q, want empty on failure", out.String())
			}
			if !strings.Contains(errb.String(), tt.wantErrSub) {
				t.Errorf("stderr = %q, want substring %q", errb.String(), tt.wantErrSub)
			}
		})
	}
}

func TestRunDSN(t *testing.T) {
	tests := []struct {
		name    string
		dsn     string
		args    []string
		wantErr string
	}{
		{"migrate unset", "", []string{"migrate"}, "burrow: BURROW_DSN not set"},
		{"store unset", "", []string{"store", "does-not-exist.json"}, "burrow: BURROW_DSN not set"},
		{"find unset", "", []string{"find", "does-not-exist.json"}, "burrow: BURROW_DSN not set"},
		{"vectors unset", "", []string{"vectors", "k", "v.json"}, "burrow: BURROW_DSN not set"},
		{"vectors replace unset", "", []string{"vectors", "--replace", "k", "v.json"}, "burrow: BURROW_DSN not set"},
		{"verify unset", "", []string{"verify", "k", "b.go"}, "burrow: BURROW_DSN not set"},
		{"get unset", "", []string{"get", "k", "go"}, "burrow: BURROW_DSN not set"},
		{"migrate bad dsn", "not-a-dsn", []string{"migrate"}, "burrow: "},
		{"store bad dsn", "not-a-dsn", []string{"store", "../../contract/testdata/retry_a.json"}, "burrow: "},
		{"find bad dsn", "not-a-dsn", []string{"find", "../../contract/testdata/retry_a.json"}, "burrow: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BURROW_DSN", tt.dsn)
			var out, errb bytes.Buffer
			if code := run(tt.args, &out, &errb); code != 1 {
				t.Fatalf("exit code = %d, want 1 (stderr %q)", code, errb.String())
			}
			if out.Len() != 0 {
				t.Errorf("stdout = %q, want empty", out.String())
			}
			if !strings.HasPrefix(errb.String(), tt.wantErr) {
				t.Errorf("stderr = %q, want prefix %q", errb.String(), tt.wantErr)
			}
		})
	}
}

func TestRunBadKeyRef(t *testing.T) {
	// A DSN that parses but is never dialed: the key is rejected before any query.
	t.Setenv("BURROW_DSN", "postgres://u:p@127.0.0.1:1/db")
	for _, args := range [][]string{
		{"vectors", "nope", "v.json"},
		{"verify", "retry@abc", "b.go"},
		{"get", "retry@ABCDEFABCDEF", "go"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 1 {
			t.Fatalf("%v: exit %d", args, code)
		}
		if !strings.HasPrefix(errb.String(), "burrow: resolve key:") {
			t.Errorf("%v: stderr = %q", args, errb.String())
		}
	}
}

func TestRunVectorsDB(t *testing.T) {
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
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
	})
	t.Setenv("BURROW_DSN", dsn)
	t.Setenv("PGOPTIONS", "-c search_path="+schema+",public")

	const (
		contractFile = "../../examples/hmac/contract.json"
		vectorsFile  = "../../examples/hmac/vectors.json"
		bodyFile     = "../../examples/hmac/body.go.txt"
		key          = "hmac/signature/validate@bc103e9a75b9"
	)
	// A different but valid suite: the first vector alone plus the failure vector.
	other := filepath.Join(t.TempDir(), "other.json")
	var suite []json.RawMessage
	raw, err := os.ReadFile(vectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatal(err)
	}
	sub, _ := json.Marshal([]json.RawMessage{suite[0], suite[5]})
	if err := os.WriteFile(other, sub, 0o600); err != nil {
		t.Fatal(err)
	}

	steps := []struct {
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{[]string{"migrate"}, 0, "migrated\n", ""},
		{[]string{"store", contractFile}, 0, "created " + key + "\n", ""},
		{[]string{"verify", key, bodyFile}, 1, "", "burrow: no stored vectors for " + key + "\n"},
		{[]string{"vectors", key, vectorsFile}, 0, "stored " + key + "\n", ""},
		{[]string{"vectors", key, vectorsFile}, 0, "stored " + key + "\n", ""},
		{[]string{"vectors", key, other}, 1, "", "burrow: vectors differ from the stored suite\n"},
		{[]string{"vectors", "hmac/signature/validate@000000000000", vectorsFile}, 1, "", "burrow: resolve key"},
		{[]string{"get", key, "go"}, 1, "", "burrow: no verified go rendering\n"},
	}
	for _, st := range steps {
		var out, errb bytes.Buffer
		code := run(st.args, &out, &errb)
		if code != st.wantCode || out.String() != st.wantOut || !strings.HasPrefix(errb.String(), st.wantErr) {
			t.Errorf("%v: code %d out %q err %q", st.args, code, out.String(), errb.String())
		}
	}
}

func TestRunDB(t *testing.T) {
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
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
	})

	var publicHas bool
	var publicBefore int
	if err := admin.QueryRow(ctx, "select to_regclass('public.functions') is not null").Scan(&publicHas); err != nil {
		t.Fatal("check public schema failed")
	}
	if publicHas {
		if err := admin.QueryRow(ctx, "select count(*) from public.functions").Scan(&publicBefore); err != nil {
			t.Fatal("count public rows failed")
		}
	}

	t.Setenv("BURROW_DSN", dsn)
	t.Setenv("PGOPTIONS", "-c search_path="+schema+",public")

	steps := []struct {
		args []string
		want string
	}{
		{[]string{"migrate"}, "migrated\n"},
		{[]string{"store", "../../contract/testdata/retry_a.json"}, "created http/request/retry@2199fcd9ca20\n"},
		{[]string{"store", "../../contract/testdata/retry_b.json"}, "exists http/request/retry@2199fcd9ca20\n"},
		{[]string{"find", "../../contract/testdata/retry_b.json"}, "found http/request/retry@2199fcd9ca20\n"},
		{[]string{"find", "../../contract/testdata/retry_c.json"}, "not found\n"},
	}
	for _, st := range steps {
		var out, errb bytes.Buffer
		if code := run(st.args, &out, &errb); code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", st.args, code, errb.String())
		}
		if out.String() != st.want {
			t.Errorf("%v: stdout = %q, want %q", st.args, out.String(), st.want)
		}
	}

	var inTest bool
	if err := admin.QueryRow(ctx, "select to_regclass($1) is not null", schema+".functions").Scan(&inTest); err != nil || !inTest {
		t.Errorf("functions table missing from test schema")
	}
	if publicHas {
		var after int
		if err := admin.QueryRow(ctx, "select count(*) from public.functions").Scan(&after); err != nil {
			t.Fatal("count public rows failed")
		}
		if after != publicBefore {
			t.Errorf("public.functions rows changed: %d -> %d", publicBefore, after)
		}
	}
}

func TestRunVerdictsDB(t *testing.T) {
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
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
	})
	t.Setenv("BURROW_DSN", dsn)
	t.Setenv("PGOPTIONS", "-c search_path="+schema+",public")

	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, _, e := do("migrate"); code != 0 {
		t.Fatalf("migrate: %d %s", code, e)
	}
	if code, out, _ := do("verdicts"); code != 0 || out != "" {
		t.Fatalf("empty list: %d %q", code, out)
	}
	if code, _, e := do("store", "../../contract/testdata/retry_a.json"); code != 0 {
		t.Fatalf("store: %d %s", code, e)
	}
	candHash := strings.Repeat("0", 64)
	if err := admin.QueryRow(ctx, "select intent_hash from "+schema+".functions").Scan(&candHash); err != nil {
		t.Fatal(err)
	}
	wantHash := strings.Repeat("ab", 32)
	for _, v := range []struct{ name, reason string }{{"m/p1", "old"}, {"m/p2", "same operation"}} {
		if _, err := admin.Exec(ctx, "insert into "+schema+".verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason) values ($1,$2,$3,$4,$5)",
			wantHash, candHash, v.name, v.name == "m/p2", v.reason); err != nil {
			t.Fatal(err)
		}
	}
	code, out, _ := do("verdicts")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 {
		t.Fatalf("list: %d %q", code, out)
	}
	if !strings.HasPrefix(lines[0], "want:abababababab http/request/retry@"+candHash[:12]+" m/p2 match same operation 20") {
		t.Errorf("newest line = %q", lines[0])
	}
	if !strings.Contains(lines[1], " m/p1 nomatch old ") {
		t.Errorf("second line = %q", lines[1])
	}
	if _, out, _ := do("verdicts", "--verifier", "m/p1"); strings.Count(out, "\n") != 1 || !strings.Contains(out, "m/p1") {
		t.Errorf("filtered list = %q", out)
	}
	if code, out, _ := do("verdicts", "--clear", "--verifier", "m/p1"); code != 0 || out != "cleared 1\n" {
		t.Errorf("clear one: %d %q", code, out)
	}
	if code, out, _ := do("verdicts", "--clear"); code != 0 || out != "cleared 1\n" {
		t.Errorf("clear all: %d %q", code, out)
	}
	if _, out, _ := do("verdicts"); out != "" {
		t.Errorf("after clear: %q", out)
	}
}

func TestRunVectorsReplaceDB(t *testing.T) {
	_, admin, schema := embedEnv(t)
	const (
		contractFile = "../../examples/hmac/contract.json"
		vectorsFile  = "../../examples/hmac/vectors.json"
		key          = "hmac/signature/validate@bc103e9a75b9"
	)
	var suite []json.RawMessage
	raw, err := os.ReadFile(vectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, v any) string {
		b, _ := json.Marshal(v)
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := write("other.json", []json.RawMessage{suite[0], suite[5]})
	invalid := write("invalid.json", []json.RawMessage{suite[0]})
	run1 := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		return code, out.String(), errb.String()
	}
	check := func(wantCode int, wantOut, wantErr string, args ...string) {
		t.Helper()
		code, out, errs := run1(args...)
		if code != wantCode || out != wantOut || !strings.HasPrefix(errs, wantErr) {
			t.Errorf("%v: code %d out %q err %q", args, code, out, errs)
		}
	}
	check(0, "migrated\n", "", "migrate")
	check(0, "created "+key+"\n", "", "store", contractFile)
	check(0, "replaced "+key+"\n", "", "vectors", "--replace", key, vectorsFile)
	check(0, "replaced "+key+"\n", "", "vectors", "--replace", key, other)
	check(1, "", "burrow: vectors differ from the stored suite\n", "vectors", key, vectorsFile)
	check(1, "", "burrow: suite needs at least one failure vector", "vectors", "--replace", key, invalid)
	// a candidate rendering does not freeze the suite
	q := "insert into " + schema + ".renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status) " +
		"select intent_hash, 'go', 1, 'package x', repeat('a', 64), repeat('b', 64), 'candidate' from " + schema + ".functions"
	if _, err := admin.Exec(context.Background(), q); err != nil {
		t.Fatal("insert candidate failed")
	}
	check(0, "replaced "+key+"\n", "", "vectors", "--replace", key, vectorsFile)
	verifyAll2 := "insert into " + schema + ".renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) " +
		"select intent_hash, 'go', 2, 'package y', repeat('a', 64), repeat('b', 64), 'verified', now() from " + schema + ".functions"
	if _, err := admin.Exec(context.Background(), verifyAll2); err != nil {
		t.Fatal("insert verified failed")
	}
	check(1, "", "burrow: function has a verified rendering; vectors are fixed\n", "vectors", "--replace", key, other)
	check(0, "stored "+key+"\n", "", "vectors", key, vectorsFile)
}

func TestVerifyLangFlagParsing(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"verify", "k", "b"}, true},
		{[]string{"verify", "--lang", "go", "k", "b"}, true},
		{[]string{"verify", "--lang", "go"}, false},
		{[]string{"verify", "--lang", "go", "k"}, false},
		{[]string{"verify", "--lang", "go", "k", "b", "x"}, false},
		{[]string{"verify", "--lang", "", "k", "b"}, false},
		{[]string{"verify", "k", "--lang", "go", "b"}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"verify", "--lang", "go", "k"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "  verify [--lang L] [--helpers <helpers.json>] <key> <body>") {
		t.Fatalf("exit %d stderr %q", code, errb.String())
	}
}

func TestGetUnknownLang(t *testing.T) {
	// No DSN is set: an unknown language is rejected before the database is touched.
	t.Setenv("BURROW_DSN", "")
	for _, args := range [][]string{
		{"get", "k@abcdefabcdef", "cobol"},
		{"verify", "--lang", "cobol", "k@abcdefabcdef", "b.go"},
	} {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), `unknown language "cobol"`) {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, code, out.String(), errb.String())
		}
	}
}
