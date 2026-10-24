package main

import (
	"bytes"
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestRunSweepUsage(t *testing.T) {
	for _, args := range [][]string{{"sweep-test-schemas", "x"}, {"sweep-test-schemas", "--all"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if out.Len() != 0 || !strings.Contains(errb.String(), "  sweep-test-schemas") {
			t.Errorf("%v: out %q err %q", args, out.String(), errb.String())
		}
	}
}

func TestRunSweepDB(t *testing.T) {
	dsn, admin, schema := embedEnv(t)
	ctx := context.Background()
	aged := "burrow_test_" + strings.Repeat("ab", 8)
	for _, q := range []string{
		"CREATE SCHEMA " + aged,
		"CREATE TABLE " + aged + ".schema_migrations (version text primary key, applied_at timestamptz not null default now())",
		"INSERT INTO " + aged + ".schema_migrations (version, applied_at) VALUES ('0001', now() - interval '3 days')",
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal("setup failed")
		}
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+aged+" CASCADE") })

	var out, errb bytes.Buffer
	code := run([]string{"sweep-test-schemas"}, &out, &errb)
	if strings.Contains(out.String()+errb.String(), dsn) {
		t.Fatal("output contains the DSN")
	}
	if code != 0 {
		t.Fatalf("code %d err %q", code, errb.String())
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	last := lines[len(lines)-1]
	names := lines[:len(lines)-1]
	if m := regexp.MustCompile(`^swept (\d+)$`).FindStringSubmatch(last); m == nil || m[1] != strconv.Itoa(len(names)) {
		t.Fatalf("last line %q for %d names", last, len(names))
	}
	found := false
	for _, n := range names {
		found = found || n == aged
		if n == schema {
			t.Fatal("swept the live test schema")
		}
	}
	if !found {
		t.Fatalf("aged schema not listed: %q", out.String())
	}
	var ok bool
	if err := admin.QueryRow(ctx, `select exists (select 1 from pg_namespace where nspname = $1)`, aged).Scan(&ok); err != nil || ok {
		t.Fatalf("aged schema still exists (%v)", err)
	}
}
