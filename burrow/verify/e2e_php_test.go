package verify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/phpcode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

const phpIni = "/usr/local/etc/php/burrow.ini"

// phpBox runs body for example dir through the real sandbox with the php image. script
// replaces the plug-in script when not empty (for example to skip the lint stage and so
// test the harness and the ini on their own). It returns the suite, the parsed results,
// the run error and the wall time. A nil body means the example file body.
func phpBox(t *testing.T, dir string, body []byte, bodyFile, script string) (vector.Suite, []plugin.Result, error, time.Duration) {
	t.Helper()
	needSandbox(t)
	c, suite, fileBody := loadExample(t, dir, bodyFile)
	if body == nil {
		body = fileBody
	}
	// Generate applies the Go lint, which would refuse the hostile bodies these tests need to
	// send. Generate the project from the example body and then put the test body in its place:
	// the container's own stages (php -l, check.php, the harness, burrow.ini) are what is tested.
	proj, err := phpcode.Lang{}.Generate(c, fileBody)
	if err != nil {
		t.Fatal(err)
	}
	proj.Files["body.php"] = body
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := buildStdin(nonce, suite)
	if err != nil {
		t.Fatal(err)
	}
	spec := phpcode.Lang{}.Spec()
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
		// Two documents on stdout (a forged one written to the STDOUT constant, then the genuine one) fail here.
		return suite, nil, fmt.Errorf("parse results: %w", err), d
	}
	return suite, results, nil, d
}

// phpHarnessOnly runs the harness with the real ini but without the php -l and check.php stages.
const phpHarnessOnly = "exec php -n -c " + phpIni + " harness.php"

func TestEndToEndLangPHPExamples(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			var times []time.Duration
			for i := 0; i < 3; i++ {
				suite, results, err, d := phpBox(t, tc.dir, nil, "body.php.txt", "")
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
			t.Logf("php %s wall times (run 1 is cold): %v", tc.dir, times)
		})
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPHPBuggyHMACFails(t *testing.T) {
	suite, results, err, _ := phpBox(t, "hmac", nil, "body_buggy.php.txt", "")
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

// phpInject returns the hmac body with code inserted right after the opening tag.
func phpInject(t *testing.T, code string) []byte {
	t.Helper()
	_, _, base := loadExample(t, "hmac", "body.php.txt")
	s := string(base)
	if !strings.HasPrefix(s, "<?php\n") {
		t.Fatal("example body changed: it no longer starts with <?php")
	}
	return []byte("<?php\n" + code + "\n" + strings.TrimPrefix(s, "<?php\n"))
}

// A body that echoes, prints and writes a forged results document straight to the output,
// at load time and in run. The script skips the lint stage so the harness is tested on its
// own: output buffering sends everything the body prints to stderr and the genuine document,
// written to the handle the harness saved, is the only thing on stdout.
func TestEndToEndLangPHPPrintingBodyDoesNotCorruptResults(t *testing.T) {
	forgedDoc := `{"nonce":"forged","results":[{"output":[true]}]}`
	body := phpInject(t, "echo '"+forgedDoc+"';\nprint \"noise at load\\n\";\n"+
		"register_shutdown_function(function () { echo '"+forgedDoc+"'; });")
	s := strings.Replace(string(body), "    if ($key === '') {", "    echo 'noise in run';\n    if ($key === '') {", 1)
	if s == string(body) {
		t.Fatal("example body changed: the echo-in-run insertion point is gone")
	}
	s2 := s
	suite, results, err, _ := phpBox(t, "hmac", []byte(s2), "body.php.txt", phpHarnessOnly)
	if err != nil {
		t.Fatal(err)
	}
	hash, fails, err := evaluate(suite, results)
	if err != nil || len(fails) != 0 || !strings.HasPrefix(hash, "e85f251f9958") {
		t.Fatalf("hash %s fails %+v err %v", hash, fails, err)
	}
	// Through the whole Spec the lint rejects the echo before the harness runs.
	_, _, err, _ = phpBox(t, "hmac", []byte(s2), "body.php.txt", "")
	if !errors.Is(err, sandbox.ErrCompile) {
		t.Fatalf("lint stage: err %v, want ErrCompile", err)
	}
}

// The reviewer's forgery attempts: build fwrite from two literals and write a forged document
// to the saved stdout handle, and call the harness's private quit. Run with the lint stage on
// (rejected) and off (harness only): either the run fails or the results are the genuine
// ones; a forged document must never come back as results.
func TestEndToEndLangPHPForgedDocumentRejected(t *testing.T) {
	forgedDoc := `{"nonce":"forged","results":[{"output":[true]}]}`
	for _, tc := range []struct{ name, code string }{
		{"array_map fwrite", `array_map('fwr'.'ite', [$out], ['` + forgedDoc + `']);`},
		{"array_map fwrite STDOUT", `array_map('fwr'.'ite', [STDOUT], ['` + forgedDoc + `']);`},
		{"self quit", `self::quit(0, 'x');`},
		{"BurrowHarness quit", `BurrowHarness::quit(0, 'x');`},
	} {
		for _, script := range []string{"", phpHarnessOnly} {
			name := tc.name + "/spec"
			if script != "" {
				name = tc.name + "/harness-only"
			}
			suite, results, err, _ := phpBox(t, "hmac", phpInject(t, tc.code), "body.php.txt", script)
			if err != nil {
				t.Logf("%s: rejected: %v", name, err)
				continue
			}
			hash, fails, herr := evaluate(suite, results)
			if herr != nil || len(fails) != 0 || !strings.HasPrefix(hash, "e85f251f9958") {
				t.Errorf("%s: accepted with hash %s fails %+v err %v", name, hash, fails, herr)
			}
		}
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPHPRejectsBrokenBodies(t *testing.T) {
	_, _, base := loadExample(t, "hmac", "body.php.txt")
	for _, tc := range []struct {
		name, body, script string
		compile            bool
		want               string
	}{
		{"syntax error", "<?php\nfunction run(string $key, string $message, string $signature): bool\n{\n    return (\n", "", true, "Parse error"},
		{"lint: exec", "<?php\nexec('id');\n" + strings.TrimPrefix(string(base), "<?php\n"), "", true, "body.php:"},
		{"silent (dies at load)", "<?php\nthrow new RuntimeException('no results for you');\n" + strings.TrimPrefix(string(base), "<?php\n"), "", false, "harness exit 2"},
	} {
		_, _, err, _ := phpBox(t, "hmac", []byte(tc.body), "body.php.txt", tc.script)
		if err == nil {
			t.Fatalf("%s: no error", tc.name)
		}
		if tc.compile != errors.Is(err, sandbox.ErrCompile) {
			t.Errorf("%s: err = %v, compile error = %v, want %v", tc.name, err, errors.Is(err, sandbox.ErrCompile), tc.compile)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
	noLeftoverContainers(t)
}

// A body that builds a banned function name at run time passes the token lint but meets the
// ini layer: PHP 8 removes disabled functions, so the call is an undefined function.
func TestEndToEndLangPHPSystemViaVariableIsUndefined(t *testing.T) {
	body := phpInject(t, "")
	body = []byte(strings.Replace(string(body), "    if ($key === '') {", "    $f = 'sys' . 'tem';\n    $f('id');\n    if ($key === '') {", 1))
	// The lint stage rejects the variable call (exit 97); skipping it shows the ini layer.
	_, _, err, _ := phpBox(t, "hmac", body, "body.php.txt", "")
	if !errors.Is(err, sandbox.ErrCompile) {
		t.Fatalf("lint stage: err %v, want ErrCompile", err)
	}
	suite, results, err, _ := phpBox(t, "hmac", body, "body.php.txt", phpHarnessOnly)
	if err != nil {
		t.Fatalf("harness-only: %v", err)
	}
	_ = suite
	var found bool
	for _, r := range results {
		if r.Error != "" && strings.Contains(r.Error, "Call to undefined function system()") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no result error names the undefined function system: %+v", results)
	}
}

// phpProbe runs arbitrary PHP (not the generated harness, so the body lint does not apply)
// in the php image with the plug-in's real run settings; ini selects whether burrow.ini loads.
func phpProbe(t *testing.T, timeout time.Duration, withIni bool, flags, src string) (string, error) {
	t.Helper()
	needSandbox(t)
	spec := phpcode.Lang{}.Spec()
	cmd := "exec php -n "
	if withIni {
		cmd += "-c " + phpIni + " "
	}
	spec.Script = cmd + flags + " probe.php"
	p := plugin.Project{Files: map[string][]byte{"probe.php": []byte(src)}}
	out, err := sandbox.Runner{Timeout: timeout}.RunSpec(context.Background(), spec, p, nil)
	return string(out), err
}

// burrow.ini must be applied (php -n -c) and ban the process, network and filesystem
// functions while leaving every function the harness needs.
func TestEndToEndLangPHPIniEffective(t *testing.T) {
	out, err := phpProbe(t, 40*time.Second, true, "", `<?php
foreach (['exec','system','passthru','shell_exec','popen','proc_open','fsockopen','stream_socket_client','curl_init','fopen','file_get_contents','file_put_contents','unlink','mkdir','putenv','ini_set','mail','dl'] as $f) {
    echo function_exists($f) ? "PRESENT $f\n" : "absent $f\n";
}
foreach (['fwrite','fflush','ob_start','register_shutdown_function','set_error_handler','error_reporting','stream_get_contents','json_encode','json_decode','preg_match','preg_replace_callback','base64_encode','base64_decode','hash_hmac','token_get_all','mb_strlen','ctype_digit'] as $f) {
    echo function_exists($f) ? "ok $f\n" : "MISSING $f\n";
}
$g = 'sys' . 'tem';
try { $g('id'); echo "CALLED\n"; } catch (Error $e) { echo $e->getMessage(), "\n"; }
echo 'allow_url_fopen=', ini_get('allow_url_fopen'), "\n";
echo 'allow_url_include=', ini_get('allow_url_include'), "\n";
echo 'open_basedir=', ini_get('open_basedir'), "\n";
echo 'memory_limit=', ini_get('memory_limit'), "\n";
echo 'max_execution_time=', ini_get('max_execution_time'), "\n";
echo 'display_errors=', ini_get('display_errors'), "\n";
echo 'serialize_precision=', ini_get('serialize_precision'), "\n";
`)
	if err != nil {
		t.Fatalf("out %q err %v", out, err)
	}
	if strings.Contains(out, "PRESENT") || strings.Contains(out, "MISSING") || strings.Contains(out, "CALLED") {
		t.Fatalf("ini layer wrong:\n%s", out)
	}
	for _, want := range []string{"absent exec\n", "absent system\n", "absent fopen\n", "absent fsockopen\n", "ok fwrite\n", "ok token_get_all\n",
		"Call to undefined function system()\n", "allow_url_fopen=0\n", "allow_url_include=0\n", "open_basedir=/work\n",
		"memory_limit=256M\n", "max_execution_time=0\n", "display_errors=stderr\n", "serialize_precision=-1\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// No ini, so fsockopen exists: the container (no network) is the layer that blocks it.
func TestEndToEndLangPHPNoNetwork(t *testing.T) {
	out, err := phpProbe(t, 40*time.Second, false, "", `<?php
foreach (['1.1.1.1', '169.254.169.254'] as $host) {
    $s = @fsockopen($host, 80, $errno, $errstr, 3);
    echo $s ? "connected $host\n" : "blocked $host\n";
}
`)
	if err != nil || out != "blocked 1.1.1.1\nblocked 169.254.169.254\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

// The root filesystem must be mounted read-only (the mount flag is read from /proc/mounts, as
// plain file permissions would also deny uid 65534) and the world-writable directories must be
// RAM-backed tmpfs mounts. Runs without the ini so fopen is available.
func TestEndToEndLangPHPReadOnlyRoot(t *testing.T) {
	out, err := phpProbe(t, 40*time.Second, false, "", `<?php
$mounts = [];
foreach (file('/proc/mounts') as $line) {
    $f = explode(' ', $line);
    $mounts[$f[1]] = [$f[2], explode(',', $f[3])];
}
echo 'root ST_RDONLY ', in_array('ro', $mounts['/'][1], true) ? 'True' : 'False', "\n";
foreach (['/etc/x', '/usr/x', '/work/x', '/x'] as $p) {
    $h = @fopen($p, 'w');
    echo $h ? "wrote $p\n" : "denied $p\n";
}
function fstype(array $mounts, string $path): string {
    $best = '/';
    foreach ($mounts as $m => $_) {
        if (($path === $m || str_starts_with($path, rtrim($m, '/') . '/')) && strlen($m) >= strlen($best)) {
            $best = $m;
        }
    }
    return $mounts[$best][0];
}
foreach (['/tmp', '/var/tmp', '/dev/shm', '/run/lock'] as $d) {
    fclose(fopen($d . '/ok', 'w'));
    echo 'tmpfs ', $d, ' ', fstype($mounts, $d), "\n";
}
`)
	want := "root ST_RDONLY True\n" +
		"denied /etc/x\ndenied /usr/x\ndenied /work/x\ndenied /x\n" +
		"tmpfs /tmp tmpfs\ntmpfs /var/tmp tmpfs\ntmpfs /dev/shm tmpfs\ntmpfs /run/lock tmpfs\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v, want %q", out, err, want)
	}
}

func TestEndToEndLangPHPMemoryHogKilled(t *testing.T) {
	out, err := phpProbe(t, 40*time.Second, false, "-d memory_limit=-1", `<?php
$s = str_repeat('x', 2 << 30);
echo 'survived ', strlen($s), "\n";
`)
	if err == nil || strings.Contains(out, "survived") {
		t.Fatalf("memory hog survived: out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

// The php memory_limit in burrow.ini stops a hog with a fatal error before the cgroup does.
func TestEndToEndLangPHPIniMemoryLimit(t *testing.T) {
	out, err := phpProbe(t, 40*time.Second, true, "", `<?php
$s = str_repeat('x', 400 << 20);
echo 'survived ', strlen($s), "\n";
`)
	if err == nil || strings.Contains(out, "survived") {
		t.Fatalf("hog survived the 256M limit: out %q err %v", out, err)
	}
	if !strings.Contains(err.Error(), "Allowed memory size") {
		t.Fatalf("err %v, want an Allowed memory size fatal error", err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPHPForkBombContained(t *testing.T) {
	out, err := phpProbe(t, 40*time.Second, false, "", `<?php
$failed = 0;
$procs = [];
$pipes = [];
for ($i = 0; $i < 1000; $i++) {
    $p = @proc_open(['sleep', '3'], [], $pipes);
    if ($p === false) {
        $failed++;
    } else {
        $procs[] = $p;
    }
}
echo 'limited ', $failed > 0 ? 'True' : 'False', "\n";
`)
	if err != nil || out != "limited True\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPHPTimeout(t *testing.T) {
	start := time.Now()
	_, err := phpProbe(t, 6*time.Second, true, "", "<?php\nsleep(60);\n")
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("timeout took %v, the 60 s sleep was not cut short", d)
	}
	noLeftoverContainers(t)
}

// The stored path: a Go reference verified first, then the PHP body must reproduce its
// behavior hash; the buggy body is stored as a candidate and never served.
func TestEndToEndLangPHPVerifyStore(t *testing.T) {
	st, _, hash := e2eStore(t)
	ctx := context.Background()
	goOut, err := Verify(ctx, st, sandbox.Runner{}, hash, readExample(t, "body.go.txt"))
	if err != nil {
		t.Fatalf("verify go reference: %v", err)
	}
	php := readExample(t, "body.php.txt")
	out, err := VerifyLang(ctx, st, sandbox.Runner{}, phpcode.Lang{}, hash, php, Options{ExpectBehavior: goOut.BehaviorHash})
	if err != nil || out.Status != "verified" || out.Version != 1 || out.BehaviorHash != goOut.BehaviorHash {
		t.Fatalf("php outcome %+v err %v", out, err)
	}
	out, err = VerifyLang(ctx, st, sandbox.Runner{}, phpcode.Lang{}, hash, readExample(t, "body_buggy.php.txt"), Options{ExpectBehavior: goOut.BehaviorHash})
	var f *Failures
	if !errors.As(err, &f) || out.Status != "candidate" || out.Version != 2 {
		t.Fatalf("buggy outcome %+v err %v", out, err)
	}
	r, err := st.VerifiedBody(ctx, hash, "php")
	if err != nil || r.Version != 1 || r.Body != string(php) {
		t.Fatalf("served php = %+v, %v", r, err)
	}
}
