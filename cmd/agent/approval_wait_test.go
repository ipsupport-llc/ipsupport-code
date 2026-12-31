package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
)

// approval_wait_seconds sets how long a prompt waits; the /config row cycles
// it and saves it. Reported: the "run timeout" row (how long a command may
// run) was taken for it, and the 2-minute wait could not be changed at all.
func TestApprovalWaitIsConfigurable(t *testing.T) {
	setHome(t, t.TempDir()) // the global config is under the home: XDG_CONFIG_HOME alone wrote the real one
	defer func(d time.Duration) { approvalTimeout = d }(approvalTimeout)
	a := &app{cfg: config.Default(), workspace: t.TempDir()}
	if err := a.setApprovalWait(300); err != nil {
		t.Fatal(err)
	}
	if approvalTimeout != 5*time.Minute || approvalWait() != "5m" {
		t.Errorf("approvalTimeout = %v (%q), want 5m", approvalTimeout, approvalWait())
	}
	cfg, err := config.Load(a.workspace)
	if err != nil || cfg.ApprovalWaitSeconds != 300 {
		t.Errorf("saved approval_wait_seconds = %d (%v), want 300", cfg.ApprovalWaitSeconds, err)
	}
	if got := nextInt(300, approvalWaitCycle); got != 600 {
		t.Errorf("the row cycles 5m → %ds, want 600", got)
	}

	// The checkout's own file has no say: 1s would deny every prompt unread.
	if err := os.MkdirAll(filepath.Join(a.workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.workspace, ".agent", "config.json"), []byte(`{"approval_wait_seconds": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(a.workspace); err != nil || cfg.ApprovalWaitSeconds != 300 {
		t.Errorf("with the workspace saying 1, approval_wait_seconds = %d (%v), want the user's 300", cfg.ApprovalWaitSeconds, err)
	}

	// Seconds past what a Duration holds wrapped to a negative wait.
	applyApprovalWait(math.MaxInt)
	if approvalTimeout <= 0 || approvalTimeout > 24*time.Hour {
		t.Errorf("approval_wait_seconds %d → %v, want at most a day", math.MaxInt, approvalTimeout)
	}
}
