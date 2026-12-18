package main

import (
	"strings"
	"testing"
	"time"

	"github.com/cstrahan/papurika"
	"github.com/cstrahan/papurika/config"
)

// papurika server must say when papurika would give up on a quiet minion
// sooner than the master itself would -- the situation that reported working
// minions as dead on a busy production master.
func TestLivenessWarning(t *testing.T) {
	sixty, ten, five := 60, 10, 5
	busy := &papurika.ServerInfo{Timeout: &sixty, GatherJobTimeout: &sixty}
	stock := &papurika.ServerInfo{Timeout: &five, GatherJobTimeout: &ten}

	if w := livenessWarning(busy, &config.Resolved{}); !strings.Contains(w, `salt_timeout = "1m0s"`) {
		t.Errorf("defaults against a 60s master: warning = %q", w)
	}
	if w := livenessWarning(stock, &config.Resolved{}); w != "" {
		t.Errorf("defaults against a default master: warning = %q, want none", w)
	}
	matched := &config.Resolved{SaltTimeout: 60 * time.Second, GatherJobTimeout: 60 * time.Second}
	if w := livenessWarning(busy, matched); w != "" {
		t.Errorf("profile matching the master: warning = %q, want none", w)
	}
	if w := livenessWarning(busy, &config.Resolved{MasterTimeouts: true}); w != "" {
		t.Errorf("master_timeouts: warning = %q, want none", w)
	}
}
