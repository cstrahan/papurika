package main

import (
	"bytes"
	"os"
	"testing"

	"github.com/cstrahan/papurika"
)

// Renders a job carrying the master's record, the way `papurika job` now does.
func TestJobHeaderShowsTheCommand(t *testing.T) {
	c := papurika.CommandResult{
		Fun: "cmd.run", JID: "20261026210705459771",
		Targeted: []string{"my-service-gcp-us-east4"},
		Meta: &papurika.JobMeta{
			Function:  "cmd.run",
			Arguments: []any{`ps -eo pid,ppid,etime,args --forest | grep -A8 "^ *347908"`},
			Target:    "my-service-gcp-us-east4", TgtType: "glob",
			User: "cstrahan", StartTime: "2026, Oct 26 21:07:05.459771",
		},
		Minions: map[string]papurika.MinionResult{
			"my-service-gcp-us-east4": {ID: "my-service-gcp-us-east4",
				Status: papurika.StatusResponded, Retcode: intp(0),
				Value: papurika.NewRawValue([]byte(`"  347908  2200  01:02:08  \\_ salt-minion"`))},
		},
	}
	var buf bytes.Buffer
	if err := renderPretty(&buf, &papurika.Result{Commands: []papurika.CommandResult{c}}, renderOpts{}); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{
		`ps -eo pid,ppid,etime,args --forest`, // the command itself
		"user cstrahan",
		"target my-service-gcp-us-east4",
		"started 2026, Oct 26 21:07:05.459771",
	} {
		if !bytes.Contains([]byte(got), []byte(want)) {
			t.Errorf("header is missing %q:\n%s", want, got)
		}
	}
	if os.Getenv("SHOW") != "" {
		t.Log("\n" + got)
	}
}
