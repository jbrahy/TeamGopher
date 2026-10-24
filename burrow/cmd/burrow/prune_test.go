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
}
