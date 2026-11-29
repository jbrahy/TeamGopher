// Package sandbox runs a generated project in a locked-down rootless podman container.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/TeamGopher/burrow/plugin"
)

const (
	defaultImage   = "localhost/burrow-go:1"
	defaultPodman  = "podman"
	defaultTimeout = 90 * time.Second
	maxStdout      = 1 << 20
	maxStderr      = 8 << 10
	cleanupTimeout = 20 * time.Second
	// containerSlackSeconds is added to the run timeout for podman's own limit.
	containerSlackSeconds = 15
	minTimeout            = time.Second
	maxTimeout            = 300 * time.Second
	maxMemoryMiB          = 1024
	maxTmpfsMiB           = 512
	lockPoll              = 100 * time.Millisecond
	lockName              = "burrow-sandbox.lock"
)

// script builds the project and execs the binary. A failed build exits plugin.CompileExit (97)
// with the compiler output on stderr, so build and run output stay separable.
const script = "go build -o /tmp/h . || exit 97; exec /tmp/h"

var (
	imagePattern = regexp.MustCompile(`^localhost/burrow-[a-z0-9-]+:[0-9]+$`)
	sizePattern  = regexp.MustCompile(`^([0-9]+)([mg])$`)
	envPattern   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*=[^\x00-\x1f\x7f]*$`)
)

// ErrTimeout is returned when compile plus run exceeds the time limit.
var ErrTimeout = errors.New("sandbox timeout")

// ErrOutputTooLarge is returned when the program prints more than 1 MiB to stdout.
var ErrOutputTooLarge = errors.New("sandbox output too large")

// ErrCompile is wrapped by the error Run returns when the project fails to
// build; the message carries the compiler output.
var ErrCompile = errors.New("compile error")

// Runner runs projects in containers. The zero value uses podman and localhost/burrow-go:1.
type Runner struct {
	// Image is the container image for Run; empty means localhost/burrow-go:1. RunSpec
	// ignores it and uses the image in the plug-in spec.
	Image string
	// Podman is the podman executable; empty means "podman" from PATH.
	Podman string
	// Timeout bounds compile plus run; zero means 90 seconds.
	Timeout time.Duration
	// LockPath is the lock file that serializes runs on a host; empty means
	// burrow/burrow-sandbox.lock under $XDG_RUNTIME_DIR (when set and absolute) or
	// under os.UserCacheDir(), in a directory created 0700. TMPDIR is not used.
	LockPath string
}

// goSpec is the run spec for Go projects with the Runner's Image override applied.
func (r Runner) goSpec() plugin.RunSpec {
	image := r.Image
	if image == "" {
		image = defaultImage
	}
	return plugin.RunSpec{
		Image:     image,
		Script:    script,
		Env:       []string{"GOCACHE=/tmp/gocache", "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0"},
		Timeout:   defaultTimeout,
		Memory:    "512m",
		TmpfsSize: "256m",
	}
}

// Run runs a Go project: RunSpec with the Go defaults and the Runner's Image override.
func (r Runner) Run(ctx context.Context, p plugin.Project, stdin []byte) ([]byte, error) {
	return r.RunSpec(ctx, r.goSpec(), p, stdin)
}

// validSize reports whether v is digits plus m or g and at most maxMiB mebibytes.
func validSize(v string, maxMiB int) bool {
	m := sizePattern.FindStringSubmatch(v)
	if m == nil || len(m[1]) > 6 {
		return false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	if m[2] == "g" {
		n *= 1024
	}
	return n >= 1 && n <= maxMiB
}

// validateSpec rejects a spec that could widen the container's limits or reach the service's environment.
func validateSpec(s plugin.RunSpec) error {
	switch {
	case !imagePattern.MatchString(s.Image):
		return errors.New("invalid run spec: image")
	case !validSize(s.Memory, maxMemoryMiB):
		return errors.New("invalid run spec: memory")
	case !validSize(s.TmpfsSize, maxTmpfsMiB):
		return errors.New("invalid run spec: tmpfs size")
	case s.Timeout < minTimeout || s.Timeout > maxTimeout:
		return errors.New("invalid run spec: timeout")
	}
	for _, e := range s.Env {
		if !envPattern.MatchString(e) || strings.HasPrefix(e, "BURROW_") {
			return errors.New("invalid run spec: env")
		}
	}
	return nil
}

// RunSpec writes p to a temporary directory, builds and runs it in a container described by
// spec with stdin on its standard input, and returns its stdout. A failed build (exit 97) is a
// "compile error" carrying up to 8 KiB of compiler output; a failed run carries up to 8 KiB of
// stderr. An invalid spec is rejected before anything runs. Runner.Timeout, when set,
// overrides spec.Timeout.
func (r Runner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	for name := range p.Files {
		if !plugin.ValidProjectPath(name) {
			return nil, errors.New("invalid project file name")
		}
	}
	// Wait for our turn before the run timeout starts, so queueing never eats the run budget.
	release, err := r.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	podman := r.Podman
	if podman == "" {
		podman = defaultPodman
	}
	timeout := spec.Timeout
	if r.Timeout > 0 {
		timeout = r.Timeout
	}
	name, err := newName()
	if err != nil {
		return nil, err
	}
	defer registerActive(name, podman)()
	dir, err := os.MkdirTemp("", "burrow-")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("unexpected temp dir %q", dir)
	}
	defer os.RemoveAll(dir)
	// The container user maps to a subuid that is neither owner nor group, so the
	// directory must be world readable and searchable.
	if err := os.Chmod(dir, 0o755); err != nil {
		return nil, fmt.Errorf("chmod temp dir: %w", err)
	}
	for fn, data := range p.Files {
		if sub := filepath.Dir(fn); sub != "." {
			// Only the h/<hash> shape passes ValidProjectPath. Chmod because MkdirAll honors the umask.
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				return nil, fmt.Errorf("create %s: %w", sub, err)
			}
			for _, d := range []string{"h", sub} {
				if err := os.Chmod(filepath.Join(dir, d), 0o755); err != nil {
					return nil, fmt.Errorf("chmod %s: %w", d, err)
				}
			}
		}
		if err := os.WriteFile(filepath.Join(dir, fn), data, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", fn, err)
		}
		// WriteFile honors the umask; the container user needs to read the file.
		if err := os.Chmod(filepath.Join(dir, fn), 0o644); err != nil {
			return nil, fmt.Errorf("chmod %s: %w", fn, err)
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout := &limitWriter{max: maxStdout, cancel: cancel}
	stderr := &limitWriter{max: maxStderr, discard: true}
	runSpec := spec
	runSpec.Timeout = timeout // the effective limit, which Runner.Timeout may override
	cmd := exec.CommandContext(runCtx, podman, r.args(name, dir, runSpec)...)
	cmd.Env = podmanEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	// podman leads its own process group, so a terminal Ctrl-C (SIGINT to the
	// foreground group) does not kill a run in progress; a cancelled context
	// kills the whole group instead of only podman.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	runErr := cmd.Run()

	if runErr != nil || runCtx.Err() != nil {
		cleanup(podman, name)
	}
	switch {
	case stdout.exceeded:
		return nil, ErrOutputTooLarge
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case runCtx.Err() != nil:
		return nil, ErrTimeout
	case runErr == nil:
		return stdout.buf.Bytes(), nil
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		text := strings.TrimSpace(stderr.buf.String())
		switch ee.ExitCode() {
		case plugin.CompileExit:
			return nil, fmt.Errorf("%w: %s", ErrCompile, text)
		case 125, 126, 127:
			return nil, fmt.Errorf("podman error: %s", text)
		}
		return nil, fmt.Errorf("harness exit %d: %s", ee.ExitCode(), text)
	}
	return nil, fmt.Errorf("run container: %w", runErr)
}

// acquire takes the exclusive host-wide run lock, polling until ctx is done, and
// returns the function that releases it.
func (r Runner) acquire(ctx context.Context) (func(), error) {
	path := r.LockPath
	if path == "" {
		var err error
		if path, err = defaultLockPath(); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open sandbox lock %s (another user may own it): %w", path, err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			f.Close()
			return nil, fmt.Errorf("lock sandbox: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("wait for sandbox lock: %w", ctx.Err())
		case <-time.After(lockPoll):
		}
	}
}

// defaultLockPath returns the default lock file path, creating its private
// directory. The directory lives under XDG_RUNTIME_DIR (when absolute) or the
// user cache directory, never in a shared world-writable directory, so another
// user cannot pre-create the lock.
func defaultLockPath() (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" || !filepath.IsAbs(base) {
		var err error
		if base, err = os.UserCacheDir(); err != nil {
			return "", fmt.Errorf("find sandbox lock directory: %w", err)
		}
	}
	dir := filepath.Join(base, "burrow")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create sandbox lock directory %s: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("check sandbox lock directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("sandbox lock directory %s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("sandbox lock directory %s is not owned by the current user", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("sandbox lock directory %s has mode %o, want no group or other access", dir, fi.Mode().Perm())
	}
	return filepath.Join(dir, lockName), nil
}

// containerTimeout is the lifetime podman itself enforces (conmon kills the
// container), in whole seconds: the run timeout rounded up plus slack, so the
// container ends even if burrow is gone.
func containerTimeout(d time.Duration) int {
	return int((d+time.Second-1)/time.Second) + containerSlackSeconds
}

func (r Runner) args(name, dir string, spec plugin.RunSpec) []string {
	a := []string{
		"run", "--rm", "-i", "--name", name,
		"--network=none", "--read-only", "--cap-drop=all",
		"--security-opt=no-new-privileges", "--pids-limit=256", "--memory=" + spec.Memory, "--cpus=1",
		"--cpu-shares=128", fmt.Sprintf("--timeout=%d", containerTimeout(spec.Timeout)),
		"--user=65534:65534", "--tmpfs", "/tmp:rw,exec,size=" + spec.TmpfsSize,
		"-v", dir + ":/work:ro,Z", "-w", "/work",
	}
	for _, e := range spec.Env {
		a = append(a, "-e", e)
	}
	return append(a, spec.Image, "sh", "-c", spec.Script)
}

// podmanEnv returns env without any BURROW_ variable (the service's DSN and token path must not
// reach podman or anything it starts).
func podmanEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "BURROW_") {
			out = append(out, kv)
		}
	}
	return out
}

func cleanup(podman, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, podman, "rm", "-f", "--time=0", name)
	c.Env = podmanEnv(os.Environ())
	_ = c.Run()
}

func newName() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random name: %w", err)
	}
	return "burrow-" + hex.EncodeToString(b), nil
}

// limitWriter keeps up to max bytes. Past the cap it either drops the excess (discard)
// or marks itself exceeded, cancels the run and fails the write.
type limitWriter struct {
	buf      bytes.Buffer
	max      int
	discard  bool
	exceeded bool
	cancel   context.CancelFunc
}

func (w *limitWriter) Write(p []byte) (int, error) {
	room := w.max - w.buf.Len()
	if len(p) <= room {
		return w.buf.Write(p)
	}
	w.buf.Write(p[:room])
	if w.discard {
		return len(p), nil
	}
	w.exceeded = true
	if w.cancel != nil {
		w.cancel()
	}
	return room, errors.New("output limit exceeded")
}

var active = struct {
	mu sync.Mutex
	m  map[string]string // container name -> podman executable
}{m: map[string]string{}}

// registerActive records a running container and returns the function that
// forgets it.
func registerActive(name, podman string) func() {
	active.mu.Lock()
	active.m[name] = podman
	active.mu.Unlock()
	return func() {
		active.mu.Lock()
		delete(active.m, name)
		active.mu.Unlock()
	}
}

// KillActive force-removes every container a Run is using now and returns how
// many it tried. A process that is about to exit calls it, because a podman
// child in its own process group would otherwise outlive it.
func KillActive() int {
	active.mu.Lock()
	snap := make(map[string]string, len(active.m))
	for n, p := range active.m {
		snap[n] = p
	}
	active.mu.Unlock()
	for n, p := range snap {
		cleanup(p, n)
	}
	return len(snap)
}
