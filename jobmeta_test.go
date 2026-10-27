package papurika

import (
	"encoding/json"
	"os"
	"testing"
)

// A jid you do not recognize is the case `papurika job` exists for, and the
// first question is always "which command was this?". salt answers it on
// GET /jobs/<jid>; papurika decoded it into Meta and then dropped it before
// anything could render it.
//
// Fixture is the verbatim capture in research/salt-test-cherrypy/out/.
func TestDecodeJobKeepsTheMastersRecord(t *testing.T) {
	raw, err := os.ReadFile("research/salt-test-cherrypy/out/02c_jobs_jid_complete.json")
	if err != nil {
		t.Skip("capture not present:", err)
	}
	var capture struct {
		Body json.RawMessage `json:"response_body"`
	}
	if err := json.Unmarshal(raw, &capture); err != nil {
		t.Fatal(err)
	}

	jr, err := decodeJob("20260626233617769051", capture.Body)
	if err != nil {
		t.Fatal(err)
	}

	// The metadata must ride on the CommandResult, not just on JobResult.Meta
	// — the renderers and the schema only ever see the CommandResult.
	m := jr.Result.Meta
	if m == nil {
		t.Fatal("CommandResult.Meta is nil; the master's record was dropped again")
	}
	if len(m.Arguments) != 1 || m.Arguments[0] != "echo async-1; sleep 3; echo async-done" {
		t.Errorf("Arguments = %#v, want the command that was run", m.Arguments)
	}
	if m.Function != "cmd.run" {
		t.Errorf("Function = %q", m.Function)
	}
	if m.Target != "*" || m.TgtType != "glob" {
		t.Errorf("target = %q (%q), want * (glob)", m.Target, m.TgtType)
	}
	if m.User != "saltdev" {
		t.Errorf("User = %q", m.User)
	}
	if m.StartTime != "2026, Jun 26 23:36:17.769051" {
		t.Errorf("StartTime = %q", m.StartTime)
	}
}

// A live run has no master record to read, and must not invent one.
func TestLiveRunHasNoMeta(t *testing.T) {
	cr := CommandResult{Client: ClientLocalAsync, Fun: "test.ping"}
	if cr.Meta != nil {
		t.Error("a CommandResult built for a live run must leave Meta nil")
	}
}
