package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/perlcode"
	"github.com/TeamGopher/burrow/vector"
)

// runLocalPerl generates the Perl project for an example, runs check.pl,
// perl -c and the harness with the laptop's perl (5.26 or newer) and returns
// the results. It runs only the hand-written bodies under examples/, never
// untrusted code. Skips without perl.
func runLocalPerl(t *testing.T, dir, bodyFile string) (vector.Suite, []plugin.Result) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(examplesDir(), dir, bodyFile))
	if err != nil {
		t.Fatal(err)
	}
	return runLocalPerlBody(t, dir, body)
}

// runLocalPerlBody is runLocalPerl with the body text given directly.
func runLocalPerlBody(t *testing.T, dir string, body []byte) (vector.Suite, []plugin.Result) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("perl not found")
	}
	if exec.Command(perl, "-e", "exit($] >= 5.026 ? 0 : 1);").Run() != nil {
		t.Skip("perl older than 5.26")
	}
	ex := filepath.Join(examplesDir(), dir)
	var c contract.Contract
	raw, err := os.ReadFile(filepath.Join(ex, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(ex, "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	suite, err := vector.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := perlcode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	for n, b := range proj.Files {
		if err := os.WriteFile(filepath.Join(work, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stdin, err := buildStdin("local-nonce", suite)
	if err != nil {
		t.Fatal(err)
	}
	run := func(stdin []byte, args ...string) []byte {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, perl, append([]string{"-I" + work}, args...)...)
		cmd.Dir = work
		cmd.Env = []string{"HOME=" + work, "PERL_HASH_SEED=0", "PERL_PERTURB_KEYS=0"}
		cmd.Stdin = bytes.NewReader(stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("perl %v: exit %d: %s", args, ee.ExitCode(), stderr.String())
			}
			t.Fatal(err)
		}
		return stdout.Bytes()
	}
	run(nil, "check.pl")
	run(nil, "-c", "body.pl")
	out := run(stdin, "harness.pl")
	results, err := plugin.ParseResults(out, "local-nonce")
	if err != nil {
		t.Fatal(err)
	}
	return suite, results
}

// TestPerlExamplesMatchGoBehavior is the cross-language acceptance test: the
// hand-written Perl bodies pass every example vector and hash to the same
// behavior hash as the Go reference.
func TestPerlExamplesMatchGoBehavior(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			suite, results := runLocalPerl(t, tc.dir, "body.pl.txt")
			hash, fails, err := evaluate(suite, results)
			if err != nil {
				t.Fatal(err)
			}
			if len(fails) != 0 {
				t.Fatalf("failing vectors: %+v", fails)
			}
			if !strings.HasPrefix(hash, tc.prefix) {
				t.Fatalf("behavior hash %s, want prefix %s", hash, tc.prefix)
			}
		})
	}
}

func TestPerlBuggyHMACFails(t *testing.T) {
	suite, results := runLocalPerl(t, "hmac", "body_buggy.pl.txt")
	_, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) == 0 {
		t.Fatal("buggy body passed every vector")
	}
}

// TestPerlQualifiedHelperNeedsNoUse: a body that calls an allowed qualified
// helper without any use line must work, because the harness loads the
// allowed modules (with an empty import list) before it loads the body.
func TestPerlQualifiedHelperNeedsNoUse(t *testing.T) {
	body := []byte(`sub run {
    my ($key, $message, $signature) = @_;
    die fail(FAIL_INVALID_INPUT) if $key eq '';
    my $want = Digest::SHA::hmac_sha256($message, $key);
    return '' if length($want) != length($signature);
    my $diff = 0;
    $diff |= ord(substr($want, $_, 1)) ^ ord(substr($signature, $_, 1)) for 0 .. length($want) - 1;
    return $diff == 0 ? 1 : '';
}
`)
	suite, results := runLocalPerlBody(t, "hmac", body)
	hash, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) != 0 {
		t.Fatalf("failing vectors: %+v", fails)
	}
	if !strings.HasPrefix(hash, "e85f251f9958") {
		t.Fatalf("behavior hash %s, want prefix e85f251f9958", hash)
	}
}
