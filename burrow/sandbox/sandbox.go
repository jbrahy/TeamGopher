// Package sandbox runs a generated Go project in a locked-down rootless podman container.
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
	"strings"
	"syscall"
	"time"

	"github.com/TeamGopher/burrow/plugin/gocode"
)

const (
	defaultImage   = "localhost/burrow-go:1"
	defaultPodman  = "podman"
	defaultTimeout = 90 * time.Second
	maxStdout      = 1 << 20
	maxStderr      = 8 << 10
	compileExit    = 97
	cleanupTimeout = 20 * time.Second
	lockPoll       = 100 * time.Millisecond
	lockName       = "burrow-sandbox.lock"
)

// script builds the project and execs the binary. A failed build exits compileExit
// with the compiler output on stderr, so build and run output stay separable.
const script = "go build -o /tmp/h . || exit 97; exec /tmp/h"

// ErrTimeout is returned when compile plus run exceeds the time limit.
var ErrTimeout = errors.New("sandbox timeout")

// ErrOutputTooLarge is returned when the program prints more than 1 MiB to stdout.
var ErrOutputTooLarge = errors.New("sandbox output too large")

// ErrCompile is wrapped by the error Run returns when the project fails to
// build; the message carries the compiler output.
var ErrCompile = errors.New("compile error")

// Runner runs projects in containers. The zero value uses podman and localhost/burrow-go:1.
type Runner struct {
	// Image is the container image; empty means localhost/burrow-go:1.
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

// Run writes p to a temporary directory, builds and runs it in a container with stdin
// on its standard input, and returns its stdout. A failed build is a "compile error"
// carrying up to 8 KiB of compiler output; a failed run carries up to 8 KiB of stderr.
func (r Runner) Run(ctx context.Context, p gocode.Project, stdin []byte) ([]byte, error) {
	for name := range p.Files {
		if !validName(name) {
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
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	name, err := newName()
	if err != nil {
		return nil, err
	}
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
		if err := os.WriteFile(filepath.Join(dir, fn), data, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", fn, err)
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout := &limitWriter{max: maxStdout, cancel: cancel}
	stderr := &limitWriter{max: maxStderr, discard: true}
	cmd := exec.CommandContext(runCtx, podman, r.args(name, dir)...)
	cmd.Env = podmanEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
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
		case compileExit:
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

func (r Runner) args(name, dir string) []string {
	image := r.Image
	if image == "" {
		image = defaultImage
	}
	return []string{
		"run", "--rm", "-i", "--name", name,
		"--network=none", "--read-only", "--cap-drop=all",
		"--security-opt=no-new-privileges", "--pids-limit=256", "--memory=512m", "--cpus=1",
		"--cpu-shares=128",
		"--user=65534:65534", "--tmpfs", "/tmp:rw,exec,size=256m",
		"-v", dir + ":/work:ro,Z", "-w", "/work",
		"-e", "GOCACHE=/tmp/gocache", "-e", "GOFLAGS=-mod=mod", "-e", "GOPROXY=off", "-e", "CGO_ENABLED=0",
		image, "sh", "-c", script,
	}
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

func validName(n string) bool {
	return n != "" && n != "." && !strings.Contains(n, "..") &&
		!strings.ContainsAny(n, "/\\\x00") && !filepath.IsAbs(n)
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
