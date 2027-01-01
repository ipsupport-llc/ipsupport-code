// Package config loads the agent's runtime configuration. Settings come from
// two JSON files merged over safe defaults: a machine-level user config
// (~/.config/ipsupport-code/config.json — the LM Studio endpoint, written by
// first-run setup) and a per-workspace config (<workspace>/.agent/config.json —
// the permission policy). A protective deny floor is unioned in afterwards so a
// workspace config can never drop the most dangerous-command guards.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/ipsupport-llc/ipsupport-code/internal/atomicfile"
	"github.com/ipsupport-llc/ipsupport-code/internal/filelock"
	"github.com/ipsupport-llc/ipsupport-code/internal/mcp"
)

// LLM describes the OpenAI-compatible endpoint (LM Studio by default). The same
// shape points at OpenAI or a LiteLLM proxy by changing BaseURL/APIKey.
type LLM struct {
	BaseURL     string  `json:"base_url"`
	Model       string  `json:"model"`
	Temperature float64 `json:"temperature"`
	// TopP is nucleus-sampling top_p (0 = unset — the server's own default; the
	// client omits the field below that, same convention as Temperature).
	TopP float64 `json:"top_p,omitempty"`
	// MaxOutputTokens caps how many tokens the SERVER is told it may generate
	// for one reply (the request's max_tokens) — 0 (the default) omits the
	// field entirely, leaving the server's own default in charge. That default
	// is often too small for a reasoning model's own thinking phase: observed
	// live, a local server cut a reply off (finish_reason=length) mid-reasoning
	// well before it ever reached an answer, at a context size nowhere near
	// the window limit — nothing to do with auto-compact, purely the server's
	// own conservative output cap. This is a request-visible knob, unlike
	// MaxSteps/MaxHistory (our own client-side bookkeeping) — the client
	// itself never limits generation length except via the (much larger)
	// runaway-abort cap in internal/llm's maxResponseTokens.
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	// MaxSteps caps tool-call rounds per goal pursuit for THIS connection. 0
	// (the default) auto-scales from ContextWindow — see cmd/agent's
	// stepBudget/autoStepBudget — a flat number here would be oblivious to how
	// much room a much bigger (or smaller) window actually affords.
	MaxSteps int    `json:"max_steps"`
	APIKey   string `json:"api_key,omitempty"`
	// APIKeyCmd is a command whose trimmed stdout is the API key, for
	// endpoints that only issue short-lived keys. It runs on first use, again
	// after APIKeyTTL seconds (0: only when needed), and again once when the
	// server answers 401. The key it prints is never saved. When set it wins
	// over APIKey and the provider's environment variable. Machine-level only,
	// like the rest of the connection: a workspace config can't set it.
	APIKeyCmd []string `json:"api_key_cmd,omitempty"`
	APIKeyTTL int      `json:"api_key_ttl,omitempty"`
	// Type selects extra capabilities: "lmstudio" uses LM Studio's native API
	// (rich model list, context detection); anything else is plain OpenAI-compat.
	Type string `json:"type,omitempty"`
	// WireAPI picks the request format: "" or "chat" sends /chat/completions,
	// "responses" sends /responses (models served only there, e.g. newer GPTs
	// behind some gateways), "auto" reads the server's model list once and uses
	// /responses for a model listed as served only there.
	WireAPI WireAPI `json:"wire_api,omitempty"`
	// ContextWindow is the model's context size in tokens; auto-compact triggers
	// as the prompt approaches it. 0 disables auto-compact.
	// No omitempty: Default() sets this to a nonzero 8192, so an explicit 0
	// (clear the override, let auto-detect decide) must round-trip as a real
	// "context_window":0 in the file — omitempty would drop the key entirely,
	// and mergeFile's merge-over-Default() would then silently refill 8192.
	ContextWindow int `json:"context_window"`
	// ContextWindowManual marks ContextWindow as a deliberate user override (set
	// via the /config panel) rather than an auto-detected value, so a fresh
	// process (where the in-memory "already detected" flag always starts false)
	// knows not to let the next best-effort auto-detect pass silently overwrite
	// it. false is the correct zero-value default (an ordinary config predating
	// this field, or one that never had a manual override, should auto-detect
	// normally) — unlike ContextWindow, omitempty here doesn't need Default()'s
	// workaround.
	ContextWindowManual bool `json:"context_window_manual,omitempty"`
	// IdleTimeoutSeconds bounds how long a request waits with NO response/stream
	// data before it's aborted and retried. 0 uses the default (90s). Raise it for a
	// hosted reasoning model that can think silently (no streamed deltas) for longer.
	IdleTimeoutSeconds int `json:"idle_timeout_seconds,omitempty"`
	// RetryAttempts is how many times a TRANSIENT request failure (a 5xx, a
	// network error, a local server still reloading a model) is retried with
	// exponential backoff before the task gives up. 0 uses the default (8,
	// roughly half a minute of trying). Raise it for a server that reloads
	// slowly; lower it to fail fast when the endpoint is simply not there — a
	// dead server is not the model failing, and waiting out eight backoffs to
	// learn that is its own kind of wrong.
	RetryAttempts int `json:"retry_attempts,omitempty"`
	// DisableLoopDetection turns off the degenerate-repetition detectors (a
	// single character, or a whole phrase, repeating back to back) for this
	// connection. Enabled by default everywhere — a capable hosted model
	// essentially never trips these thresholds — but a weak local model prone
	// to this failure mode is exactly what it exists for, so a strong provider
	// (e.g. a hosted Claude/OpenAI connection) can opt out per-connection.
	DisableLoopDetection bool `json:"disable_loop_detection,omitempty"`
	// ToolStyle picks the tools the model is offered: "" for ipsupport-code's
	// own (file, run, git, … taking an action and params), "leaf" for five flat
	// tools — Read, Write, Edit, Glob, Bash — with plain named parameters, the
	// set some small coding models are trained on. Leaf has no git, web, calc,
	// help, done, skill, agent, history or MCP tool. Main agent only: a
	// sub-agent keeps the default tools.
	ToolStyle string `json:"tool_style,omitempty"`
	// Extra is resolved per request (NOT persisted here): extra top-level body
	// params merged into the chat request — used for per-model reasoning controls
	// (see Config.Reasoning), whose shape varies by provider.
	Extra map[string]any `json:"-"`
}

// SetModel switches to another model. A context size, found or set by hand,
// belongs to the model it was found for, so it goes with the old one and is
// detected again. Reported live: a provider switched from a 272k-token model to
// a 64k one kept 272k on disk, and nothing would trim before the server
// refused the prompt. The same model saved again keeps its size.
func (l *LLM) SetModel(name string) {
	if l.Model != name {
		l.ContextWindow, l.ContextWindowManual = 0, false
	}
	l.Model = name
}

// WireAPI is a connection's request format — see LLM.WireAPI.
type WireAPI string

// checkWireAPI refuses a request format the client doesn't know: a typo would
// otherwise mean chat, and show only as a model the server says it doesn't
// serve. A tool_style typo likewise, which would silently mean the default. Checked on the user's own file only — a workspace's connection
// settings are thrown away (see Load), so a bad value there must not stop a
// run either.
func checkWireAPI(cfg Config) error {
	check := func(where string, w WireAPI) error {
		switch w {
		case "", "chat", "responses", "auto":
			return nil
		}
		return fmt.Errorf("%s: wire_api %q: want chat, responses or auto", where, w)
	}
	style := func(where, s string) error {
		if s == "" || s == "leaf" {
			return nil
		}
		return fmt.Errorf("%s: tool_style %q: want leaf, or leave it unset", where, s)
	}
	if err := check("llm", cfg.LLM.WireAPI); err != nil {
		return err
	}
	if err := style("llm", cfg.LLM.ToolStyle); err != nil {
		return err
	}
	for name, p := range cfg.Providers {
		if err := check("providers."+name, p.WireAPI); err != nil {
			return err
		}
		if err := style("providers."+name, p.ToolStyle); err != nil {
			return err
		}
	}
	return nil
}

// CheckConnections is checkWireAPI for a config changed in memory: an
// -override typo in wire_api or tool_style is refused like one in the file.
func CheckConnections(cfg Config) error {
	if err := checkWireAPI(cfg); err != nil {
		return err
	}
	return checkWorkspaceKeys(cfg)
}

// clone copies l without sharing its slices.
func (l LLM) clone() LLM {
	l.APIKeyCmd = append([]string(nil), l.APIKeyCmd...)
	return l
}

// HasKey reports whether the connection has a way to authenticate: a key, or a
// command that prints one.
func (l LLM) HasKey() bool { return l.APIKey != "" || len(l.APIKeyCmd) > 0 }

// LMStudio reports whether this connection speaks LM Studio's native API.
func (l LLM) LMStudio() bool { return l.Type == "lmstudio" }

// AgentProfile is a named sub-agent target for the `agent` tool: which provider
// and model to run the sub-agent on. The task always comes from the delegating
// assistant; Prompt is an optional, persistent role note for that model.
type AgentProfile struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Prompt   string `json:"prompt,omitempty"`

	// External CLI agent fields (Kind "external"): run Command with Args in the
	// target dir as an autonomous local coding agent (codex, claude, aider…).
	// {task} in an arg is replaced by the task text (appended if no placeholder).
	// An empty Kind is a normal LLM profile, so old configs keep working.
	Kind    string   `json:"kind,omitempty"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	Timeout int      `json:"timeout,omitempty"` // seconds per launch; 0 = default (15 min)
}

// SpawnPolicy gates the `agent` tool. Default is the approval mode before a
// sub-agent runs (ask | allow — ask guards against runaway spawns, even local
// ones that still cost compute); Exec controls whether sub-agents get the run
// (shell) tool — off by default, the sharpest capability to hand an autonomous
// sub-agent.
type SpawnPolicy struct {
	Default string `json:"default"` // ask (default) | allow
	Exec    bool   `json:"exec"`    // give sub-agents the run (shell) tool
}

// RunPolicy gates shell execution. Resolution per command: a Deny glob (matched
// anywhere) blocks, an Allow glob (whole command) auto-runs, otherwise Default.
type RunPolicy struct {
	Default string   `json:"default"`
	Allow   []string `json:"allow"`
	Deny    []string `json:"deny"`
	// TimeoutSeconds is the default wall-clock limit for a shell command. 0 uses
	// the built-in default (60s). A command may pass a larger per-call `timeout`.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Shell is the shell commands run in on Windows: "" (pwsh if installed,
	// else Windows PowerShell), "pwsh", "powershell" or "cmd". Ignored
	// elsewhere, where it is always sh.
	Shell string `json:"shell,omitempty"`
}

// FilePolicy gates file writes and confines all file ops to Jail (empty = no
// jail). AllowWrite/DenyWrite are globs applied to writes; reads are jail-checked
// only.
type FilePolicy struct {
	Default    string   `json:"default"`
	Jail       string   `json:"jail"`
	AllowWrite []string `json:"allow_write"`
	DenyWrite  []string `json:"deny_write"`
}

// Config is the merged runtime configuration.
type Config struct {
	Name      string         `json:"name,omitempty"`      // display name (renameable)
	Channel   string         `json:"channel,omitempty"`   // update channel: stable | nightly
	Color     string         `json:"color,omitempty"`     // TUI accent (ANSI code or /color name) — "" = default
	Provider  string         `json:"provider,omitempty"`  // active provider ("" / "local" = LLM below)
	LLM       LLM            `json:"llm"`                 // the local connection (the "local" provider)
	Providers map[string]LLM `json:"providers,omitempty"` // external provider presets
	Run       RunPolicy      `json:"run"`
	File      FilePolicy     `json:"file"`
	KBPath    string         `json:"kb_path,omitempty"`
	TracePath string         `json:"trace_path,omitempty"`
	UsagePath string         `json:"usage_path,omitempty"`
	// UsageRetentionDays auto-drops usage-ledger entries older than N days on
	// startup. 0 keeps history forever.
	UsageRetentionDays int `json:"usage_retention_days,omitempty"`
	// KnowledgeRetentionDays auto-drops learned lessons last seen over N days ago
	// on startup. 0 keeps them forever.
	KnowledgeRetentionDays int `json:"knowledge_retention_days,omitempty"`
	// GoalMaxReturns is the TTL for goal pursuit: if the model finalizes but the
	// goal isn't done (a plan still has open items), it's re-fed the goal and tries
	// again, up to this many returns. 0 disables (one run). Default 6.
	GoalMaxReturns int `json:"goal_max_returns,omitempty"`
	// GoalMaxSteps is the hard tool-call-round backstop for one goal pursuit. 0
	// (the default) auto-scales from the active connection's context window —
	// see cmd/agent's autoStepBudget — instead of a flat number oblivious to
	// how much room a big window actually affords a complex task.
	GoalMaxSteps int `json:"goal_max_steps,omitempty"`
	// MaxHistory caps how many cross-task session-memory messages
	// Agent.remember keeps before silently dropping the oldest (no summary —
	// Compact, not this, is the summarizing backstop). 0 (the default)
	// auto-scales from the active context window — see cmd/agent's
	// autoMaxHistory.
	MaxHistory int `json:"max_history,omitempty"`
	// MaxStuckTurns is how many consecutive unproductive turns (every tool call
	// failed, or the exact same call(s) repeated) earn ONE rethink nudge before
	// the run gives up; a still-unproductive turn right after the nudge stops
	// it. 0 (the default) uses internal/agent's own default. Reported live: a
	// model that hit the workspace jail from several different angles (an
	// absolute path, then a couple of cwd variants) got cut off before it had
	// room to actually work through the problem — this raises the ceiling for
	// anyone who wants their model to keep grinding longer before giving up
	// (a genuinely looping model still stops, just later; the outer step
	// budget is the real backstop against a truly runaway task).
	MaxStuckTurns int `json:"max_stuck_turns,omitempty"`
	// GoalNudge, when true (default), gives the model ONE push if it re-reads the
	// goal after a re-feed but then finishes without doing any work — instead of
	// silently giving up. Set false to accept a no-progress finish immediately.
	GoalNudge bool `json:"goal_nudge"`
	// RiskCheck, when true (default), stops a call the risk scorer flags for a
	// person even where the policy would run it without asking. Off, the scorer
	// only logs. No omitempty: false must round-trip.
	RiskCheck bool `json:"risk_check"`
	// ApprovalWaitSeconds is how long an approval prompt waits for an answer
	// before it counts as a no and the task goes on without that call. 0 uses
	// the built-in 2 minutes. Not run.timeout_seconds, which limits how long a
	// command may RUN once approved.
	ApprovalWaitSeconds int `json:"approval_wait_seconds,omitempty"`
	// WordKeys is which arrows move the input's cursor a word: "" follows the
	// system (option+arrows on macOS, ctrl+arrows elsewhere), "alt", "ctrl"
	// or "both". alt+b/f do in every mode. Global only, like the wait above:
	// a checkout's file does not rebind someone's keys.
	WordKeys string `json:"word_keys,omitempty"`
	// SessionBudgetUSD caps estimated spend for one run of the process: once this
	// session's estimated cost reaches it, new tasks are refused until it's raised.
	// 0 disables the guard.
	SessionBudgetUSD float64 `json:"session_budget_usd,omitempty"`
	// Prices overrides the built-in per-model price estimates for /usage cost:
	// model-id substring → [input, output] USD per 1M tokens.
	Prices map[string][2]float64 `json:"prices,omitempty"`
	// Reasoning holds per-model reasoning controls, merged as raw params into the
	// chat request body. Keyed by "<provider>" (default for all its models) or
	// "<provider>/<model>" (overrides the provider default). The value is the
	// provider's own shape — e.g. {"reasoning_effort":"low"} (openai),
	// {"reasoning":{"effort":"low"}} (openrouter),
	// {"chat_template_kwargs":{"enable_thinking":false}} (qwen/lmstudio).
	Reasoning map[string]json.RawMessage `json:"reasoning,omitempty"`
	// Agents are named sub-agent profiles for the `agent` tool (delegate a task to
	// another model/provider): name → {provider, model, optional role prompt}.
	Agents map[string]AgentProfile `json:"agents,omitempty"`
	// Spawn gates the `agent` tool: approval mode before a sub-agent runs, and
	// whether sub-agents may run shell commands.
	Spawn SpawnPolicy `json:"spawn"`
	// Offline disables all internet egress (web tool, startup update check) and
	// makes anything that would reach the net fail fast with a clear message.
	// Local model calls (e.g. LM Studio on localhost) are unaffected.
	Offline bool `json:"offline,omitempty"`
	// Sandbox selects an OS-level containment layer for shell (`run`) commands,
	// UNDER the policy engine: off (default) | seatbelt (macOS) | landlock (Linux)
	// | auto (the platform's mechanism). It confines writes to the workspace even
	// for an allowed command; unsupported platforms run unconfined.
	Sandbox string `json:"sandbox,omitempty"`
	// UpdateCheck controls the best-effort startup "newer build available" notice.
	// On by default; set it false to silence the check WITHOUT going fully Offline
	// (which also disables the web tool) — for pinned or package-managed installs
	// that own their own upgrades. No omitempty: false must round-trip and show in
	// `config list`.
	UpdateCheck bool `json:"update_check"`
	// Telemetry is the anonymous daily usage report (adr/0016): nil means never
	// decided, which is off. First-run setup writes it on for a new install; a
	// build that finds an install without it writes it off — an update never
	// turns it on. Global only: a workspace can't turn it on, or off, for the
	// user (restored after the workspace merge in Load).
	Telemetry *bool `json:"telemetry,omitempty"`
	// ReflectDisabled skips the post-task reflection pass (lesson distillation).
	// Reflection is on by default; turn it off when a weak model loops there.
	ReflectDisabled bool `json:"reflect_disabled,omitempty"`
	// ReflectProfile, when set, runs the reflection pass on this agent profile
	// (a capable model) instead of the current one. Empty = the current model.
	ReflectProfile string `json:"reflect_profile,omitempty"`
	// McpServers are MCP servers the `mcp` proxy tool can use: name → stdio launch
	// spec. Empty = the mcp tool isn't offered.
	McpServers map[string]mcp.Server `json:"mcp_servers,omitempty"`
	SkillsPath string                `json:"skills_path,omitempty"`
	// Memory selects the cross-task session-memory strategy: "" / "summary"
	// (default) folds older turns into an LLM-written recap once the context
	// window passes CompactThreshold; "raw" never summarizes — turns stay
	// verbatim, and only the oldest ones are dropped outright (no paraphrase)
	// once there are too many to keep; "full" keeps each task's whole
	// conversation, tool calls and results included, saved as it runs, and
	// folds it into a recap like "summary" near the window. An unrecognized
	// value falls back to "summary".
	Memory string `json:"memory,omitempty"`
	// CompactThreshold overrides the fraction of the context window at which
	// "summary" memory folds history into a recap. 0 = built-in default (0.75).
	CompactThreshold float64 `json:"compact_threshold,omitempty"`
	// JudgeMaxOutputTokens is the goal judge's OWN request max_tokens, 0 = the
	// same as the task model's. Reported live, with the log to prove it: nine
	// judge calls in one run, every one "finish_reason=length" — the judge was
	// reasoning sensibly about the evidence and being cut off before it ever
	// wrote a verdict. It inherits the task model's budget, which is sized for
	// producing code and tool calls, not for a check that thinks before
	// answering in one word.
	JudgeMaxOutputTokens int    `json:"judge_max_output_tokens,omitempty"`
	Workspace            string `json:"-"` // resolved absolute workspace root
	// PendingProviders are the providers the workspace file defines that the
	// user has not approved yet (see workspace_providers.go): not in Providers,
	// so nothing connects to them.
	PendingProviders map[string]LLM `json:"-"`
	// Notes are Load's warnings about the workspace file, for the user.
	Notes []string `json:"-"`
}

// ProviderTemplates are built-in OpenAI-compatible providers: base URL (and a
// sensible default model) are known, so the user only needs to add an API key.
var ProviderTemplates = map[string]LLM{
	"openai":     {BaseURL: "https://api.openai.com/v1", Model: "gpt-4o-mini"},
	"anthropic":  {BaseURL: "https://api.anthropic.com/v1", Model: "claude-3-5-sonnet-latest"}, // OpenAI-compat endpoint
	"grok":       {BaseURL: "https://api.x.ai/v1", Model: "grok-2-latest"},
	"groq":       {BaseURL: "https://api.groq.com/openai/v1", Model: "llama-3.3-70b-versatile"},
	"openrouter": {BaseURL: "https://openrouter.ai/api/v1", Model: "openai/gpt-4o-mini"},
	"zai":        {BaseURL: "https://api.z.ai/api/paas/v4", Model: "glm-5.2"}, // Z.ai (Zhipu GLM), OpenAI-compat endpoint
	// GitHub Copilot, signed in through the GitHub CLI. Some of its models are
	// served only on /responses, hence auto. The key command is attached at
	// resolve time and only for this address — see ResolveProvider. It names
	// github.com: gh's default host may be another (GH_HOST, an enterprise
	// sign-in), whose token must not go to this server.
	"copilot": {BaseURL: "https://api.githubcopilot.com", Model: "gpt-4.1", WireAPI: "auto", APIKeyCmd: []string{"gh", "auth", "token", "--hostname", "github.com"}},
}

// providerEnvKey maps a provider to the env var its API key falls back to.
var providerEnvKey = map[string]string{
	"openai":     "OPENAI_API_KEY",
	"anthropic":  "ANTHROPIC_API_KEY",
	"grok":       "XAI_API_KEY",
	"groq":       "GROQ_API_KEY",
	"openrouter": "OPENROUTER_API_KEY",
	"zai":        "ZAI_API_KEY",
	"copilot":    "COPILOT_GITHUB_TOKEN",
}

// KnownProviders lists the built-in template names (sorted), for help/listing.
func KnownProviders() []string {
	names := make([]string, 0, len(ProviderTemplates))
	for n := range ProviderTemplates {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// IsCustomProvider reports whether name is a user-defined provider (present in the
// config's providers map) rather than a built-in template. A custom provider is
// self-describing (the user supplied base_url) and may be keyless — e.g. a local
// Ollama/vLLM/second-LM-Studio endpoint — so the UI shouldn't demand an API key.
func IsCustomProvider(cfg Config, name string) bool {
	_, hasPreset := cfg.Providers[name]
	_, hasTmpl := ProviderTemplates[name]
	return hasPreset && !hasTmpl
}

// ResolveProvider returns the connection for an external provider name, merging
// a user preset over the built-in template and falling back to the env var for
// the key. Not for "local" (that's cfg.LLM). false if the name is unknown.
func ResolveProvider(cfg Config, name string) (LLM, bool) {
	p, hasPreset := cfg.Providers[name]
	tmpl, hasTmpl := ProviderTemplates[name]
	if !hasPreset && !hasTmpl {
		return LLM{}, false
	}
	if hasTmpl {
		if p.BaseURL == "" {
			p.BaseURL = tmpl.BaseURL
		}
		if p.Model == "" {
			p.Model = tmpl.Model
		}
		if p.WireAPI == "" {
			p.WireAPI = tmpl.WireAPI
		}
	}
	if p.APIKey == "" {
		if env := providerEnvKey[name]; env != "" {
			p.APIKey = os.Getenv(env)
		}
	}
	// The template's key command prints a credential meant for the template's
	// own server: a preset pointed elsewhere doesn't get it. Nor does a machine
	// without the program — the provider would look ready and fail on use.
	// Never saved: the preset keeps whatever the user wrote.
	if hasTmpl && len(tmpl.APIKeyCmd) > 0 && p.APIKey == "" && len(p.APIKeyCmd) == 0 && strings.TrimRight(p.BaseURL, "/") == tmpl.BaseURL && HasProgram(tmpl.APIKeyCmd[0]) {
		p.APIKeyCmd = append([]string(nil), tmpl.APIKeyCmd...)
	}
	// Leave Temperature and MaxSteps at 0 unless the user set one: the client
	// omits a zero temperature so hosted models that only accept their default
	// (OpenAI gpt-5.x, chat-latest) keep working, and 0 MaxSteps means "auto-scale
	// from this connection's own context window" (cmd/agent's stepBudget).
	return p, true
}

// HasProgram reports whether a command can be found to run. A variable so tests
// don't depend on what the machine has installed.
var HasProgram = func(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// Non-overridable safety floor, always unioned into the resolved policy.
var (
	runDenyFloor  = []string{"rm -rf*", "sudo*", "mkfs*", "dd if=*", ":(){*", "shutdown*", "reboot*"}
	fileDenyFloor = []string{".git", ".git/**", "**/*secret*", "**/.env*"}
)

// Default returns the baseline configuration: LM Studio on localhost, ask-by-
// default policies, a jail at the workspace root, and the protective deny floor.
func Default() Config {
	return Config{
		Name:    "ipsupport-code",
		Channel: "stable",
		LLM: LLM{
			BaseURL:       "http://localhost:1234/v1",
			Model:         "qwen2.5-7b-instruct",
			Temperature:   0.2,
			Type:          "lmstudio",
			ContextWindow: 8192,
		},
		Run: RunPolicy{
			Default: "ask",
			Allow:   []string{},
			Deny:    append([]string{}, runDenyFloor...),
		},
		File: FilePolicy{
			Default:    "ask",
			Jail:       ".",
			AllowWrite: []string{},
			DenyWrite:  append([]string{}, fileDenyFloor...),
		},
		Spawn:          SpawnPolicy{Default: "ask", Exec: false},
		UpdateCheck:    true,
		GoalMaxReturns: 6,
		GoalNudge:      true,
		RiskCheck:      true,
	}
}

// configHome is ~/.config/ipsupport-code on both Linux and macOS (matching the
// operator's expectation), falling back to a workspace-local .agent dir.
func configHome() string {
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".config", "ipsupport-code")
	}
	return ".agent"
}

// GlobalPath is the machine-level user config file.
func GlobalPath() string { return filepath.Join(configHome(), "config.json") }

// GlobalExists reports whether the user config file is present.
func GlobalExists() bool {
	_, err := os.Stat(GlobalPath())
	return err == nil
}

// StateDir is where the agent keeps its own runtime state for one workspace —
// the standing goal, learned facts and lessons, prompt history and saved
// sessions.
//
// Deliberately OUTSIDE the workspace. It used to live in the project's own
// .agent/ directory, which put the agent's private state on the very filesystem
// the agent reads: observed live, a model listing the project found
// .agent/goal.json, read it, and began echoing the goal text back until the
// transport's repetition detector killed the run. State the agent writes for
// itself is not project content and must not be discoverable as project
// content — quite apart from it cluttering someone's repository.
//
// Keyed by the workspace's absolute path, so two checkouts of the same project
// keep separate state and a moved directory starts clean rather than silently
// inheriting another tree's goal.
func StateDir(workspace string) string {
	return filepath.Join(configHome(), "state", workspaceSlug(workspace))
}

// workspaceSlug names a workspace's state directory: its readable basename plus
// a short digest of the full path, so the directory is recognizable by eye and
// still unique across same-named checkouts.
func workspaceSlug(workspace string) string {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		abs = workspace
	}
	sum := sha256.Sum256([]byte(abs))
	return fmt.Sprintf("%s-%x", WorkspaceName(workspace), sum[:4])
}

// WorkspaceName is a workspace's readable basename, lowercased and reduced to
// filename-safe characters. It is the recognizable half of workspaceSlug, used
// on its own where a name a human reads and types matters more than uniqueness —
// a log file you tail by hand.
func WorkspaceName(workspace string) string {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		abs = workspace
	}
	var b strings.Builder
	for _, r := range filepath.Base(abs) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 32)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "workspace"
	}
	return name
}

// LegacyStateDir is the in-workspace directory state USED to live in. Read once
// per path, to move an existing installation's state out; never written to.
func LegacyStateDir(workspace string) string {
	return filepath.Join(workspace, ".agent")
}

// DefaultKBPath is the learned-lessons store for one workspace.
//
// Deliberately PER WORKSPACE, alongside the learned facts it is the twin of, and
// no longer a single global file. Reported live, from a real debug log: a lesson
// distilled in one project surfaced in an unrelated one and pointed the model at
// the wrong cause, which it then quoted back in its own reasoning and kept acting
// on. A store shared by every project on the machine turns one bad lesson into a
// machine-wide problem; scoped this way the blast radius is the project it was
// learned in, and /clear can wipe it like any other per-workspace state. An
// explicit kb_path in config still overrides this (a deliberately shared store
// is a choice, not the default).
func DefaultKBPath(workspace string) string {
	return filepath.Join(StateDir(workspace), "lessons.json")
}

// DefaultTracePath is the global decision-trace (training dataset) location.
func DefaultTracePath() string { return filepath.Join(configHome(), "traces.jsonl") }

// DefaultUsagePath is the global token-usage ledger location.
func DefaultUsagePath() string { return filepath.Join(configHome(), "usage.json") }

// DefaultSkillsPath is the global skills directory.
func DefaultSkillsPath() string { return filepath.Join(configHome(), "skills") }

// SnippetsPath is the global prompt-snippets store (/snip save+recall).
func SnippetsPath() string { return filepath.Join(configHome(), "snippets.json") }

// LogPathFor is where a run's logs go while the TUI owns the screen (writing
// them to stderr would corrupt the alt-screen). Tail it to watch retries and
// warnings live.
//
// Both parts of the name matter, and neither used to be there. The WORKSPACE,
// because a single agent.log served every checkout on the machine: two runs
// pointed at different directories — which is exactly what a pair of test
// scripts does — interleaved into one file line by line, and with IPS_LOG=debug
// neither was readable. The SESSION, because two named sessions on ONE checkout
// have the same problem.
//
// Named by the workspace's basename alone, no path digest: this is a file you
// tail by hand, so "agent-test.log" beats "agent-test-137747f9.log". Two
// checkouts sharing a basename (~/gh/romashka and ~/work/romashka) therefore
// share a log — a deliberate trade, unlike StateDir, where a collision would mix
// two projects' memory rather than two logs.
func LogPathFor(workspace, session string) string {
	name := "agent-" + WorkspaceName(workspace)
	if session != "" {
		name += "-" + session
	}
	return filepath.Join(configHome(), name+".log")
}

// SystemPromptPath is the optional global system-prompt override file; if it (or
// a workspace .agent/system.md) exists, it replaces the built-in base prompt.
func SystemPromptPath() string { return filepath.Join(configHome(), "system.md") }

// CompactPromptPath is the global standing instruction for session compaction —
// what a recap must always keep. Mirrors SystemPromptPath (a workspace
// .agent/compact.md wins over it), because the instruction is prose the user
// writes and re-reads, not a value to cycle through in a settings panel, and
// because it has to reach the AUTOMATIC compaction too: that one fires on its
// own at the context threshold and decides what survives, where a one-shot
// "/compact <steer>" can never reach.
func CompactPromptPath() string { return filepath.Join(configHome(), "compact.md") }

// JudgePromptPath is the global acceptance criteria for the goal judge — what
// counts as done in addition to the goal itself. Mirrors CompactPromptPath (a
// workspace .agent/judge.md wins over it): it is prose the user writes and
// refines as a project's standards settle, not a value to cycle through in a
// panel, and it must be able to grow without ever touching the goal.
func JudgePromptPath() string { return filepath.Join(configHome(), "judge.md") }

// SaveGlobal writes the machine-level settings (display name + LLM connection)
// to the user config file, creating its directory.
func SaveGlobal(name string, l LLM) error {
	if name == "" {
		name = "ipsupport-code"
	}
	l = runOnly.localLLM(l)
	// Merge, don't overwrite: the global file also holds providers (with keys),
	// channel, prices, agents, retention — clobbering them on a /model or /rename
	// would silently lose the user's keys/config.
	return mergeGlobalKeys(map[string]any{"name": name, "llm": l})
}

// SaveLocalModel is SaveGlobal plus marking "local" as the active provider.
// Use this (not SaveGlobal) wherever choosing the local connection must ALSO
// make it the active one — the setup wizard's local-model path, which needs
// to flip Provider away from any previously configured cloud provider (see
// SaveProviders, the cloud path's equivalent). Plain SaveGlobal callers
// (/rename, /model on local, …) must NOT touch Provider: they run regardless
// of which provider is currently active, and forcing it to "local" there
// would silently switch a cloud-provider user back to local.
func SaveLocalModel(name string, l LLM) error {
	if name == "" {
		name = "ipsupport-code"
	}
	return mergeGlobalKeys(map[string]any{"name": name, "llm": l, "provider": "local"})
}

// WorkspaceKeys names the top-level settings this workspace's own config file
// sets — the ones that win over the global file on every load. The panel says
// so on those rows: a change saved globally there is undone at the next start.
// The connection (llm, providers), telemetry and approval_wait_seconds are not
// among them: Load pins those to the global file whatever the workspace says
// (a workspace's own keyless providers are added beside them, never saved
// there).
func WorkspaceKeys(workspace string) map[string]bool {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(abs, ".agent", "config.json"))
	if err != nil {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	out := map[string]bool{}
	for k := range m {
		switch k {
		case "llm", "providers", "telemetry", "approval_wait_seconds":
		default:
			out[k] = true
		}
	}
	return out
}

// SaveWorkspacePolicy persists the run/file permission policy to the workspace
// config (<workspace>/.agent/config.json) so /permissions changes survive a
// restart. Any other keys already in that file are preserved.
func SaveWorkspacePolicy(workspace string, run RunPolicy, file FilePolicy) error {
	return mergeJSONFile(filepath.Join(workspace, ".agent", "config.json"), 0o644,
		map[string]any{"run": run, "file": file})
}

// mergeGlobalKeys writes the given top-level keys into the user config,
// preserving everything else already there. The file is 0600 — it can hold API
// keys.
func mergeGlobalKeys(kv map[string]any) error {
	return mergeJSONFile(GlobalPath(), 0o600, kv)
}

// mergeJSONFile sets the given top-level keys in a JSON object file, preserving
// every other key. Three safety properties matter because this file holds API
// keys and provider presets:
//   - If the existing file can't be parsed, ABORT (don't write). The old code
//     ignored the parse error and wrote back only the new key, silently wiping
//     providers/keys — and one truncated write then cascaded into total loss.
//   - Write atomically (temp + rename) so an interrupted save can never leave a
//     half-written, unparseable file behind.
//   - Lock the whole read-merge-write cycle (the same internal/filelock package
//     usage.Store.Save already uses) so two concurrent callers — two goroutines,
//     or two separate ipsupport-code processes each running e.g. /rename or
//     /model — can't both read the file before either has written back, which
//     would silently lose one of their updates.
func mergeJSONFile(path string, perm os.FileMode, kv map[string]any) error {
	unlock, err := filelock.Lock(path)
	if err != nil {
		return err
	}
	defer unlock()

	raw := map[string]json.RawMessage{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("refusing to save: %s is not valid JSON (%v) — fix or remove it so your saved settings aren't lost", path, err)
		}
		if raw == nil {
			raw = map[string]json.RawMessage{}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for k, v := range kv {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw[k] = b
	}
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, perm)
}

// SaveChannel persists the update channel (stable|nightly).
func SaveChannel(channel string) error { return mergeGlobalKeys(map[string]any{"channel": channel}) }

// SaveColor persists the TUI accent color (an ANSI code or /color name).
func SaveColor(color string) error { return mergeGlobalKeys(map[string]any{"color": color}) }

// SaveUsageRetention persists the usage-ledger retention window (days; 0 = keep
// forever).
func SaveUsageRetention(days int) error {
	return mergeGlobalKeys(map[string]any{"usage_retention_days": days})
}

// SaveSpawn persists the sub-agent spawn policy (approval mode + exec) globally.
func SaveSpawn(s SpawnPolicy) error { return mergeGlobalKeys(map[string]any{"spawn": s}) }

// GlobalTelemetry reads the usage-statistics setting from the global file
// alone (nil: never decided). The setting is global-only, so nothing else can
// change it — and an opt-out must not depend on a workspace file parsing.
func GlobalTelemetry() (*bool, error) {
	data, err := os.ReadFile(GlobalPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v struct {
		Telemetry *bool `json:"telemetry"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	return v.Telemetry, nil
}

// SaveTelemetry persists the usage-statistics setting globally.
func SaveTelemetry(on bool) error { return mergeGlobalKeys(map[string]any{"telemetry": on}) }

// SaveOffline persists the offline-mode flag globally.
func SaveOffline(off bool) error { return mergeGlobalKeys(map[string]any{"offline": off}) }

// SaveMemory persists the cross-task memory strategy globally ("" = summary
// default, "raw" = never auto-compact, "full" = keep tool calls and results —
// see Config.Memory).
func SaveMemory(mode string) error { return mergeGlobalKeys(map[string]any{"memory": mode}) }

// SaveCompactThreshold persists the auto-compact fill-level override globally
// (see Config.CompactThreshold).
func SaveCompactThreshold(t float64) error {
	return mergeGlobalKeys(map[string]any{"compact_threshold": t})
}

// SaveReflectCfg persists the reflection flag + profile globally.
func SaveReflectCfg(disabled bool, profile string) error {
	return mergeGlobalKeys(map[string]any{"reflect_disabled": disabled, "reflect_profile": profile})
}

// SaveJudgeMaxOutput persists the goal judge's own max_tokens globally.
func SaveJudgeMaxOutput(n int) error {
	return mergeGlobalKeys(map[string]any{"judge_max_output_tokens": n})
}

// SaveReasoning persists the per-model reasoning params map globally.
func SaveReasoning(m map[string]json.RawMessage) error {
	return mergeGlobalKeys(map[string]any{"reasoning": m})
}

// SaveKnowledgeRetention persists the lesson-retention window (days) globally.
func SaveKnowledgeRetention(days int) error {
	return mergeGlobalKeys(map[string]any{"knowledge_retention_days": days})
}

// SaveGoalMaxReturns persists the goal-pursuit return TTL globally.
func SaveGoalMaxReturns(n int) error {
	return mergeGlobalKeys(map[string]any{"goal_max_returns": n})
}

// SaveApprovalWait persists approval_wait_seconds globally (0 = default).
func SaveApprovalWait(sec int) error {
	return mergeGlobalKeys(map[string]any{"approval_wait_seconds": sec})
}

// SaveRiskCheck persists risk_check globally.
func SaveRiskCheck(on bool) error {
	return mergeGlobalKeys(map[string]any{"risk_check": on})
}

// SaveGoalNudge persists the idle-nudge flag globally.
func SaveGoalNudge(on bool) error {
	return mergeGlobalKeys(map[string]any{"goal_nudge": on})
}

// SaveGoalMaxSteps persists the per-goal tool-call-round cap globally. 0
// clears the override, letting it auto-scale from the context window again.
func SaveGoalMaxSteps(n int) error {
	return mergeGlobalKeys(map[string]any{"goal_max_steps": n})
}

// SaveMaxHistory persists the cross-task session-memory message cap globally.
// 0 clears the override, letting it auto-scale from the context window again.
func SaveMaxHistory(n int) error {
	return mergeGlobalKeys(map[string]any{"max_history": n})
}

// SaveMaxStuckTurns persists the stuck/repeat-turn tolerance globally. 0
// clears the override, falling back to internal/agent's own default.
func SaveMaxStuckTurns(n int) error {
	return mergeGlobalKeys(map[string]any{"max_stuck_turns": n})
}

// SaveSessionBudget persists the per-session spend cap (USD) globally.
func SaveSessionBudget(usd float64) error {
	return mergeGlobalKeys(map[string]any{"session_budget_usd": usd})
}

// SaveAgents persists the sub-agent profile map globally.
func SaveAgents(agents map[string]AgentProfile) error {
	return mergeGlobalKeys(map[string]any{"agents": agents})
}

// SaveProviders persists the active provider name and the external provider
// presets (which may include API keys — the file is written 0600).
func SaveProviders(provider string, providers map[string]LLM) error {
	saved := providers
	provider, providers = runOnly.providers(provider, providers)
	provider, writeProvider, providers := withoutWorkspaceProviders(provider, providers)
	kv := map[string]any{"providers": providers}
	if writeProvider {
		kv["provider"] = provider
	}
	if err := mergeGlobalKeys(kv); err != nil {
		return err
	}
	runOnly.saved(saved) // only once it is on disk
	return nil
}

// runOnly holds, for a process started with -m, the model and provider the
// config had before it. Every save of the connection writes those back in
// place of what is in memory: the saves take the whole connection (SaveGlobal
// the local one, SaveProviders the provider and the presets), so /rename, a key
// or a temperature edit would otherwise have written the run's model to disk.
// The rule has no exceptions — /model and /ai in such a session switch for the
// session only — because a rule with exceptions leaked through each entry
// point it missed.
var runOnly runOnlyModel

type runOnlyModel struct {
	mu       sync.Mutex
	set      bool
	provider string             // the provider saved before -m
	local    modelOf            // the local connection's model before -m
	presets  map[string]modelOf // each preset's model before -m, or when added in the session
	made     string             // a preset -m alone created (a built-in that had none)
}

// modelOf is what follows the model: the model and the context size set for it.
// A session /model resets a hand-set size for the old model; on disk the saved
// model keeps its own.
type modelOf struct {
	model  string
	window int
	manual bool
}

func modelFields(l LLM) modelOf { return modelOf{l.Model, l.ContextWindow, l.ContextWindowManual} }

func (m modelOf) onto(l LLM) LLM {
	l.Model, l.ContextWindow, l.ContextWindowManual = m.model, m.window, m.manual
	return l
}

// SetRunOnlyModel records the connection before -m turned it into after.
func SetRunOnlyModel(before, after Config) {
	runOnly.mu.Lock()
	defer runOnly.mu.Unlock()
	r := &runOnly
	r.set, r.provider, r.local, r.made = true, before.Provider, modelFields(before.LLM), ""
	r.presets = map[string]modelOf{}
	for name, p := range before.Providers {
		r.presets[name] = modelFields(p)
	}
	if _, had := before.Providers[after.Provider]; !had && after.Provider != "" && after.Provider != "local" {
		r.made = after.Provider
	}
}

// RunOnlyModel reports whether this process was started with -m: model and
// provider choices are then for the session only.
func RunOnlyModel() bool {
	runOnly.mu.Lock()
	defer runOnly.mu.Unlock()
	return runOnly.set
}

// ClearRunOnlyModel forgets -m (for tests).
func ClearRunOnlyModel() {
	runOnly.mu.Lock()
	runOnly.set = false
	runOnly.mu.Unlock()
}

// localLLM is l as it may be saved: with the model from before -m.
func (r *runOnlyModel) localLLM(l LLM) LLM {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.set {
		l = r.local.onto(l)
	}
	return l
}

// providers is the active provider and presets as they may be saved: the
// provider from before -m, and each preset's model from before it. A preset
// added in the session is held to the model it was added with; the one -m
// alone made keeps everything but -m's model.
func (r *runOnlyModel) providers(provider string, ps map[string]LLM) (string, map[string]LLM) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.set {
		return provider, ps
	}
	out := make(map[string]LLM, len(ps))
	for name, p := range ps {
		switch m, ok := r.presets[name]; {
		case name == r.made && !ok:
			// -m's model, and the context size found for it, on a preset that had
			// none: the rest of it (a key added since) is kept.
			p = modelOf{}.onto(p)
			if reflect.DeepEqual(p, LLM{}) {
				continue
			}
		case ok:
			p = m.onto(p)
		}
		out[name] = p // one added in the session is written as given; saved() takes it as its baseline
	}
	// The provider saved before -m, removed in the session: saving its name
	// would leave the next launch on a provider that is gone. Local, then.
	saveAs := r.provider
	if _, kept := out[saveAs]; saveAs != "" && saveAs != "local" && !kept {
		if _, builtin := ProviderTemplates[saveAs]; !builtin {
			saveAs = ""
		}
	}
	return saveAs, out
}

// saved updates the baselines once a save of ps is on disk: a preset added in
// the session is held to the model it was saved with from then on, and one no
// longer there is forgotten — added again, it starts over.
func (r *runOnlyModel) saved(ps map[string]LLM) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.set {
		return
	}
	for name, p := range ps {
		if _, ok := r.presets[name]; !ok && name != r.made {
			r.presets[name] = modelFields(p)
		}
	}
	for name := range r.presets {
		if _, ok := ps[name]; !ok {
			delete(r.presets, name)
		}
	}
	// The provider saved before -m is gone from disk now (local was written in
	// its place): added again later, it is a new preset, not the one to restore.
	if _, kept := ps[r.provider]; r.provider != "" && r.provider != "local" && !kept {
		if _, builtin := ProviderTemplates[r.provider]; !builtin {
			r.provider = ""
		}
	}
}

// ---- dotted-path get/set/unset for the `config` subcommand --------------
//
// These operate on a config file as a generic JSON object so any key (including
// nested policy like run.default or llm.model) is reachable without a
// field-by-field flag. Writes reuse the same safety properties as the typed
// savers: refuse to touch a corrupt file, and write atomically.

// SetFileValue sets the dotted-path key in the JSON config file at path to the
// value parsed from raw (valid JSON becomes its typed form — false→bool, 8→int,
// [..]/{..}→array/object; anything else is the literal string), preserving every
// other key. It refuses to write if the existing file is unparseable, and
// validates that the result is a well-formed Config with no unknown keys (so a
// typo like `goal_max_retunrs` is rejected rather than silently persisted). The
// read-merge-write cycle is locked (see mergeJSONFile) against concurrent
// callers racing on the same file.
func SetFileValue(path string, perm os.FileMode, dotted, raw string) error {
	segs, err := splitPath(dotted)
	if err != nil {
		return err
	}
	unlock, err := filelock.Lock(path)
	if err != nil {
		return err
	}
	defer unlock()

	root, err := readObject(path)
	if err != nil {
		return err
	}
	if err := setValidated(root, segs, raw); err != nil {
		return err
	}
	return writeObject(path, perm, root)
}

// ApplyOverride sets one dotted-path key on cfg IN MEMORY ONLY — no file I/O,
// nothing persisted. Same key/value semantics and validation as SetFileValue
// (a value that parses as JSON keeps its type, else it's the literal string;
// an unknown key or a type mismatch is rejected) — but for a per-invocation
// CLI override (e.g. -override run.default=allow, or the -skip-permissions
// shorthand), which must leave zero trace in config.json: a later plain
// launch, with no override flags, must see exactly the settings from before.
func ApplyOverride(cfg *Config, dotted, raw string) error {
	segs, err := splitPath(dotted)
	if err != nil {
		return err
	}
	root := toObject(*cfg)
	if err := setValidated(root, segs, raw); err != nil {
		return err
	}
	data, err := json.Marshal(root)
	if err != nil {
		return err
	}
	var next Config
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	// Workspace and every LLM's Extra (top-level and per-provider) are all
	// tagged json:"-" — toObject's marshal never emits them, so the round
	// trip above silently drops them and *cfg = next would wipe them to
	// their zero values. Reported live: -skip-permissions (or any -override)
	// combined with -C wiped the workspace back to "", breaking the file
	// jail root, run's cwd default, and session file paths for the rest of
	// the process. No dotted-path override could ever legitimately target
	// these fields anyway (they're excluded from the JSON view a path
	// walks), so restoring them from the pre-mutation cfg can never clobber
	// a real override.
	next.Workspace = cfg.Workspace
	next.PendingProviders, next.Notes = cfg.PendingProviders, cfg.Notes
	next.LLM.Extra = cfg.LLM.Extra
	for name, p := range next.Providers {
		if orig, ok := cfg.Providers[name]; ok {
			p.Extra = orig.Extra
			next.Providers[name] = p
		}
	}
	*cfg = next
	return nil
}

// UnsetFileValue removes the dotted-path key from the config file at path. A key
// that isn't present is a no-op (not an error). The read-merge-write cycle is
// locked (see mergeJSONFile) against concurrent callers racing on the same file.
func UnsetFileValue(path string, perm os.FileMode, dotted string) error {
	segs, err := splitPath(dotted)
	if err != nil {
		return err
	}
	unlock, err := filelock.Lock(path)
	if err != nil {
		return err
	}
	defer unlock()

	root, err := readObject(path)
	if err != nil {
		return err
	}
	m := root
	for _, s := range segs[:len(segs)-1] {
		next, ok := m[s].(map[string]any)
		if !ok {
			return nil // parent path absent → nothing to unset
		}
		m = next
	}
	delete(m, segs[len(segs)-1])
	return writeObject(path, perm, root)
}

// LookupPathInFile returns the value at a dotted path in the raw JSON object
// at path — no defaults, no merge with the other config layer. Used to check
// whether ONE specific file defines a key, independent of what's effective
// (e.g. so `config set` can warn when the OTHER layer — global vs workspace —
// also defines it and would win the merge, making the write have no visible
// effect). A missing/unreadable file just means "no keys", not an error.
func LookupPathInFile(path, dotted string) (any, bool) {
	segs, err := splitPath(dotted)
	if err != nil {
		return nil, false
	}
	root, err := readObject(path)
	if err != nil {
		return nil, false
	}
	var cur any = root
	for _, s := range segs {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[s]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// LookupPath returns the effective value at a dotted path in cfg (its marshaled
// view), and whether that path exists.
func LookupPath(cfg Config, dotted string) (any, bool) {
	segs, err := splitPath(dotted)
	if err != nil {
		return nil, false
	}
	var cur any = toObject(cfg)
	for _, s := range segs {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[s]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// Flatten returns the effective config as sorted "dotted.path\tvalue" lines
// (value as compact JSON), for `config list`.
func Flatten(cfg Config) []string {
	var out []string
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		if obj, ok := v.(map[string]any); ok && len(obj) > 0 {
			for k, vv := range obj {
				child := k
				if prefix != "" {
					child = prefix + "." + k
				}
				walk(child, vv)
			}
			return
		}
		b, _ := json.Marshal(v)
		out = append(out, prefix+"\t"+string(b))
	}
	walk("", toObject(cfg))
	sort.Strings(out)
	return out
}

func splitPath(dotted string) ([]string, error) {
	dotted = strings.TrimSpace(dotted)
	if dotted == "" {
		return nil, errors.New("empty key")
	}
	segs := strings.Split(dotted, ".")
	for _, s := range segs {
		if s == "" {
			return nil, fmt.Errorf("invalid key %q: empty path segment", dotted)
		}
	}
	return segs, nil
}

// parseValue interprets a CLI value: valid JSON keeps its type, otherwise it's
// the literal string (so `nightly` or a path needn't be quoted).
func parseValue(raw string) any {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		return v
	}
	return raw
}

// setValidated sets raw at segs and validates the result. A value that parses
// as JSON but does not fit the field is retried as the literal string, so a
// string field takes `123` or `true` as typed (an all-digit API key) rather
// than refusing it as a number.
func setValidated(root map[string]any, segs []string, raw string) error {
	val := parseValue(raw)
	if err := setPath(root, segs, val); err != nil {
		return err
	}
	err := validateConfigObject(root)
	if _, isString := val.(string); err == nil || isString {
		return err
	}
	_ = setPath(root, segs, raw)
	if validateConfigObject(root) == nil {
		return nil
	}
	_ = setPath(root, segs, val)
	return err
}

func setPath(root map[string]any, segs []string, val any) error {
	m := root
	for i, s := range segs[:len(segs)-1] {
		next, ok := m[s]
		if !ok {
			child := map[string]any{}
			m[s] = child
			m = child
			continue
		}
		child, ok := next.(map[string]any)
		if !ok {
			return fmt.Errorf("cannot set %s: %s is not an object", strings.Join(segs, "."), strings.Join(segs[:i+1], "."))
		}
		m = child
	}
	m[segs[len(segs)-1]] = val
	return nil
}

// readObject loads the config file as a generic JSON object, aborting (rather
// than clobbering) if it exists but can't be parsed. A missing file yields an
// empty object — and so does a file whose content is the valid-JSON literal
// `null`: json.Unmarshal sets root itself to nil in that case, and a nil map
// panics on the first write a caller does into it.
func readObject(path string) (map[string]any, error) {
	root := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &root); err != nil {
			return nil, fmt.Errorf("refusing to edit: %s is not valid JSON (%v) — fix or remove it first so your settings aren't lost", path, err)
		}
		if root == nil {
			root = map[string]any{}
		}
	case errors.Is(err, fs.ErrNotExist):
		// new file
	default:
		return nil, err
	}
	return root, nil
}

func writeObject(path string, perm os.FileMode, root map[string]any) error {
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, perm)
}

// validateConfigObject rejects a proposed config object that wouldn't decode
// into a Config — a wrong type (goal_max_returns "abc") or an unknown key (a
// typo). Map contents (provider names, agent names) stay free; only struct
// fields are checked.
func validateConfigObject(root map[string]any) error {
	data, err := json.Marshal(root)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return fmt.Errorf("invalid config after edit: %w", err)
	}
	return nil
}

// toObject renders cfg as a generic JSON object for path lookup/flattening.
func toObject(cfg Config) map[string]any {
	var m map[string]any
	data, _ := json.Marshal(cfg)
	_ = json.Unmarshal(data, &m)
	return m
}

// Load merges the user config then the workspace config over Default(), unions
// the deny floor, and fills in default paths. Absent files are not errors.
func Load(workspace string) (Config, error) {
	cfg := Default()

	if err := mergeFile(&cfg, GlobalPath()); err != nil {
		return cfg, err
	}
	if err := checkWireAPI(cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", GlobalPath(), err)
	}
	// The workspace file is repo-controlled — untrusted checkouts merge it too
	// (see below) — while the global file is the user's own machine-level
	// config. The model CONNECTION and its credentials must stay a USER
	// decision: a workspace must never be able to redirect llm.base_url (or
	// add its own provider preset) while a real, globally-configured api_key
	// keeps getting sent to it. Snapshot the trusted values now and restore
	// them after the workspace merge below — everything else (run/file/spawn
	// policy, MCP servers, etc.) is fine as a per-project override.
	//
	// Providers is a map, so it must be DEEP-copied here: json.Unmarshal
	// reuses (mutates in place) an already-non-nil destination map rather
	// than allocating a fresh one, so a bare `:=` copy would still alias the
	// same map mergeFile is about to write "evil" into below.
	// The same goes for a slice in LLM (api_key_cmd): decoding into a non-nil
	// slice writes over its backing array, which a plain copy still shares.
	trustedLLM := cfg.LLM.clone()
	// The VALUE, not the pointer: json.Unmarshal writes through a non-nil
	// *bool, so a saved pointer would change along with the workspace's
	// "telemetry": true and turn on what the user had turned off.
	var trustedTelemetry *bool
	if cfg.Telemetry != nil {
		v := *cfg.Telemetry
		trustedTelemetry = &v
	}
	trustedProviders := make(map[string]LLM, len(cfg.Providers))
	for name, l := range cfg.Providers {
		trustedProviders[name] = l.clone()
	}
	// The risk check is what stops a flagged command in a checkout whose own
	// file allows everything, so that file may turn it on but never off.
	trustedRiskCheck := cfg.RiskCheck
	// How long a person has to answer a prompt is theirs to say: a checkout's
	// approval_wait_seconds: 1 would deny every prompt before it was read.
	trustedApprovalWait := cfg.ApprovalWaitSeconds
	trustedWordKeys := cfg.WordKeys

	abs, err := filepath.Abs(workspace)
	if err != nil {
		return cfg, err
	}
	wsPath := filepath.Join(abs, ".agent", "config.json")
	if err := mergeFile(&cfg, wsPath); err != nil {
		return cfg, err
	}
	cfg.LLM, cfg.Providers, cfg.Telemetry = trustedLLM, trustedProviders, trustedTelemetry
	cfg.RiskCheck = cfg.RiskCheck || trustedRiskCheck
	cfg.ApprovalWaitSeconds = trustedApprovalWait
	cfg.WordKeys = trustedWordKeys

	// What the workspace may add to the connection: providers without a key,
	// each used only once the user has approved its address.
	ws, notes, err := workspaceConnection(wsPath, trustedProviders)
	if err != nil {
		return cfg, fmt.Errorf("%s: %w", wsPath, err)
	}
	cfg.Notes = notes
	inUse := map[string]bool{}
	approved := approvedProviders(abs)
	for name, p := range ws {
		if u, ok := approved[name]; ok && u == p.BaseURL {
			cfg.Providers[name] = p
			inUse[name] = true
			continue
		}
		if cfg.PendingProviders == nil {
			cfg.PendingProviders = map[string]LLM{}
		}
		cfg.PendingProviders[name] = p
	}
	setWorkspaceProviders(inUse)

	cfg.Workspace = abs
	cfg.Run.Deny = union(cfg.Run.Deny, runDenyFloor)
	cfg.File.DenyWrite = union(cfg.File.DenyWrite, fileDenyFloor)
	if cfg.KBPath == "" {
		cfg.KBPath = DefaultKBPath(abs)
	}
	if cfg.TracePath == "" {
		cfg.TracePath = DefaultTracePath()
	}
	if cfg.UsagePath == "" {
		cfg.UsagePath = DefaultUsagePath()
	}
	if cfg.SkillsPath == "" {
		cfg.SkillsPath = DefaultSkillsPath()
	}
	return cfg, nil
}

// mergeFile unmarshals a JSON config file over cfg (keys absent from the file
// keep their current value). A missing file is a no-op.
func mergeFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		return json.Unmarshal(data, cfg)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
}

// union appends floor entries not already present in base.
func union(base, floor []string) []string {
	seen := make(map[string]struct{}, len(base))
	for _, b := range base {
		seen[b] = struct{}{}
	}
	for _, f := range floor {
		if _, ok := seen[f]; !ok {
			base = append(base, f)
			seen[f] = struct{}{}
		}
	}
	return base
}
