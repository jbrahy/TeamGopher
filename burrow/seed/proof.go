package seed

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
)

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// EntryDigest is the content hash a ledger proof binds to. It is the sha256 of
// four text lines, "<file> <sha256 hex of the file>\n", for contract.json,
// vectors.json, body.go.txt and mutant.go.txt in that order (a missing file
// hashes as empty).
func EntryDigest(e Entry) string {
	var b strings.Builder
	for _, f := range []struct {
		name string
		data []byte
	}{{"contract.json", e.Contract}, {"vectors.json", e.Vectors}, {"body.go.txt", e.Body}, {"mutant.go.txt", e.Mutant}} {
		s := sha256.Sum256(f.data)
		fmt.Fprintf(&b, "%s %s\n", f.name, hex.EncodeToString(s[:]))
	}
	s := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(s[:])
}

// ReadLedger decodes every line of a ledger file strictly.
func ReadLedger(path string) ([]LedgerLine, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	defer f.Close()
	var out []LedgerLine
	sc := bufio.NewScanner(io.LimitReader(f, 16*maxFileBytes))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(sc.Text()))
		dec.DisallowUnknownFields()
		var l LedgerLine
		if err := dec.Decode(&l); err != nil {
			return nil, fmt.Errorf("ledger line %d: %v", n, err)
		}
		out = append(out, l)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	return out, nil
}

// CheckProof reports whether the ledger proves local verification of the
// entry at path whose files hash to digest: a local_pass and a mutant_killed
// line for the path, after the last implemented or adjudicated line (later in
// the file and not earlier in time), carrying digest as their sha256. A proof
// whose sha256 differs is stale: the files changed after the check.
func CheckProof(lines []LedgerLine, path, digest string) error {
	boundary := -1
	var boundaryTime time.Time
	for i, l := range lines {
		if l.Path != path || (l.Event != "implemented" && l.Event != "adjudicated") {
			continue
		}
		t, err := time.Parse(time.RFC3339, l.Time)
		if err != nil {
			return fmt.Errorf("ledger line for %s has a bad time", path)
		}
		if boundary < 0 || !t.Before(boundaryTime) {
			boundaryTime = t
		}
		boundary = i
	}
	for _, event := range []string{"local_pass", "mutant_killed"} {
		fresh, current := false, false
		for i, l := range lines {
			if l.Path != path || l.Event != event || i <= boundary {
				continue
			}
			if t, err := time.Parse(time.RFC3339, l.Time); err != nil || t.Before(boundaryTime) {
				continue
			}
			fresh = true
			if l.SHA256 == digest {
				current = true
			}
		}
		switch {
		case !fresh:
			return fmt.Errorf("no %s line after the last implemented or adjudicated event", event)
		case !current:
			return fmt.Errorf("%s proof is stale: the entry files changed since its sha256 was recorded", event)
		}
	}
	return nil
}

// packageVars returns "line N" for every package-level var declaration in a
// Go source (single, grouped or blank). An unparsable source returns nil: the
// lint reports parse errors.
func packageVars(src []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "body.go", src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range file.Decls {
		if gen, ok := d.(*ast.GenDecl); ok && gen.Tok == token.VAR {
			out = append(out, fmt.Sprintf("line %d", fset.Position(gen.Pos()).Line))
		}
	}
	return out
}
