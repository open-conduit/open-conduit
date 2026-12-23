package storage

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultPublishRetry tries a finished run's output up to seven times in
// all, over about sixteen seconds: longer than a passing fault of the
// artifact store, and shorter than the host waits for a stopped turn's
// result.
var DefaultPublishRetry = RetryPolicy{Attempts: 7, Backoff: func(n int) time.Duration {
	step := 250 * time.Millisecond << (n - 1)
	return step/2 + rand.N(step/2+1)
}}

// Publisher publishes what one finished run wrote. A store that fails is
// tried again under Retry, whose attempts are the run's and not each
// output's, so a store that stays down holds a run's result up once however
// much it wrote. Once they are spent each further output is tried once.
// What could not be published is named by Err, so no output is left out
// without saying so. The zero Retry is DefaultPublishRetry. A Publisher is
// for one goroutine.
type Publisher struct {
	Artifacts Artifacts
	Retry     RetryPolicy

	failed           int
	unstored, unread []string
}

// Publish publishes one output, called name to people. open opens its
// content afresh for each try. An error of open's is returned at once, and
// counts the output as lost unless it is fs.ErrNotExist (there is no such
// output). An error of ctx is returned as it is and counts nothing: the
// caller has stopped, and must record nothing for the run.
func (p *Publisher) Publish(ctx context.Context, name, mediaType string, open func() (io.ReadCloser, error)) (ArtifactRef, error) {
	var ref ArtifactRef
	var unopened error
	err := p.Do(ctx, func() error {
		content, err := open()
		if err != nil {
			unopened = err
			return nil
		}
		defer content.Close()
		w, err := p.Artifacts.Create(ctx, mediaType)
		if err != nil {
			return err
		}
		if _, err = io.Copy(w, content); err != nil {
			_ = w.Close()
			return err
		}
		ref, err = w.Commit(ctx)
		return err
	})
	switch {
	case unopened != nil:
		if !errors.Is(unopened, fs.ErrNotExist) {
			p.unread = append(p.unread, name)
		}
		return ArtifactRef{}, unopened
	case err != nil:
		if ctx.Err() == nil {
			p.unstored = append(p.unstored, name)
		}
		return ArtifactRef{}, err
	}
	return ref, nil
}

// Do runs once, one call or more on the store, again under the run's
// attempts while it fails. What trying again can't cure (ErrInvalid,
// ErrNotFound, ErrCorrupt, ErrUnsupported) is returned at once, and so is
// ctx's error once ctx has ended, whatever once answered.
func (p *Publisher) Do(ctx context.Context, once func() error) error {
	policy := p.Retry
	if policy.Attempts == 0 {
		policy = DefaultPublishRetry
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := once()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrCorrupt) || errors.Is(err, ErrUnsupported) {
			return err
		}
		if p.failed++; p.failed >= policy.Attempts {
			return err
		}
		if !policy.wait(ctx, p.failed) {
			return ctx.Err()
		}
	}
}

// Err says in one line, for people, which outputs were lost and why, ""
// when none was.
func (p *Publisher) Err() string {
	var parts []string
	if len(p.unstored) > 0 {
		parts = append(parts, named(p.unstored)+" could not be stored: the artifact store failed")
	}
	if len(p.unread) > 0 {
		parts = append(parts, named(p.unread)+" could not be read")
	}
	return strings.Join(parts, "; ")
}

// named lists at most five names.
func named(names []string) string {
	const most = 5
	if n := len(names); n > most {
		names = append(slices.Clone(names[:most]), strconv.Itoa(n-most)+" more")
	}
	return strings.ToValidUTF8(strings.Join(names, ", "), "")
}
