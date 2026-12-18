package papurika

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// WithLivenessTimeouts sets this Client's default liveness timings -- salt's
// `timeout` and `gather_job_timeout`, as papurika uses them (see
// WithSaltTimeout). A zero leaves that one at salt's default. Per-call
// WithSaltTimeout / WithGatherTimeout still win.
//
// Set these to your master's values when they differ from salt's defaults:
// operators raise them on busy masters for exactly the reason papurika needs
// them raised -- a loaded master answers liveness checks slowly, and a check
// that gives up too early reports working minions as dead. `papurika server`
// prints the master's values. Not combinable with WithMasterLivenessTimeouts.
func WithLivenessTimeouts(timeout, gatherJobTimeout time.Duration) Option {
	return func(o *options) { o.livenessTimeout, o.livenessGatherJobTimeout = timeout, gatherJobTimeout }
}

// WithMasterLivenessTimeouts makes this Client read the master's own `timeout`
// and `gather_job_timeout` (once, on first use) and use them as its liveness
// timings, instead of salt's defaults.
//
// It is opt-in and strict on purpose. Reading them needs the wheel client
// (config.values), which an endpoint may not enable and an eauth user may not
// be permitted -- so a silent fallback would make the same call behave
// differently depending on who runs it. Instead, if the values cannot be read,
// every Run / Watch / client-batched Submit fails with that error before
// submitting anything. Per-call WithSaltTimeout / WithGatherTimeout still win.
func WithMasterLivenessTimeouts() Option {
	return func(o *options) { o.livenessFromMaster = true }
}

// errLivenessOptions is returned by New for contradictory liveness options.
var errLivenessOptions = errors.New("papurika: WithLivenessTimeouts and WithMasterLivenessTimeouts are mutually exclusive")

// resolveLiveness fills cfg's liveness timings: per call, else the Client's,
// else (opted in) the master's, else salt's defaults.
func (c *Client) resolveLiveness(ctx context.Context, cfg runConfig) (runConfig, error) {
	if cfg.saltTimeout > 0 && cfg.gatherTimeout > 0 {
		return cfg, nil
	}
	timeout, gather := c.livenessTimeout, c.livenessGatherJobTimeout
	if c.livenessFromMaster {
		var err error
		if timeout, gather, err = c.masterLiveness(ctx); err != nil {
			return cfg, err
		}
	}
	if timeout <= 0 {
		timeout = DefaultSaltTimeout
	}
	if gather <= 0 {
		gather = DefaultGatherJobTimeout
	}
	if cfg.saltTimeout <= 0 {
		cfg.saltTimeout = timeout
	}
	if cfg.gatherTimeout <= 0 {
		cfg.gatherTimeout = gather
	}
	return cfg, nil
}

// masterLiveness reads (once, then caches) the master's timeout and
// gather_job_timeout. A failure is not cached: the next call asks again.
func (c *Client) masterLiveness(ctx context.Context) (time.Duration, time.Duration, error) {
	c.livenessMu.Lock()
	defer c.livenessMu.Unlock()
	if c.masterTimeouts != nil {
		return c.masterTimeouts[0], c.masterTimeouts[1], nil
	}
	info := &ServerInfo{}
	c.readGatherCost(ctx, info)
	if info.Timeout == nil || info.GatherJobTimeout == nil {
		why := info.TimeoutErr
		if why == "" {
			why = "the master config did not carry both values"
		}
		return 0, 0, fmt.Errorf("WithMasterLivenessTimeouts: cannot read the master's timeout and "+
			"gather_job_timeout (%s); set them explicitly instead (WithLivenessTimeouts, or the profile's "+
			"salt_timeout / gather_job_timeout)", why)
	}
	t := [2]time.Duration{time.Duration(*info.Timeout) * time.Second, time.Duration(*info.GatherJobTimeout) * time.Second}
	c.masterTimeouts = &t
	return t[0], t[1], nil
}
