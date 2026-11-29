package verify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/perlcode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

// perlBox runs body for example dir through the real sandbox with the perl image. script
// replaces the plug-in script when not empty (for example to skip the lint stages and so
// test the harness on its own). A nil body means the example file body.
func perlBox(t *testing.T, dir string, body []byte, bodyFile, script string) (vector.Suite, []plugin.Result, error, time.Duration) {
	t.Helper()
	needSandbox(t)
	c, suite, fileBody := loadExample(t, dir, bodyFile)
	if body == nil {
		body = fileBody
	}
	// Generate applies the Go lint, which would refuse the hostile bodies these tests need to
	// send. Generate the project from the example body and then put the test body in place of
	// the body: the stages in the container (check.pl, perl -c, the harness) are what is tested.
	proj, err := perlcode.Lang{}.Generate(c, fileBody)
	if err != nil {
		t.Fatal(err)
	}
	proj.Files["body.pl"] = []byte(perlPrologue + string(body) + "\n1;\n")
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := buildStdin(nonce, suite)
	if err != nil {
		t.Fatal(err)
	}
	spec := perlcode.Lang{}.Spec()
	if script != "" {
		spec.Script = script
	}
	start := time.Now()
	out, err := sandbox.Runner{}.RunSpec(context.Background(), spec, proj, stdin)
	d := time.Since(start)
	if err != nil {
		return suite, nil, err, d
	}
	results, err := plugin.ParseResults(out, nonce)
	if err != nil {
		return suite, nil, fmt.Errorf("parse results: %w", err), d
	}
	return suite, results, nil, d
}

// perlPrologue is what the plug-in puts in front of every body (see bodyPrologue in perlcode).
const perlPrologue = "package main;\nuse strict;\nuse warnings;\nuse utf8;\nuse BurrowTypes;\n# line 1 \"body.pl\"\n"

// perlHarnessOnly runs the harness without the lint stages (the test-only path).
const perlHarnessOnly = "exec perl -I/work harness.pl"

func TestEndToEndLangPerlExamples(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			var times []time.Duration
			for i := 0; i < 3; i++ {
				suite, results, err, d := perlBox(t, tc.dir, nil, "body.pl.txt", "")
				if err != nil {
					t.Fatal(err)
				}
				times = append(times, d)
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
			}
			t.Logf("perl %s wall times (run 1 is cold): %v", tc.dir, times)
		})
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPerlBuggyHMACFails(t *testing.T) {
	suite, results, err, _ := perlBox(t, "hmac", nil, "body_buggy.pl.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	_, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) == 0 {
		t.Fatal("buggy body passed every vector")
	}
}

// perlInject returns the hmac body with code put in front of it.
func perlInject(t *testing.T, code string) []byte {
	t.Helper()
	_, _, base := loadExample(t, "hmac", "body.pl.txt")
	return []byte(code + "\n" + string(base))
}

// A body containing print "x"; is rejected by the lint stage: exit 97 (ErrCompile) with a
// message naming print. Perl bans the output builtins, so a body cannot write at all.
func TestEndToEndLangPerlPrintRejectedByLint(t *testing.T) {
	_, _, err, _ := perlBox(t, "hmac", perlInject(t, `print "x";`), "body.pl.txt", "")
	if !errors.Is(err, sandbox.ErrCompile) {
		t.Fatalf("err %v, want ErrCompile (exit 97)", err)
	}
	// ErrCompile is the sandbox's mapping of exit 97 (plugin.CompileExit).
	if !strings.Contains(err.Error(), "name not allowed: print") {
		t.Fatalf("err %v does not name print", err)
	}
	noLeftoverContainers(t)
}

// Test-only path: the lint stages are skipped so a body that prints (and one that writes a
// forged results document to the stdout handle) meets the harness alone. The harness diverts
// output, so the genuine document stays the only thing on the real stdout.
func TestEndToEndLangPerlStdoutDiversionHarnessOnly(t *testing.T) {
	forged := `{"nonce":"forged","results":[{"output":[true]}]}`
	body := perlInject(t, "print '"+forged+"';\nprint \"noise at load\\n\";\nprintf STDOUT '%s', '"+forged+"';")
	suite, results, err, _ := perlBox(t, "hmac", body, "body.pl.txt", perlHarnessOnly)
	if err != nil {
		t.Fatalf("harness-only: %v", err)
	}
	hash, fails, err := evaluate(suite, results)
	if err != nil || len(fails) != 0 || !strings.HasPrefix(hash, "e85f251f9958") {
		t.Fatalf("hash %s fails %+v err %v", hash, fails, err)
	}
}

func TestEndToEndLangPerlRejectsBrokenBodies(t *testing.T) {
	_, _, base := loadExample(t, "hmac", "body.pl.txt")
	for _, tc := range []struct {
		name, body string
		compile    bool
	}{
		{"syntax error", "sub run {\n    my ($key, $message, $signature) = @_;\n    return (\n", true},
		{"lint: system", "system('id');\n" + string(base), true},
		{"lint: open", "open(my $fh, '>', '/work/x');\n" + string(base), true},
	} {
		_, _, err, _ := perlBox(t, "hmac", []byte(tc.body), "body.pl.txt", "")
		if err == nil {
			t.Fatalf("%s: no error", tc.name)
		}
		if tc.compile != errors.Is(err, sandbox.ErrCompile) {
			t.Errorf("%s: err = %v, compile error = %v, want %v", tc.name, err, errors.Is(err, sandbox.ErrCompile), tc.compile)
		}
	}
	noLeftoverContainers(t)
}

// perlProbe runs arbitrary Perl (not the generated harness, so the body lint does not apply)
// in the perl image with the plug-in's real run settings (environment, limits, mounts).
func perlProbe(t *testing.T, timeout time.Duration, src string) (string, error) {
	t.Helper()
	needSandbox(t)
	spec := perlcode.Lang{}.Spec()
	spec.Script = "exec perl probe.pl"
	p := plugin.Project{Files: map[string][]byte{"probe.pl": []byte(src)}}
	out, err := sandbox.Runner{Timeout: timeout}.RunSpec(context.Background(), spec, p, nil)
	return string(out), err
}

func TestEndToEndLangPerlNoNetwork(t *testing.T) {
	out, err := perlProbe(t, 40*time.Second, `use strict; use warnings; use IO::Socket::INET;
for my $host ('1.1.1.1', '169.254.169.254') {
    my $s = IO::Socket::INET->new(PeerAddr => $host, PeerPort => 80, Timeout => 3);
    print $s ? "connected $host\n" : "blocked $host\n";
}
`)
	if err != nil || out != "blocked 1.1.1.1\nblocked 169.254.169.254\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

// The root filesystem is mounted read-only (read from /proc/mounts, as file permissions alone
// would also deny uid 65534) and the world-writable directories are RAM-backed tmpfs mounts.
func TestEndToEndLangPerlReadOnlyRoot(t *testing.T) {
	out, err := perlProbe(t, 40*time.Second, `use strict; use warnings;
my %m;
open(my $fh, '<', '/proc/mounts') or die;
while (my $l = <$fh>) { my @f = split / /, $l; $m{$f[1]} = [$f[2], $f[3]]; }
close $fh;
print 'root ro ', (grep { $_ eq 'ro' } split /,/, $m{'/'}[1]) ? 'True' : 'False', "\n";
for my $p ('/etc/x', '/usr/x', '/work/x', '/x') {
    if (open(my $h, '>', $p)) { print "wrote $p\n"; close $h } else { print "denied $p\n" }
}
sub fstype {
    my $best = '/';
    for my $k (keys %m) {
        next unless $_[0] eq $k || index($_[0], $k eq '/' ? '/' : "$k/") == 0;
        $best = $k if length($k) >= length($best);
    }
    return $m{$best}[0];
}
for my $d ('/tmp', '/var/tmp', '/dev/shm', '/run/lock') {
    open(my $h, '>', "$d/ok") or die "$d: $!";
    close $h;
    print "tmpfs $d ", fstype($d), "\n";
}
`)
	want := "root ro True\n" +
		"denied /etc/x\ndenied /usr/x\ndenied /work/x\ndenied /x\n" +
		"tmpfs /tmp tmpfs\ntmpfs /var/tmp tmpfs\ntmpfs /dev/shm tmpfs\ntmpfs /run/lock tmpfs\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v, want %q", out, err, want)
	}
}

func TestEndToEndLangPerlMemoryHogKilled(t *testing.T) {
	out, err := perlProbe(t, 40*time.Second, `my $s = 'x' x (2 << 30); print 'survived ', length($s), "\n";`+"\n")
	if err == nil || strings.Contains(out, "survived") {
		t.Fatalf("memory hog survived: out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPerlForkBombContained(t *testing.T) {
	out, err := perlProbe(t, 40*time.Second, `use strict; use warnings;
my ($failed, @kids) = (0);
for (1 .. 1000) {
    my $pid = fork();
    if (!defined $pid) { $failed++; next }
    if ($pid == 0) { sleep 3; exit 0 }
    push @kids, $pid;
}
kill 'KILL', @kids;
waitpid($_, 0) for @kids;
print 'limited ', $failed > 0 ? 'True' : 'False', "\n";
`)
	if err != nil || out != "limited True\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPerlTimeout(t *testing.T) {
	start := time.Now()
	_, err := perlProbe(t, 6*time.Second, "sleep 60;\n")
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("timeout took %v, the 60 s sleep was not cut short", d)
	}
	noLeftoverContainers(t)
}

// The stored path: a Go reference verified first, then the Perl body must reproduce its
// behavior hash; the buggy body is stored as a candidate and never served.
func TestEndToEndLangPerlVerifyStore(t *testing.T) {
	st, _, hash := e2eStore(t)
	ctx := context.Background()
	goOut, err := Verify(ctx, st, sandbox.Runner{}, hash, readExample(t, "body.go.txt"))
	if err != nil {
		t.Fatalf("verify go reference: %v", err)
	}
	pl := readExample(t, "body.pl.txt")
	out, err := VerifyLang(ctx, st, sandbox.Runner{}, perlcode.Lang{}, hash, pl, Options{ExpectBehavior: goOut.BehaviorHash})
	if err != nil || out.Status != "verified" || out.Version != 1 || out.BehaviorHash != goOut.BehaviorHash {
		t.Fatalf("perl outcome %+v err %v", out, err)
	}
	out, err = VerifyLang(ctx, st, sandbox.Runner{}, perlcode.Lang{}, hash, readExample(t, "body_buggy.pl.txt"), Options{ExpectBehavior: goOut.BehaviorHash})
	var f *Failures
	if !errors.As(err, &f) || out.Status != "candidate" || out.Version != 2 {
		t.Fatalf("buggy outcome %+v err %v", out, err)
	}
	r, err := st.VerifiedBody(ctx, hash, "perl")
	if err != nil || r.Version != 1 || r.Body != string(pl) {
		t.Fatalf("served perl = %+v, %v", r, err)
	}
}
