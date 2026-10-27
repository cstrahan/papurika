package main

import (
	"strings"
	"testing"
)

// The cost of a fleet-wide gather is the MASTER's timeout + gather_job_timeout,
// not a constant. "15s" is only what salt's defaults add up to, and it leaks
// into prose easily because every local harness runs those defaults.
//
// Quoting it flat is worse than saying nothing: an operator told "~15s" who
// then waits 72s concludes papurika is broken rather than that their master is
// configured differently. So every occurrence of 15s must sit next to the word
// "default", and the formula must be named.
func TestFleetGatherCostTextNamesTheFormula(t *testing.T) {
	root := newRootCmd()
	jobs, _, err := root.Find([]string{"jobs"})
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{
		"warning":     activeJobsCostWarning,
		"jobs --help": jobs.Long,
	}

	for name, text := range texts {
		if !strings.Contains(text, "gather_job_timeout") {
			t.Errorf("%s never names timeout + gather_job_timeout: %q", name, text)
		}
		for i := 0; ; {
			j := strings.Index(text[i:], "15s")
			if j < 0 {
				break
			}
			at := i + j
			lo := max(0, at-80)
			hi := min(len(text), at+80)
			if around := text[lo:hi]; !strings.Contains(around, "default") {
				t.Errorf("%s quotes 15s as if it were the cost, with no mention of defaults:\n  …%s…",
					name, around)
			}
			i = at + 3
		}
	}
}
