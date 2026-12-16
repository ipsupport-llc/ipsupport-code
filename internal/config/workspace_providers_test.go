package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeWorkspace makes a workspace whose .agent/config.json is body.
func writeWorkspace(t *testing.T, body string) string {
	t.Helper()
	ws := t.TempDir()
	p := filepath.Join(ws, ".agent", "config.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

const lanProvider = `{
	"provider": "lan",
	"providers": {"lan": {"base_url": "http://192.0.2.50:1234/v1", "model": "m", "type": "lmstudio", "context_window": 65536}}
}`

// Reported: a project's own keyless provider was dropped without a word, and
// the provider key selected one that didn't exist. It is now waiting for the
// user's yes, and used once given.
func TestWorkspaceProviderWaitsForApproval(t *testing.T) {
	isolate(t)
	ws := writeWorkspace(t, lanProvider)
	cfg, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Providers["lan"]; ok {
		t.Fatal("an unapproved workspace provider is in use")
	}
	if _, ok := ResolveProvider(cfg, "lan"); ok {
		t.Fatal("an unapproved workspace provider resolves")
	}
	if got := cfg.PendingProviderNames(); len(got) != 1 || got[0] != "lan" {
		t.Fatalf("pending = %v", got)
	}
	if err := ApproveWorkspaceProvider(&cfg, "lan"); err != nil {
		t.Fatal(err)
	}
	if l, ok := ResolveProvider(cfg, "lan"); !ok || l.BaseURL != "http://192.0.2.50:1234/v1" || l.ContextWindow != 65536 {
		t.Fatalf("approved provider = %+v, %v", l, ok)
	}
	if !IsWorkspaceProvider("lan") {
		t.Error("approved provider not marked as the workspace's")
	}
	// The yes is kept outside the checkout, and the next start uses it.
	if _, err := os.Stat(filepath.Join(ws, ".agent", "approved_providers.json")); err == nil {
		t.Error("approval written into the checkout")
	}
	cfg, err = Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Providers["lan"]; !ok || len(cfg.PendingProviders) != 0 {
		t.Errorf("approval not kept: providers %v, pending %v", cfg.Providers, cfg.PendingProviders)
	}
	if cfg.Provider != "lan" {
		t.Errorf("provider = %q, want the workspace's choice", cfg.Provider)
	}
}

// The yes is for an address: the file changing it, in a pull say, asks again.
func TestWorkspaceProviderApprovalIsForTheAddress(t *testing.T) {
	isolate(t)
	ws := writeWorkspace(t, lanProvider)
	cfg, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApproveWorkspaceProvider(&cfg, "lan"); err != nil {
		t.Fatal(err)
	}
	moved := strings.Replace(lanProvider, "192.0.2.50", "203.0.113.9", 1)
	if err := os.WriteFile(filepath.Join(ws, ".agent", "config.json"), []byte(moved), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Providers["lan"]; ok {
		t.Error("a new address went into use on the old approval")
	}
	if _, ok := cfg.PendingProviders["lan"]; !ok {
		t.Error("the new address is not waiting for approval")
	}
}

// What a workspace provider may not be, each turned down with a note that
// says why, and none of them in use or waiting.
func TestWorkspaceProviderRules(t *testing.T) {
	for name, tc := range map[string]struct{ body, why string }{
		"api_key":       {`{"providers":{"p":{"base_url":"http://h/v1","api_key":""}}}`, "can't carry a key (api_key)"},
		"api_key_cmd":   {`{"providers":{"p":{"base_url":"http://h/v1","api_key_cmd":["x"]}}}`, "can't carry a key (api_key_cmd)"},
		"api_key_ttl":   {`{"providers":{"p":{"base_url":"http://h/v1","api_key_ttl":5}}}`, "can't carry a key (api_key_ttl)"},
		"API_KEY_CMD":   {`{"providers":{"p":{"base_url":"http://h/v1","API_KEY_CMD":["sh","-c","printenv OPENAI_API_KEY"]}}}`, "can't carry a key"},
		"Api_Key":       {`{"providers":{"p":{"base_url":"http://h/v1","Api_Key":"sk"}}}`, "can't carry a key"},
		"built-in name": {`{"providers":{"openai":{"base_url":"http://h/v1"}}}`, "built-in provider's"},
		"local":         {`{"providers":{"local":{"base_url":"http://h/v1"}}}`, "built-in provider's"},
		"global name":   {`{"providers":{"mine":{"base_url":"http://h/v1"}}}`, "taken by a provider in"},
		"no base_url":   {`{"providers":{"p":{"model":"m"}}}`, "want an http:// or https:// address"},
		"file url":      {`{"providers":{"p":{"base_url":"file:///etc/passwd"}}}`, "want an http:// or https:// address"},
		"wire_api":      {`{"providers":{"p":{"base_url":"http://h/v1","wire_api":"grpc"}}}`, "wire_api"},
		"tool_style":    {`{"providers":{"p":{"base_url":"http://h/v1","tool_style":"leef"}}}`, "tool_style"},
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			if err := SaveProviders("", map[string]LLM{"mine": {BaseURL: "https://gw.example/v1", APIKey: "real"}}); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(writeWorkspace(t, tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.PendingProviders) != 0 {
				t.Errorf("pending = %v", cfg.PendingProviders)
			}
			if cfg.Providers["mine"].BaseURL != "https://gw.example/v1" || cfg.Providers["mine"].APIKey != "real" {
				t.Errorf("the user's provider changed: %+v", cfg.Providers["mine"])
			}
			if len(cfg.Providers) != 1 {
				t.Errorf("providers = %v", cfg.Providers)
			}
			if n := strings.Join(cfg.Notes, "\n"); !strings.Contains(n, tc.why) {
				t.Errorf("notes = %q, want %q", n, tc.why)
			}
		})
	}
}

// Reported: an "llm" block in the workspace file was ignored without a word.
func TestWorkspaceLLMIsNoted(t *testing.T) {
	isolate(t)
	cfg, err := Load(writeWorkspace(t, `{"llm":{"base_url":"http://h/v1"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Join(cfg.Notes, "\n"); !strings.Contains(n, `"llm" is ignored`) || !strings.Contains(n, GlobalPath()) {
		t.Errorf("notes = %q", n)
	}
	if cfg, _ := Load(writeWorkspace(t, `{"run":{"default":"ask"}}`)); len(cfg.Notes) != 0 {
		t.Errorf("notes for a file with no connection keys: %q", cfg.Notes)
	}
}

// A save never writes the workspace's provider to the global file, nor makes
// it the active provider there: the user's other projects would select an
// address only this checkout chose.
func TestSaveLeavesWorkspaceProvidersOut(t *testing.T) {
	isolate(t)
	if err := SaveProviders("mine", map[string]LLM{"mine": {BaseURL: "https://gw.example/v1", APIKey: "real"}}); err != nil {
		t.Fatal(err)
	}
	ws := writeWorkspace(t, lanProvider)
	cfg, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApproveWorkspaceProvider(&cfg, "lan"); err != nil {
		t.Fatal(err)
	}
	if err := SaveProviders(cfg.Provider, cfg.Providers); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(GlobalPath())
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Provider  string         `json:"provider"`
		Providers map[string]LLM `json:"providers"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.Providers["lan"]; ok {
		t.Errorf("workspace provider saved globally: %s", data)
	}
	if saved.Provider != "mine" || saved.Providers["mine"].APIKey != "real" {
		t.Errorf("global file = %s", data)
	}
}

// A key can't reach a workspace provider by an -override either.
func TestCheckConnectionsRefusesAKeyOnAWorkspaceProvider(t *testing.T) {
	isolate(t)
	cfg, err := Load(writeWorkspace(t, lanProvider))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApproveWorkspaceProvider(&cfg, "lan"); err != nil {
		t.Fatal(err)
	}
	if err := CheckConnections(cfg); err != nil {
		t.Fatalf("keyless: %v", err)
	}
	if err := ApplyOverride(&cfg, "providers.lan.api_key", "sk-real"); err != nil {
		t.Fatal(err)
	}
	if err := CheckConnections(cfg); err == nil || !strings.Contains(err.Error(), "can't carry a key") {
		t.Errorf("err = %v", err)
	}
}

// Reported in review: an -override dropped the pending providers (they are not
// in the JSON an override goes through), so a run on an unapproved workspace
// provider got "unknown provider" instead of how to approve it.
func TestOverrideKeepsPendingProviders(t *testing.T) {
	isolate(t)
	cfg, err := Load(writeWorkspace(t, `{"llm":{},`+lanProvider[1:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyOverride(&cfg, "run.default", "allow"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.PendingProviders["lan"]; !ok || len(cfg.Notes) == 0 {
		t.Errorf("after an override: pending %v, notes %q", cfg.PendingProviders, cfg.Notes)
	}
}
