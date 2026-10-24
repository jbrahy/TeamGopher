package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
)

const (
	// maxBuilds bounds the builds the service holds at once, running and
	// waiting together: one runs and three wait. One worker runs them, so a
	// build uses at most 2 pooled connections at a time (the build package
	// needs 2 per concurrent build); a new build beyond the bound is ErrBusy.
	maxBuilds = 4
	// buildTimeout is the longest one build may run.
	buildTimeout = 45 * time.Minute
	// failTimeout bounds the bookkeeping that finishes a build row.
	failTimeout = 5 * time.Second
)

var buildIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// errBuildsBusy is ErrBusy for a full build queue.
var errBuildsBusy = fmt.Errorf("%w: builds", ErrBusy)

// errBuildsNotConfigured is returned by StartBuild when the service has no
// builder; the HTTP layer classes it as upstream:builds_not_configured.
var errBuildsNotConfigured = errors.New("builds are not configured")

// BuildStart is the answer to StartBuild. ID is empty when the language
// already has a served verified rendering (Status verified, Rendering set);
// otherwise Status is queued or running and Rendering is nil.
type BuildStart struct {
	ID, Key, Lang, Status string
	Rendering             *RenderingInfo
}

// BuildInfo is the state of one build. Rendering is the served rendering and
// is set only for a verified build. ErrorClass is set for a failed build.
type BuildInfo struct {
	ID, Key, Lang, Status, ErrorClass string
	Attempts                          int
	Rendering                         *RenderingInfo
	CreatedAt                         time.Time
	FinishedAt                        *time.Time
}

// buildRunner is the part of *build.Builder the service uses; tests replace it.
type buildRunner interface {
	Prepare(ctx context.Context, hash, lang, origin string) (served *catalog.Rendering, buildID string, err error)
	Run(ctx context.Context, buildID string) (build.Result, error)
}

type buildJob struct{ id, slot string }

// builder returns the build runner, or nil when builds are not configured.
func (s *Service) builder() buildRunner {
	if s.runner != nil {
		return s.runner
	}
	if s.Builder != nil {
		return s.Builder
	}
	return nil
}

func (s *Service) buildLog(format string, args ...any) {
	if s.BuildLog != nil {
		s.BuildLog(fmt.Sprintf(format, args...))
	}
}

// ModelSlot takes the slot that lets one model call run at a time and
// returns its release. Lookup verification and build translation share it.
func (s *Service) ModelSlot(ctx context.Context) (release func(), err error) {
	select {
	case s.verifier <- struct{}{}:
		return func() { <-s.verifier }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// StartBuilds starts the one worker that runs queued builds and gives the
// Builder the shared model slot if it has none. Each build runs for at most
// 45 minutes under a context derived from ctx: when ctx ends, the running
// build finishes failed with class canceled, and so does every waiting one
// (WaitBuilds). Call it once. Shutdown therefore waits for the running build
// and relies on the translator and the sandbox honoring cancellation
// promptly; a kill (for example systemd after its timeout) leaves the row
// running, and the next startup's sweep marks it interrupted.
func (s *Service) StartBuilds(ctx context.Context) {
	if s.Builder != nil && s.Builder.Slot == nil {
		s.Builder.Slot = s.ModelSlot
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case j := <-s.jobs:
				s.runJob(ctx, j)
			}
		}
	}()
}

// WaitBuilds waits for the worker to stop after the context given to
// StartBuilds ended, then fails every build still waiting as canceled.
func (s *Service) WaitBuilds() {
	s.workers.Wait()
	for {
		select {
		case j := <-s.jobs:
			s.finishFailed(j, "canceled")
		default:
			return
		}
	}
}

func (s *Service) release(slot string) {
	s.bmu.Lock()
	delete(s.active, slot)
	s.bmu.Unlock()
}

// finishFailed marks a build failed on a fresh context. A build that is
// already finished is left alone.
func (s *Service) finishFailed(j buildJob, class string) {
	defer s.release(j.slot)
	fctx, cancel := context.WithTimeout(context.Background(), failTimeout)
	defer cancel()
	if err := s.Catalog.FinishBuild(fctx, j.id, "failed", nil, class); err == nil {
		s.buildLog("build id=%s failed class=%s", j.id, class)
	}
}

func (s *Service) runJob(ctx context.Context, j buildJob) {
	if ctx.Err() != nil {
		s.finishFailed(j, "canceled")
		return
	}
	done := false
	defer func() {
		if p := recover(); p != nil {
			s.buildLog("build id=%s panic", j.id)
			s.finishFailed(j, "internal")
			return
		}
		if !done {
			s.release(j.slot)
		}
	}()
	bctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	res, err := s.builder().Run(bctx, j.id)
	switch {
	case err == nil:
		s.buildLog("build id=%s verified attempts=%d", j.id, res.Attempts)
	default:
		var f *build.Failed
		if errors.As(err, &f) {
			s.buildLog("build id=%s failed class=%s attempts=%d", j.id, f.Class, f.Attempts)
			break
		}
		// Run failed before it could finish the row itself (for example a
		// database error reading it): the build package calls that upstream.
		class := "upstream"
		if bctx.Err() != nil {
			class = "canceled"
		}
		done = true
		s.finishFailed(j, class)
	}
}

// keyOf returns the path@12hex key of the function with the given hash.
func (s *Service) keyOf(ctx context.Context, hash string) (string, error) {
	c, err := s.Catalog.Get(ctx, hash)
	if err != nil {
		return "", fmt.Errorf("load contract: %w", err)
	}
	k, err := c.Key()
	if err != nil {
		return "", fmt.Errorf("derive key: %w", err)
	}
	k.Hash = hash
	return k.String(), nil
}

func renderingInfo(r catalog.Rendering) *RenderingInfo {
	info := &RenderingInfo{Lang: r.Lang, Version: r.Version, Body: r.Body, BehaviorHash: r.BehaviorHash, ContentHash: r.ContentHash}
	if r.VerifiedAt != nil {
		info.VerifiedAt = *r.VerifiedAt
	}
	return info
}

// StartBuild starts building the lang rendering of the function named by ref
// (the full hash or path@prefix) from its verified Go rendering. A served
// rendering comes back at once with no id. A build already waiting or running
// for the same function and language returns its id and creates no second
// row. At most 4 builds (one running, three waiting) are held; a new one
// beyond that is ErrBusy and creates no row. An unknown lang, a malformed or
// ambiguous ref wraps ErrInvalid, an unknown function wraps catalog.ErrNotFound
// and a function with no verified Go rendering wraps verify.ErrNoReference.
// The build runs on the worker started by StartBuilds, not on ctx.
func (s *Service) StartBuild(ctx context.Context, ref, lang string) (BuildStart, error) {
	if _, err := s.language(lang); err != nil {
		return BuildStart{}, err
	}
	if !validKeyText(ref) || !keyRefRE.MatchString(ref) {
		return BuildStart{}, fmt.Errorf("%w: key must be 64 hex characters or path@hash-prefix", ErrInvalid)
	}
	b := s.builder()
	if b == nil {
		return BuildStart{}, errBuildsNotConfigured
	}
	hash, err := s.Catalog.ResolveKey(ctx, ref)
	if err != nil {
		return BuildStart{}, mapResolveError(err)
	}
	key, err := s.keyOf(ctx, hash)
	if err != nil {
		return BuildStart{}, err
	}
	out := BuildStart{Key: key, Lang: lang, Status: "queued"}
	slot := hash + "/" + lang

	// The lock spans Prepare so two requests for one slot cannot both create
	// a row. It also serializes the DB reads below; with one build running at
	// a time that is acceptable.
	s.bmu.Lock()
	defer s.bmu.Unlock()
	if id, ok := s.active[slot]; ok {
		out.ID = id
		// The row may already be finished while the slot is not yet released:
		// report its real state.
		if bd, err := s.Catalog.GetBuild(ctx, id); err == nil {
			out.Status = bd.Status
			if bd.Status == "verified" {
				if r, err := s.Catalog.VerifiedBody(ctx, hash, lang); err == nil {
					out.ID, out.Rendering = "", renderingInfo(r)
				}
			}
		}
		return out, nil
	}
	if len(s.active) >= maxBuilds {
		r, err := s.Catalog.VerifiedBody(ctx, hash, lang)
		if err == nil {
			out.Status, out.Rendering = "verified", renderingInfo(r)
			return out, nil
		}
		if !errors.Is(err, catalog.ErrNotFound) {
			return BuildStart{}, fmt.Errorf("load rendering: %w", err)
		}
		return BuildStart{}, errBuildsBusy
	}
	served, id, err := b.Prepare(ctx, hash, lang, "http")
	if err != nil {
		return BuildStart{}, err
	}
	if served != nil {
		out.Status, out.Rendering = "verified", renderingInfo(*served)
		return out, nil
	}
	s.active[slot] = id
	s.jobs <- buildJob{id: id, slot: slot}
	out.ID = id
	return out, nil
}

// BuildStatus returns the state of a build. An id that is not 32 lowercase
// hex characters wraps ErrInvalid and an unknown one wraps catalog.ErrNotFound.
func (s *Service) BuildStatus(ctx context.Context, id string) (BuildInfo, error) {
	if !buildIDRE.MatchString(id) {
		return BuildInfo{}, fmt.Errorf("%w: build id must be 32 hex characters", ErrInvalid)
	}
	bd, err := s.Catalog.GetBuild(ctx, id)
	if err != nil {
		return BuildInfo{}, err
	}
	key, err := s.keyOf(ctx, bd.IntentHash)
	if err != nil {
		return BuildInfo{}, err
	}
	out := BuildInfo{ID: bd.ID, Key: key, Lang: bd.Lang, Status: bd.Status, ErrorClass: bd.ErrorClass,
		Attempts: bd.Attempts, CreatedAt: bd.CreatedAt, FinishedAt: bd.FinishedAt}
	if bd.Status == "verified" {
		r, err := s.Catalog.VerifiedBody(ctx, bd.IntentHash, bd.Lang)
		switch {
		case err == nil:
			out.Rendering = renderingInfo(r)
		case !errors.Is(err, catalog.ErrNotFound):
			return BuildInfo{}, fmt.Errorf("load rendering: %w", err)
		}
	}
	return out, nil
}
