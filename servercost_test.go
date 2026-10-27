package papurika

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cstrahan/papurika/config"
	"github.com/cstrahan/papurika/internal/tokencache"
)

// serverInfoStub serves GET / plus the two POSTs ServerInfo makes, letting a
// test decide what the wheel call does.
func serverInfoStub(t *testing.T, wheel func(w http.ResponseWriter)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "CherryPy/18")
		switch {
		case r.URL.Path == "/login":
			io.WriteString(w, loginBody("TOK1"))
		case r.URL.Path == "/" && r.Method == http.MethodGet:
			io.WriteString(w, `{"clients":["local","runner","wheel"]}`)
		case r.URL.Path == "/":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "config.values") {
				wheel(w)
				return
			}
			// runner salt.cmd test.version
			io.WriteString(w, `{"return":[{"tag":"x","data":{"return":"3008.3","success":true}}]}`)
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, WithHTTPClient(srv.Client()),
		WithCredentials("alice", config.StaticSecret("pw")), WithEauth("pam"),
		WithTokenCache(tokencache.NewMemStore()))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestServerInfoReadsGatherCost(t *testing.T) {
	c := serverInfoStub(t, func(w http.ResponseWriter) {
		io.WriteString(w, `{"return":[{"tag":"t","data":{"success":true,"return":{"timeout":30,"gather_job_timeout":42,"cluster_secret":"hunter2"}}}]}`)
	})
	info, err := c.ServerInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Timeout == nil || *info.Timeout != 30 {
		t.Errorf("Timeout = %v, want 30", info.Timeout)
	}
	if info.GatherJobTimeout == nil || *info.GatherJobTimeout != 42 {
		t.Errorf("GatherJobTimeout = %v, want 42", info.GatherJobTimeout)
	}

	// The rest of the master config must not survive onto ServerInfo. It can
	// carry cluster_secret / cluster_key_pass, and `papurika server` output is
	// meant to be safe to paste into a ticket.
	b, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "cluster_secret") {
		t.Errorf("master config leaked into ServerInfo: %s", b)
	}
}

// The wheel client is frequently disabled on the endpoint or denied to the
// eauth user. That is a normal state, not a failure: the rest of the report is
// still useful and must still be produced.
func TestServerInfoSurvivesWheelDenied(t *testing.T) {
	for name, deny := range map[string]func(http.ResponseWriter){
		"401 denied": func(w http.ResponseWriter) { http.Error(w, "denied", http.StatusUnauthorized) },
		"500 error":  func(w http.ResponseWriter) { http.Error(w, "boom", http.StatusInternalServerError) },
		"empty":      func(w http.ResponseWriter) { io.WriteString(w, `{"return":[{"tag":"t","data":{"return":{}}}]}`) },
	} {
		t.Run(name, func(t *testing.T) {
			c := serverInfoStub(t, deny)
			info, err := c.ServerInfo(context.Background())
			if err != nil {
				t.Fatalf("ServerInfo failed instead of degrading: %v", err)
			}
			if info.Timeout != nil || info.GatherJobTimeout != nil {
				t.Errorf("timeouts should be nil, got %v/%v", info.Timeout, info.GatherJobTimeout)
			}
			if info.TimeoutErr == "" {
				t.Error("TimeoutErr must explain why the values are missing")
			}
			if info.SaltVersion != "3008.3" {
				t.Errorf("the rest of the report was lost: %+v", info)
			}
		})
	}
}
