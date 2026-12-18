package papurika

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cstrahan/papurika/config"
	"github.com/cstrahan/papurika/internal/tokencache"
)

// Opening the shared event stream is work done for the caller that triggered
// it, so it must give up when that caller does -- even though the stream, once
// open, outlives it. These pin both halves.

// A master that accepts connections and never answers, as a silently dropped
// route behaves. ExecAsync opens the event stream before it submits, so the
// first thing it does against such a master is the stream's login.
func TestExecAsyncHonoursTheDeadlineAgainstASilentMaster(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() }) // hold it open, say nothing
		}
	}()
	c, err := New("http://"+ln.Addr().String(),
		WithCredentials("alice", config.StaticSecret("pw")),
		WithEauth("pam"),
		WithTokenCache(tokencache.NewMemStore()),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := Runner("cache.grains")
	cmd.Client = ClientRunnerAsync
	start := time.Now()
	if _, err := c.ExecAsync(ctx, cmd); err == nil {
		t.Fatal("expected an error from a master that never answers")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("ExecAsync took %s against a 300ms deadline", elapsed)
	}
}

// The login works, the submit works, and GET /events never sends headers. The
// stream's connect must not outlast the job's deadline; the job falls back to
// polling /jobs and reports the deadline.
func TestRunHonoursTheDeadlineWhenTheEventStreamHangs(t *testing.T) {
	fastPolls(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch {
		case r.URL.Path == "/login":
			io.WriteString(w, loginBody("TOK1"))
		case r.URL.Path == "/events":
			<-r.Context().Done() // never answer
		case strings.HasPrefix(r.URL.Path, "/jobs/"):
			jid := strings.TrimPrefix(r.URL.Path, "/jobs/")
			io.WriteString(w, jobBody(jid, []string{"m1"}, nil)) // still running
		case r.URL.Path == "/":
			b, _ := io.ReadAll(r.Body)
			jid := extractJID(string(b))
			io.WriteString(w, `{"return":[{"jid":"`+jid+`","minions":["m1"]}]}`)
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := sharedClient(t, srv)

	start := time.Now()
	res, err := c.Run(context.Background(), JobSpec{Target: "*", Fun: "test.ping"},
		WithDeadline(400*time.Millisecond))
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Run took %s against a 400ms deadline", elapsed)
	}
	if err == nil {
		t.Error("expected the deadline to be reported")
	}
	if res == nil || len(res.JIDs()) == 0 {
		t.Error("the partial result must still carry the jid")
	}
}

// The other half: once open, the stream belongs to every job using it. The
// job that happened to open it finishing -- its context ending -- must not
// close it under the others.
func TestSharedStreamOutlivesTheJobThatOpenedIt(t *testing.T) {
	srv := &sharedEventsServer{}
	c := sharedClient(t, srv.start(t))

	openerCtx, cancelOpener := context.WithCancel(context.Background())
	opened, releaseOpener := c.acquireEvents(openerCtx)
	if opened == nil {
		t.Fatal("the stream did not open")
	}
	other, releaseOther := c.acquireEvents(context.Background())
	if other != opened {
		t.Fatal("the second job should share the first job's stream")
	}

	cancelOpener()
	time.Sleep(50 * time.Millisecond)
	if err := opened.ctx.Err(); err != nil {
		t.Fatalf("the stream died when its opener's context ended: %v", err)
	}

	releaseOpener()
	if opened.ctx.Err() != nil {
		t.Fatal("the stream closed while another job still held it")
	}
	releaseOther()
	if opened.ctx.Err() == nil {
		t.Error("the stream should close once the last job releases it")
	}
	if n := srv.opens.Load(); n != 1 {
		t.Errorf("/events connections = %d, want 1", n)
	}
}

// Only one caller opens the stream; the others wait for it. Each waiter must
// wait under its OWN deadline, not under the opener's -- here the opener has
// none at all, and the open never finishes.
func TestAcquireEventsWaiterHonoursItsOwnDeadline(t *testing.T) {
	entered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch r.URL.Path {
		case "/login":
			io.WriteString(w, loginBody("TOK1"))
		case "/events":
			select {
			case entered <- struct{}{}:
			default:
			}
			<-r.Context().Done() // never send headers
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := sharedClient(t, srv)

	openerCtx, cancelOpener := context.WithCancel(context.Background())
	defer cancelOpener()
	go c.acquireEvents(openerCtx) // no deadline: would hold the open forever
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the opener never reached GET /events")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	stream, release := c.acquireEvents(ctx)
	defer release()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a waiter with a 200ms deadline waited %s for another caller's open", elapsed)
	}
	if stream != nil {
		t.Error("a waiter that gave up must not be handed a stream")
	}
}

// When the opener gives up, a caller that is still waiting takes over the open
// rather than inheriting the abandonment.
func TestAcquireEventsWaiterTakesOverAnAbandonedOpen(t *testing.T) {
	var opens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch r.URL.Path {
		case "/login":
			io.WriteString(w, loginBody("TOK1"))
		case "/events":
			if opens.Add(1) == 1 {
				<-r.Context().Done() // the first open hangs
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := sharedClient(t, srv)

	openerCtx, cancelOpener := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelOpener()
	go c.acquireEvents(openerCtx)
	for opens.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, release := c.acquireEvents(ctx)
	defer release()
	if stream == nil {
		t.Fatal("the waiter should have opened the stream after the opener gave up")
	}
}
