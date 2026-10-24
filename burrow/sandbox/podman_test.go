package sandbox

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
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
	"path/filepath"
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
	"path/filepath"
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
	"path/filepath"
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
	"path/filepath"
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
	"path/filepath"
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
	"path/filepath"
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

// TestPodmanWarmBuildTime logs a cold and a warm go build of the generated HMAC
// project inside one container, to size a prebuilt cache if one is ever needed.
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
	dir, err := os.MkdirTemp("", "burrow-")
	if err != nil || dir == "" || !filepath.IsAbs(dir) {
		t.Fatalf("temp dir %q: %v", dir, err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, b := range p.Files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := Runner{}.args("burrow-timing", dir)
	args[len(args)-1] = `s=$(date +%s%N); go build -o /tmp/h . || exit 1; m=$(date +%s%N); rm /tmp/h; go build -o /tmp/h . || exit 1; e=$(date +%s%N); echo cold_ms=$(( (m-s)/1000000 )) warm_ms=$(( (e-m)/1000000 )) cache=$(du -sm /tmp/gocache | cut -f1)MB`
	out, err := exec.Command("podman", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}
