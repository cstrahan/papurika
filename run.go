package papurika

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"
)

// Poll cadence for the /jobs reconciliation safety net. Package vars so tests
// can shrink them; /jobs polling is not free (spawns a runner per call), so the
// first poll is lazy and the interval backs off.
var (
	initialPollDelay = 2 * time.Second
	pollBackoffMax   = 10 * time.Second
)

// Source identifies where a gathered minion result came from.
type Source int

const (
	SourceEvent   Source = iota // arrived via /events SSE
	SourcePoll                  // backfilled via /jobs polling
	SourceMissing               // master flagged the minion absent (salt/job/<jid>/new)
	SourceFindJob               // settled no-response after a saltutil.find_job liveness check
)

// Update is a streamed per-minion progress event (delivered to OnUpdate).
type Update struct {
	JID    string
	Minion MinionResult
	Source Source
}

// Job is the identity of a submitted async job.
type Job struct {
	JID      string
	Targeted []string
	Fun      string
	Client   ClientType
}

// Submission is the result of a fire-and-forget Submit: the jid(s) only.
type Submission struct {
	Jobs []Job
}

// JIDs returns the submitted jids.
func (s *Submission) JIDs() []string {
	out := make([]string, 0, len(s.Jobs))
	for _, j := range s.Jobs {
		out = append(out, j.JID)
	}
	return out
}

type runConfig struct {
	deadline         time.Duration
	saltTimeout      time.Duration
	gatherTimeout    time.Duration
	onUpdate         func(Update)
	onSubmit         func(Job)
	killOnCancel     bool
	serverBatch      bool // true => JobSpec.Batch goes through salt's local_batch
	batchConcurrency int  // max client-batch chunks gathered concurrently
	untilAnyReturn   bool // Watch(WatchJobDone): stop at the first return
}

// Salt's own defaults for the master settings `timeout` and
// `gather_job_timeout`, which are what the liveness timings default to.
// papurika does not read the master's values unless asked to
// (WithMasterLivenessTimeouts): see WithLivenessTimeouts.
const (
	DefaultSaltTimeout      = 5 * time.Second
	DefaultGatherJobTimeout = 10 * time.Second
)

// defaultRunConfig imposes no wall-clock bound: there is no default hard
// deadline (WithDeadline), so a caller opts into one explicitly. The liveness
// timings (WithSaltTimeout / WithGatherTimeout) are not bounds either: they
// pace the saltutil.find_job checks that tell a minion still running the job
// (keep waiting, however long) from one that is not (settle it). Left unset,
// they come from the Client (WithLivenessTimeouts / WithMasterLivenessTimeouts),
// else salt's defaults.
func defaultRunConfig() runConfig {
	return runConfig{batchConcurrency: 8}
}

// RunOption configures Run/Submit/Watch.
type RunOption func(*runConfig)

// WithDeadline bounds the whole operation in wall-clock time (a convenience over
// setting a deadline on ctx). The job keeps running on the master past it.
func WithDeadline(d time.Duration) RunOption { return func(c *runConfig) { c.deadline = d } }

// WithSaltTimeout and WithGatherTimeout set the liveness timings for one call,
// with the meanings salt gives its own `timeout` and `gather_job_timeout`:
//
//   - WithSaltTimeout: how long returns may stay quiet before papurika asks
//     the minions still pending, with saltutil.find_job, whether they are
//     running the job. Each new return restarts it.
//   - WithGatherTimeout: how long that check waits for their answers.
//
// A minion is settled as StatusNoResponse only after it fails two checks in a
// row -- it does not answer, or answers that it is not running the job -- so a
// dead minion is reported after roughly 2 × (salt + gather) timeout. A minion
// that says it is still running is waited for, however long the job takes.
// Neither is a bound on the call: that is the context, or WithDeadline.
//
// Unset, each comes from the Client (WithLivenessTimeouts,
// WithMasterLivenessTimeouts), else DefaultSaltTimeout / DefaultGatherJobTimeout.
func WithSaltTimeout(d time.Duration) RunOption   { return func(c *runConfig) { c.saltTimeout = d } }
func WithGatherTimeout(d time.Duration) RunOption { return func(c *runConfig) { c.gatherTimeout = d } }

// OnUpdate registers a per-minion progress callback.
func WithOnUpdate(fn func(Update)) RunOption { return func(c *runConfig) { c.onUpdate = fn } }

// WithOnSubmit registers a callback invoked once per async job the moment it is
// submitted (jid + targeted set known), before gathering begins — the hook that
// lets a streaming consumer record the jid before any return arrives, so an
// interrupt can never lose it. For client-side batching it fires once per chunk
// jid (possibly concurrently — the callback must be safe for concurrent use).
func WithOnSubmit(fn func(Job)) RunOption { return func(c *runConfig) { c.onSubmit = fn } }

// WithKillOnCancel sends saltutil.kill_job when ctx is canceled (default: leave
// the job running, jid recoverable).
func WithKillOnCancel(v bool) RunOption { return func(c *runConfig) { c.killOnCancel = v } }

// WithServerBatch routes JobSpec.Batch through salt's own local_batch instead
// of papurika's client-side fan-out (the default).
//
// The master orchestrates the waves and the run survives this process dying,
// which is the right trade for a very large fleet or an unattended job. The
// cost is severe and inherent to salt-api, not to papurika: the call is a
// synchronous POST whose entire response is buffered until the job completes,
// so there is **no jid and no progress** (verified — see async.md §F). That is
// why it is opt-in, and why Submit rejects it outright: "fire and forget, here
// are the jids" is not something local_batch can do.
func WithServerBatch() RunOption { return func(c *runConfig) { c.serverBatch = true } }

// WithBatchConcurrency caps how many client-side-batch chunks are gathered at
// once (default 8; n < 1 is treated as 1). It applies to client-side batching only:
// server-side local_batch has no separate concurrency knob — there the batch
// size IS the concurrency (the master serializes the waves), so tune that with
// the batch size instead. Lower it to be gentle on the master (e.g. GPG-pillar
// render load); raise it to drain a large fleet faster.
func WithBatchConcurrency(n int) RunOption { return func(c *runConfig) { c.batchConcurrency = n } }

func buildRunConfig(opts []RunOption) runConfig {
	c := defaultRunConfig()
	for _, fn := range opts {
		fn(&c)
	}
	return c
}

// Submit fires an async job (or batched jobs) and returns immediately with the
// jid(s). No gathering is performed.
//
// WithServerBatch is rejected here. salt's local_batch is a synchronous call
// that returns no jid at all, so there is nothing for Submit to hand back —
// and the old behavior, silently dropping the batch size and publishing one
// job to the whole target, was worse than any error: the caller asked to limit
// the blast radius and got the opposite.
func (c *Client) Submit(ctx context.Context, spec JobSpec, opts ...RunOption) (*Submission, error) {
	cfg := buildRunConfig(opts)
	if spec.Batch != "" {
		if cfg.serverBatch {
			return nil, fmt.Errorf("%w: Submit cannot use server-side batching — salt's local_batch is synchronous and returns no jid; drop WithServerBatch to batch client-side, or use Run", ErrUnsupported)
		}
		return c.submitClientBatch(ctx, spec, cfg)
	}
	job, err := c.submitOne(ctx, spec)
	if errors.Is(err, errNoMatch) {
		return &Submission{}, nil // nothing matched; no jids
	}
	if err != nil {
		return nil, err
	}
	return &Submission{Jobs: []Job{job}}, nil
}

// errNoMatch is an internal sentinel: the async submit matched no minion
// (salt returns {"return":[{}]} with no jid). It is not an error to the caller —
// Run/Submit translate it to an empty result.
var errNoMatch = errors.New("papurika: target matched no minion")

// submitOne POSTs a single local_async job and returns its identity.
//
// It mints the jid itself rather than letting the master do it, which is what
// makes a lost response recoverable: when the POST fails ambiguously we already
// know the jid to ask about. See reconcileSubmit.
func (c *Client) submitOne(ctx context.Context, spec JobSpec) (Job, error) {
	cmd := spec.command(ClientLocalAsync)
	if cmd.JID == "" {
		cmd.JID = newJID()
	}
	job, err := c.sendJob(ctx, spec, cmd)
	if err != nil && !errors.Is(err, errNoMatch) {
		job, err = c.reconcileSubmit(ctx, spec, cmd, err)
		if err != nil && submitMayHaveLanded(err) {
			// The error already says so in words; this makes the jid
			// available to code too, so the result can carry it.
			job = Job{JID: cmd.JID, Fun: spec.Fun, Client: ClientLocalAsync}
		}
	}
	return job, err
}

// submitMayHaveLanded reports whether a failed submit leaves it possible that
// the job exists. Only a request salt understood and rejected rules it out.
func submitMayHaveLanded(err error) bool {
	return !errors.Is(err, ErrAuthDenied) && !errors.Is(err, ErrAuthFailure) &&
		!errors.Is(err, ErrMalformed) && !errors.Is(err, ErrUnsupported)
}

// unknownSubmitResult is what Run returns when the submit failed: empty, or
// -- when the job may exist -- naming its jid, so the caller can look.
func unknownSubmitResult(spec JobSpec, job Job) *Result {
	if job.JID == "" {
		return &Result{}
	}
	return &Result{Commands: []CommandResult{{
		Client: ClientLocal, Fun: spec.Fun, JID: job.JID, Minions: map[string]MinionResult{},
	}}}
}

// sendJob POSTs the job and reads its identity out of the response.
func (c *Client) sendJob(ctx context.Context, spec JobSpec, cmd Command) (Job, error) {
	res, err := c.Exec(ctx, cmd)
	if err != nil {
		return Job{}, err
	}
	cr := res.Commands[0]
	if cr.JID == "" {
		// No jid + no targeted minions => the target matched nothing.
		if len(cr.Targeted) == 0 {
			return Job{}, errNoMatch
		}
		return Job{}, apiError(ErrMalformed, 0, "", string(cr.Raw()), ModuleUnknown)
	}
	return Job{JID: cr.JID, Targeted: cr.Targeted, Fun: spec.Fun, Client: ClientLocalAsync}, nil
}

// reconcileSubmit decides what a failed submit means, now that we know the jid
// it would have used.
//
// The master writes the job-cache entry (_prep_jid, then save_load inside
// _prep_pub) strictly BEFORE it publishes to minions (_send_pub) — verified
// against salt's source and live, see cherrypy_learnings.md. So the question
// "did /jobs/<jid> resolve?" answers "did anything execute?" in the only
// direction that matters:
//
//   - not found  => save_load never ran => _send_pub never ran => nothing
//     executed, and re-sending is safe no matter what the command does.
//   - found      => the job exists and may be running right now. Adopt it and
//     gather; never re-send, or we double-execute.
//   - can't tell => the master is unreachable enough that we cannot ask. Only
//     here does Command.ResendOnUnknown get a say.
//
// The failure that is NOT ambiguous — one that proves the request never left —
// was already retried by the transport, so anything arriving here is either
// ambiguous or terminal.
func (c *Client) reconcileSubmit(ctx context.Context, spec JobSpec, cmd Command, subErr error) (Job, error) {
	if !isAmbiguousSubmit(subErr) || ctx.Err() != nil {
		return Job{}, subErr
	}
	c.log.Warn("submit failed ambiguously; reconciling against the job cache",
		"jid", cmd.JID, "fun", spec.Fun, "err", subErr)

	jr, err := c.Job(ctx, cmd.JID)
	switch {
	case err == nil && jr != nil:
		// The job exists. Adopt it rather than submitting again.
		targeted := jr.Result.Targeted
		c.log.Info("submit landed after all; adopting the existing job", "jid", cmd.JID)
		return Job{JID: cmd.JID, Targeted: targeted, Fun: spec.Fun, Client: ClientLocalAsync}, nil

	case errors.Is(err, ErrJobNotFound):
		// Proven never published. Re-send under the same jid: it stays
		// recoverable, and a stale duplicate would be dropped by the minion.
		c.log.Info("submit never reached salt; re-sending", "jid", cmd.JID)
		return c.sendJob(ctx, spec, cmd)

	default:
		// We could not ask. Without evidence, only an explicit declaration that
		// repeating is harmless justifies sending again.
		if !cmd.ResendOnUnknown && !c.resendOnUnknown {
			c.log.Warn("cannot determine whether the job was submitted; not re-sending",
				"jid", cmd.JID, "reconcile_err", err)
			return Job{}, fmt.Errorf("%w (jid %s may or may not be running; check `papurika job %s`)",
				subErr, cmd.JID, cmd.JID)
		}
		c.log.Warn("cannot reconcile, but the caller allows re-sending on an unknown outcome; re-sending",
			"jid", cmd.JID, "reconcile_err", err)
		return c.sendJob(ctx, spec, cmd)
	}
}

// isAmbiguousSubmit reports whether err leaves it unknown whether the master
// acted on the request. Auth, authz and malformed-request failures are
// terminal: the request was understood and rejected, so nothing was published
// and there is nothing to reconcile.
func isAmbiguousSubmit(err error) bool {
	switch {
	case errors.Is(err, ErrAuthDenied), errors.Is(err, ErrAuthFailure),
		errors.Is(err, ErrMalformed), errors.Is(err, ErrUnsupported),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return false
	case errors.Is(err, ErrServerError), errors.Is(err, ErrTransport):
		return true
	}
	return false
}

// noMatchResult is the empty-but-valid result for a target that matched nothing.
func noMatchResult(spec JobSpec) *Result {
	return &Result{Commands: []CommandResult{{
		Client: ClientLocal, Fun: spec.Fun, Minions: map[string]MinionResult{}, Complete: true,
	}}}
}

// Run submits and gathers to completion or deadline, returning the normalized
// Result. On ctx cancellation/deadline it returns the PARTIAL result (non-nil)
// alongside ctx.Err(), so the jid(s) and gathered returns are never lost.
//
// A deadline is the caller's bound, not the job's: the master keeps running
// it. res.Pending() lists the minions that may still be running it, and
// Watch on res.JIDs() picks the wait back up:
//
//	res, err := c.Run(ctx, spec, papurika.WithDeadline(time.Minute))
//	if errors.Is(err, context.DeadlineExceeded) && len(res.Pending()) > 0 {
//		// Not a failure of those minions -- they have not finished yet.
//		more, err := c.Watch(context.Background(), res.JIDs(), papurika.WatchAllReturned)
//		...
//	}
//
// The only other error after a successful submit is one wrapping the reason
// papurika could not run its liveness checks (Reason ReasonLivenessUnavailable).
// The result then still names the jid, and its pending minions are unknown,
// not failed.
func (c *Client) Run(ctx context.Context, spec JobSpec, opts ...RunOption) (res *Result, err error) {
	cfg := buildRunConfig(opts)
	if cfg.deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.deadline)
		defer cancel()
	}
	if !(spec.Batch != "" && cfg.serverBatch) {
		if cfg, err = c.resolveLiveness(ctx, cfg); err != nil {
			return &Result{}, err
		}
	}

	// Server-side batch (opt-in): a synchronous POST, master-orchestrated. It
	// blocks until done and carries no jid; we decode the merged per-chunk result.
	if spec.Batch != "" && cfg.serverBatch {
		cmd := spec.command(ClientLocalBatch)
		r, e := c.Exec(ctx, cmd)
		if e != nil {
			return r, e
		}
		return r, nil
	}

	// Client-side batch (default): fan out async per chunk through the same
	// gather, so every chunk has a recoverable jid and progress streams.
	if spec.Batch != "" {
		return c.runClientBatch(ctx, spec, cfg)
	}

	// Default: one async job, gathered over events + /jobs.
	job, err := c.submitOne(ctx, spec)
	if errors.Is(err, errNoMatch) {
		return noMatchResult(spec), nil
	}
	if err != nil {
		// If the job may exist, the result names its jid: never lose one.
		return unknownSubmitResult(spec, job), err
	}
	if cfg.onSubmit != nil {
		cfg.onSubmit(job)
	}
	cr, gerr := c.gather(ctx, job, cfg)
	res = &Result{Commands: []CommandResult{cr}}
	if gerr != nil {
		return res, gerr
	}
	if cr.Reason == ReasonCanceled {
		return res, context.Canceled
	}
	if cr.Reason == ReasonDeadline {
		return res, context.DeadlineExceeded
	}
	return res, nil
}

// livenessStrikes is how many consecutive liveness checks a minion must fail
// -- not answer, or answer that it is not running the job -- before it is
// settled as StatusNoResponse. One more than salt's own CLI uses: a single
// missed check under a briefly overloaded master is how working minions came
// to be reported dead in production (async.md §B). The cost is one more
// check round before a genuinely dead minion is reported.
const livenessStrikes = 2

// livenessFailures is how many consecutive check rounds may fail to produce
// an answer -- the check could not be sent, or its silence could not be
// confirmed -- before the gather stops and says so. Terminal failures (auth,
// malformed) stop it at once: they will not fix themselves.
const livenessFailures = 2

// probeRound is one saltutil.find_job liveness check in flight.
type probeRound struct {
	jid     string
	ids     []string
	sent    bool            // the check was submitted (it may still have failed to land)
	sendErr error           // why the submit failed, if it did
	answers map[string]bool // id -> running? (present = answered)
	events  <-chan Event
	unsub   func()
	gap     bool // the event stream reconnected (or was absent) during the window
	timer   *time.Timer
}

func (p *probeRound) close() {
	if p.unsub != nil {
		p.unsub()
	}
	if p.timer != nil {
		p.timer.Stop()
	}
}

// gather collects returns for one job from the event bus and /jobs polling until
// every targeted minion has returned or been settled, or ctx fires. It always
// returns a populated CommandResult (never loses the jid). The error is non-nil
// only when the liveness checks themselves could not be run
// (ReasonLivenessUnavailable); a deadline or cancel is reported in Reason.
func (c *Client) gather(ctx context.Context, job Job, cfg runConfig) (CommandResult, error) {
	cr := CommandResult{
		Client:   ClientLocal,
		Fun:      job.Fun,
		JID:      job.JID,
		Targeted: append([]string(nil), job.Targeted...),
		Minions:  map[string]MinionResult{},
	}
	for _, id := range job.Targeted {
		cr.Minions[id] = MinionResult{ID: id, Status: StatusPending}
	}

	// Subscribe to this job's events before doing anything else. Best-effort: if
	// the stream can't open, we fall back to polling only.
	//
	// The connection is shared across every in-flight gather on this Client
	// (acquireEvents); this job only takes a tag-filtered subscription on it.
	// Both the subscription and the reconnect listener MUST be released — the
	// shared stream outlives this gather, so anything left registered is a leak
	// for the life of the Client.
	var stream *EventStream
	var events <-chan Event
	var reconnects <-chan struct{}
	if s, release := c.acquireEvents(ctx); s != nil {
		stream = s
		defer release()
		var unsub, unrec func()
		events, unsub = stream.Subscribe("salt/job/" + job.JID + "/")
		reconnects, unrec = stream.Reconnects()
		defer unsub()
		defer unrec()
	}

	// The quiet period: how long returns may stay quiet before we ask the
	// stragglers whether they are still running the job (salt's `timeout`).
	// Each new return restarts it. It is NOT a give-up timeout.
	quiet, window := cfg.saltTimeout, cfg.gatherTimeout
	if quiet <= 0 {
		quiet = DefaultSaltTimeout
	}
	if window <= 0 {
		window = DefaultGatherJobTimeout
	}
	settleTimer := time.NewTimer(quiet)
	defer settleTimer.Stop()
	resetSettle := func() {
		if !settleTimer.Stop() {
			select {
			case <-settleTimer.C:
			default:
			}
		}
		settleTimer.Reset(quiet)
	}

	terminal := func() int {
		n := 0
		for _, m := range cr.Minions {
			if m.Status == StatusResponded || m.Status == StatusNoResponse {
				n++
			}
		}
		return n
	}
	allTerminal := func() bool { return terminal() == len(cr.Targeted) && len(cr.Targeted) > 0 }
	anyResponded := func() bool {
		for _, m := range cr.Minions {
			if m.Status == StatusResponded {
				return true
			}
		}
		return false
	}
	setMinion := func(m MinionResult, src Source) {
		cur, ok := cr.Minions[m.ID]
		if ok && cur.Status != StatusPending {
			return // already terminal
		}
		if !ok {
			cr.Targeted = append(cr.Targeted, m.ID) // a minion the submit didn't list
		}
		cr.Minions[m.ID] = m
		if m.Status == StatusResponded {
			resetSettle() // a fresh return — extend the quiet window
		}
		if cfg.onUpdate != nil {
			cfg.onUpdate(Update{JID: job.JID, Minion: m, Source: src})
		}
	}
	// done finishes a gather in which every minion reached a terminal status.
	done := func() CommandResult {
		cr.Complete, cr.Reason = true, ReasonAllReturned
		for _, m := range cr.Minions {
			if m.Status == StatusNoResponse {
				cr.Reason = ReasonSettled
				break
			}
		}
		return cr
	}
	// satisfied reports whether the caller's condition is met: every minion
	// terminal, or -- for Watch(WatchJobDone) -- any minion returned.
	satisfied := func() bool { return allTerminal() || (cfg.untilAnyReturn && anyResponded()) }
	finishSatisfied := func() CommandResult {
		if allTerminal() {
			return done()
		}
		return cr // WatchJobDone: a snapshot of a job still in progress
	}

	if satisfied() {
		return finishSatisfied(), nil
	}

	pollTimer := time.NewTimer(initialPollDelay) // lazy first poll
	defer pollTimer.Stop()
	pollInterval := initialPollDelay
	maxPoll := pollBackoffMax
	resetPoll := func(d time.Duration) {
		if !pollTimer.Stop() {
			select {
			case <-pollTimer.C:
			default:
			}
		}
		pollTimer.Reset(d)
	}

	poll := func() bool {
		jr, err := c.Job(ctx, job.JID)
		if err != nil {
			if errors.Is(err, ErrJobNotFound) {
				cr.Reason = ReasonStreamFatal
				return true // give up: jid aged out / wrong master
			}
			return false // transient; keep trying
		}
		for id, m := range jr.Result.Minions {
			if m.Status == StatusResponded {
				m.ID = id
				setMinion(m, SourcePoll)
			}
		}
		return satisfied()
	}
	finishPoll := func() CommandResult {
		if cr.Reason == ReasonStreamFatal {
			return cr
		}
		return finishSatisfied()
	}

	// stopped ends the gather because ctx died — a hard deadline (exit 124) or a
	// cancel, never the "settled as non-responder" normal completion. Pending
	// minions stay pending: nothing has shown they are not running the job.
	stopped := func() CommandResult {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			cr.Reason = ReasonDeadline
		} else {
			cr.Reason = ReasonCanceled
		}
		if cfg.killOnCancel {
			c.killPending(ctx, job.JID, cr)
		}
		return cr
	}

	// --- liveness checks (async.md §B) ---
	strikes := map[string]int{}
	lastCause := map[string]Cause{}
	failures := 0
	var lastErr error
	var probe *probeRound
	defer func() {
		if probe != nil {
			probe.close()
		}
	}()

	// unavailable ends the gather because the liveness checks cannot be run.
	// Guessing would mean either settling working minions as dead or waiting
	// forever, so the caller gets the jid, the pending minions, and the error.
	unavailable := func() (CommandResult, error) {
		cr.Reason = ReasonLivenessUnavailable
		return cr, fmt.Errorf("cannot check whether jid %s is still running on %d minion(s); "+
			"the job may still be running (see `papurika job %s`): %w",
			job.JID, len(cr.Targeted)-terminal(), job.JID, lastErr)
	}

	startProbe := func() {
		var ids []string
		for id, m := range cr.Minions {
			if m.Status == StatusPending {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		p := &probeRound{jid: newJID(), ids: ids, answers: map[string]bool{}, gap: stream == nil}
		if stream != nil {
			p.events, p.unsub = stream.Subscribe("salt/job/" + p.jid + "/")
		}
		cmd := Local(strings.Join(ids, ","), "saltutil.find_job", job.JID).WithTgtType(TgtList)
		cmd.Client = ClientLocalAsync
		cmd.JID = p.jid
		_, err := c.Exec(ctx, cmd)
		p.sent = err == nil || isAmbiguousSubmit(err)
		if err != nil {
			p.sendErr = err
			// An ambiguous submit may not have landed, so silence proves
			// nothing until the job cache confirms the check exists.
			p.gap = true
			c.log.Debug("liveness check submit failed", "jid", job.JID, "check_jid", p.jid, "err", err)
		}
		if !p.sent {
			p.timer = time.NewTimer(0) // judge at once: nothing to wait for
		} else {
			p.timer = time.NewTimer(window)
		}
		probe = p
	}

	// judge closes the check round and applies its verdicts. ok=false means
	// the gather must end (the returned values say how).
	judge := func() (CommandResult, error, bool) {
		p := probe
		probe = nil
		p.close()
		if poll() {
			return finishPoll(), nil, false
		}
		if ctx.Err() != nil {
			return stopped(), nil, false
		}
		var silent []string
		for _, id := range p.ids {
			if _, answered := p.answers[id]; !answered && cr.Minions[id].Status == StatusPending {
				silent = append(silent, id)
			}
		}
		// Silence counts only if we could have heard an answer: the event
		// stream was up for the whole window, or the job cache confirms it.
		// The cache lookup needs @jobs; an eauth user without it can still
		// send the check (salt whitelists find_job), so it is only a backstop
		// for a stream gap, not a requirement.
		confirmed := p.sent && !p.gap
		var lookupErr error
		if len(silent) > 0 && p.sent && p.gap {
			jr, err := c.Job(ctx, p.jid)
			if ctx.Err() != nil {
				return stopped(), nil, false
			}
			lookupErr = err
			if err == nil {
				confirmed = true
				for id, m := range jr.Result.Minions {
					if m.Status == StatusResponded {
						mp, isMap := m.Value.Map()
						p.answers[id] = isMap && len(mp) > 0
					}
				}
			}
		}
		for _, id := range p.ids {
			if cr.Minions[id].Status != StatusPending {
				continue // it returned meanwhile
			}
			running, answered := p.answers[id]
			switch {
			case running:
				strikes[id] = 0
			case answered:
				strikes[id]++
				lastCause[id] = CauseLost
			case confirmed:
				strikes[id]++
				lastCause[id] = CauseUnreachable
			}
		}
		// Did this round produce an answer for everyone it asked? Only a
		// refused SUBMIT is terminal: a failed cache lookup (an eauth user
		// without @jobs gets 401 there) just leaves this round inconclusive.
		var roundErr error
		terminalErr := false
		switch {
		case !p.sent:
			roundErr, terminalErr = p.sendErr, isTerminalLivenessErr(p.sendErr)
		case len(silent) > 0 && !confirmed:
			// Report the root cause: a failed submit, else the failed lookup.
			roundErr = p.sendErr
			if roundErr == nil {
				roundErr = lookupErr
			}
		}
		if roundErr != nil {
			failures++
			lastErr = roundErr
			if terminalErr || failures >= livenessFailures {
				res, err := unavailable()
				return res, err, false
			}
		} else {
			failures = 0
		}
		for _, id := range p.ids {
			if cr.Minions[id].Status == StatusPending && strikes[id] >= livenessStrikes {
				setMinion(MinionResult{ID: id, Status: StatusNoResponse, Cause: lastCause[id]}, SourceFindJob)
			}
		}
		if allTerminal() {
			return done(), nil, false
		}
		resetSettle()
		return CommandResult{}, nil, true
	}

	// probeEvents is the in-flight check's event channel, or nil.
	probeEvents := func() <-chan Event {
		if probe == nil {
			return nil
		}
		return probe.events
	}
	probeTimer := func() <-chan time.Time {
		if probe == nil {
			return nil
		}
		return probe.timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return stopped(), nil

		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if c.applyEvent(&cr, ev, setMinion) || satisfied() {
				return finishSatisfied(), nil
			}

		case ev, ok := <-probeEvents():
			if !ok {
				probe.events = nil
				probe.gap = true
				continue
			}
			if id, running, isRet := findJobAnswer(ev); isRet {
				probe.answers[id] = running
				if len(probe.answers) >= len(probe.ids) {
					// Everyone answered: no need to wait out the window.
					probe.timer.Reset(0)
				}
			}

		case <-probeTimer():
			if res, err, cont := judge(); !cont {
				return res, err
			}

		case <-settleTimer.C:
			if probe != nil {
				continue // a check is already in flight
			}
			// Returns have been quiet. Poll once for stragglers first, then ask
			// whoever is still pending whether they are running the job —
			// salt-api gives no "missing" signal for async gathers (verified).
			if poll() {
				return finishPoll(), nil
			}
			if ctx.Err() != nil {
				return stopped(), nil
			}
			if terminal() == len(cr.Minions) {
				// Nobody is pending -- e.g. a job that targeted no one -- so
				// there is nobody to ask. Never send a check with no target.
				return done(), nil
			}
			startProbe()
			if ctx.Err() != nil {
				return stopped(), nil
			}

		case <-reconnects:
			if probe != nil {
				probe.gap = true // an answer may have been lost in the gap
			}
			// The stream is shared, so one blip pulses EVERY in-flight job at
			// once and each wants a /jobs backfill. Polling inline would land
			// all of them on the master together — exactly when it is least
			// healthy. Schedule the backfill with jitter instead.
			resetPoll(backfillJitter())

		case <-pollTimer.C:
			if poll() {
				return finishPoll(), nil
			}
			if pollInterval < maxPoll {
				pollInterval *= 2
				if pollInterval > maxPoll {
					pollInterval = maxPoll
				}
			}
			pollTimer.Reset(pollInterval)
		}
	}
}

// isTerminalLivenessErr reports whether a failed liveness check will fail the
// same way every time, so retrying only delays telling the caller.
func isTerminalLivenessErr(err error) bool {
	return errors.Is(err, ErrAuthFailure) || errors.Is(err, ErrAuthDenied) ||
		errors.Is(err, ErrMalformed) || errors.Is(err, ErrUnsupported)
}

// findJobAnswer reads one minion's answer to a saltutil.find_job check off a
// salt/job/<check-jid>/ret/<id> event. A minion running the job answers with
// its non-empty job-info map; one that is up but not running it answers {}
// (verified, research/salt-test-cherrypy/out/27c, 27d). Any other value is an
// answer that does not show the job running.
func findJobAnswer(ev Event) (id string, running, ok bool) {
	i := strings.Index(ev.Tag, "/ret/")
	if i < 0 {
		return "", false, false
	}
	id = ev.Tag[i+len("/ret/"):]
	var d struct {
		Return json.RawMessage `json:"return"`
	}
	_ = json.Unmarshal(ev.Data, &d)
	var m map[string]any
	if json.Unmarshal(d.Return, &m) == nil && len(m) > 0 {
		return id, true, true
	}
	return id, false, true
}

// applyEvent folds a salt event into the gather state. Returns true when the job
// is complete. Handles ret/<minion> (responded) and /new (missing pre-seed).
func (c *Client) applyEvent(cr *CommandResult, ev Event, set func(MinionResult, Source)) bool {
	switch {
	case strings.Contains(ev.Tag, "/ret/"):
		id := ev.Tag[strings.LastIndex(ev.Tag, "/")+1:]
		var d struct {
			Return  json.RawMessage `json:"return"`
			Retcode *int            `json:"retcode"`
		}
		_ = json.Unmarshal(ev.Data, &d)
		val := d.Return
		if len(val) == 0 {
			val = json.RawMessage("null")
		}
		set(MinionResult{ID: id, Status: StatusResponded, Retcode: d.Retcode, Value: NewRawValue(val), raw: val}, SourceEvent)
	case strings.HasSuffix(ev.Tag, "/new"):
		var d struct {
			Missing []string `json:"missing"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			for _, id := range d.Missing {
				set(MinionResult{ID: id, Status: StatusNoResponse, Cause: CauseMissing}, SourceMissing)
			}
		}
	}
	n := 0
	for _, m := range cr.Minions {
		if m.Status == StatusResponded || m.Status == StatusNoResponse {
			n++
		}
	}
	return n == len(cr.Targeted) && len(cr.Targeted) > 0
}

// Ping runs test.ping and classifies liveness via the unified result.
func (c *Client) Ping(ctx context.Context, target string, tgtType TgtType, opts ...RunOption) (*Result, error) {
	return c.Run(ctx, JobSpec{Target: target, TgtType: tgtType, Fun: "test.ping"}, opts...)
}

// Kill sends saltutil.kill_job for jid (SIGKILL on the minions; idempotent) to
// exactly the minions the job targeted that have not returned, and gathers
// their answers like any other job.
//
// It looks the job up first, so the kill goes nowhere else: publishing it to
// "*" would make a one-host job's kill a fleet-wide publish. If the job
// cannot be looked up, Kill returns that error rather than guessing a target.
// A job with nothing left running returns an empty result and no error.
func (c *Client) Kill(ctx context.Context, jid string, opts ...RunOption) (*Result, error) {
	jr, err := c.Job(ctx, jid)
	if err != nil {
		return nil, fmt.Errorf("looking up jid %s to find whom to send kill_job: %w", jid, err)
	}
	var ids []string
	for _, id := range jr.Result.Targeted {
		if m, ok := jr.Result.Minions[id]; !ok || m.Status != StatusResponded {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return &Result{Commands: []CommandResult{{
			Client: ClientLocal, Fun: "saltutil.kill_job", Minions: map[string]MinionResult{}, Complete: true,
		}}}, nil
	}
	sort.Strings(ids)
	return c.Run(ctx, JobSpec{
		Target: strings.Join(ids, ","), TgtType: TgtList,
		Fun: "saltutil.kill_job", Arg: []any{jid},
	}, opts...)
}

// killTimeout bounds the kill that WithKillOnCancel sends. The caller has
// already given up, so the kill runs under a context of its own -- which
// must still end.
var killTimeout = 10 * time.Second

// killPending is WithKillOnCancel: fire saltutil.kill_job at the minions of
// cr still pending, without waiting for their answers. It never targets "*".
func (c *Client) killPending(ctx context.Context, jid string, cr CommandResult) {
	var ids []string
	for id, m := range cr.Minions {
		if m.Status == StatusPending {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer cancel()
	sub, err := c.Submit(kctx, JobSpec{
		Target: strings.Join(ids, ","), TgtType: TgtList,
		Fun: "saltutil.kill_job", Arg: []any{jid},
	})
	if err != nil {
		c.log.Warn("kill on cancel failed; the job may still be running", "jid", jid, "err", err)
		return
	}
	c.log.Info("sent kill_job on cancel", "jid", jid, "minions", len(ids), "kill_jid", sub.JIDs())
}

// --- client-side batching ---

// resolveTargets discovers the target set with a test.ping, which is also our
// liveness model: the job goes only to minions that answer.
//
// The ones that do not answer are returned too, with their ping outcome, so
// the batched result can report them (CauseNotSent) instead of silently
// shrinking the fleet the caller asked about.
func (c *Client) resolveTargets(ctx context.Context, spec JobSpec, cfg runConfig) (live []string, skipped []MinionResult, err error) {
	res, err := c.Run(ctx, JobSpec{Target: spec.Target, TgtType: spec.TgtType, Fun: "test.ping"},
		WithSaltTimeout(cfg.saltTimeout), WithGatherTimeout(cfg.gatherTimeout))
	if err != nil {
		return nil, nil, err
	}
	for _, cmd := range res.Commands {
		for id, m := range cmd.Minions {
			if m.Status == StatusResponded {
				live = append(live, id)
			} else {
				skipped = append(skipped, MinionResult{ID: id, Status: StatusNoResponse, Cause: CauseNotSent})
			}
		}
	}
	sort.Strings(live)
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].ID < skipped[j].ID })
	return live, skipped, nil
}

func (c *Client) submitClientBatch(ctx context.Context, spec JobSpec, cfg runConfig) (*Submission, error) {
	if cfg2, err := c.resolveLiveness(ctx, cfg); err != nil {
		return nil, err
	} else {
		cfg = cfg2
	}
	targets, _, err := c.resolveTargets(ctx, spec, cfg)
	if err != nil {
		return nil, err
	}
	sub := &Submission{}
	for _, chunk := range chunkTargets(targets, spec.Batch) {
		js := spec
		js.Target = strings.Join(chunk, ",")
		js.TgtType = TgtList
		js.Batch = ""
		job, err := c.submitOne(ctx, js)
		if errors.Is(err, errNoMatch) {
			continue // a chunk's minions vanished between resolve and submit
		}
		if err != nil {
			if job.JID != "" {
				sub.Jobs = append(sub.Jobs, job) // may be running: keep the jid
			}
			return sub, err
		}
		sub.Jobs = append(sub.Jobs, job)
	}
	return sub, nil
}

// runClientBatch fans the job out in chunks, each its own async job, and
// merges them into one CommandResult.
//
// Every targeted minion is accounted for in the merged result, whatever
// happened to it: one that did not answer discovery, or whose chunk's submit
// was rejected, is StatusNoResponse with CauseNotSent; one whose chunk's submit
// may or may not have landed stays pending under that chunk's jid. Submit
// errors are returned (joined), never swallowed.
func (c *Client) runClientBatch(ctx context.Context, spec JobSpec, cfg runConfig) (*Result, error) {
	targets, skipped, err := c.resolveTargets(ctx, spec, cfg)
	if err != nil {
		res := &Result{}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			// Discovery was cut short; nothing was sent.
			res.Commands = []CommandResult{{Client: ClientLocal, Fun: spec.Fun, Minions: map[string]MinionResult{}}}
		}
		return res, err
	}
	chunks := chunkTargets(targets, spec.Batch)
	merged := CommandResult{Client: ClientLocal, Fun: spec.Fun, Minions: map[string]MinionResult{}}
	for _, m := range skipped {
		merged.Targeted = append(merged.Targeted, m.ID)
		merged.Minions[m.ID] = m
	}
	var mu sync.Mutex
	sem := make(chan struct{}, max(1, cfg.batchConcurrency))
	var wg sync.WaitGroup
	var canceled bool
	var errs []error
	// Every chunk is its own job. Keeping only the first jid — as this once
	// did — handed an interrupted batched run one recoverable job out of N,
	// which is precisely what the engine promises never to happen
	// (async.md §C). Chunks finish in nondeterministic order, so these are
	// sorted before being split into JID + ExtraJIDs.
	var chunkJIDs []string

	for _, chunk := range chunks {
		wg.Add(1)
		go func(chunk []string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			js := spec
			js.Target = strings.Join(chunk, ",")
			js.TgtType = TgtList
			js.Batch = ""
			job, err := c.submitOne(ctx, js)
			if errors.Is(err, errNoMatch) {
				return // its minions vanished between discovery and submit
			}
			if err != nil {
				mu.Lock()
				defer mu.Unlock()
				errs = append(errs, err)
				st, cause := StatusNoResponse, CauseNotSent
				if job.JID != "" {
					// It may have landed: unknown, not failed, and the jid is
					// how to find out.
					st, cause = StatusPending, CauseNone
					chunkJIDs = append(chunkJIDs, job.JID)
				}
				for _, id := range chunk {
					merged.Targeted = append(merged.Targeted, id)
					merged.Minions[id] = MinionResult{ID: id, Status: st, Cause: cause}
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					canceled = true
				}
				return
			}
			if cfg.onSubmit != nil {
				cfg.onSubmit(job)
			}
			cr, gerr := c.gather(ctx, job, cfg)
			mu.Lock()
			defer mu.Unlock()
			if gerr != nil {
				errs = append(errs, gerr)
			}
			merged.Targeted = append(merged.Targeted, cr.Targeted...)
			for id, m := range cr.Minions {
				merged.Minions[id] = m
			}
			if cr.JID != "" {
				chunkJIDs = append(chunkJIDs, cr.JID)
			}
			if cr.Reason == ReasonCanceled || cr.Reason == ReasonDeadline {
				canceled = true
			}
		}(chunk)
	}
	wg.Wait()
	sort.Strings(chunkJIDs)
	sort.Strings(merged.Targeted)
	if len(chunkJIDs) > 0 {
		merged.JID, merged.ExtraJIDs = chunkJIDs[0], chunkJIDs[1:]
	}
	res := &Result{Commands: []CommandResult{merged}}
	if canceled {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, context.DeadlineExceeded
		}
		return res, context.Canceled
	}
	if err := errors.Join(errs...); err != nil {
		return res, err
	}
	merged.Complete = true
	res.Commands[0] = merged
	return res, nil
}

func chunkTargets(targets []string, size string) [][]string {
	n := parseBatchSize(size, len(targets))
	if n <= 0 {
		n = 1
	}
	var out [][]string
	for i := 0; i < len(targets); i += n {
		end := min(i+n, len(targets))
		out = append(out, targets[i:end])
	}
	return out
}

// parseBatchSize interprets "N" or "N%" against the total target count.
func parseBatchSize(size string, total int) int {
	size = strings.TrimSpace(size)
	if strings.HasSuffix(size, "%") {
		var pct float64
		if _, err := fmt.Sscanf(size, "%f%%", &pct); err == nil && pct > 0 {
			n := int(float64(total) * pct / 100.0)
			if n < 1 {
				n = 1
			}
			return n
		}
	}
	var n int
	if _, err := fmt.Sscanf(size, "%d", &n); err == nil {
		return n
	}
	return 1
}

// reconnectBackfillMax bounds the jitter applied to the /jobs backfill a
// reconnect triggers. Small enough that recovery stays prompt, large enough to
// smear many concurrent jobs across the window instead of stacking them.
var reconnectBackfillMax = 750 * time.Millisecond

// backfillJitter picks a random delay in (0, reconnectBackfillMax].
func backfillJitter() time.Duration {
	return time.Duration(rand.Int64N(int64(reconnectBackfillMax))) + time.Millisecond
}
