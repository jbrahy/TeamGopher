// Package localrun runs a generated Go project with the local Go toolchain.
// It is for local test use only, for repository bodies that were written and
// reviewed here; it is never wired into serve and gives no isolation.
package localrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/seed"
)

const (
	maxStdout    = 1 << 20
	buildTimeout = 120 * time.Second
	defaultRun   = 90 * time.Second
)

// Runner implements verify.Runner with the local Go toolchain. It builds each
// distinct project once and keeps the binary until Close. Safe for concurrent
// use; builds are serialised.
type Runner struct {
	// Timeout bounds one run (not the build); zero means the spec's Timeout,
	// or 90 seconds when that is zero too.
	Timeout time.Duration

	mu     sync.Mutex
	dir    string
	bins   map[string]string // project key -> binary path
	builds int
}

// RunSpec builds proj (once per distinct project) and runs it with stdin. The
// spec's image and script are ignored; only its Timeout is used.
func (r *Runner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	bin, work, err := r.build(ctx, p)
	if err != nil {
		return nil, err
	}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = spec.Timeout
	}
	if timeout == 0 {
		timeout = defaultRun
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &capWriter{max: maxStdout, cancel: cancel}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(runCtx, bin)
	cmd.Dir, cmd.Env = work, localEnv()
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = out, &stderr
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	switch {
	case out.exceeded:
		return nil, sandbox.ErrOutputTooLarge
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case runCtx.Err() != nil:
		return nil, sandbox.ErrTimeout
	case runErr == nil:
		return out.buf.Bytes(), nil
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		return nil, fmt.Errorf("harness exit %d: %s", ee.ExitCode(), stderr.String())
	}
	return nil, runErr
}

// Close removes every built binary and project directory.
func (r *Runner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dir != "" {
		_ = os.RemoveAll(r.dir)
	}
	r.dir, r.bins = "", nil
}

func localEnv() []string {
	return append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0", "GOTOOLCHAIN=local")
}

// key is the sha256 of the sorted file names and contents.
func key(p plugin.Project) string {
	names := make([]string, 0, len(p.Files))
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%d:%s\n%d:", len(n), n, len(p.Files[n]))
		h.Write(p.Files[n])
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (r *Runner) build(ctx context.Context, p plugin.Project) (bin, work string, err error) {
	for n := range p.Files {
		if !plugin.ValidProjectPath(n) {
			return "", "", fmt.Errorf("project file name %q is not a valid project path", n)
		}
	}
	goBin, skip := seed.LocalGo()
	if skip != "" {
		return "", "", errors.New(skip)
	}
	k := key(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dir == "" {
		if r.dir, err = os.MkdirTemp("", "burrow-localrun-"); err != nil {
			return "", "", err
		}
		r.bins = map[string]string{}
	}
	work = filepath.Join(r.dir, k)
	if b, ok := r.bins[k]; ok {
		return b, work, nil
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return "", "", err
	}
	for n, b := range p.Files {
		if sub := filepath.Dir(n); sub != "." {
			if err := os.MkdirAll(filepath.Join(work, sub), 0o700); err != nil {
				return "", "", err
			}
		}
		if err := os.WriteFile(filepath.Join(work, n), b, 0o600); err != nil {
			return "", "", err
		}
	}
	bctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	exe := filepath.Join(r.dir, k+".bin")
	cmd := exec.CommandContext(bctx, goBin, "build", "-o", exe, ".")
	cmd.Dir, cmd.Env = work, localEnv()
	r.builds++
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("%w: go build: %v\n%s", sandbox.ErrCompile, err, out)
	}
	r.bins[k] = exe
	return exe, work, nil
}

// capWriter collects output up to max bytes; past that it cancels the run.
type capWriter struct {
	buf      bytes.Buffer
	max      int
	exceeded bool
	cancel   context.CancelFunc
}

func (w *capWriter) Write(b []byte) (int, error) {
	if w.buf.Len()+len(b) > w.max {
		w.exceeded = true
		w.cancel()
		return 0, errors.New("stdout limit exceeded")
	}
	return w.buf.Write(b)
}
