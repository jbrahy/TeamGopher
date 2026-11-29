package main

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
	dsn, admin, schema := embedEnv(t) // schema is fresh and stamped now
	ctx := context.Background()
	aged := "burrow_test_" + strings.Repeat("ab", 8)
	stamp := "burrow_test_created=" + time.Now().UTC().Format(time.RFC3339)
	for _, q := range []string{
		"CREATE SCHEMA " + aged,
		"COMMENT ON SCHEMA " + aged + " IS '" + stamp + "'",
		"COMMENT ON SCHEMA " + aged + " IS 'burrow_test_created=" + time.Now().Add(-72*time.Hour).UTC().Format(time.RFC3339) + "'",
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal("setup failed")
		}
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+aged+" CASCADE") })
	exists := func(n string) bool {
		var ok bool
		if err := admin.QueryRow(ctx, `select exists (select 1 from pg_namespace where nspname = $1)`, n).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}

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
	if !found || exists(aged) {
		t.Fatalf("aged schema not swept: %q", out.String())
	}
	if !exists(schema) {
		t.Fatal("fresh schema was dropped")
	}
}

func TestSweepOutputFormat(t *testing.T) {
	var errb bytes.Buffer
	fake := func(context.Context, *pgxpool.Pool, time.Duration) ([]string, []string, error) {
		return []string{"a", "b"}, []string{"s1"}, nil
	}
	out, err := sweepOutput(context.Background(), nil, &errb, fake)
	if err != nil || out != "a\nb\nswept 2\n" || errb.String() != "skipped s1\n" {
		t.Fatalf("out %q err %v stderr %q", out, err, errb.String())
	}
}

func TestRunSweepPartialFailure(t *testing.T) {
	t.Setenv("BURROW_DSN", "postgres://u:p@127.0.0.1:1/db")
	saved := sweepFn
	defer func() { sweepFn = saved }()
	sweepFn = func(context.Context, *pgxpool.Pool, time.Duration) ([]string, []string, error) {
		return []string{"burrow_test_a"}, []string{"burrow_test_s"}, errors.New("drop test schema burrow_test_b: boom")
	}
	var out, errb bytes.Buffer
	code := run([]string{"sweep-test-schemas"}, &out, &errb)
	if code != 1 || out.String() != "burrow_test_a\nswept 1\n" ||
		errb.String() != "skipped burrow_test_s\nburrow: drop test schema burrow_test_b: boom\n" {
		t.Fatalf("code %d out %q err %q", code, out.String(), errb.String())
	}
}
