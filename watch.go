package papurika

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// WatchState is the condition Watch blocks for.
type WatchState int

const (
	// WatchAllReturned is satisfied when every targeted minion of a jid returned.
	WatchAllReturned WatchState = iota
	// WatchJobDone is satisfied as soon as a jid has any returns (the master has
	// begun completing it).
	WatchJobDone
)

// Watch blocks until each jid reaches the desired state, returning the current
// normalized Result per jid.
//
// The jids are watched concurrently, and the deadline (ctx or WithDeadline)
// bounds the whole call: "wait at most this long for all of these". The
// returned map has an entry for EVERY jid, however the call ends -- so a jid
// is never "not checked" -- and each entry's Reason says how its watch ended:
//
//   - already in the target state: returned IMMEDIATELY from an authoritative
//     GET /jobs/<jid> snapshot taken before any blocking, so there is no deadlock;
//   - reached it while watching: ReasonAllReturned / ReasonSettled, or for
//     WatchJobDone a snapshot (ReasonNone) taken at the first return;
//   - deadline / cancel: its current snapshot, ReasonDeadline / ReasonCanceled;
//   - missing or aged out: ReasonStreamFatal, rather than blocking forever.
//
// The error is ctx's on a deadline or cancel; otherwise the per-jid failures
// (a lookup that failed, liveness checks that could not run), joined. A jid
// whose lookup failed has an entry with no minions and ReasonNone.
func (c *Client) Watch(ctx context.Context, jids []string, want WatchState, opts ...RunOption) (map[string]*Result, error) {
	cfg := buildRunConfig(opts)
	if cfg.deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.deadline)
		defer cancel()
	}
	cfg.untilAnyReturn = want == WatchJobDone

	out := make(map[string]*Result, len(jids))
	for _, jid := range jids {
		out[jid] = &Result{Commands: []CommandResult{{JID: jid}}} // replaced below
	}
	cfg, err := c.resolveLiveness(ctx, cfg)
	if err != nil {
		return out, err
	}

	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, jid := range uniq(jids) {
		wg.Add(1)
		go func(jid string) {
			defer wg.Done()
			res, err := c.watchOne(ctx, jid, want, cfg)
			mu.Lock()
			defer mu.Unlock()
			out[jid] = res
			if err != nil {
				errs = append(errs, err)
			}
		}(jid)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		for _, r := range out {
			if cr := r.Commands[0]; cr.Reason == ReasonDeadline || cr.Reason == ReasonCanceled {
				return out, err
			}
		}
	}
	return out, errors.Join(errs...)
}

// watchOne watches a single jid; it always returns a non-nil Result naming it.
func (c *Client) watchOne(ctx context.Context, jid string, want WatchState, cfg runConfig) (*Result, error) {
	// Only what cannot name a job is refused: salt accepts any jid a client
	// supplies, so a stricter shape check could refuse a real one.
	if jid == "" || strings.Contains(jid, "/") {
		return &Result{Commands: []CommandResult{{JID: jid}}},
			fmt.Errorf("%w: %q is not a jid", ErrMalformed, jid)
	}
	jr, err := c.Job(ctx, jid)
	if errors.Is(err, ErrJobNotFound) {
		return &Result{Commands: []CommandResult{{JID: jid, Reason: ReasonStreamFatal}}}, nil
	}
	if err != nil {
		cr := CommandResult{JID: jid}
		if ctx.Err() != nil {
			cr.Reason = ReasonDeadline
			if errors.Is(ctx.Err(), context.Canceled) {
				cr.Reason = ReasonCanceled
			}
			return &Result{Commands: []CommandResult{cr}}, nil
		}
		return &Result{Commands: []CommandResult{cr}}, fmt.Errorf("watching jid %s: %w", jid, err)
	}
	if watchSatisfied(jr, want) {
		return &Result{Commands: []CommandResult{jr.Result}}, nil
	}
	// Not yet there — gather until satisfied or ctx fires. gather subscribes to
	// events first and reconciles via /jobs, so it converges even across SSE
	// gaps; the upfront snapshot above guarantees we never block on a done job.
	job := Job{JID: jid, Targeted: jr.Meta.Minions, Fun: jr.Meta.Function}
	cr, gerr := c.gather(ctx, job, cfg)
	return &Result{Commands: []CommandResult{cr}}, gerr
}

func uniq(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func watchSatisfied(jr *JobResult, want WatchState) bool {
	switch want {
	case WatchJobDone:
		for _, m := range jr.Result.Minions {
			if m.Status == StatusResponded {
				return true
			}
		}
		return false
	default: // WatchAllReturned
		return jr.Complete
	}
}
