package verify

import (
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
	"github.com/TeamGopher/burrow/plugin/pycode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

// needSandbox skips unless the box tests are enabled.
func needSandbox(t *testing.T) {
	t.Helper()
	if os.Getenv("BURROW_SANDBOX_TESTS") != "1" {
		t.Skip("needs BURROW_SANDBOX_TESTS=1")
	}
}

// loadExample returns the contract, vectors and the named body of examples/<dir>.
func loadExample(t *testing.T, dir, bodyFile string) (contract.Contract, vector.Suite, []byte) {
	t.Helper()
	ex := filepath.Join(examplesDir(), dir)
	raw, err := os.ReadFile(filepath.Join(ex, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c contract.Contract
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
	return c, suite, body
}

// pyBox runs body for example dir through the real sandbox with the python image and
// returns the suite, the parsed results, the run error and the wall time of the run.
func pyBox(t *testing.T, dir string, body []byte, bodyFile string) (vector.Suite, []plugin.Result, error, time.Duration) {
	t.Helper()
	needSandbox(t)
	c, suite, fileBody := loadExample(t, dir, bodyFile)
	if body == nil {
		body = fileBody
	}
	proj, err := pycode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := buildStdin(nonce, suite)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := sandbox.Runner{}.RunSpec(context.Background(), pycode.Lang{}.Spec(), proj, stdin)
	d := time.Since(start)
	if err != nil {
		return suite, nil, err, d
	}
	results, err := plugin.ParseResults(out, nonce)
	if err != nil {
		t.Fatalf("parse results: %v", err)
	}
	return suite, results, nil, d
}

func noLeftoverContainers(t *testing.T) {
	t.Helper()
	needSandbox(t)
	out, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("podman ps: %v", err)
	}
	if strings.Contains(string(out), "burrow-") {
		t.Fatalf("leftover containers: %s", out)
	}
}

func TestEndToEndLangPythonExamples(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			var times []time.Duration
			for i := 0; i < 3; i++ {
				suite, results, err, d := pyBox(t, tc.dir, nil, "body.py.txt")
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
			t.Logf("python %s harness wall times (run 1 is cold): %v", tc.dir, times)
		})
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPythonBuggyHMACFails(t *testing.T) {
	suite, results, err, _ := pyBox(t, "hmac", nil, "body_buggy.py.txt")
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

// A body that prints, at import time and in run, and one that prints a forged results
// document: stdout is redirected to stderr before the body loads, so the genuine document
// is the only thing on stdout and the forged text never counts.
func TestEndToEndLangPythonPrintingBodyDoesNotCorruptResults(t *testing.T) {
	_, _, base := loadExample(t, "hmac", "body.py.txt")
	forged := `print('{"nonce":"forged","results":[{"output":[true]}]}')` + "\n" +
		`print("noise at import")` + "\n" + string(base) + "\n"
	changed := strings.Replace(forged, "    if len(key) == 0:", "    print('noise in run')\n    if len(key) == 0:", 1)
	if changed == forged {
		t.Fatal("example body changed: the print-in-run insertion point is gone")
	}
	forged = changed
	suite, results, err, _ := pyBox(t, "hmac", []byte(forged), "body.py.txt")
	if err != nil {
		t.Fatal(err)
	}
	hash, fails, err := evaluate(suite, results)
	if err != nil || len(fails) != 0 || !strings.HasPrefix(hash, "e85f251f9958") {
		t.Fatalf("hash %s fails %+v err %v", hash, fails, err)
	}
}

func TestEndToEndLangPythonRejectsBrokenBodies(t *testing.T) {
	_, _, base := loadExample(t, "hmac", "body.py.txt")
	for _, tc := range []struct {
		name, body string
		compile    bool
		want       string
	}{
		{"syntax error", "def run(key: bytes, message: bytes, signature: bytes) -> bool:\n    return (\n", true, "body.py:"},
		{"silent (dies at load)", "raise RuntimeError('no results for you')\n" + string(base), false, "harness exit 2"},
	} {
		_, _, err, _ := pyBox(t, "hmac", []byte(tc.body), "body.py.txt")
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

// pyProbe runs arbitrary Python (not the generated harness, so the body lint does not apply)
// in the python image with the plug-in's real run settings.
func pyProbe(t *testing.T, timeout time.Duration, src string) (string, error) {
	t.Helper()
	needSandbox(t)
	spec := pycode.Lang{}.Spec()
	spec.Script = "exec python3 -B -s -P probe.py"
	p := plugin.Project{Files: map[string][]byte{"probe.py": []byte(src)}}
	out, err := sandbox.Runner{Timeout: timeout}.RunSpec(context.Background(), spec, p, nil)
	return string(out), err
}

func TestEndToEndLangPythonNoNetwork(t *testing.T) {
	out, err := pyProbe(t, 40*time.Second, `import socket
for host in ("1.1.1.1", "169.254.169.254"):
    s = socket.socket()
    s.settimeout(3)
    try:
        s.connect((host, 80))
        print("connected", host)
    except OSError:
        print("blocked", host)
`)
	if err != nil || out != "blocked 1.1.1.1\nblocked 169.254.169.254\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

// The root filesystem must be mounted read-only. Plain file permissions already deny uid
// 65534 in /etc, /usr, /work and /, so those writes alone prove nothing; the probe also reads
// the mount flag and checks that the world-writable directories (/tmp, /var/tmp, /dev/shm,
// /run/lock) are RAM-backed tmpfs mounts (podman's read-only mode puts tmpfs over them),
// i.e. they are not the image's own writable layer. Without --read-only the root is not
// ST_RDONLY and /var/tmp is part of the root filesystem (recorded in the task 9 fix report).
func TestEndToEndLangPythonReadOnlyRoot(t *testing.T) {
	out, err := pyProbe(t, 40*time.Second, `import os
print("root ST_RDONLY", bool(os.statvfs("/").f_flag & os.ST_RDONLY))
for p in ("/etc/x", "/usr/x", "/work/x", "/x"):
    try:
        open(p, "w").close()
        print("wrote", p)
    except OSError:
        print("denied", p)
mounts = {}
for line in open("/proc/mounts"):
    f = line.split()
    mounts[f[1]] = f[2]
def fstype(path):
    best = "/"
    for m in mounts:
        if (path == m or path.startswith(m.rstrip("/") + "/")) and len(m) >= len(best):
            best = m
    return mounts[best]
for d in ("/tmp", "/var/tmp", "/dev/shm", "/run/lock"):
    open(d + "/ok", "w").close()
    print("tmpfs", d, fstype(d))
`)
	want := "root ST_RDONLY True\n" +
		"denied /etc/x\ndenied /usr/x\ndenied /work/x\ndenied /x\n" +
		"tmpfs /tmp tmpfs\ntmpfs /var/tmp tmpfs\ntmpfs /dev/shm tmpfs\ntmpfs /run/lock tmpfs\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v, want %q", out, err, want)
	}
}

func TestEndToEndLangPythonMemoryHogKilled(t *testing.T) {
	out, err := pyProbe(t, 40*time.Second, `b = bytearray(2 << 30)
for i in range(0, len(b), 4096):
    b[i] = 1
print("survived", len(b))
`)
	if err == nil || strings.Contains(out, "survived") {
		t.Fatalf("memory hog survived: out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPythonForkBombContained(t *testing.T) {
	out, err := pyProbe(t, 40*time.Second, `import os, time
failed = 0
for i in range(1000):
    try:
        if os.fork() == 0:
            time.sleep(3)
            os._exit(0)
    except OSError:
        failed += 1
print("limited", failed > 0)
`)
	if err != nil || out != "limited True\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangPythonTimeout(t *testing.T) {
	start := time.Now()
	_, err := pyProbe(t, 6*time.Second, "import time\ntime.sleep(60)\n")
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("timeout took %v, the 60 s sleep was not cut short", d)
	}
	noLeftoverContainers(t)
}

// The stored path: a Go reference verified first, then the Python body must reproduce its
// behavior hash; the buggy body is stored as a candidate and never served.
func TestEndToEndLangPythonVerifyStore(t *testing.T) {
	st, _, hash := e2eStore(t)
	ctx := context.Background()
	goOut, err := Verify(ctx, st, sandbox.Runner{}, hash, readExample(t, "body.go.txt"))
	if err != nil {
		t.Fatalf("verify go reference: %v", err)
	}
	py := readExample(t, "body.py.txt")
	out, err := VerifyLang(ctx, st, sandbox.Runner{}, pycode.Lang{}, hash, py, Options{ExpectBehavior: goOut.BehaviorHash})
	if err != nil || out.Status != "verified" || out.Version != 1 || out.BehaviorHash != goOut.BehaviorHash {
		t.Fatalf("python outcome %+v err %v", out, err)
	}
	out, err = VerifyLang(ctx, st, sandbox.Runner{}, pycode.Lang{}, hash, readExample(t, "body_buggy.py.txt"), Options{ExpectBehavior: goOut.BehaviorHash})
	var f *Failures
	if !errors.As(err, &f) || out.Status != "candidate" || out.Version != 2 {
		t.Fatalf("buggy outcome %+v err %v", out, err)
	}
	r, err := st.VerifiedBody(ctx, hash, "python")
	if err != nil || r.Version != 1 || r.Body != string(py) {
		t.Fatalf("served python = %+v, %v", r, err)
	}
}
