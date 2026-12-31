package main

import (
	"testing"
	"time"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
)

// approval_wait_seconds sets how long a prompt waits; the /config row cycles
// it and saves it. Reported: the "run timeout" row (how long a command may
// run) was taken for it, and the 2-minute wait could not be changed at all.
func TestApprovalWaitIsConfigurable(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
}
