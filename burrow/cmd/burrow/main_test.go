package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"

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
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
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
