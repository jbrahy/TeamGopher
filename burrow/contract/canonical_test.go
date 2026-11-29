package contract

import (
	"math/rand"
	"os"
	"testing"
)

func TestCanonicalRetryA(t *testing.T) {
	f, err := os.Open("testdata/retry_a.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := Load(f)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	want := "burrow-contract/v1\n" +
		"verb:retry\n" +
		"object:http.request\n" +
		"inputs:record{base_delay_ms:int64,max_attempts:int64},record{body:bytes,method:string,url:string}\n" +
		"outputs:record{body:bytes,status:int64}\n" +
		"effects:network\n" +
		"traits:exponential-backoff,idempotent-only\n" +
		"failures:max_attempts_exceeded,timeout"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCanonicalInvalid(t *testing.T) {
	if _, err := (Contract{}).Canonical(); err == nil {
		t.Error("expected error for invalid contract")
	}
}

func TestCanonicalEmptyLists(t *testing.T) {
	got, err := Contract{Verb: "get", Object: "x"}.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	want := "burrow-contract/v1\nverb:get\nobject:x\ninputs:\noutputs:\neffects:\ntraits:\nfailures:"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestVerbSynonyms(t *testing.T) {
	groups := map[string][]string{
		"get":      {"fetch", "retrieve", "load", "read", "obtain"},
		"create":   {"make", "new", "build", "generate", "add"},
		"delete":   {"remove", "destroy", "drop", "erase"},
		"update":   {"modify", "edit", "change", "patch"},
		"validate": {"check", "verify", "assert"},
		"convert":  {"transform", "translate", "map"},
		"send":     {"post", "emit", "publish", "dispatch"},
		"parse":    {"decode", "deserialize", "unmarshal"},
		"format":   {"encode", "serialize", "marshal", "render"},
		"retry":    {"reattempt"},
	}
	for canon, syns := range groups {
		for _, s := range append([]string{canon}, syns...) {
			for _, in := range []string{s, "  " + s + " ", capitalize(s)} {
				got, err := Contract{Verb: in, Object: "x"}.Canonical()
				if err != nil {
					t.Fatal(err)
				}
				want := "burrow-contract/v1\nverb:" + canon + "\nobject:x\ninputs:\noutputs:\neffects:\ntraits:\nfailures:"
				if got != want {
					t.Errorf("verb %q: got %q, want canonical %q", in, got, canon)
				}
			}
		}
	}
}

func capitalize(s string) string {
	return string(s[0]-32) + s[1:]
}

func TestVerbUnmapped(t *testing.T) {
	got, err := Contract{Verb: " Frobnicate ", Object: "x"}.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if want := "burrow-contract/v1\nverb:frobnicate\nobject:x\ninputs:\noutputs:\neffects:\ntraits:\nfailures:"; got != want {
		t.Errorf("got %q", got)
	}
}

func TestTraitNormalization(t *testing.T) {
	tests := []struct {
		in   []string
		want string
	}{
		{[]string{"Exponential Backoff"}, "exponential-backoff"},
		{[]string{"  idempotent_only "}, "idempotent-only"},
		{[]string{"a - _ b"}, "a-b"},
		{[]string{"a__b--c  d"}, "a-b-c-d"},
		{[]string{"a\tb", "a b"}, "a-b"},
		{[]string{"a \t_-b"}, "a-b"},
		{[]string{"idempotent_", "idempotent", "-idempotent-", "_ idempotent"}, "idempotent"},
		{[]string{"Pure", "pure", "PURE "}, "pure"},
		{[]string{"zeta", "alpha"}, "alpha,zeta"},
	}
	for _, tt := range tests {
		got, err := Contract{Verb: "get", Object: "x", Traits: tt.in}.Canonical()
		if err != nil {
			t.Fatal(err)
		}
		want := "burrow-contract/v1\nverb:get\nobject:x\ninputs:\noutputs:\neffects:\ntraits:" + tt.want + "\nfailures:"
		if got != want {
			t.Errorf("traits %q: got %q, want traits:%s", tt.in, got, tt.want)
		}
	}
}

func TestEffectsFailuresDedupe(t *testing.T) {
	c := Contract{
		Verb: "get", Object: "x",
		Effects:  []string{"DB", "db", "Network"},
		Failures: []string{"Timeout", "timeout", "Abort"},
	}
	got, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	want := "burrow-contract/v1\nverb:get\nobject:x\ninputs:\noutputs:\neffects:db,network\ntraits:\nfailures:abort,timeout"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCanonicalOrderIndependent(t *testing.T) {
	base := Contract{
		Verb: "Fetch", Object: "User.Profile",
		Inputs: []Param{
			{"id", "int64"}, {"name", "string"}, {"tags", "list<string>"},
			{"meta", "map<string,int64>"}, {"opt", "optional<bool>"},
		},
		Outputs:  []string{"string", "int64", "bytes"},
		Effects:  []string{"network", "db", "clock", "fs"},
		Traits:   []string{"Cached", "read only", "pure", "x_y"},
		Failures: []string{"not_found", "timeout", "denied", "bad"},
	}
	want, err := base.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 50; i++ {
		c := base
		c.Inputs = append([]Param(nil), base.Inputs...)
		c.Outputs = append([]string(nil), base.Outputs...)
		c.Effects = append([]string(nil), base.Effects...)
		c.Traits = append([]string(nil), base.Traits...)
		c.Failures = append([]string(nil), base.Failures...)
		rng.Shuffle(len(c.Inputs), func(a, b int) { c.Inputs[a], c.Inputs[b] = c.Inputs[b], c.Inputs[a] })
		rng.Shuffle(len(c.Outputs), func(a, b int) { c.Outputs[a], c.Outputs[b] = c.Outputs[b], c.Outputs[a] })
		rng.Shuffle(len(c.Effects), func(a, b int) { c.Effects[a], c.Effects[b] = c.Effects[b], c.Effects[a] })
		rng.Shuffle(len(c.Traits), func(a, b int) { c.Traits[a], c.Traits[b] = c.Traits[b], c.Traits[a] })
		rng.Shuffle(len(c.Failures), func(a, b int) { c.Failures[a], c.Failures[b] = c.Failures[b], c.Failures[a] })
		got, err := c.Canonical()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("iteration %d differs:\n%s\nvs\n%s", i, got, want)
		}
	}
}

func TestCanonicalIgnoresParamNames(t *testing.T) {
	a := Contract{Verb: "get", Object: "x", Inputs: []Param{{"alpha", "string"}}}
	b := Contract{Verb: "get", Object: "x", Inputs: []Param{{"beta", "string"}}}
	ca, _ := a.Canonical()
	cb, _ := b.Canonical()
	if ca != cb {
		t.Errorf("param names leaked into key:\n%s\n%s", ca, cb)
	}
}
