package seed

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckRejectsPackageVar(t *testing.T) {
	hostile := map[string]string{
		"global builder": "package main\n\nimport \"strings\"\n\nvar sb strings.Builder\n\nfunc Run(in In) (Out, error) {\n\tsb.WriteString(in.Text)\n\treturn Out{R0: int64(sb.Len())}, nil\n}\n",
		"alias array":    "package main\n\nvar counter [1]int64\n\nfunc Run(in In) (Out, error) {\n\tc := &counter\n\tc[0]++\n\treturn Out{R0: c[0]}, nil\n}\n",
		"getter":         "package main\n\nvar calls = &struct{ n int64 }{}\n\nfunc tally() *struct{ n int64 } { return calls }\n\nfunc Run(in In) (Out, error) {\n\tt := tally()\n\tt.n++\n\treturn Out{R0: t.n}, nil\n}\n",
		"append":         "package main\n\nvar seen []string\n\nfunc Run(in In) (Out, error) {\n\tseen = append(seen, in.Text)\n\treturn Out{R0: int64(len(seen))}, nil\n}\n",
		"blank":          "package main\n\nvar _ = 1\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n",
		"grouped":        "package main\n\nvar (\n\ta = 1\n\tb = 2\n)\n\nfunc Run(in In) (Out, error) { return Out{R0: int64(a + b)}, nil }\n",
	}
	for name, src := range hostile {
		for _, file := range []string{"body", "mutant"} {
			e := good(t)
			if file == "body" {
				e.Body = []byte(src)
			} else {
				e.Mutant = []byte(src)
			}
			errs := Check(e, true)
			mustFail(t, errs, file+": line ")
			mustFail(t, errs, "package-level var")
			_ = name
		}
	}
	// const, type and func stay allowed.
	e := good(t)
	e.Body = []byte("package main\n\nconst k = 2\n\ntype pair struct{ a, b int64 }\n\nfunc helper(p pair) int64 { return p.a * k }\n\nfunc Run(in In) (Out, error) {\n\tvar n int64\n\tn = helper(pair{1, 2})\n\treturn Out{R0: n}, nil\n}\n")
	e.Mutant = []byte(strings.Replace(string(e.Body), "pair{1, 2}", "pair{1, 3}", 1))
	for _, err := range Check(e, true) {
		if strings.Contains(err.Error(), "package-level var") {
			t.Errorf("allowed constructs rejected: %v", err)
		}
	}
}

func TestExistingBodiesHaveNoPackageVar(t *testing.T) {
	var files []string
	for _, g := range []string{"../examples/*/body*.txt", "../examples/*/body*.go", "../library/*/*/*/body.go.txt", "../library/*/*/*/mutant.go.txt"} {
		m, _ := filepath.Glob(g)
		files = append(files, m...)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if msgs := packageVars(b); len(msgs) > 0 {
			t.Errorf("%s: %v", f, msgs)
		}
	}
	if len(files) == 0 {
		t.Log("no example or library bodies found")
	}
}

func digestOf(parts ...[]byte) string {
	names := []string{"contract.json", "vectors.json", "body.go.txt", "mutant.go.txt"}
	var b strings.Builder
	for i, p := range parts {
		s := sha256.Sum256(p)
		fmt.Fprintf(&b, "%s %s\n", names[i], hex.EncodeToString(s[:]))
	}
	s := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(s[:])
}

func TestEntryDigest(t *testing.T) {
	e := good(t)
	want := digestOf(e.Contract, e.Vectors, e.Body, e.Mutant)
	if got := EntryDigest(e); got != want {
		t.Fatalf("digest %s, want %s", got, want)
	}
	for name, mut := range map[string]func(*Entry){
		"contract": func(e *Entry) { e.Contract = append([]byte(nil), append(e.Contract, ' ')...) },
		"vectors":  func(e *Entry) { e.Vectors = append([]byte(nil), append(e.Vectors, ' ')...) },
		"body":     func(e *Entry) { e.Body = append([]byte(nil), append(e.Body, ' ')...) },
		"mutant":   func(e *Entry) { e.Mutant = append([]byte(nil), append(e.Mutant, ' ')...) },
	} {
		x := good(t)
		mut(&x)
		if EntryDigest(x) == want {
			t.Errorf("digest ignores %s", name)
		}
	}
}

func ev(time, event string, sha string) LedgerLine {
	return LedgerLine{Time: time, Path: "p/q", Batch: 1, Event: event, Role: "controller", Model: "none", SHA256: sha}
}

func TestCheckProof(t *testing.T) {
	h := strings.Repeat("a", 64)
	old := strings.Repeat("b", 64)
	T1, T2, T3 := "2026-10-25T10:00:00Z", "2026-10-25T11:00:00Z", "2026-10-25T12:00:00Z"
	other := func(l LedgerLine) LedgerLine { l.Path = "other/path"; return l }
	for _, tc := range []struct {
		name  string
		lines []LedgerLine
		want  string // substring of the error, "" for ok
	}{
		{"ok", []LedgerLine{ev(T1, "implemented", ""), ev(T2, "local_pass", h), ev(T2, "mutant_killed", h)}, ""},
		{"ok after adjudicated", []LedgerLine{ev(T1, "implemented", ""), ev(T1, "local_pass", old), ev(T2, "adjudicated", ""), ev(T3, "local_pass", h), ev(T3, "mutant_killed", h)}, ""},
		{"no lines", nil, "no local_pass"},
		{"missing mutant_killed", []LedgerLine{ev(T1, "implemented", ""), ev(T2, "local_pass", h)}, "mutant_killed"},
		{"missing local_pass", []LedgerLine{ev(T1, "implemented", ""), ev(T2, "mutant_killed", h)}, "local_pass"},
		{"stale hash", []LedgerLine{ev(T1, "implemented", ""), ev(T2, "local_pass", old), ev(T2, "mutant_killed", old)}, "stale"},
		{"old line without sha", []LedgerLine{ev(T1, "implemented", ""), ev(T2, "local_pass", ""), ev(T2, "mutant_killed", "")}, "stale"},
		{"older than implemented", []LedgerLine{ev(T1, "local_pass", h), ev(T1, "mutant_killed", h), ev(T2, "implemented", "")}, "no local_pass"},
		{"older than adjudicated", []LedgerLine{ev(T1, "implemented", ""), ev(T2, "local_pass", h), ev(T2, "mutant_killed", h), ev(T3, "adjudicated", "")}, "no local_pass"},
		{"same second, proof before implemented", []LedgerLine{ev(T2, "local_pass", h), ev(T2, "mutant_killed", h), ev(T2, "implemented", "")}, "no local_pass"},
		{"earlier time but later position", []LedgerLine{ev(T2, "implemented", ""), ev(T1, "local_pass", h), ev(T1, "mutant_killed", h)}, "no local_pass"},
		{"proof of another path", []LedgerLine{ev(T1, "implemented", ""), other(ev(T2, "local_pass", h)), other(ev(T2, "mutant_killed", h))}, "no local_pass"},
		{"never implemented", []LedgerLine{ev(T2, "local_pass", h), ev(T2, "mutant_killed", h)}, ""},
	} {
		err := CheckProof(tc.lines, "p/q", h)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestLedgerSHA256Field(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ledger.jsonl")
	line := `{"time":"2026-10-25T10:00:00Z","path":"p","batch":1,"event":"local_pass","role":"controller","model":"none","verdict":"","reason":"","sha256":"%s"}` + "\n"
	if err := os.WriteFile(p, []byte(fmt.Sprintf(line, strings.Repeat("a", 64))), 0o644); err != nil {
		t.Fatal(err)
	}
	if errs := CheckLedger(p); len(errs) != 0 {
		t.Fatalf("good sha256 line: %v", errs)
	}
	ls, err := ReadLedger(p)
	if err != nil || len(ls) != 1 || ls[0].SHA256 != strings.Repeat("a", 64) {
		t.Fatalf("ReadLedger: %v %v", ls, err)
	}
	if err := os.WriteFile(p, []byte(fmt.Sprintf(line, "XYZ")), 0o644); err != nil {
		t.Fatal(err)
	}
	mustFail(t, CheckLedger(p), "sha256")
}
