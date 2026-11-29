package perlcode

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// hostile bodies are harmless demonstrations of review findings: they create a
// marker file inside the test's temp dir or return something only a bypassed
// capability could produce. Each must be rejected by the Go lint and by
// check.pl, and its witness proves that, run without the lint, the capability
// is real (so the rejection matters).
type hostile struct {
	name string
	body string // MARK stands for the marker path
	// witness inspects the harness result of the unlinted body; nil means
	// the marker file must exist.
	witness func(t *testing.T, dir, out string) bool
}

func hostileBodies() []hostile {
	eeBody := func(sub string) string {
		return "sub run {\n    my ($x) = @_;\n    my $c = 'mk' . 'dir(q{MARK})';\n    (my $t = 'a') =~ " + sub + ";\n    return $x;\n}\n"
	}
	var hs []hostile
	for _, s := range []string{
		"s+a+$c+ee", "s?a?$c?ee", "s.a.$c.ee", "s:a:$c:ee", "s=a=$c=ee", "s%a%$c%ee", "s^a^$c^ee",
		"s{a}{$c}ee", "s(a)($c)ee", "s[a][$c]ee", "s/a/$c/ee", "s,a,$c,ee", "s!a!$c!ee",
		"s#a#$c#ee", "s/a/$c/ee.",
	} {
		hs = append(hs, hostile{name: "ee " + s, body: eeBody(s)})
	}
	hs = append(hs,
		hostile{name: "arrow dump", body: "use Digest::SHA;\nsub run {\n    my ($x) = @_;\n    my $d = Digest::SHA->new(256);\n    $d->dump(q{MARK});\n    return $x;\n}\n"},
		hostile{name: "qualified addfile", body: "use Digest::SHA;\nsub run {\n    my ($x) = @_;\n    my $s = Digest::SHA::new('Digest::SHA', 256);\n    Digest::SHA::addfile($s, 'body.pl');\n    return $s->hexdigest;\n}\n",
			witness: func(t *testing.T, dir, out string) bool {
				b, _ := os.ReadFile(filepath.Join(dir, "body.pl"))
				sum := sha256.Sum256(b)
				return strings.Contains(out, hex.EncodeToString(sum[:]))
			}},
		hostile{name: "glob with space", body: "sub run {\n    my ($x) = @_;\n    my $p = '*';\n    my @f = <$p >;\n    return join(',', @f);\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "harness.pl") }},
		hostile{name: "glob leading space", body: "sub run {\n    my ($x) = @_;\n    my @f = < *>;\n    return join(',', @f);\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "harness.pl") }},
		hostile{name: "apostrophe separator", body: "sub run {\n    my ($x) = @_;\n    XSLoader'load('B');\n    my $cv = B'main_cv();\n    return ref($cv);\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "B::CV") }},
		hostile{name: "glob in array ref", body: "sub run {\n    my ($x) = @_;\n    my $r = [ < * > ];\n    return join(',', @$r);\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "harness.pl") }},
		hostile{name: "glob after concat", body: "sub run {\n    my ($x) = @_;\n    my $r = '' . < * >;\n    return $r;\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, ".pl") }},
		hostile{name: "sort by name", body: "our $HIT = 0;\nsub tally { $HIT++; return $a <=> $b }\nsub run {\n    my ($x) = @_;\n    my $n = 'tally';\n    my @s = sort $n (3, 1, 2);\n    return $HIT > 0 ? 'called' : 'not';\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "called") }},
		hostile{name: "bareword class call", body: "sub helper { return 'hit' }\nsub run {\n    my ($x) = @_;\n    return main->helper();\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "hit") }},
		hostile{name: "string class call", body: "sub helper { return 'hit' }\nsub run {\n    my ($x) = @_;\n    return 'main'->helper();\n}\n",
			witness: func(t *testing.T, dir, out string) bool { return strings.Contains(out, "hit") }},
	)
	return hs
}

func TestPerlHostileRejected(t *testing.T) {
	bin := perlBin(t)
	c := echoContract("string", "string")
	dir := writeProject(t, c, echoBody)
	for _, h := range hostileBodies() {
		body := strings.ReplaceAll(h.body, "MARK", filepath.Join(dir, "marker"))
		if _, err := (Lang{}).Generate(c, []byte(body)); err == nil {
			t.Errorf("%s: the Go lint accepted the body", h.name)
		}
		writeRawBody(t, dir, body)
		if _, _, code := runPerl(t, bin, dir, "", "check.pl"); code != 97 {
			t.Errorf("%s: check.pl exit %d, want 97", h.name, code)
		}
	}
}

// TestPerlHostileWitness runs the same bodies with no lint at all: the
// capability each one reaches is real, so the rejection above is needed.
func TestPerlHostileWitness(t *testing.T) {
	bin := perlBin(t)
	c := echoContract("string", "string")
	for _, h := range hostileBodies() {
		if strings.HasPrefix(h.name, "ee ") && !strings.Contains(h.name, "ee s+a") && !strings.Contains(h.name, "ee s{a}{") {
			continue // one witness per delimiter family is enough
		}
		t.Run(h.name, func(t *testing.T) {
			dir := writeProject(t, c, echoBody)
			marker := filepath.Join(dir, "marker")
			writeRawBody(t, dir, strings.ReplaceAll(h.body, "MARK", marker))
			stdout, stderr, code := runPerl(t, bin, dir, request(vec(`"a"`)), "harness.pl")
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			ok := false
			if h.witness != nil {
				ok = h.witness(t, dir, stdout)
			} else {
				_, err := os.Stat(marker)
				ok = err == nil
			}
			if !ok {
				t.Errorf("the capability did not show (stdout %q, stderr %q)", stdout, stderr)
			}
		})
	}
}

var _ = contract.Contract{}
var _ = plugin.ErrInput
