package contract

import (
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

var updateKeys = flag.Bool("update-keys", false, "rewrite testdata/keys_golden.json")

// Every contract under library/ and examples/ keeps the intent key it had before Phase 4i (the empty record), so no
// stored function is orphaned by a grammar change. The golden file was made from the code before that change; change
// it only on purpose, and a changed key is a migration problem, not a test problem.
func TestKeysGolden(t *testing.T) {
	got := map[string]string{}
	for _, root := range []string{filepath.Join("..", "library"), filepath.Join("..", "examples")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() != "contract.json" {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			c, err := Load(f)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				return nil
			}
			k, err := c.Key()
			if err != nil {
				t.Errorf("%s: %v", path, err)
				return nil
			}
			rel, _ := filepath.Rel("..", path)
			got[filepath.ToSlash(rel)] = k.Hash
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	golden := filepath.Join("testdata", "keys_golden.json")
	if *updateKeys {
		b, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(golden, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update-keys once, on code that has not changed the grammar)", err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) < 12 {
		t.Fatalf("only %d contracts found: the walk did not work", len(got))
	}
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if got[n] != want[n] {
			t.Errorf("%s: key %q, golden %q", n, got[n], want[n])
		}
	}
	for n := range got {
		if _, ok := want[n]; !ok {
			t.Errorf("%s has no golden key: add it on purpose with -update-keys", n)
		}
	}
}
