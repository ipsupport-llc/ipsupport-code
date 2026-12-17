package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// A workspace's .agent/config.json may define providers of its own, as long as
// they carry no credentials: a keyless server on the LAN that one project uses.
// The connection is otherwise the user's (see Load), and these rules keep it so:
//   - no api_key, api_key_cmd or api_key_ttl, and no env-var key (that comes
//     only with a built-in name, which a workspace provider can't take);
//   - no name of a global provider, a built-in one, or "local", so it can't
//     stand in for an entry that has a key;
//   - not used until the user approves its base_url once (kept under StateDir,
//     never in the checkout), because prompts and file contents go there;
//   - never saved to the global file, and no key can be set on it.

// workspaceProviders names the providers in use that came from the workspace
// file. SaveProviders leaves them out.
var workspaceProviders struct {
	mu    sync.Mutex
	names map[string]bool
}

func setWorkspaceProviders(names map[string]bool) {
	workspaceProviders.mu.Lock()
	workspaceProviders.names = names
	workspaceProviders.mu.Unlock()
}

// IsWorkspaceProvider reports whether name is a provider defined by the
// workspace's .agent/config.json (and approved) rather than the user's config.
func IsWorkspaceProvider(name string) bool {
	workspaceProviders.mu.Lock()
	defer workspaceProviders.mu.Unlock()
	return workspaceProviders.names[name]
}

// workspaceConnection reads the connection keys of the workspace file at path:
// the providers it defines that pass the rules above, and a note for each key
// Load ignores and each provider it turns down. Turned down, not an error: the
// file comes with the checkout, and a bad entry must not stop the agent there.
// global is the user's own providers.
func workspaceConnection(path string, global map[string]LLM) (map[string]LLM, []string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, nil, err
	}
	var notes []string
	if _, ok := top["llm"]; ok {
		notes = append(notes, fmt.Sprintf(`%s: "llm" is ignored — the connection is set in %s. A workspace can define a provider without a key under "providers" and select it with "provider".`, path, GlobalPath()))
	}
	raw, ok := top["providers"]
	if !ok {
		return nil, notes, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, append(notes, fmt.Sprintf("%s: providers is not used: %v", path, err)), nil
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]LLM, len(entries))
	for _, name := range names {
		p, why := workspaceProvider(name, entries[name], global)
		if why != "" {
			notes = append(notes, fmt.Sprintf("%s: providers.%s is not used: %s", path, name, why))
			continue
		}
		out[name] = p
	}
	return out, notes, nil
}

// workspaceProvider decodes one workspace provider, or says why it can't be
// used.
func workspaceProvider(name string, raw json.RawMessage, global map[string]LLM) (LLM, string) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return LLM{}, err.Error()
	}
	// By name in any case: json fills "API_KEY_CMD" into api_key_cmd too.
	for f := range fields {
		for _, k := range []string{"api_key", "api_key_cmd", "api_key_ttl"} {
			if strings.EqualFold(f, k) {
				return LLM{}, fmt.Sprintf("a workspace provider can't carry a key (%s) — keys belong in %s", f, GlobalPath())
			}
		}
	}
	_, builtin := ProviderTemplates[name]
	_, taken := global[name]
	switch {
	case name == "" || name == "local" || builtin:
		return LLM{}, "the name is a built-in provider's — give the workspace one its own name"
	case taken:
		return LLM{}, fmt.Sprintf("the name is taken by a provider in %s — give the workspace one its own name", GlobalPath())
	}
	var p LLM
	if err := json.Unmarshal(raw, &p); err != nil {
		return LLM{}, err.Error()
	}
	// And by what was decoded, whatever spelling got it there.
	if p.HasKey() || p.APIKeyTTL != 0 {
		return LLM{}, fmt.Sprintf("a workspace provider can't carry a key — keys belong in %s", GlobalPath())
	}
	if u, err := url.Parse(p.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return LLM{}, fmt.Sprintf("base_url %q: want an http:// or https:// address", p.BaseURL)
	}
	if err := checkWireAPI(Config{Providers: map[string]LLM{name: p}}); err != nil {
		return LLM{}, err.Error()
	}
	return p, ""
}

// approvedPath holds, per workspace, the base_url the user approved for each of
// its providers. Under StateDir, not the checkout: the repo must not approve
// its own.
func approvedPath(workspace string) string {
	return filepath.Join(StateDir(workspace), "approved_providers.json")
}

func approvedProviders(workspace string) map[string]string {
	var m map[string]string
	if data, err := os.ReadFile(approvedPath(workspace)); err == nil {
		_ = json.Unmarshal(data, &m)
	}
	return m
}

// PendingProviderNames lists, sorted, the workspace providers waiting for the
// user's approval.
func (c Config) PendingProviderNames() []string {
	names := make([]string, 0, len(c.PendingProviders))
	for n := range c.PendingProviders {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ApproveWorkspaceProvider records the user's yes for a pending workspace
// provider at its current base_url, and puts it in use. A later change to the
// address in the workspace file asks again.
func ApproveWorkspaceProvider(cfg *Config, name string) error {
	p, ok := cfg.PendingProviders[name]
	if !ok {
		return fmt.Errorf("%q is not a workspace provider waiting for approval", name)
	}
	path := approvedPath(cfg.Workspace)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := mergeJSONFile(path, 0o600, map[string]any{name: p.BaseURL}); err != nil {
		return err
	}
	delete(cfg.PendingProviders, name)
	if cfg.Providers == nil {
		cfg.Providers = map[string]LLM{}
	}
	cfg.Providers[name] = p
	workspaceProviders.mu.Lock()
	if workspaceProviders.names == nil {
		workspaceProviders.names = map[string]bool{}
	}
	workspaceProviders.names[name] = true
	workspaceProviders.mu.Unlock()
	return nil
}

// withoutWorkspaceProviders is what SaveProviders may write: the workspace's
// providers left out, and the active provider not written when it is one of
// them (the global file keeps its own).
func withoutWorkspaceProviders(provider string, ps map[string]LLM) (string, bool, map[string]LLM) {
	workspaceProviders.mu.Lock()
	defer workspaceProviders.mu.Unlock()
	if len(workspaceProviders.names) == 0 {
		return provider, true, ps
	}
	out := make(map[string]LLM, len(ps))
	for n, p := range ps {
		if !workspaceProviders.names[n] {
			out[n] = p
		}
	}
	return provider, !workspaceProviders.names[provider], out
}

// checkWorkspaceKeys refuses a key on a workspace provider, however it got
// there (an -override, say).
func checkWorkspaceKeys(cfg Config) error {
	for n, p := range cfg.Providers {
		if IsWorkspaceProvider(n) && p.HasKey() {
			return fmt.Errorf("providers.%s is defined by the workspace and can't carry a key — keys belong in %s", n, GlobalPath())
		}
	}
	return nil
}
