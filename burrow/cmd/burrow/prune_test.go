package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunPruneUsage(t *testing.T) {
	for _, args := range [][]string{
		{"prune", "--keep"},
		{"prune", "--keep", "0"},
		{"prune", "--keep", "-1"},
		{"prune", "--keep", "x"},
		{"prune", "--keep", "+3"},
		{"prune", "--keep", "3", "--keep", "4"},
		{"prune", "--nope"},
		{"prune", "a@b", "c@d"},
		{"prune", "--keep", "3", "a@b", "c@d"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if out.Len() != 0 || !strings.Contains(errb.String(), "  prune [<key>] [--keep N]") {
			t.Errorf("%v: out %q err %q", args, out.String(), errb.String())
		}
	}
}

func TestRunPruneBadKeyRef(t *testing.T) {
	t.Setenv("BURROW_DSN", "postgres://u:p@127.0.0.1:1/db")
	var out, errb bytes.Buffer
	if code := run([]string{"prune", "nope"}, &out, &errb); code != 1 || !strings.HasPrefix(errb.String(), "burrow: resolve key:") {
		t.Errorf("code %d err %q", code, errb.String())
	}
}

func TestRunPruneDB(t *testing.T) {
	dsn, admin, schema := embedEnv(t)
	ctx := context.Background()
	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		if strings.Contains(out.String()+errb.String(), dsn) {
			t.Fatalf("%v: output contains the DSN", args)
		}
		return code, out.String(), errb.String()
	}
	if code, _, e := do("migrate"); code != 0 {
		t.Fatalf("migrate: %d %q", code, e)
	}
	keys := map[string]string{}
	for _, f := range []string{"../../contract/testdata/retry_a.json", "../../examples/hmac/contract.json"} {
		code, out, e := do("store", f)
		if code != 0 {
			t.Fatalf("store %s: %d %q", f, code, e)
		}
		keys[f] = strings.TrimSpace(strings.TrimPrefix(out, "created "))
	}
	seed := func(key string, n int) {
		_, err := admin.Exec(ctx,
			`insert into `+schema+`.renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
			 select intent_hash, 'go', v, 'package x', repeat('c', 64), repeat('b', 64), 'candidate'
			 from `+schema+`.functions, generate_series(1, $2::int) v
			 where intent_hash like $1 || '%'`, key[strings.LastIndex(key, "@")+1:], n)
		if err != nil {
			t.Fatal("seed renderings failed")
		}
		// Every candidate has provenance, which a prune must delete with it.
		_, err = admin.Exec(ctx,
			`insert into `+schema+`.rendering_provenance (intent_hash, lang, version, project, run_id, leaf_id, source)
			 select intent_hash, lang, version, 'proj', 'run', 'leaf', 'store'
			 from `+schema+`.renderings where intent_hash like $1 || '%'`, key[strings.LastIndex(key, "@")+1:])
		if err != nil {
			t.Fatal("seed provenance failed")
		}
	}
	retry, hmac := keys["../../contract/testdata/retry_a.json"], keys["../../examples/hmac/contract.json"]
	seed(retry, 8)
	seed(hmac, 7)

	steps := []struct {
		args    []string
		wantOut string
	}{
		{[]string{"prune", retry, "--keep", "6"}, "pruned 2\n"},
		{[]string{"prune", retry, "--keep", "6"}, "pruned 0\n"},
		{[]string{"prune", "--keep", "5"}, "pruned 3\n"}, // retry has 6 left, hmac 7
		{[]string{"prune"}, "pruned 0\n"},
	}
	for _, st := range steps {
		code, out, e := do(st.args...)
		if code != 0 || out != st.wantOut {
			t.Errorf("%v: code %d out %q err %q, want %q", st.args, code, out, e, st.wantOut)
		}
	}
	var orphans int
	if err := admin.QueryRow(ctx, `select count(*) from `+schema+`.rendering_provenance p
		where not exists (select 1 from `+schema+`.renderings r
		                  where r.intent_hash = p.intent_hash and r.lang = p.lang and r.version = p.version)`).Scan(&orphans); err != nil || orphans != 0 {
		t.Errorf("provenance rows without a rendering = %d, %v", orphans, err)
	}
}

func TestPruneTrailsMinimum(t *testing.T) {
	// An unreachable DSN: a refusal must come before any connection.
	t.Setenv("BURROW_DSN", "postgres://u:p@127.0.0.1:1/db")
	for _, args := range [][]string{
		{"prune", "--trails", "--older-than", "29"},
		{"prune", "--trails", "--older-than", "0"},
		{"prune", "--trails", "--older-than", "-30"},
		{"prune", "--trails", "--older-than", "+30"},
		{"prune", "--trails", "--older-than", "030"},
		{"prune", "--trails", "--older-than", "x"},
		{"prune", "--trails", "--older-than", "36501"},
		{"prune", "--trails", "--older-than"},
		{"prune", "--trails"},
		{"prune", "--older-than", "30"},
		{"prune", "--trails", "--trails", "--older-than", "30"},
		{"prune", "--trails", "--older-than", "30", "--older-than", "31"},
		{"prune", "--trails", "--older-than", "30", "--keep", "3"},
		{"prune", "--trails", "--older-than", "30", "a@b"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || out.Len() != 0 || !strings.HasPrefix(errb.String(), "usage: burrow <command>") {
			t.Errorf("%v: code %d out %q err %q", args, code, out.String(), errb.String())
		}
	}
	for _, c := range []struct {
		args []string
		days int
	}{
		{[]string{"--trails", "--older-than", "30"}, 30},
		{[]string{"--older-than", "36500", "--trails"}, 36500},
	} {
		o, ok := parsePruneArgs(c.args)
		if !ok || !o.trails || o.olderThan != c.days || o.key != "" {
			t.Errorf("%v: %+v %v", c.args, o, ok)
		}
	}
}

func TestPruneTrailsDeletes(t *testing.T) {
	dsn, admin, schema := embedEnv(t)
	ctx := context.Background()
	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		if strings.Contains(out.String()+errb.String(), dsn) {
			t.Fatalf("%v: output contains the DSN", args)
		}
		return code, out.String(), errb.String()
	}
	if code, _, e := do("migrate"); code != 0 {
		t.Fatalf("migrate: %d %q", code, e)
	}
	for _, days := range []int{0, 29, 31, 40, 400} {
		if _, err := admin.Exec(ctx, `insert into `+schema+`.lookup_trails (request_id, created_at, intent_hash, intent_path,
			result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
			values ('0123456789abcdef', now() - make_interval(days => $1), repeat('d', 64), 'text/words/count', 'miss',
			'no_candidate', 0, 0, 5, '{}'::jsonb, '{}'::jsonb)`, days); err != nil {
			t.Fatal("insert trail failed")
		}
	}
	left := func() int { return countRows(t, admin, `select count(*) from `+schema+`.lookup_trails`) }
	for _, st := range []struct {
		args []string
		out  string
		left int
	}{
		{[]string{"prune", "--trails", "--older-than", "100"}, "pruned 1 trails\n", 4},
		{[]string{"prune", "--trails", "--older-than", "100"}, "pruned 0 trails\n", 4},
		{[]string{"prune", "--trails", "--older-than", "30"}, "pruned 2 trails\n", 2},
		{[]string{"prune", "--older-than", "30", "--trails"}, "pruned 0 trails\n", 2},
	} {
		code, out, e := do(st.args...)
		if code != 0 || out != st.out || left() != st.left {
			t.Errorf("%v: code %d out %q err %q left %d, want %q and %d", st.args, code, out, e, left(), st.out, st.left)
		}
	}
}
