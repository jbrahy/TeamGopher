package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
)

func TestArgs(t *testing.T) {
	r := Runner{}
	got := strings.Join(r.args("burrow-0123456789abcdef", "/tmp/burrow-x", r.goSpec()), " ")
	want := "run --rm -i --name burrow-0123456789abcdef --network=none --read-only --cap-drop=all " +
		"--security-opt=no-new-privileges --pids-limit=256 --memory=512m --cpus=1 --cpu-shares=128 --timeout=105 --user=65534:65534 " +
		"--tmpfs /tmp:rw,exec,size=256m -v /tmp/burrow-x:/work:ro,Z -w /work " +
		"-e GOCACHE=/tmp/gocache -e GOFLAGS=-mod=mod -e GOPROXY=off -e CGO_ENABLED=0 " +
		"localhost/burrow-go:1 sh -c " + script
	if got != want {
		t.Fatalf("args:\n got %s\nwant %s", got, want)
	}
	if got := (Runner{Image: "localhost/burrow-go:2"}).args("n", "/d", Runner{Image: "localhost/burrow-go:2"}.goSpec()); !contains(got, "localhost/burrow-go:2") {
		t.Fatalf("custom image missing: %v", got)
	}
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func TestNameFormat(t *testing.T) {
	re := regexp.MustCompile(`^burrow-[0-9a-f]{16}$`)
	a, err := newName()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newName()
	if !re.MatchString(a) || a == b {
		t.Fatalf("bad names %q %q", a, b)
	}
}

func TestInvalidFileNames(t *testing.T) {
	for _, n := range []string{"", ".", "..", "../x", "a/b", "/etc/passwd", `a\b`, "a..b/c", "x\x00y"} {
		_, err := Runner{Podman: "/nonexistent"}.Run(context.Background(),
			gocode.Project{Files: map[string][]byte{n: []byte("x")}}, nil)
		if err == nil || err.Error() != "invalid project file name" {
			t.Errorf("name %q: err %v", n, err)
		}
	}
}

// fakePodman installs a shell script named podman first on PATH. Its behavior
// is chosen by FAKE_MODE; it logs its argv, stdin and the /work listing.
func fakePodman(t *testing.T, mode string) string {
	t.Helper()
	dir := t.TempDir()
	const sh = `#!/bin/sh
echo "$@" >> "$FAKE_DIR/calls"
if [ "$1" != rm ]; then env > "$FAKE_DIR/env"; fi
if [ "$1" = rm ]; then exit 0; fi
for a in "$@"; do case "$a" in *:/work:ro,Z) d="${a%:/work:ro,Z}"; ls "$d" | tr '\n' ' ' > "$FAKE_DIR/files"; stat -c '%a' "$d" > "$FAKE_DIR/dirmode" 2>/dev/null || stat -f '%Lp' "$d" > "$FAKE_DIR/dirmode"; echo "$d" > "$FAKE_DIR/dir"; (cd "$d" && for p in $(find . | sort); do printf '%s %s\n' "$p" "$(stat -c '%a' "$p" 2>/dev/null || stat -f '%Lp' "$p")"; done) > "$FAKE_DIR/tree";; esac; done
cat > "$FAKE_DIR/stdin"
case "$FAKE_MODE" in
ok) printf 'out'; echo warn >&2;;
big) head -c 3000000 /dev/zero; sleep 20;;
exit125) echo podman boom >&2; exit 125;;
exit126) echo cannot exec >&2; exit 126;;
exit127) echo not found >&2; exit 127;;
compile) echo 'main.go:1: syntax error' >&2; exit 97;;
fail) head -c 20000 /dev/zero | tr '\0' x >&2; exit 3;;
hang) exec sleep 30;;
group) ps -o pgid= -p $$ > "$FAKE_DIR/pgid"; echo $$ > "$FAKE_DIR/pid"; sleep 30 & echo $! > "$FAKE_DIR/child"; wait;;
serial) echo start >> "$FAKE_DIR/events"; sleep 1; echo end >> "$FAKE_DIR/events"; printf out;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("FAKE_MODE", mode)
	return dir
}

func proj() gocode.Project {
	return gocode.Project{Files: map[string][]byte{"main.go": []byte("package main"), "go.mod": []byte("module x")}}
}

func TestRunFake(t *testing.T) {
	d := fakePodman(t, "ok")
	out, err := Runner{}.Run(context.Background(), proj(), []byte("input"))
	if err != nil || string(out) != "out" {
		t.Fatalf("out %q err %v", out, err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "stdin")); string(b) != "input" {
		t.Fatalf("stdin %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "files")); string(b) != "go.mod main.go " {
		t.Fatalf("files %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "dirmode")); strings.TrimSpace(string(b)) != "755" {
		t.Fatalf("dir mode %q", b)
	}
	dir, _ := os.ReadFile(filepath.Join(d, "dir"))
	if _, err := os.Stat(strings.TrimSpace(string(dir))); !os.IsNotExist(err) {
		t.Fatalf("temp dir not removed: %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(d, "calls"))
	if bytes.Contains(calls, []byte("input")) || bytes.Contains(calls, []byte("package main")) {
		t.Fatalf("content leaked into argv: %s", calls)
	}
}

func TestRunCompileError(t *testing.T) {
	fakePodman(t, "compile")
	_, err := Runner{}.Run(context.Background(), proj(), nil)
	if err == nil || !strings.HasPrefix(err.Error(), "compile error: ") || !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("err %v", err)
	}
}

func TestRunCompileErrorIsErrCompile(t *testing.T) {
	fakePodman(t, "compile")
	_, err := Runner{}.Run(context.Background(), proj(), nil)
	if !errors.Is(err, ErrCompile) {
		t.Fatalf("err %v is not ErrCompile", err)
	}
	fakePodman(t, "fail")
	_, err = Runner{}.Run(context.Background(), proj(), nil)
	if errors.Is(err, ErrCompile) {
		t.Fatalf("harness failure reported as compile error: %v", err)
	}
}

func TestRunHarnessFailureCapsStderr(t *testing.T) {
	fakePodman(t, "fail")
	_, err := Runner{}.Run(context.Background(), proj(), nil)
	if err == nil || !strings.HasPrefix(err.Error(), "harness exit 3: ") {
		t.Fatalf("err %v", err)
	}
	if n := len(strings.TrimPrefix(err.Error(), "harness exit 3: ")); n != maxStderr {
		t.Fatalf("stderr kept %d bytes, want %d", n, maxStderr)
	}
}

func TestRunPodmanErrors(t *testing.T) {
	for _, code := range []string{"125", "126", "127"} {
		fakePodman(t, "exit"+code)
		_, err := Runner{}.Run(context.Background(), proj(), nil)
		if err == nil || !strings.HasPrefix(err.Error(), "podman error: ") ||
			strings.Contains(err.Error(), "harness exit") || strings.Contains(err.Error(), "compile error") {
			t.Errorf("exit %s: err %v", code, err)
		}
	}
}

func TestRunOutputTooLarge(t *testing.T) {
	d := fakePodman(t, "big")
	start := time.Now()
	_, err := Runner{}.Run(context.Background(), proj(), nil)
	if !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("err %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("did not stop at the cap")
	}
	if calls, _ := os.ReadFile(filepath.Join(d, "calls")); !regexp.MustCompile(`(?m)^rm -f --time=0 burrow-[0-9a-f]{16}$`).Match(calls) {
		t.Fatalf("no rm -f: %s", calls)
	}
}

func TestRunTimeout(t *testing.T) {
	d := fakePodman(t, "hang")
	start := time.Now()
	_, err := Runner{Timeout: 300 * time.Millisecond}.Run(context.Background(), proj(), nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("slow timeout")
	}
	if calls, _ := os.ReadFile(filepath.Join(d, "calls")); !regexp.MustCompile(`(?m)^rm -f --time=0 burrow-[0-9a-f]{16}$`).Match(calls) {
		t.Fatalf("no rm -f: %s", calls)
	}
}

func TestRunCallerCancel(t *testing.T) {
	d := fakePodman(t, "hang")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	_, err := Runner{}.Run(ctx, proj(), nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	if calls, _ := os.ReadFile(filepath.Join(d, "calls")); !bytes.Contains(calls, []byte("rm -f --time=0 burrow-")) {
		t.Fatalf("no rm -f: %s", calls)
	}
}

func TestLimitWriter(t *testing.T) {
	w := &limitWriter{max: 4}
	if _, err := w.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("cd")); err != nil || w.exceeded {
		t.Fatal("exactly at cap must not exceed")
	}
	if _, err := w.Write([]byte("e")); err == nil || !w.exceeded {
		t.Fatal("over cap must fail")
	}
	if string(w.buf.Bytes()) != "abcd" {
		t.Fatalf("buf %q", w.buf.Bytes())
	}
}

func TestRunsSerialize(t *testing.T) {
	d := fakePodman(t, "serial")
	r := Runner{LockPath: filepath.Join(t.TempDir(), "lock")}
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := r.Run(context.Background(), proj(), nil)
			errs <- err
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(d, "events"))
	if got := strings.Fields(string(b)); strings.Join(got, " ") != "start end start end" {
		t.Fatalf("events %q, want runs not to overlap", b)
	}
}

// holdLock takes the lock on its own open file and returns a function that releases it.
func holdLock(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return func() { _ = syscall.Flock(fd, syscall.LOCK_UN) }
}

func TestHeldLockHonorsContext(t *testing.T) {
	d := fakePodman(t, "ok")
	lock := filepath.Join(t.TempDir(), "lock")
	holdLock(t, lock)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Runner{LockPath: lock}.Run(ctx, proj(), nil)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("did not stop waiting")
	}
	if _, err := os.Stat(filepath.Join(d, "calls")); !os.IsNotExist(err) {
		t.Fatal("podman ran without the lock")
	}
}

func TestWaitDoesNotEatRunTimeout(t *testing.T) {
	fakePodman(t, "ok")
	lock := filepath.Join(t.TempDir(), "lock")
	release := holdLock(t, lock)
	// The run is a short shell script, slow under -race; the budget is generous
	// and the wait is longer than the whole budget, so it would be gone if the
	// wait counted.
	const budget = 3 * time.Second
	time.AfterFunc(budget+time.Second, release)
	out, err := Runner{LockPath: lock, Timeout: budget}.Run(context.Background(), proj(), nil)
	if err != nil || string(out) != "out" {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestLockReleasedAfterError(t *testing.T) {
	fakePodman(t, "exit125")
	lock := filepath.Join(t.TempDir(), "lock")
	if _, err := (Runner{LockPath: lock}).Run(context.Background(), proj(), nil); err == nil {
		t.Fatal("want error")
	}
	f, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock still held after an error: %v", err)
	}
}

func TestUnopenableLockIsClearError(t *testing.T) {
	fakePodman(t, "ok")
	_, err := Runner{LockPath: filepath.Join(t.TempDir(), "missing-dir", "lock")}.Run(context.Background(), proj(), nil)
	if err == nil || !strings.Contains(err.Error(), "open sandbox lock") {
		t.Fatalf("err %v", err)
	}
}

func TestRunDoesNotPassBurrowEnv(t *testing.T) {
	d := fakePodman(t, "ok")
	t.Setenv("BURROW_DSN", "marker-dsn-value")
	t.Setenv("BURROW_TOKEN_FILE", "marker-token-path")
	t.Setenv("HOME", "/marker/home")
	if _, err := (Runner{LockPath: filepath.Join(t.TempDir(), "lock")}).Run(context.Background(), proj(), nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(d, "env"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(b)
	if strings.Contains(env, "marker-dsn-value") || strings.Contains(env, "marker-token-path") {
		t.Fatal("a BURROW_ value reached podman")
	}
	// Only variable names count: sudo puts the whole command line, BURROW_ words included, into SUDO_COMMAND.
	for _, line := range strings.Split(env, "\n") {
		if strings.HasPrefix(line, "BURROW_") {
			t.Fatalf("a BURROW_ variable reached podman: %.12s", line)
		}
	}
	if !strings.Contains(env, "\nPATH="+d) && !strings.HasPrefix(env, "PATH="+d) {
		t.Errorf("PATH missing or changed")
	}
	if !strings.Contains(env, "HOME=/marker/home") {
		t.Errorf("HOME not passed")
	}
}

func TestDefaultLockPathXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	got, err := defaultLockPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(xdg, "burrow", lockName); got != want {
		t.Fatalf("path %s, want %s", got, want)
	}
	fi, err := os.Lstat(filepath.Join(xdg, "burrow"))
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir not a 0700 directory: %v %v", fi, err)
	}
}

func TestDefaultLockPathCacheDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, xdg := range []string{"", "relative/run"} {
		t.Setenv("XDG_RUNTIME_DIR", xdg)
		got, err := defaultLockPath()
		if err != nil {
			t.Fatalf("XDG_RUNTIME_DIR=%q: %v", xdg, err)
		}
		if want := filepath.Join(cache, "burrow", lockName); got != want {
			t.Fatalf("XDG_RUNTIME_DIR=%q: path %s, want %s", xdg, got, want)
		}
	}
}

func TestDefaultLockPathRefusesUnsafeDir(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	dir := filepath.Join(xdg, "burrow")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := defaultLockPath(); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("mode 0777 dir: err %v", err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := defaultLockPath(); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("symlinked dir: err %v", err)
	}
}

func TestRunUsesDefaultLockPath(t *testing.T) {
	fakePodman(t, "ok")
	xdg := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	if _, err := (Runner{}).Run(context.Background(), proj(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(xdg, "burrow", lockName)); err != nil {
		t.Fatalf("default lock file missing: %v", err)
	}
}

func TestArgsGoSpecUnchanged(t *testing.T) {
	want := []string{
		"run", "--rm", "-i", "--name", "n",
		"--network=none", "--read-only", "--cap-drop=all",
		"--security-opt=no-new-privileges", "--pids-limit=256", "--memory=512m", "--cpus=1",
		"--cpu-shares=128", "--timeout=105",
		"--user=65534:65534", "--tmpfs", "/tmp:rw,exec,size=256m",
		"-v", "/d:/work:ro,Z", "-w", "/work",
		"-e", "GOCACHE=/tmp/gocache", "-e", "GOFLAGS=-mod=mod", "-e", "GOPROXY=off", "-e", "CGO_ENABLED=0",
		"localhost/burrow-go:1", "sh", "-c", "go build -o /tmp/h . || exit 97; exec /tmp/h",
	}
	got := Runner{}.args("n", "/d", gocode.Lang{}.Spec())
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args:\n got %q\nwant %q", got, want)
	}
	if got := (Runner{}).goSpec(); got.Image != "localhost/burrow-go:1" || got.Timeout != 90*time.Second {
		t.Fatalf("go spec %+v", got)
	}
}

func pySpec() plugin.RunSpec {
	return plugin.RunSpec{
		Image: "localhost/burrow-python:1", Script: "python3 main.py", Timeout: 60 * time.Second,
		Memory: "1g", TmpfsSize: "64m", Env: []string{"PYTHONDONTWRITEBYTECODE=1", "HOME=/tmp"},
	}
}

func TestArgsCustomSpec(t *testing.T) {
	want := []string{
		"run", "--rm", "-i", "--name", "n",
		"--network=none", "--read-only", "--cap-drop=all",
		"--security-opt=no-new-privileges", "--pids-limit=256", "--memory=1g", "--cpus=1",
		"--cpu-shares=128", "--timeout=75",
		"--user=65534:65534", "--tmpfs", "/tmp:rw,exec,size=64m",
		"-v", "/d:/work:ro,Z", "-w", "/work",
		"-e", "PYTHONDONTWRITEBYTECODE=1", "-e", "HOME=/tmp",
		"localhost/burrow-python:1", "sh", "-c", "python3 main.py",
	}
	got := Runner{}.args("n", "/d", pySpec())
	if !slices.Equal(got, want) {
		t.Fatalf("args:\n got %q\nwant %q", got, want)
	}
}

func TestRunSpecRejects(t *testing.T) {
	d := fakePodman(t, "ok")
	mod := func(f func(*plugin.RunSpec)) plugin.RunSpec { s := pySpec(); f(&s); return s }
	cases := map[string]plugin.RunSpec{
		"image wrong registry":   mod(func(s *plugin.RunSpec) { s.Image = "docker.io/library/python:3" }),
		"image missing tag":      mod(func(s *plugin.RunSpec) { s.Image = "localhost/burrow-python" }),
		"image trailing newline": mod(func(s *plugin.RunSpec) { s.Image = "localhost/burrow-python:1\n" }),
		"image uppercase":        mod(func(s *plugin.RunSpec) { s.Image = "localhost/burrow-Python:1" }),
		"memory over cap in g":   mod(func(s *plugin.RunSpec) { s.Memory = "2g" }),
		"memory over cap in m":   mod(func(s *plugin.RunSpec) { s.Memory = "1025m" }),
		"memory zero":            mod(func(s *plugin.RunSpec) { s.Memory = "0m" }),
		"memory not a size":      mod(func(s *plugin.RunSpec) { s.Memory = "lots" }),
		"tmpfs over cap in m":    mod(func(s *plugin.RunSpec) { s.TmpfsSize = "513m" }),
		"tmpfs over cap in g":    mod(func(s *plugin.RunSpec) { s.TmpfsSize = "1g" }),
		"env BURROW_ prefix":     mod(func(s *plugin.RunSpec) { s.Env = []string{"BURROW_DSN=x"} }),
		"env lowercase name":     mod(func(s *plugin.RunSpec) { s.Env = []string{"a=b"} }),
		"env missing equals":     mod(func(s *plugin.RunSpec) { s.Env = []string{"AB"} }),
		"env value NUL":          mod(func(s *plugin.RunSpec) { s.Env = []string{"A=b\x00c"} }),
		"env value CR":           mod(func(s *plugin.RunSpec) { s.Env = []string{"A=b\rc"} }),
		"env value LF":           mod(func(s *plugin.RunSpec) { s.Env = []string{"A=b\nc"} }),
		"env value ESC":          mod(func(s *plugin.RunSpec) { s.Env = []string{"A=b\x1bc"} }),
		"env value DEL":          mod(func(s *plugin.RunSpec) { s.Env = []string{"A=b\x7fc"} }),
		"timeout zero":           mod(func(s *plugin.RunSpec) { s.Timeout = 0 }),
		"timeout above max":      mod(func(s *plugin.RunSpec) { s.Timeout = 301 * time.Second }),
		"timeout below min":      mod(func(s *plugin.RunSpec) { s.Timeout = 999 * time.Millisecond }),
	}
	for name, spec := range cases {
		_, err := Runner{LockPath: filepath.Join(t.TempDir(), "lock")}.RunSpec(context.Background(), spec, proj(), nil)
		if err == nil || !strings.Contains(err.Error(), "invalid run spec") {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(d, "calls")); !os.IsNotExist(err) {
		t.Fatal("podman ran for a rejected spec")
	}
	if _, err := (Runner{LockPath: filepath.Join(t.TempDir(), "lock")}).RunSpec(context.Background(), pySpec(), proj(), nil); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
}

func TestRunSpecAcceptsPlainEnvValues(t *testing.T) {
	fakePodman(t, "ok")
	spec := pySpec()
	spec.Env = []string{"A=normal value", "B="}
	if _, err := (Runner{LockPath: filepath.Join(t.TempDir(), "lock")}).RunSpec(context.Background(), spec, proj(), nil); err != nil {
		t.Fatalf("plain env values rejected: %v", err)
	}
}

func readInt(t *testing.T, path string) int {
	t.Helper()
	var n int
	for i := 0; i < 100; i++ {
		b, _ := os.ReadFile(path)
		if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &n); err == nil && n > 0 {
			return n
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no number in %s", path)
	return 0
}

// TestRunOwnProcessGroup: the podman child leads its own process group, so a
// terminal Ctrl-C (SIGINT to the foreground group) does not reach it.
func TestRunOwnProcessGroup(t *testing.T) {
	d := fakePodman(t, "group")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		readInt(t, filepath.Join(d, "child"))
		cancel()
	}()
	Runner{}.Run(ctx, proj(), nil)
	pid, pgid := readInt(t, filepath.Join(d, "pid")), readInt(t, filepath.Join(d, "pgid"))
	if pgid != pid || pgid == syscall.Getpgrp() {
		t.Fatalf("pid %d pgid %d, own group %d: child must lead its own group", pid, pgid, syscall.Getpgrp())
	}
}

// TestRunCancelKillsGroup: cancelling the context kills the whole group, so a
// process podman started does not outlive the run.
func TestRunCancelKillsGroup(t *testing.T) {
	d := fakePodman(t, "group")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		readInt(t, filepath.Join(d, "child"))
		cancel()
	}()
	Runner{}.Run(ctx, proj(), nil)
	child := readInt(t, filepath.Join(d, "child"))
	for i := 0; i < 60; i++ {
		if err := syscall.Kill(child, 0); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	syscall.Kill(child, syscall.SIGKILL)
	t.Fatalf("child %d survived the cancel", child)
}

// TestRunPassesContainerTimeout: the run's own timeout is also given to podman,
// with slack, so conmon kills the container if burrow dies (a second interrupt).
func TestRunPassesContainerTimeout(t *testing.T) {
	d := fakePodman(t, "ok")
	if _, err := (Runner{Timeout: 20 * time.Second}).Run(context.Background(), proj(), nil); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(d, "calls"))
	if !bytes.Contains(calls, []byte(" --timeout=35 ")) {
		t.Fatalf("run argv lacks --timeout=35: %s", calls)
	}
	frac := plugin.RunSpec{Image: "i", Script: "s", Timeout: 1500 * time.Millisecond, Memory: "1g", TmpfsSize: "1m"}
	if got := (Runner{}).args("n", "/d", frac); !contains(got, "--timeout=17") {
		t.Fatalf("fractional timeout: %v", got)
	}
}

func TestKillActive(t *testing.T) {
	d := fakePodman(t, "hang")
	if n := KillActive(); n != 0 {
		t.Fatalf("killed %d with nothing active", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Runner{}.Run(ctx, proj(), nil)
		done <- err
	}()
	var n int
	for i := 0; i < 100 && n == 0; i++ {
		time.Sleep(50 * time.Millisecond)
		n = KillActive()
	}
	if n != 1 {
		t.Fatalf("KillActive = %d, want 1", n)
	}
	calls, _ := os.ReadFile(filepath.Join(d, "calls"))
	if !regexp.MustCompile(`(?m)^rm -f --time=0 burrow-[0-9a-f]{16}$`).Match(calls) {
		t.Fatalf("no rm -f: %s", calls)
	}
	// Once the run has ended its name is gone from the registry.
	cancel()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("run did not end after cancel")
	}
	if n := KillActive(); n != 0 {
		t.Fatalf("name still registered after the run: %d", n)
	}
}

func TestRunSpecRefusesBadNestedNames(t *testing.T) {
	d := fakePodman(t, "ok")
	h64 := strings.Repeat("a", 64)
	for _, n := range []string{"h/" + h64 + "/x/body.go", "h/../main.go", "h/" + h64[:63] + "/body.go", "H/" + h64 + "/body.go",
		"/abs.go", "h/" + h64 + "/body.txt", "h/" + h64 + "/body.go\x00", "x/" + h64 + "/body.go", "h/" + h64 + "//body.go", "h/" + h64 + "/main.go", "h"} {
		lock := filepath.Join(t.TempDir(), "lock")
		p := proj()
		p.Files[n] = []byte("x")
		_, err := Runner{LockPath: lock}.RunSpec(context.Background(), pySpec(), p, nil)
		if err == nil || err.Error() != "invalid project file name" {
			t.Errorf("name %q: err %v", n, err)
		}
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Errorf("name %q: lock taken before the check", n)
		}
	}
	if _, err := os.Stat(filepath.Join(d, "calls")); !os.IsNotExist(err) {
		t.Fatal("podman ran for a refused name")
	}
}

func TestRunSpecWritesNestedDirs(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	d := fakePodman(t, "ok")
	h64 := strings.Repeat("b", 64)
	p := proj()
	p.Files["h/"+h64+"/body.go"] = []byte("package helper")
	p.Files["h/"+h64+"/types.go"] = []byte("package helper")
	if _, err := (Runner{LockPath: filepath.Join(t.TempDir(), "lock")}).RunSpec(context.Background(), pySpec(), p, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(d, "tree"))
	got := strings.Fields(string(b))
	want := []string{".", "755", "./go.mod", "644", "./h", "755", "./h/" + h64, "755", "./h/" + h64 + "/body.go", "644",
		"./h/" + h64 + "/types.go", "644", "./main.go", "644"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("tree %v, want %v", got, want)
	}
}
