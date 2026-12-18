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
)

// minionKind is how a fleetServer minion behaves.
type minionKind int

const (
	mOK     minionKind = iota // returns at once
	mDown                     // never returns, never answers a liveness check
	mSlow                     // runs forever; answers liveness checks "running"
	mLate                     // returns lateAfter after the job is published
	mReject                   // a submit that names it is rejected (HTTP 400)
)

const lateAfter = 150 * time.Millisecond

// fleetServer fakes a salt-api over a small fleet: async submits under the
// client's jid, ret events on /events, and /jobs/<jid> lookups.
type fleetServer struct {
	kinds map[string]minionKind

	mu     sync.Mutex
	posts  []map[string]any
	jobs   map[string]fleetJob
	subs   []chan string
	serial int
}

type fleetJob struct {
	fun     string
	minions []string
	start   time.Time
	answers map[string]answer // find_job only
}

func newFleet(t *testing.T, kinds map[string]minionKind) (*fleetServer, *Client) {
	t.Helper()
	fastPolls(t)
	f := &fleetServer{kinds: kinds, jobs: map[string]fleetJob{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, engineClient(t, srv)
}

func (f *fleetServer) all() []string {
	var out []string
	for id := range f.kinds {
		out = append(out, id)
	}
	return out
}

// addJob pre-registers a job, as if submitted earlier by someone else.
func (f *fleetServer) addJob(jid, fun string, minions []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs[jid] = fleetJob{fun: fun, minions: minions, start: time.Now()}
}

// postsOf returns every lowstate POSTed for fun.
func (f *fleetServer) postsOf(fun string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, p := range f.posts {
		if p["fun"] == fun {
			out = append(out, p)
		}
	}
	return out
}

func (f *fleetServer) broadcast(frame string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.subs {
		select {
		case ch <- frame:
		default:
		}
	}
}

func retFrame(jid, id, ret string) string {
	tag := "salt/job/" + jid + "/ret/" + id
	return fmt.Sprintf("tag: %s\ndata: {\"tag\":%q,\"data\":{\"id\":%q,\"return\":%s,\"retcode\":0}}\n\n", tag, tag, id, ret)
}

// returnedNow says which of a job's minions have returned by now.
func (f *fleetServer) returnedNow(j fleetJob) map[string]string {
	rets := map[string]string{}
	if j.fun == "saltutil.find_job" {
		for id, a := range j.answers {
			switch a {
			case running:
				rets[id] = `{"jid":"x","pid":1}`
			case idle:
				rets[id] = `{}`
			}
		}
		return rets
	}
	for _, id := range j.minions {
		switch f.kinds[id] {
		case mOK, mReject: // a rejected minion is healthy; only its submit fails
			rets[id] = "true"
		case mLate:
			if time.Since(j.start) >= lateAfter {
				rets[id] = "true"
			}
		}
	}
	return rets
}

func (f *fleetServer) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Server", "CherryPy/18")
	switch {
	case r.URL.Path == "/login":
		io.WriteString(w, loginBody("TOK1"))

	case r.URL.Path == "/events":
		ch := make(chan string, 256)
		f.mu.Lock()
		f.subs = append(f.subs, ch)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case fr := <-ch:
				io.WriteString(w, fr)
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}

	case strings.HasPrefix(r.URL.Path, "/jobs/"):
		jid := strings.TrimPrefix(r.URL.Path, "/jobs/")
		f.mu.Lock()
		j, ok := f.jobs[jid]
		f.mu.Unlock()
		if !ok {
			io.WriteString(w, `{"info":[{"Error":"Cannot contact returner or no job with this jid"}],"return":[{}]}`)
			return
		}
		body := jobBody(jid, j.minions, f.returnedNow(j))
		body = strings.Replace(body, `"Function":"test.ping"`, fmt.Sprintf(`"Function":%q`, j.fun), 1)
		io.WriteString(w, body)

	case r.URL.Path == "/":
		b, _ := io.ReadAll(r.Body)
		var low []map[string]any
		_ = json.Unmarshal(b, &low)
		p := low[0]
		f.mu.Lock()
		f.posts = append(f.posts, p)
		f.serial++
		jid, _ := p["jid"].(string)
		if jid == "" {
			jid = fmt.Sprintf("2026121800000000%04d", f.serial)
		}
		f.mu.Unlock()

		minions := f.all()
		if p["tgt_type"] == "list" {
			minions = strings.Split(fmt.Sprint(p["tgt"]), ",")
		}
		fun := fmt.Sprint(p["fun"])
		for _, id := range minions {
			if f.kinds[id] == mReject && fun != "test.ping" && fun != "saltutil.find_job" {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		}
		j := fleetJob{fun: fun, minions: minions, start: time.Now()}
		if fun == "saltutil.find_job" {
			j.answers = map[string]answer{}
			for _, id := range minions {
				switch f.kinds[id] {
				case mSlow, mLate:
					j.answers[id] = running
				case mOK:
					j.answers[id] = idle
				}
			}
		}
		f.mu.Lock()
		f.jobs[jid] = j
		f.mu.Unlock()
		fmt.Fprintf(w, `{"return":[{"jid":%q,"minions":%s}]}`, jid, jsonList(minions))
		for id, ret := range f.returnedNow(j) {
			f.broadcast(retFrame(jid, id, ret))
		}
		for _, id := range minions {
			if f.kinds[id] == mLate && fun != "saltutil.find_job" {
				go func(id string) {
					time.Sleep(lateAfter)
					f.broadcast(retFrame(jid, id, "true"))
				}(id)
			}
		}

	default:
		http.Error(w, "nope", http.StatusNotFound)
	}
}

// --- client-side batching (3.5) ---

// A minion that does not answer discovery is never sent the job -- and must
// still be in the result, as not_sent, rather than vanish from the count.
func TestClientBatchReportsMinionsItDidNotSendTo(t *testing.T) {
	f, c := newFleet(t, map[string]minionKind{"a": mOK, "b": mOK, "c": mDown})
	spec := JobSpec{Target: "*", Fun: "state.apply", Batch: "1"}
	res, err := c.Run(context.Background(), spec, append(quickLiveness, WithDeadline(10*time.Second))...)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	cr := res.Commands[0]
	if cm := cr.Minions["c"]; cm.Status != StatusNoResponse || cm.Cause != CauseNotSent {
		t.Errorf("c = %v/%v, want noresponse/not_sent", cm.Status, cm.Cause)
	}
	if len(cr.Targeted) != 3 {
		t.Errorf("targeted = %v, want all three", cr.Targeted)
	}
	for _, p := range f.postsOf("state.apply") {
		if strings.Contains(fmt.Sprint(p["tgt"]), "c") {
			t.Errorf("the job was sent to c: %v", p)
		}
	}
}

// A chunk whose submit is rejected must not take its minions out of the
// result, and the error must reach the caller.
func TestClientBatchReportsARejectedChunk(t *testing.T) {
	_, c := newFleet(t, map[string]minionKind{"a": mOK, "b": mReject})
	spec := JobSpec{Target: "*", Fun: "state.apply", Batch: "1"}
	res, err := c.Run(context.Background(), spec, append(quickLiveness, WithDeadline(10*time.Second))...)
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want the chunk's ErrMalformed", err)
	}
	cr := res.Commands[0]
	if bm := cr.Minions["b"]; bm.Status != StatusNoResponse || bm.Cause != CauseNotSent {
		t.Errorf("b = %v/%v, want noresponse/not_sent", bm.Status, bm.Cause)
	}
	if am := cr.Minions["a"]; am.Status != StatusResponded {
		t.Errorf("a = %v, want responded", am.Status)
	}
}

// --- Kill (3.6) ---

func TestKillTargetsOnlyTheJobsPendingMinions(t *testing.T) {
	f, c := newFleet(t, map[string]minionKind{"a": mOK, "b": mSlow, "z": mOK})
	jid := "20261218000000000100"
	f.addJob(jid, "state.apply", []string{"a", "b"})

	if _, err := c.Kill(context.Background(), jid, append(quickLiveness, WithDeadline(300*time.Millisecond))...); err != nil &&
		!errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	kills := f.postsOf("saltutil.kill_job")
	if len(kills) != 1 {
		t.Fatalf("kill_job posts = %d, want 1", len(kills))
	}
	if k := kills[0]; k["tgt"] != "b" || k["tgt_type"] != "list" || k["client"] != "local_async" {
		t.Errorf("kill sent as %v, want an async list target of just b (never \"*\")", k)
	}
}

func TestKillOfAnUnknownJobDoesNotGuessATarget(t *testing.T) {
	f, c := newFleet(t, map[string]minionKind{"a": mOK})
	if _, err := c.Kill(context.Background(), "20261218000000000101"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("err = %v, want ErrJobNotFound", err)
	}
	if n := len(f.postsOf("saltutil.kill_job")); n != 0 {
		t.Errorf("sent %d kill_job publishes for a job it could not look up", n)
	}
}

func TestKillOnCancelTargetsOnlyPendingMinions(t *testing.T) {
	f, c := newFleet(t, map[string]minionKind{"a": mOK, "b": mSlow, "z": mOK})
	_, err := c.Run(context.Background(), JobSpec{Target: "a,b", TgtType: TgtList, Fun: "state.apply"},
		append(quickLiveness, WithDeadline(300*time.Millisecond), WithKillOnCancel(true))...)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	kills := f.postsOf("saltutil.kill_job")
	if len(kills) != 1 || kills[0]["tgt"] != "b" || kills[0]["tgt_type"] != "list" {
		t.Errorf("kill_job posts = %v, want one list-targeted at b", kills)
	}
}

// --- Watch (3.1) ---

// Every jid gets an entry, however the call ends, and a slow jid does not
// stop the others being watched.
func TestWatchReportsEveryJidOnDeadline(t *testing.T) {
	f, c := newFleet(t, map[string]minionKind{"a": mOK, "b": mSlow, "l": mLate})
	slow, late, gone := "20261218000000000200", "20261218000000000201", "20261218000000000202"
	f.addJob(slow, "state.apply", []string{"b"}) // listed FIRST: it must not block the rest
	f.addJob(late, "state.apply", []string{"l"})

	start := time.Now()
	out, err := c.Watch(context.Background(), []string{slow, late, gone}, WatchAllReturned,
		append(quickLiveness, WithDeadline(500*time.Millisecond))...)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("took %s against a 500ms deadline", time.Since(start))
	}
	if len(out) != 3 {
		t.Fatalf("entries = %d, want one per jid", len(out))
	}
	if r := out[slow].Commands[0]; r.Reason != ReasonDeadline || r.Minions["b"].Status != StatusPending {
		t.Errorf("slow: reason=%v b=%v, want deadline/pending", r.Reason, r.Minions["b"].Status)
	}
	if r := out[late].Commands[0]; r.Minions["l"].Status != StatusResponded {
		t.Errorf("late: l=%v, want responded (watched concurrently with the slow jid)", r.Minions["l"].Status)
	}
	if r := out[gone].Commands[0]; r.Reason != ReasonStreamFatal {
		t.Errorf("gone: reason=%v, want stream_fatal", r.Reason)
	}
}

// WatchJobDone is satisfied by the first return -- including one that arrives
// while watching, not only one already in the first snapshot.
func TestWatchJobDoneStopsAtTheFirstReturn(t *testing.T) {
	f, c := newFleet(t, map[string]minionKind{"l": mLate, "b": mSlow})
	jid := "20261218000000000203"
	f.addJob(jid, "state.apply", []string{"l", "b"})

	out, err := c.Watch(context.Background(), []string{jid}, WatchJobDone,
		append(quickLiveness, WithDeadline(5*time.Second))...)
	if err != nil {
		t.Fatalf("err = %v (WatchJobDone waited past the first return)", err)
	}
	cr := out[jid].Commands[0]
	if cr.Minions["l"].Status != StatusResponded || cr.Minions["b"].Status != StatusPending {
		t.Errorf("l=%v b=%v, want responded/pending", cr.Minions["l"].Status, cr.Minions["b"].Status)
	}
}

// --- small API (3.2, 3.4, 3.9) ---

func TestResultMinionLookup(t *testing.T) {
	res := &Result{Commands: []CommandResult{{
		Targeted: []string{"a", "b"},
		Minions: map[string]MinionResult{
			"a": {Status: StatusResponded},
			"b": {Status: StatusNoResponse, Cause: CauseUnreachable},
		},
	}}}
	if m, ok := res.Minion("b"); !ok || m.ID != "b" || m.Cause != CauseUnreachable {
		t.Errorf("Minion(b) = %+v, %v", m, ok)
	}
	if _, ok := res.Minion("ghost"); ok {
		t.Error("Minion(ghost) found a minion nobody targeted")
	}
}

// A runner called with invalid arguments reports success:true; OK and the v1
// outcome must not believe it.
func TestCommandResultOKCatchesInvalidRunnerArguments(t *testing.T) {
	yes := true
	bad := CommandResult{Client: ClientRunner, Success: &yes, Minions: map[string]MinionResult{},
		Value: NewRawValue([]byte(`"Passed invalid arguments: lookup_jid() missing 1 required positional argument: 'jid'"`))}
	if bad.OK() {
		t.Error("OK() = true for salt's invalid-arguments return")
	}
	good := bad
	good.Value = NewRawValue([]byte(`{"x":1}`))
	if !good.OK() {
		t.Error("OK() = false for an ordinary runner return")
	}
	no := false
	failed := good
	failed.Success = &no
	if failed.OK() {
		t.Error("OK() = true with success:false")
	}
}
