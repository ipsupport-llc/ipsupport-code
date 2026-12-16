package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
)

// lanWorkspace makes a workspace whose .agent/config.json defines and selects
// a keyless provider.
func lanWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	p := filepath.Join(ws, ".agent", "config.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"provider":"lan","providers":{"lan":{"base_url":"http://192.0.2.50:1234/v1","model":"m"}}}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

// Without a terminal nothing is asked, and a workspace provider the user never
// approved is refused with how to approve it, not dialled.
func TestUnapprovedWorkspaceProviderIsRefused(t *testing.T) {
	setHome(t, t.TempDir())
	_, cleanup, err := build(lanWorkspace(t), "", nil, false, bufio.NewReader(strings.NewReader("y\n")), "")
	if err == nil {
		cleanup()
		t.Fatal("built on an unapproved workspace provider")
	}
	if !strings.Contains(err.Error(), "not approved yet") || !strings.Contains(err.Error(), "192.0.2.50") {
		t.Errorf("err = %v", err)
	}
}

// Approved, the workspace provider is the one in use. A key can't be set on it
// (it would go to an address the checkout chose), and /ai add can't take its
// name over.
func TestWorkspaceProviderTakesNoKey(t *testing.T) {
	setHome(t, t.TempDir())
	ws := lanWorkspace(t)
	cfg, err := config.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ApproveWorkspaceProvider(&cfg, "lan"); err != nil {
		t.Fatal(err)
	}
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if a.providerName() != "lan" || a.activeLLM().BaseURL != "http://192.0.2.50:1234/v1" {
		t.Fatalf("in use: %s %+v", a.providerName(), a.activeLLM())
	}
	if _, err := a.setActiveKey("sk-real", false); err == nil || !strings.Contains(err.Error(), "can't carry a key") {
		t.Errorf("setActiveKey err = %v", err)
	}
	if out := strings.Join(a.setProviderKey("lan", "sk-real"), "\n"); !strings.Contains(out, "can't carry a key") {
		t.Errorf("/ai key = %q", out)
	}
	if a.activeLLM().HasKey() {
		t.Error("the key reached the workspace provider")
	}
	if _, err := a.addProviderFields("lan", "http://192.0.2.99/v1", "m", "sk-real"); err == nil || !strings.Contains(err.Error(), ".agent/config.json") {
		t.Errorf("addProviderFields err = %v", err)
	}
	if a.activeLLM().BaseURL != "http://192.0.2.50:1234/v1" || a.activeLLM().HasKey() {
		t.Errorf("workspace provider changed: %+v", a.activeLLM())
	}
	// A setting without a key lasts the session and stays out of the global file.
	if err := a.updateActive(func(l *config.LLM) { l.Temperature = 0.3 }); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(config.GlobalPath()); strings.Contains(string(data), "192.0.2.50") || strings.Contains(string(data), `"lan"`) {
		t.Errorf("global file = %s", data)
	}
}

// Reported in review: /login reloaded the config with no approval check, so a
// newly selected, unapproved workspace provider showed as in use while the
// requests went to the local server.
func TestReconfigureRefusesAnUnapprovedWorkspaceProvider(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, _ := os.ReadFile(filepath.Join(lanWorkspace(t), ".agent", "config.json"))
	if err := os.MkdirAll(filepath.Join(ws, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".agent", "config.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.reconfigure(); err == nil || !strings.Contains(err.Error(), "not approved yet") {
		t.Errorf("reconfigure err = %v", err)
	}
	if a.providerName() == "lan" {
		t.Error("the session switched to the unapproved provider")
	}
}

// Reported in review: /ai add could take the name of a workspace provider still
// waiting for approval, and the workspace's "provider" would then select the
// user's own entry, key and all.
func TestAddRefusesAPendingWorkspaceName(t *testing.T) {
	setHome(t, t.TempDir())
	a, cleanup, err := build(lanWorkspace(t), "", []string{"provider=local"}, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := a.addProviderFields("lan", "http://192.0.2.50:1234/v1", "m", "sk-real"); err == nil || !strings.Contains(err.Error(), ".agent/config.json") {
		t.Errorf("addProviderFields err = %v", err)
	}
	if data, _ := os.ReadFile(config.GlobalPath()); strings.Contains(string(data), "sk-real") {
		t.Errorf("global file = %s", data)
	}
}
