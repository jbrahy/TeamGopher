package sandbox

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/plugin/rustcode"
)

func podmanProject(src string) gocode.Project {
	return gocode.Project{Files: map[string][]byte{
		"go.mod":  []byte("module probe\n\ngo 1.27\n"),
		"main.go": []byte(src),
	}}
}

func needPodman(t *testing.T) {
	t.Helper()
	if os.Getenv("BURROW_SANDBOX_TESTS") != "1" {
		t.Skip("BURROW_SANDBOX_TESTS not set")
	}
}

// repoFile returns a path under the repo root. On the box the test binary runs from another directory, and
// BURROW_EXAMPLES_DIR (the examples dir) locates the root as its parent. Under BURROW_SANDBOX_TESTS=1 a missing
// fixture is fatal: the sandbox test must really run there.
func repoFile(t *testing.T, parts ...string) string {
	t.Helper()
	root := ".."
	if d := os.Getenv("BURROW_EXAMPLES_DIR"); d != "" {
		root = filepath.Dir(filepath.Clean(d))
	}
	p := filepath.Join(append([]string{root}, parts...)...)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture %s: %v (set BURROW_EXAMPLES_DIR to the examples directory of a checkout)", p, err)
	}
	return p
}

func runProbe(t *testing.T, timeout time.Duration, src string, stdin string) (string, error) {
	t.Helper()
	needPodman(t)
	out, err := Runner{Timeout: timeout}.Run(context.Background(), podmanProject(src), []byte(stdin))
	return string(out), err
}

func noBurrowContainers(t *testing.T) {
	t.Helper()
	out, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("podman ps: %v", err)
	}
	if strings.Contains(string(out), "burrow-") {
		t.Fatalf("leftover containers: %s", out)
	}
}

func TestPodmanHello(t *testing.T) {
	out, err := runProbe(t, 80*time.Second, `package main

import (
	"fmt"
	"io"
	"os"
)

func main() {
	b, _ := io.ReadAll(os.Stdin)
	fmt.Printf("hello %s", b)
}
`, "world")
	if err != nil || out != "hello world" {
		t.Fatalf("out %q err %v", out, err)
	}
	noBurrowContainers(t)
}

func TestPodmanNoNetwork(t *testing.T) {
	_, err := runProbe(t, 80*time.Second, `package main

import (
	"fmt"
	"net"
	"os"
)

func main() {
	c, err := net.Dial("tcp", "1.1.1.1:80")
	if err == nil {
		c.Close()
		fmt.Println("DIALED")
		return
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(2)
}
`, "")
	if err == nil || !strings.HasPrefix(err.Error(), "harness exit 2: ") {
		t.Fatalf("dial must fail, got %v", err)
	}
}

func TestPodmanOnlyLoopback(t *testing.T) {
	out, err := runProbe(t, 80*time.Second, `package main

import (
	"fmt"
	"os"
)

func main() {
	es, err := os.ReadDir("/sys/class/net")
	if err != nil {
		fmt.Println(err)
		os.Exit(3)
	}
	for _, e := range es {
		fmt.Println(e.Name())
	}
}
`, "")
	if err != nil || out != "lo\n" {
		t.Fatalf("interfaces %q err %v", out, err)
	}
}

func TestPodmanReadOnlyFilesystem(t *testing.T) {
	out, err := runProbe(t, 80*time.Second, `package main

import (
	"fmt"
	"os"
)

func main() {
	for _, p := range []string{"/outside", "/work/x", "/etc/x", "/usr/x", "/tmp/x"} {
		err := os.WriteFile(p, []byte("x"), 0o644)
		fmt.Printf("%s %v\n", p, err == nil)
	}
}
`, "")
	want := "/outside false\n/work/x false\n/etc/x false\n/usr/x false\n/tmp/x true\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestPodmanHostFilesInvisible(t *testing.T) {
	out, err := runProbe(t, 80*time.Second, `package main

import (
	"fmt"
	"os"
)

func main() {
	_, err := os.ReadFile("/etc/burrow/env")
	fmt.Println("env", err == nil)
	_, err = os.Stat("/etc/burrow")
	fmt.Println("etcburrow", err == nil)
	es, _ := os.ReadDir("/home")
	fmt.Println("home", len(es))
	_, err = os.Stat("/var/lib/burrow")
	fmt.Println("runhome", err == nil)
	_, err = os.Stat("/srv/burrow")
	fmt.Println("optburrow", err == nil)
}
`, "")
	want := "env false\netcburrow false\nhome 0\nrunhome false\noptburrow false\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestPodmanCompileError(t *testing.T) {
	_, err := runProbe(t, 80*time.Second, "package main\n\nfunc main() { undefinedThing() }\n", "")
	if err == nil || !strings.HasPrefix(err.Error(), "compile error: ") || !strings.Contains(err.Error(), "undefined: undefinedThing") {
		t.Fatalf("err %v", err)
	}
}

func TestPodmanOutputTooLarge(t *testing.T) {
	_, err := runProbe(t, 80*time.Second, `package main

import "os"

func main() {
	b := make([]byte, 1<<20)
	for i := 0; i < 2; i++ {
		os.Stdout.Write(b)
	}
}
`, "")
	if !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("err %v", err)
	}
	noBurrowContainers(t)
}

func TestPodmanInfiniteLoopTimesOut(t *testing.T) {
	needPodman(t)
	start := time.Now()
	_, err := Runner{}.Run(context.Background(), podmanProject("package main\n\nfunc main() {\n\tfor {\n\t}\n}\n"), nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 100*time.Second {
		t.Fatalf("took %v", d)
	}
	noBurrowContainers(t)
}

func TestPodmanShortTimeoutLeavesNoContainer(t *testing.T) {
	_, err := runProbe(t, 40*time.Second, "package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(time.Hour) }\n", "")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	noBurrowContainers(t)
}

func TestPodmanForkBombContained(t *testing.T) {
	start := time.Now()
	out, err := runProbe(t, 80*time.Second, `package main

import (
	"fmt"
	"os"
	"os/exec"
	"time"
)

func main() {
	if len(os.Args) > 1 {
		time.Sleep(3 * time.Second)
		return
	}
	failed := 0
	for i := 0; i < 1000; i++ {
		if err := exec.Command("/proc/self/exe", "child").Start(); err != nil {
			failed++
		}
	}
	fmt.Println("limited", failed > 0)
}
`, "")
	if err != nil || out != "limited true\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	if d := time.Since(start); d > 80*time.Second {
		t.Fatalf("took %v", d)
	}
	noBurrowContainers(t)
}

func TestPodmanMemoryHogKilled(t *testing.T) {
	out, err := runProbe(t, 80*time.Second, `package main

import "fmt"

func main() {
	b := make([]byte, 2<<30)
	for i := range b {
		b[i] = 1
	}
	fmt.Println("survived", len(b))
}
`, "")
	if err == nil || !strings.HasPrefix(err.Error(), "harness exit ") {
		t.Fatalf("hog must be killed, out %q err %v", out, err)
	}
	noBurrowContainers(t)
}

const hmacContractJSON = `{
  "verb": "Verify",
  "object": "HMAC.Signature",
  "inputs": [
    {"name": "key", "type": "bytes"},
    {"name": "message", "type": "bytes"},
    {"name": "signature", "type": "bytes"}
  ],
  "outputs": ["bool"],
  "effects": [],
  "traits": ["constant time"],
  "failures": ["invalid_input"]
}`

const hmacTestBody = `package main

import (
	"crypto/hmac"
	"crypto/sha256"
)

func Run(in In) (Out, error) {
	m := hmac.New(sha256.New, in.Key)
	m.Write(in.Message)
	return Out{R0: hmac.Equal(m.Sum(nil), in.Signature)}, nil
}
`

// TestPodmanGeneratedHMAC runs a real generated harness twice and logs the
// compile-and-run time of each, to track the cold build cost.
func TestPodmanGeneratedHMAC(t *testing.T) {
	needPodman(t)
	c, err := contract.Load(strings.NewReader(hmacContractJSON))
	if err != nil {
		t.Fatal(err)
	}
	p, err := gocode.Generate(c, []byte(hmacTestBody))
	if err != nil {
		t.Fatal(err)
	}
	m := hmac.New(sha256.New, []byte("k"))
	m.Write([]byte("hello"))
	enc := base64.StdEncoding.EncodeToString
	in := `{"nonce":"n1","vectors":[{"input":["` + enc([]byte("k")) + `","` + enc([]byte("hello")) + `","` + enc(m.Sum(nil)) + `"]}]}`
	for i := 0; i < 2; i++ {
		start := time.Now()
		out, err := Runner{}.Run(context.Background(), p, []byte(in))
		t.Logf("run %d: %v", i+1, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		res, err := gocode.ParseResults(out, "n1")
		if err != nil || len(res) != 1 || string(res[0].Output[0]) != "true" {
			t.Fatalf("res %+v err %v out %s", res, err, out)
		}
	}
}

// writeProject writes p to a world-readable temp dir removed at test end.
func writeProject(t *testing.T, p gocode.Project) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "burrow-")
	if err != nil || dir == "" || !filepath.IsAbs(dir) {
		t.Fatalf("temp dir %q: %v", dir, err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, b := range p.Files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// timeContainer runs shell script in a sandbox container over p, with a random
// name, a hard timeout and removal of the container at test end.
func timeContainer(t *testing.T, p gocode.Project, timeout time.Duration, sh string) string {
	t.Helper()
	name, err := newName()
	if err != nil {
		t.Fatal(err)
	}
	args := Runner{}.args(name, writeProject(t, p), Runner{}.goSpec())
	args[len(args)-1] = sh
	t.Cleanup(func() { exec.Command("podman", "rm", "-f", "--time=0", name).Run() })
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

const timeScript = `s=$(date +%s%N); go build -o /tmp/h . || exit 1; m=$(date +%s%N); rm /tmp/h; go build -o /tmp/h . || exit 1; e=$(date +%s%N); echo cold_ms=$(( (m-s)/1000000 )) warm_ms=$(( (e-m)/1000000 )) cache=$(du -sm /tmp/gocache | cut -f1)MB`

// slowProject imports net/http and crypto/tls, whose cold compile is far longer than a few seconds.
func slowProject() gocode.Project {
	return podmanProject(`package main

import (
	"crypto/tls"
	"net/http"
)

var _ = http.Get
var _ = tls.Dial

func main() {}
`)
}

// TestPodmanWarmBuildTime logs a cold and a warm go build of the generated HMAC
// project inside one container, and the cold build of the slow project used by
// the compile-timeout test, to confirm that project really is slow.
func TestPodmanWarmBuildTime(t *testing.T) {
	needPodman(t)
	c, err := contract.Load(strings.NewReader(hmacContractJSON))
	if err != nil {
		t.Fatal(err)
	}
	p, err := gocode.Generate(c, []byte(hmacTestBody))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("hmac: %s", timeContainer(t, p, 120*time.Second, timeScript))
	t.Logf("slow: %s", timeContainer(t, slowProject(), 170*time.Second, timeScript))
}

// TestPodmanTimeoutDuringCompile checks that a timeout while go build is still
// running removes the container promptly (PID 1 is sh, which ignores SIGTERM).
func TestPodmanTimeoutDuringCompile(t *testing.T) {
	needPodman(t)
	const timeout = 3 * time.Second
	start := time.Now()
	_, err := Runner{Timeout: timeout}.Run(context.Background(), slowProject(), nil)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v after %v", err, elapsed)
	}
	// Cleanup can take 20 s plus the 5 s WaitDelay.
	if elapsed > timeout+30*time.Second {
		t.Fatalf("took %v, want under %v", elapsed, timeout+30*time.Second)
	}
	noBurrowContainers(t)
}

// TestPodmanLangImagesExist asserts every registered non-Go language has its image in this user's storage.
func TestPodmanLangImagesExist(t *testing.T) {
	needPodman(t)
	for _, name := range langs.Names() {
		if name == "go" {
			continue
		}
		l, err := langs.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.Command("podman", "image", "exists", l.Spec().Image).Run(); err != nil {
			t.Errorf("language %s: image %s missing (build it from sandbox/<language>/Containerfile): %v", name, l.Spec().Image, err)
		}
	}
}

// TestPodmanRustCompileTime compiles the hmac Rust project three times with the real Rust run
// settings and logs each wall time and the container's peak memory. The peak is the cgroup's own
// memory.peak read inside the container after the compile and the (empty-request) harness run,
// which cannot miss a sub-second compile the way sampling podman stats can. Run it on a calm box.
func TestPodmanRustCompileTime(t *testing.T) {
	needPodman(t)
	c, err := contract.Load(strings.NewReader(hmacContractJSON))
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("BURROW_EXAMPLES_DIR")
	if dir == "" {
		dir = filepath.Join("..", "examples")
	}
	body, err := os.ReadFile(filepath.Join(dir, "hmac", "body.rs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := rustcode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	spec := rustcode.Lang{}.Spec()
	if !strings.Contains(spec.Script, "exec /tmp/h") {
		t.Fatal("rust spec script changed: update this test")
	}
	// The harness gets no request and exits 2; the compile is what is measured.
	spec.Script = strings.Replace(spec.Script, "exec /tmp/h", "/tmp/h </dev/null >/dev/null 2>&1; cat /sys/fs/cgroup/memory.peak", 1)
	for i := 1; i <= 3; i++ {
		start := time.Now()
		out, err := Runner{}.RunSpec(context.Background(), spec, p, nil)
		d := time.Since(start)
		var peak int64
		fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &peak)
		t.Logf("rust compile+run %d: %v peak memory %.1f MiB (limit %s) err: %v", i, d, float64(peak)/(1<<20), spec.Memory, err)
		if err != nil || peak == 0 {
			t.Errorf("run %d: err %v out %q (a timeout or kill means the limits are too tight)", i, err, out)
		}
	}
	noBurrowContainers(t)
}

// TestSandboxBundleRun runs the screaming bundle (a root over the library snakecase helper) in the container.
func TestSandboxBundleRun(t *testing.T) {
	needPodman(t)
	read := func(parts ...string) []byte {
		b, err := os.ReadFile(repoFile(t, append([]string{"examples", "bundle", "screaming"}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	load := func(path string) contract.Contract {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		c, err := contract.Load(f)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	hdir := repoFile(t, "library", "string", "snakecase", "convert")
	hc := load(filepath.Join(hdir, "contract.json"))
	k, err := hc.Key()
	if err != nil {
		t.Fatal(err)
	}
	hbody, err := os.ReadFile(filepath.Join(hdir, "body.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := gocode.GenerateBundle(load(repoFile(t, "examples", "bundle", "screaming", "contract.json")),
		read("body.go.txt"), []gocode.HelperSource{{Hash: k.Hash, Contract: hc, Body: hbody}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Runner{}.Run(context.Background(), p, []byte(`{"nonce":"n1","vectors":[{"input":["HTTPServer"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := gocode.ParseResults(out, "n1")
	if err != nil || len(res) != 1 || len(res[0].Output) != 1 || string(res[0].Output[0]) != `"HTTP_SERVER"` {
		t.Fatalf("results %+v err %v", res, err)
	}
}
