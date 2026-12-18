package papurika

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cstrahan/papurika/config"
	"github.com/cstrahan/papurika/internal/tokencache"
)

var staticPW = config.StaticSecret("pw")

func memStore() tokencache.Store { return tokencache.NewMemStore() }

// These pin the liveness check (async.md §B): a minion is settled as
// StatusNoResponse only on evidence -- two consecutive saltutil.find_job checks
// it failed -- and a check that could not be run is never evidence.
//
// The production failure they guard against (2026-12-18): a loaded master
// answered a hard-coded 2s check too slowly, and minions that were running the
// job, and later finished it with retcode 0, were reported as non-responders.

// answer is one minion's reply to one liveness check.
type answer int

const (
	silent  answer = iota // no reply at all
	running               // a non-empty job-info map: still running the job
	idle                  // {}: up, but not running the job
)

// fakeMaster fakes a salt-api that runs one job and answers async
// saltutil.find_job checks the way the real one does (captured in
// research/salt-test-cherrypy/out/27*): answers arrive as ret events on the
// check's own jid, and are recorded under /jobs/<check-jid>.
type fakeMaster struct {
	jid      string
	targeted []string
	sse      bool // serve /events (else 404: polling only)

	// returned reports which minions have returned the job, given how many
	// checks have been sent so far.
	returned func(checks int) map[string]string
	// check says how each minion answers check n (1-based).
	check func(n int, id string) answer
	// checkStatus, if set, is the HTTP status for check n's submit (0 = OK).
	checkStatus func(n int) int
	// lookupStatus, if non-zero, is the status of GET /jobs/<check-jid>
	// (401 is what an eauth user without @jobs gets -- verified).
	lookupStatus int

	mu      sync.Mutex
	checks  int
	answers map[string]map[string]answer // check jid -> id -> answer
	frames  chan string
}

func (m *fakeMaster) nChecks() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checks
}

func (m *fakeMaster) start(t *testing.T) *httptest.Server {
	t.Helper()
	m.answers = map[string]map[string]answer{}
	m.frames = make(chan string, 256)
	if m.returned == nil {
		m.returned = func(int) map[string]string { return nil }
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch {
		case r.URL.Path == "/login":
			io.WriteString(w, loginBody("TOK1"))

		case r.URL.Path == "/events":
			if !m.sse {
				http.Error(w, "no sse", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			for {
				select {
				case f := <-m.frames:
					io.WriteString(w, f)
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}

		case r.URL.Path == "/jobs/"+m.jid:
			io.WriteString(w, jobBody(m.jid, m.targeted, m.returned(m.nChecks())))

		case strings.HasPrefix(r.URL.Path, "/jobs/"):
			if m.lookupStatus != 0 {
				// What a user without @jobs actually gets (out/28c).
				http.Error(w, `Authentication failure of type "token" occurred for user saltguest.`, m.lookupStatus)
				return
			}
			cj := strings.TrimPrefix(r.URL.Path, "/jobs/")
			m.mu.Lock()
			ans, ok := m.answers[cj]
			m.mu.Unlock()
			if !ok {
				io.WriteString(w, `{"info":[{"Error":"Cannot contact returner or no job with this jid"}],"return":[{}]}`)
				return
			}
			rets := map[string]string{}
			for id, a := range ans {
				switch a {
				case running:
					rets[id] = fmt.Sprintf(`{"jid":%q,"pid":1}`, m.jid)
				case idle:
					rets[id] = `{}`
				}
			}
			io.WriteString(w, jobBody(cj, nil, rets))

		case r.URL.Path == "/":
			b, _ := io.ReadAll(r.Body)
			var low []map[string]any
			_ = json.Unmarshal(b, &low)
			if len(low) == 0 || low[0]["fun"] != "saltutil.find_job" {
				fmt.Fprintf(w, `{"return":[{"jid":%q,"minions":%s}]}`, m.jid, jsonList(m.targeted))
				return
			}
			m.mu.Lock()
			m.checks++
			n := m.checks
			m.mu.Unlock()
			if m.checkStatus != nil {
				if st := m.checkStatus(n); st != 0 {
					http.Error(w, "Authorization error occurred.", st)
					return
				}
			}
			cj, _ := low[0]["jid"].(string)
			ids := strings.Split(fmt.Sprint(low[0]["tgt"]), ",")
			ans := map[string]answer{}
			for _, id := range ids {
				ans[id] = m.check(n, id)
			}
			m.mu.Lock()
			m.answers[cj] = ans
			m.mu.Unlock()
			fmt.Fprintf(w, `{"return":[{"jid":%q,"minions":%s}]}`, cj, jsonList(ids))
			for id, a := range ans {
				var ret string
				switch a {
				case running:
					ret = fmt.Sprintf(`{"jid":%q,"pid":1}`, m.jid)
				case idle:
					ret = `{}`
				default:
					continue
				}
				tag := "salt/job/" + cj + "/ret/" + id
				m.frames <- fmt.Sprintf("tag: %s\ndata: {\"tag\":%q,\"data\":{\"id\":%q,\"fun\":\"saltutil.find_job\",\"return\":%s,\"retcode\":0}}\n\n",
					tag, tag, id, ret)
			}

		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// quick liveness timings for tests: probe often, answer fast.
var quickLiveness = []RunOption{WithSaltTimeout(30 * time.Millisecond), WithGatherTimeout(60 * time.Millisecond)}

func runFake(t *testing.T, m *fakeMaster, extra ...RunOption) (*Result, error) {
	t.Helper()
	fastPolls(t)
	c := engineClient(t, m.start(t))
	opts := append(append([]RunOption{}, quickLiveness...), extra...)
	return c.Run(context.Background(), JobSpec{Target: "*", Fun: "state.apply"}, opts...)
}

// The production case: a minion misses one check (the master was too busy to
// relay its answer in time), then shows it is still running, then returns.
// It must end responded -- not settled after the first miss.
func TestLivenessOneMissedCheckIsNotDeath(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000001", targeted: []string{"m1", "m2"}, sse: true,
		check: func(n int, id string) answer {
			if n == 1 {
				return silent
			}
			return running
		},
		returned: func(checks int) map[string]string {
			if checks >= 3 {
				return map[string]string{"m1": "true", "m2": "true"}
			}
			return map[string]string{"m1": "true"}
		},
	}
	res, err := runFake(t, m, WithDeadline(5*time.Second))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := res.Commands[0].Minions["m2"].Status; got != StatusResponded {
		t.Fatalf("m2 = %v, want responded: one missed check is not evidence of death", got)
	}
	if res.Commands[0].Reason != ReasonAllReturned {
		t.Errorf("reason = %v, want all_returned", res.Commands[0].Reason)
	}
}

// A minion that never answers is still settled -- after two checks, with the
// cause saying so. The check-jid lookup is refused (401, an eauth user without
// @jobs), which must not matter: the event stream was up throughout, so the
// silence is real.
func TestLivenessSilentMinionSettlesUnreachable(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000002", targeted: []string{"m1", "m2"}, sse: true, lookupStatus: 401,
		check: func(int, string) answer { return silent },
		returned: func(int) map[string]string {
			return map[string]string{"m1": "true"}
		},
	}
	res, err := runFake(t, m, WithDeadline(5*time.Second))
	if err != nil {
		t.Fatalf("a dead minion is a normal completion, got err %v", err)
	}
	cr := res.Commands[0]
	if cr.Reason != ReasonSettled {
		t.Errorf("reason = %v, want settled", cr.Reason)
	}
	m2 := cr.Minions["m2"]
	if m2.Status != StatusNoResponse || m2.Cause != CauseUnreachable {
		t.Errorf("m2 = %v/%v, want noresponse/unreachable", m2.Status, m2.Cause)
	}
	if n := m.nChecks(); n != livenessStrikes {
		t.Errorf("checks sent = %d, want %d", n, livenessStrikes)
	}
	if got := res.NonResponders(); len(got) != 1 || got[0] != "m2" {
		t.Errorf("NonResponders = %v, want [m2]", got)
	}
}

// Up, answering, but not running the job, and no return: CauseLost -- a
// different situation from a dead minion, and reported as one.
func TestLivenessIdleMinionSettlesLost(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000003", targeted: []string{"m1"}, sse: true,
		check: func(int, string) answer { return idle },
	}
	res, err := runFake(t, m, WithDeadline(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	m1 := res.Commands[0].Minions["m1"]
	if m1.Status != StatusNoResponse || m1.Cause != CauseLost {
		t.Errorf("m1 = %v/%v, want noresponse/lost", m1.Status, m1.Cause)
	}
}

// {} on one check, then the return lands (it was in flight through a busy
// master): responded, not lost.
func TestLivenessIdleThenLateReturnIsResponded(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000004", targeted: []string{"m1"}, sse: true,
		check: func(int, string) answer { return idle },
		returned: func(checks int) map[string]string {
			if checks >= 1 {
				return map[string]string{"m1": "true"}
			}
			return nil
		},
	}
	res, err := runFake(t, m, WithDeadline(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Commands[0].Minions["m1"].Status; got != StatusResponded {
		t.Errorf("m1 = %v, want responded", got)
	}
}

// Polling only (no event stream): silence counts only when the check's own
// record in the job cache confirms it.
func TestLivenessWithoutStreamConfirmsSilenceFromCache(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000005", targeted: []string{"m1"},
		check: func(int, string) answer { return silent },
	}
	res, err := runFake(t, m, WithDeadline(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if m1 := res.Commands[0].Minions["m1"]; m1.Status != StatusNoResponse || m1.Cause != CauseUnreachable {
		t.Errorf("m1 = %v/%v, want noresponse/unreachable", m1.Status, m1.Cause)
	}
}

// Polling only AND the cache refuses the lookup: papurika cannot hear an
// answer at all. That is not evidence -- it must stop and say so, leaving the
// minion pending and the jid on the result, not settle it as dead.
func TestLivenessUnconfirmableSilenceIsNotDeath(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000006", targeted: []string{"m1"}, lookupStatus: 401,
		check: func(int, string) answer { return silent },
	}
	res, err := runFake(t, m, WithDeadline(5*time.Second))
	if err == nil {
		t.Fatal("want an error: liveness could not be determined")
	}
	if !errors.Is(err, ErrAuthDenied) {
		t.Errorf("err = %v, want it to wrap the cause (the lookup's permission 401)", err)
	}
	cr := res.Commands[0]
	if cr.Reason != ReasonLivenessUnavailable {
		t.Errorf("reason = %v, want liveness_unavailable", cr.Reason)
	}
	if cr.Minions["m1"].Status != StatusPending {
		t.Errorf("m1 = %v, want pending (unknown, not dead)", cr.Minions["m1"].Status)
	}
	if res.JIDs()[0] != m.jid {
		t.Errorf("jid lost: %v", res.JIDs())
	}
}

// A check whose submit fails (here a 500) tells us nothing about the minion.
// Twice in a row and the gather stops with the error; minions stay pending.
func TestLivenessCheckSubmitFailuresAreNotDeath(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000007", targeted: []string{"m1"}, sse: true,
		check:       func(int, string) answer { return silent },
		checkStatus: func(int) int { return http.StatusInternalServerError },
	}
	res, err := runFake(t, m, WithDeadline(10*time.Second))
	if !errors.Is(err, ErrServerError) {
		t.Fatalf("err = %v, want one wrapping ErrServerError", err)
	}
	if got := res.Commands[0].Minions["m1"].Status; got != StatusPending {
		t.Errorf("m1 = %v, want pending", got)
	}
	if res.Commands[0].Reason != ReasonLivenessUnavailable {
		t.Errorf("reason = %v, want liveness_unavailable", res.Commands[0].Reason)
	}
}

// One failed check, then working ones: the failure is forgotten, and the
// minion that was running all along returns normally.
func TestLivenessTransientCheckFailureRecovers(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000008", targeted: []string{"m1"}, sse: true,
		check: func(int, string) answer { return running },
		checkStatus: func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return 0
		},
		returned: func(checks int) map[string]string {
			if checks >= 3 {
				return map[string]string{"m1": "true"}
			}
			return nil
		},
	}
	res, err := runFake(t, m, WithDeadline(10*time.Second))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := res.Commands[0].Minions["m1"].Status; got != StatusResponded {
		t.Errorf("m1 = %v, want responded", got)
	}
}

// A check refused outright (authorization) will be refused every time:
// stop at once rather than wait out another round.
func TestLivenessRefusedCheckStopsAtOnce(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000009", targeted: []string{"m1"}, sse: true,
		check:       func(int, string) answer { return running },
		checkStatus: func(int) int { return http.StatusUnauthorized },
	}
	_, err := runFake(t, m, WithDeadline(10*time.Second))
	if !errors.Is(err, ErrAuthDenied) {
		t.Fatalf("err = %v, want ErrAuthDenied", err)
	}
	if n := m.nChecks(); n != 1 {
		t.Errorf("checks sent = %d, want 1", n)
	}
}

// A minion that keeps saying it is running is waited for until the caller's
// deadline -- and is then pending, not settled.
func TestLivenessRunningMinionWaitsForDeadline(t *testing.T) {
	m := &fakeMaster{
		jid: "20261218000000000010", targeted: []string{"m1", "m2"}, sse: true,
		check:    func(int, string) answer { return running },
		returned: func(int) map[string]string { return map[string]string{"m1": "true"} },
	}
	res, err := runFake(t, m, WithDeadline(400*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if got := res.Commands[0].Minions["m2"].Status; got != StatusPending {
		t.Errorf("m2 = %v, want pending", got)
	}
	if got := res.Pending(); len(got) != 1 || got[0] != "m2" {
		t.Errorf("Pending = %v, want [m2]", got)
	}
	if got := res.NonResponders(); len(got) != 0 {
		t.Errorf("NonResponders = %v, want none: a running minion is not a non-responder", got)
	}
	if n := m.nChecks(); n < 2 {
		t.Errorf("checks sent = %d, want it re-checked while waiting", n)
	}
}

func TestLivenessTimingsResolve(t *testing.T) {
	c, err := New("http://x", WithLivenessTimeouts(60*time.Second, 0))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := c.resolveLiveness(context.Background(), runConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.saltTimeout != 60*time.Second || cfg.gatherTimeout != DefaultGatherJobTimeout {
		t.Errorf("got %v/%v, want 60s and salt's default", cfg.saltTimeout, cfg.gatherTimeout)
	}
	cfg, _ = c.resolveLiveness(context.Background(), runConfig{saltTimeout: time.Second})
	if cfg.saltTimeout != time.Second {
		t.Errorf("per-call value lost: %v", cfg.saltTimeout)
	}
	if _, err := New("http://x", WithLivenessTimeouts(time.Second, 0), WithMasterLivenessTimeouts()); !errors.Is(err, errLivenessOptions) {
		t.Errorf("contradictory options: err = %v", err)
	}
}

// Opting into the master's timings is strict: if they cannot be read, nothing
// is submitted and the caller is told why -- no silent fallback to defaults
// that would make the same call behave differently per eauth user.
func TestMasterLivenessTimeoutsFailLoudly(t *testing.T) {
	var submits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch r.URL.Path {
		case "/login":
			io.WriteString(w, loginBody("TOK1"))
		case "/":
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), "config.values") {
				http.Error(w, "Authorization error occurred.", http.StatusUnauthorized)
				return
			}
			submits++
			io.WriteString(w, `{"return":[{"jid":"20261218000000000011","minions":["m1"]}]}`)
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, WithHTTPClient(srv.Client()), WithMasterLivenessTimeouts(),
		WithCredentials("alice", staticPW), WithTokenCache(memStore()))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Run(context.Background(), JobSpec{Target: "*", Fun: "test.ping"})
	if err == nil || !strings.Contains(err.Error(), "WithMasterLivenessTimeouts") {
		t.Fatalf("err = %v, want it to name the opt-in that failed", err)
	}
	if submits != 0 {
		t.Errorf("submitted %d job(s) before the timings were known", submits)
	}
}

func TestMasterLivenessTimeoutsAreUsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch r.URL.Path {
		case "/login":
			io.WriteString(w, loginBody("TOK1"))
		case "/":
			io.WriteString(w, `{"return":[{"tag":"t","data":{"success":true,"return":{"timeout":60,"gather_job_timeout":45,"cluster_secret":"x"}}}]}`)
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, WithHTTPClient(srv.Client()), WithMasterLivenessTimeouts(),
		WithCredentials("alice", staticPW), WithTokenCache(memStore()))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := c.resolveLiveness(context.Background(), runConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.saltTimeout != 60*time.Second || cfg.gatherTimeout != 45*time.Second {
		t.Errorf("got %v/%v, want the master's 60s/45s", cfg.saltTimeout, cfg.gatherTimeout)
	}
}
