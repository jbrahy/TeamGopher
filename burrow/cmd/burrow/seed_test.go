package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/seed"
)

const seedPath = "text/words/count"

// seedRoot copies the seed package's good fixture into a temp library root
// with an empty ledger and returns the root.
func seedRoot(t *testing.T) string {
	t.Helper()
	src := filepath.Join("..", "..", "seed", "testdata", "good")
	root := t.TempDir()
	for _, rel := range []string{"catalog.json", seedPath + "/contract.json", seedPath + "/vectors.json", seedPath + "/body.go.txt", seedPath + "/mutant.go.txt"} {
		b, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		writeSeedFile(t, filepath.Join(root, filepath.FromSlash(rel)), b)
	}
	writeProof(t, root, seedPath, "")
	return root
}

// proofLines are the ledger lines of a proven entry: implemented, then
// local_pass and mutant_killed carrying the entry's digest (or sha when set).
func proofLines(t *testing.T, root, path, sha string) string {
	t.Helper()
	if sha == "" {
		cat, err := seed.LoadCatalog(filepath.Join(root, "catalog.json"))
		if err != nil {
			t.Fatal(err)
		}
		es, err := seed.LoadEntries(root, cat, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			if e.Path == path {
				sha = seed.EntryDigest(e)
			}
		}
	}
	l := `{"time":"%s","path":"%s","batch":1,"event":"%s","role":"%s","model":"%s","verdict":"","reason":""%s}` + "\n"
	sh := fmt.Sprintf(`,"sha256":"%s"`, sha)
	return fmt.Sprintf(l, "2026-10-25T10:00:00Z", path, "implemented", "implementer", "sonnet", "") +
		fmt.Sprintf(l, "2026-10-25T11:00:00Z", path, "local_pass", "controller", "none", sh) +
		fmt.Sprintf(l, "2026-10-25T11:00:00Z", path, "mutant_killed", "controller", "none", sh)
}

// writeProof replaces the ledger with a valid proof for path.
func writeProof(t *testing.T, root, path, sha string) {
	t.Helper()
	writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), []byte(proofLines(t, root, path, sha)))
}

func writeSeedFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func runSeed(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(append([]string{"seed"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func goodKey(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(seedPath), "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := loadContract(filepath.Join(root, filepath.FromSlash(seedPath), "contract.json"))
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	return k.String()
}

func TestSeedCheckOK(t *testing.T) {
	root := seedRoot(t)
	code, out, errs := runSeed("--check", "--complete", root)
	want := "ok " + goodKey(t, root) + "\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d out %q err %q, want out %q", code, out, errs, want)
	}
	if !strings.HasPrefix(want, "ok "+seedPath+"@") || len(want) != len("ok "+seedPath+"@")+12+1 {
		t.Fatalf("key line shape: %q", want)
	}
}

func TestSeedCheckFail(t *testing.T) {
	root := seedRoot(t)
	p := filepath.Join(root, filepath.FromSlash(seedPath), "contract.json")
	b, _ := os.ReadFile(p)
	writeSeedFile(t, p, bytes.Replace(b, []byte(`"int64"`), []byte(`"string"`), 1))
	code, out, _ := runSeed("--check", root)
	if code != 1 || !strings.HasPrefix(out, "fail "+seedPath+": ") || strings.Count(out, "\n") != 1 {
		t.Fatalf("exit %d out %q", code, out)
	}
}

func TestSeedCheckCatalogAndLedgerFail(t *testing.T) {
	root := seedRoot(t)
	writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), []byte("not json\n"))
	code, out, _ := runSeed("--check", root)
	if code != 1 || !strings.Contains(out, "fail ledger: ") {
		t.Fatalf("exit %d out %q", code, out)
	}
	root = seedRoot(t)
	p := filepath.Join(root, "catalog.json")
	b, _ := os.ReadFile(p)
	writeSeedFile(t, p, bytes.Replace(b, []byte(`"Count"`), []byte(`"Frobnicate"`), 1))
	code, out, _ = runSeed("--check", root)
	if code != 1 || !strings.Contains(out, "fail catalog: ") {
		t.Fatalf("exit %d out %q", code, out)
	}
	code, _, errs := runSeed("--check", t.TempDir())
	if code != 1 || errs == "" {
		t.Fatalf("missing catalog: exit %d err %q", code, errs)
	}
}

func TestSeedCheckIncomplete(t *testing.T) {
	root := seedRoot(t)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(seedPath), "mutant.go.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(seedPath), "body.go.txt")); err != nil {
		t.Fatal(err)
	}
	want := "incomplete " + seedPath + " missing body.go.txt mutant.go.txt\n"
	code, out, _ := runSeed("--check", root)
	if code != 0 || out != want {
		t.Fatalf("exit %d out %q, want %q", code, out, want)
	}
	code, out, _ = runSeed("--check", "--complete", root)
	if code != 1 || out != want {
		t.Fatalf("with --complete: exit %d out %q", code, out)
	}
}

func TestSeedCheckVectorsDir(t *testing.T) {
	root := seedRoot(t)
	vp := filepath.Join(root, filepath.FromSlash(seedPath), "vectors.json")
	b, _ := os.ReadFile(vp)
	if err := os.Remove(vp); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runSeed("--check", "--complete", root)
	if code != 1 || !strings.Contains(out, "missing vectors.json") {
		t.Fatalf("without staging: exit %d out %q", code, out)
	}
	stage := t.TempDir()
	writeSeedFile(t, filepath.Join(stage, filepath.FromSlash(seedPath), "vectors.json"), b)
	code, out, errs := runSeed("--check", "--complete", "--vectors-dir", stage, root)
	if code != 0 || out != "ok "+goodKey(t, root)+"\n" {
		t.Fatalf("with staging: exit %d out %q err %q", code, out, errs)
	}
}

func TestSeedConventions(t *testing.T) {
	root := seedRoot(t)
	dir := filepath.Join(root, filepath.FromSlash(seedPath))
	c, err := loadContract(filepath.Join(dir, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := gocode.GeneratedConventions(c)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs := runSeed("--conventions", dir)
	if code != 0 || out != want {
		t.Fatalf("exit %d err %q, output differs from GeneratedConventions", code, errs)
	}
	if code, out, _ := runSeed("--conventions", t.TempDir()); code != 1 || out != "" {
		t.Fatalf("missing contract: exit %d out %q", code, out)
	}
	bad := t.TempDir()
	writeSeedFile(t, filepath.Join(bad, "contract.json"), []byte(`{"verb":"x"}`))
	if code, out, _ := runSeed("--conventions", bad); code != 1 || out != "" {
		t.Fatalf("invalid contract: exit %d out %q", code, out)
	}
}

const (
	vecMarker  = "VECTORMARKER_7c41"
	bodyMarker = "BODYMARKER_19ab"
	mutMarker  = "MUTANTMARKER_55e0"
)

func markedRoot(t *testing.T) string {
	t.Helper()
	root := seedRoot(t)
	dir := filepath.Join(root, filepath.FromSlash(seedPath))
	for name, m := range map[string]string{"vectors.json": vecMarker, "body.go.txt": bodyMarker, "mutant.go.txt": mutMarker} {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		writeSeedFile(t, filepath.Join(dir, name), append(b, []byte("\n"+m+"\n")...))
	}
	return root
}

func TestSeedBriefImplementerHasNoVectors(t *testing.T) {
	root := markedRoot(t)
	// The command must not even open vectors.json for this role.
	if err := os.Chmod(filepath.Join(root, filepath.FromSlash(seedPath), "vectors.json"), 0); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runSeed("--brief", "implementer", root, seedPath)
	if code != 0 {
		t.Fatalf("exit %d err %q", code, errs)
	}
	for _, m := range []string{vecMarker, bodyMarker, mutMarker} {
		if strings.Contains(out, m) {
			t.Fatalf("implementer brief contains %s", m)
		}
	}
	c, _ := loadContract(filepath.Join(root, filepath.FromSlash(seedPath), "contract.json"))
	conv, _ := gocode.GeneratedConventions(c)
	cat, _ := seed.LoadCatalog(filepath.Join(root, "catalog.json"))
	for _, want := range []string{conv, cat.Functions[0].Spec, `"object": "Text.Words"`, "body.go.txt", "mutant.go.txt", "vectors.json"} {
		if !strings.Contains(out, want) {
			t.Fatalf("implementer brief lacks %q", want)
		}
	}
}

func TestSeedBriefAuthorHasNoBody(t *testing.T) {
	root := markedRoot(t)
	for _, name := range []string{"body.go.txt", "mutant.go.txt", "vectors.json", "contract.json"} {
		if err := os.Chmod(filepath.Join(root, filepath.FromSlash(seedPath), name), 0); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errs := runSeed("--brief", "author", root, seedPath)
	if code != 0 {
		t.Fatalf("exit %d err %q", code, errs)
	}
	for _, m := range []string{vecMarker, bodyMarker, mutMarker} {
		if strings.Contains(out, m) {
			t.Fatalf("author brief contains %s", m)
		}
	}
	cat, _ := seed.LoadCatalog(filepath.Join(root, "catalog.json"))
	for _, want := range []string{cat.Functions[0].Spec, seedPath, "Naming scheme", "Vector rules", "Allocate", "Base64URL", ".superpowers/sdd/2026-10-25-phase-4f-library-seeding/staging/" + seedPath + "/vectors.json", `"object": "Text.Words"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("author brief lacks %q", want)
		}
	}
}

func writeFailing(t *testing.T, content string) {
	t.Helper()
	writeSeedFile(t, filepath.Join(filepath.FromSlash(seedStaging), filepath.FromSlash(seedPath), "failing.txt"), []byte(content))
}

func TestSeedBriefAdjudicatorHasEverything(t *testing.T) {
	root := markedRoot(t)
	t.Chdir(t.TempDir())
	writeFailing(t, "FAILMARKER_3d vector \"x\" expected 1 got 2\n")
	code, out, errs := runSeed("--brief", "adjudicator", root, seedPath)
	if code != 0 {
		t.Fatalf("exit %d err %q", code, errs)
	}
	for _, m := range []string{vecMarker, bodyMarker, mutMarker, "FAILMARKER_3d"} {
		if !strings.Contains(out, m) {
			t.Fatalf("adjudicator brief lacks %s", m)
		}
	}
	if strings.Contains(out, "(none given)") {
		t.Fatal("placeholder rendered")
	}
}

func TestSeedBriefAdjudicatorRefusesWithoutFailing(t *testing.T) {
	root := markedRoot(t)
	t.Chdir(t.TempDir())
	code, out, errs := runSeed("--brief", "adjudicator", root, seedPath)
	if code != 1 || out != "" || !strings.Contains(errs, "failing.txt") {
		t.Fatalf("missing file: exit %d out %q err %q", code, out, errs)
	}
	writeFailing(t, " \n\t\n")
	code, out, errs = runSeed("--brief", "adjudicator", root, seedPath)
	if code != 1 || out != "" || !strings.Contains(errs, "is empty") {
		t.Fatalf("blank file: exit %d out %q err %q", code, out, errs)
	}
}

func TestSeedBriefRowHasNoAuthoringMetadata(t *testing.T) {
	root := seedRoot(t)
	code, out, errs := runSeed("--brief", "author", root, seedPath)
	if code != 0 {
		t.Fatalf("exit %d err %q", code, errs)
	}
	for _, k := range []string{`"tier"`, `"calibration"`, `"batch"`, `"dropped"`} {
		if strings.Contains(out, k) {
			t.Fatalf("author brief shows %s", k)
		}
	}
	for _, k := range []string{`"path"`, `"verb"`, `"object"`, `"inputs"`, `"outputs"`, `"failures"`, `"spec"`} {
		if !strings.Contains(out, k) {
			t.Fatalf("author brief lacks %s", k)
		}
	}
}

func TestSeedBriefErrors(t *testing.T) {
	root := seedRoot(t)
	if code, _, errs := runSeed("--brief", "implementer", root, "no/such/path"); code != 1 || !strings.Contains(errs, "no/such/path") {
		t.Fatalf("unknown path: exit %d err %q", code, errs)
	}
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(seedPath), "contract.json")); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runSeed("--brief", "implementer", root, seedPath); code != 1 {
		t.Fatalf("missing contract: exit %d", code)
	}
	if code, _, _ := runSeed("--brief", "adjudicator", root, seedPath); code != 1 {
		t.Fatalf("adjudicator without contract: exit %d", code)
	}
}

func TestSeedArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"seed", "--check", "r"}, true},
		{[]string{"seed", "--check", "--complete", "r"}, true},
		{[]string{"seed", "--check", "--vectors-dir", "d", "r"}, true},
		{[]string{"seed", "--check", "--complete", "--vectors-dir", "d", "r"}, true},
		{[]string{"seed", "--check", "--vectors-dir", "d", "--complete", "r"}, true},
		{[]string{"seed", "--check"}, false},
		{[]string{"seed", "--check", "--vectors-dir", "r"}, false},
		{[]string{"seed", "--check", "--complete", "--complete", "r"}, false},
		{[]string{"seed", "--check", "a", "b"}, false},
		{[]string{"seed", "--conventions", "d"}, true},
		{[]string{"seed", "--conventions"}, false},
		{[]string{"seed", "--conventions", "a", "b"}, false},
		{[]string{"seed", "--brief", "author", "r", "p"}, true},
		{[]string{"seed", "--brief", "implementer", "r", "p", "q"}, true},
		{[]string{"seed", "--brief", "adjudicator", "r", "p"}, true},
		{[]string{"seed", "--brief", "author", "r"}, false},
		{[]string{"seed", "--brief", "reviewer", "r", "p"}, false},
		{[]string{"seed"}, false},
		{[]string{"seed", "r"}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	if code, _, errs := runSeed(); code != 2 || !strings.Contains(errs, "  seed --check") {
		t.Fatalf("usage: exit %d err %q", code, errs)
	}
}

// TestRealLibraryIncomplete: every catalog row is either complete (ok) or still incomplete; none may fail.
func TestRealLibraryIncomplete(t *testing.T) {
	code, out, errs := runSeed("--check", filepath.Join("..", "..", "library"))
	if code != 0 {
		t.Fatalf("exit %d err %q out %.300s", code, errs, out)
	}
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(l, "incomplete ") && !strings.HasPrefix(l, "ok ") {
			t.Fatalf("unexpected line %q", l)
		}
		n++
	}
	if n != 338 {
		t.Fatalf("%d lines, want 338", n)
	}
}
