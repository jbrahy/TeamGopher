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
	"github.com/TeamGopher/burrow/plugin/phpcode"
	"github.com/TeamGopher/burrow/vector"
)

// runLocalPHP generates the PHP project for an example, runs php -l, check.php
// and the harness with the laptop's php (8.1 or newer) and returns the results.
// It runs only the hand-written bodies under examples/, never untrusted code.
// Skips without php.
func runLocalPHP(t *testing.T, dir, bodyFile string) (vector.Suite, []plugin.Result) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("php not found")
	}
	if exec.Command(php, "-n", "-r", "exit(PHP_VERSION_ID >= 80100 && function_exists('token_get_all') ? 0 : 1);").Run() != nil {
		t.Skip("php older than 8.1 or without the tokenizer")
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
	body, err := os.ReadFile(filepath.Join(ex, bodyFile))
	if err != nil {
		t.Fatal(err)
	}
	proj, err := phpcode.Lang{}.Generate(c, body)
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
		cmd := exec.CommandContext(ctx, php, append([]string{"-n"}, args...)...)
		cmd.Dir = work
		cmd.Env = []string{"HOME=" + work}
		cmd.Stdin = bytes.NewReader(stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("php %v: exit %d: %s", args, ee.ExitCode(), stderr.String())
			}
			t.Fatal(err)
		}
		return stdout.Bytes()
	}
	run(nil, "-l", "body.php")
	run(nil, "check.php")
	out := run(stdin, "-d", "display_errors=stderr", "-d", "log_errors=0", "-d", "zend.assertions=-1", "harness.php")
	results, err := plugin.ParseResults(out, "local-nonce")
	if err != nil {
		t.Fatal(err)
	}
	return suite, results
}

// TestPHPExamplesMatchGoBehavior is the cross-language acceptance test: the
// hand-written PHP bodies pass every example vector and hash to the same
// behavior hash as the Go reference.
func TestPHPExamplesMatchGoBehavior(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			suite, results := runLocalPHP(t, tc.dir, "body.php.txt")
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

func TestPHPBuggyHMACFails(t *testing.T) {
	suite, results := runLocalPHP(t, "hmac", "body_buggy.php.txt")
	_, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) == 0 {
		t.Fatal("buggy body passed every vector")
	}
}
