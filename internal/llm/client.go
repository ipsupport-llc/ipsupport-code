// Package llm is the model boundary. Everything that reasons or reflects depends
// only on the Chatter interface, so the concrete backend — LLMTray, LM Studio,
// Ollama, a LiteLLM proxy or a cloud provider, all OpenAI-compatible and swapped by
// base_url/api_key — is interchangeable.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
)

// ToolCall is a function call the model wants to make. Arguments is the raw JSON
// argument string exactly as the model emitted it.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Message is one chat message in either direction.
type Message struct {
	Role       string // system | user | assistant | tool
	Content    string
	ToolCalls  []ToolCall // assistant → tools
	ToolCallID string     // tool → which call this answers
	Name       string     // tool name (on role=tool)
	// FinishReason is the server's own stated reason for ending this reply
	// (e.g. "stop", "length", "tool_calls") — only ever set on an assistant
	// reply the client parsed, never sent back on a request. Diagnostic only:
	// makes an empty-content, no-tool-call reply distinguishable in logs from
	// one that got cut off for length vs. one the server just calls "stop".
	FinishReason string
	// Reasoning is a reasoning model's streamed thinking text (reasoning/
	// reasoning_content deltas), same diagnostic-only status as FinishReason:
	// never sent back to the model (toWire maps only the fields it explicitly
	// lists), only ever set on a parsed assistant reply. Shows WHAT the model
	// was thinking when it ends up with empty Content and no tool calls — a
	// refusal, a trailed-off thought, or nothing at all are very different
	// failures that empty Content alone can't tell apart.
	Reasoning string
	// IsError marks a tool result whose call FAILED. Same diagnostic-only status
	// as the two fields above — toWire maps only the fields it explicitly lists,
	// so this never reaches the server. It exists because a tool result is just
	// text: nothing downstream could tell "wrote the report" from "could not
	// write the report" without re-parsing prose, and the goal judge was being
	// shown a failed write's intended content as though it had been written.
	IsError bool
	// Record is the program's own account of what a remembered turn did —
	// files written, commands run and how they ended — kept with the session
	// for compaction. Like the fields above it is never sent with the
	// conversation (a compaction summary is made from it, and the history
	// tool's archive keeps a copy in other words). It used
	// to be appended to the model's own answer in the history, and a weak model
	// that saw such a list in its past answers began writing one itself, for
	// actions it never took.
	Record string
	// Images are image files sent with a user message, read and encoded only
	// when a request is built, so the bytes stay out of the trace and every
	// size estimate. Never saved: a session file is not trusted to name files
	// for the program to upload.
	Images []string `json:"-"`
	// Past marks a message of an earlier task in a running one's
	// conversation, where full memory keeps tool calls too: what one task did
	// must not be counted as another's (see Current). Never sent or saved.
	Past bool `json:"-"`
}

// Current is the part of a run's messages after those of earlier tasks.
func Current(msgs []Message) []Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Past {
			return msgs[i+1:]
		}
	}
	return msgs
}

// Chatter is the one-method abstraction over any chat model with tool calling.
type Chatter interface {
	Chat(ctx context.Context, msgs []Message, tools []map[string]any) (Message, error)
}

// Convenience constructors.
func System(content string) Message { return Message{Role: "system", Content: content} }
func User(content string) Message   { return Message{Role: "user", Content: content} }
func ToolResult(callID, name, content string) Message {
	return Message{Role: "tool", ToolCallID: callID, Name: name, Content: content}
}

// OpenAIClient talks to an OpenAI-compatible /chat/completions endpoint.
type OpenAIClient struct {
	baseURL string
	model   string
	apiKey  string
	keys    *keyCmd // api_key_cmd: the key comes from here instead of apiKey
	keyTTL  time.Duration
	// tuning is what each request is sent with that may change while a task
	// runs (SetTuning): swapped whole, read once per request, so a change
	// applies from the model's next turn without rebuilding the client.
	tuning atomic.Pointer[tuning]
	hc     *http.Client

	// OnRetry, if set, is called before each backoff so the UI can show that
	// we're retrying/backing off (e.g. while LM Studio reloads an unloaded
	// model) rather than just "thinking".
	OnRetry func(attempt int, wait time.Duration, reason string)

	// OnModelMismatch, if set, is called when a reply says it came from a
	// different model than the one asked for (see SameModel). Some servers —
	// LM Studio among them — answer an id they can't resolve with whatever model
	// is loaded and still return 200, so this is the only sign of it. Called on
	// every such reply; the caller decides how often to tell the user.
	OnModelMismatch func(asked, served string)

	// idle bounds how long we wait with NO response or stream data before giving
	// up on a request and retrying. It's an idle (not total) deadline, so a slow-
	// but-progressing generation isn't killed, while a server that went silent
	// (LM Studio idle, connection still open) fails fast instead of hanging
	// forever. Set once at construction; tests shorten it before use.
	idle time.Duration
	// slower is how many times the wait has been doubled (see waitIdle): a
	// request the server let go silent for the whole window is retried with a
	// longer one, since the same wait would only end the same way.
	slower atomic.Int32

	// maxRespTk caps the tokens one turn may generate before we abort it. A turn
	// producing far more than the context window has stopped making progress —
	// usually a reasoning model looping in its own monologue — and would otherwise
	// stream for many minutes. Derived from the context window at construction.
	maxRespTk    int
	mu           sync.Mutex
	promptTk     int
	complTk      int
	lastPromptTk int             // prompt size of the most recent request (context fullness)
	live         strings.Builder // the current (or most recent) call's live output — reasoning text if the model streams any, else the answer text as it's generated

	// liveReasoning/liveContent mirror live but keep each channel's text
	// separate, so checkPhraseRepeat can compare a channel only against its
	// own prior text — never across the reasoning→content boundary, where a
	// model's reasoning legitimately drafts its final sentence and the
	// content phase then restates that same sentence verbatim (a common CoT
	// pattern), which is not a repetition loop.
	liveReasoning strings.Builder
	liveContent   strings.Builder

	// wireAPI is the configured request format (config.LLM.WireAPI); responses
	// is the one in use — set at construction for "responses", by lookup for
	// "auto".
	wireAPI   string
	responses atomic.Bool
	// window is the configured context window (0 = unknown). When it is unknown
	// and the key comes from api_key_cmd — so no probe could read the model
	// list before the first request — lookup reads it, and foundWindow holds
	// what the list said (see FoundWindow).
	window      int
	foundWindow atomic.Int64
	lookupMu    sync.Mutex
	looked      bool
	lookupFails int
}

// tuning is the per-request part of a connection's settings.
type tuning struct {
	temp         float64
	topP         float64
	maxOutputTok int            // request's max_tokens; 0 = omit, server's own default
	extra        map[string]any // extra top-level request params (per-model reasoning, etc.)
	// retryAttempts bounds the transient-failure retry loop in Chat. Configurable
	// because the right answer differs sharply: a local server reloading a model
	// wants patience, while an endpoint that simply is not running wants to fail
	// fast — waiting out eight exponential backoffs to discover nothing is
	// listening is its own kind of wrong.
	retryAttempts int
	// disableLoopDetection turns off the degenerate-repetition detectors
	// (config.LLM.DisableLoopDetection). The token-count runaway cap
	// (maxRespTk) is unaffected; this only covers the character- and
	// phrase-repetition checks.
	disableLoopDetection bool
}

// SetTuning applies c's sampling, output cap, extra params (reasoning), retry
// count and loop detection to the requests from now on — safe while a request
// is in flight, which keeps the request body it started with (loop detection
// is read as the stream arrives, so a change reaches a reply mid-stream). The
// address, model, key, idle timeout and context window are fixed at
// construction.
func (cl *OpenAIClient) SetTuning(c config.LLM) {
	cl.tuning.Store(&tuning{
		temp:                 c.Temperature,
		topP:                 c.TopP,
		maxOutputTok:         c.MaxOutputTokens,
		extra:                maps.Clone(c.Extra), // the caller's map may change; requests range over this one
		retryAttempts:        retryAttempts(c.RetryAttempts),
		disableLoopDetection: c.DisableLoopDetection,
	})
}

func (c *OpenAIClient) loopDetectionOff() bool {
	t := c.tuning.Load()
	return t != nil && t.disableLoopDetection
}

// deadlineConn arms a fresh read deadline before every Read, so a single read
// can't block longer than idle. A read that returns re-arms the next one, so a
// live stream is unaffected; a wedged read is force-woken with a deadline error
// (which send() treats as retriable). The netpoller enforces this regardless of
// socket/kernel state — unlike ctx-cancel, nothing else has to fire. (The timer
// is monotonic, so on a laptop suspend it counts from RESUME, not during sleep.)
type deadlineConn struct {
	net.Conn
	idle func() time.Duration
}

func (c *deadlineConn) Read(b []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle()))
	return c.Conn.Read(b)
}

// NewOpenAIClient builds a client from LLM config (LM Studio by default). The
// http client has no TOTAL timeout on purpose — a long generation can run for
// minutes; the idle watchdog in send() guards against a silent stream. But the
// transport DOES bound the connect/handshake/response-header phases so a dead
// connection (e.g. after the laptop sleeps) can't wedge a request forever —
// short of that, a stuck socket read ignores context cancellation.
// UserAgent names this program on every request to the model server, so a
// proxy in front of it (LLMTray, a gateway) can tell it from any other Go
// client — they all said "Go-http-client/1.1". Set once at startup; empty
// leaves Go's default.
var UserAgent string

func setUserAgent(req *http.Request) {
	if UserAgent != "" {
		req.Header.Set("User-Agent", UserAgent)
	}
}

func NewOpenAIClient(c config.LLM) *OpenAIClient {
	idle := 90 * time.Second
	if c.IdleTimeoutSeconds > 0 {
		idle = time.Duration(c.IdleTimeoutSeconds) * time.Second
	}
	var cl *OpenAIClient
	cl = &OpenAIClient{
		baseURL: strings.TrimRight(c.BaseURL, "/"),
		model:   c.Model,
		apiKey:  c.APIKey,
		keys:    keyCommand(c),
		keyTTL:  keyTTL(c),
		hc: &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				// Wrap the conn with a ROLLING read deadline: every read is bounded by
				// the idle window, re-armed as data flows. This is the self-contained
				// floor under the idle watchdog — a wedged read (e.g. a dead socket
				// after the laptop sleeps) wakes on the netpoller's own timer without
				// depending on ctx propagation or the transport closing the right conn.
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					cn, err := (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					return &deadlineConn{Conn: cn, idle: cl.waitIdle}, nil
				},
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				IdleConnTimeout:       60 * time.Second, // drop pooled conns so a post-sleep zombie isn't reused
				TLSHandshakeTimeout:   30 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
				ResponseHeaderTimeout: idle << maxSlower, // the longest wait waitIdle can reach; the watchdog holds the current one
			},
		},
		idle:      idle,
		maxRespTk: maxResponseTokens(c.ContextWindow),
		wireAPI:   string(c.WireAPI),
		window:    c.ContextWindow,
	}
	cl.responses.Store(c.WireAPI == "responses")
	cl.SetTuning(c)
	return cl
}

// lookupTimeout bounds the one model-list read before the first request.
const lookupTimeout = 5 * time.Second

// lookupTries is how many requests in a row may try the model-list read
// before it is given up — enough for a server that was briefly unavailable,
// not a read before every turn from one that has no list.
const lookupTries = 3

// lookup reads this client's model from the server's model list once, before
// the first request, when something depends on it: an "auto" wire format, or
// a window nobody could detect because the key only exists once api_key_cmd
// has run. Best-effort: until a read succeeds (or lookupTries have failed),
// requests go to /chat/completions with the configured window.
func (c *OpenAIClient) lookup(ctx context.Context) {
	if c.wireAPI != "auto" && (c.window > 0 || c.keys == nil) {
		return
	}
	c.lookupMu.Lock()
	defer c.lookupMu.Unlock()
	if c.looked {
		return
	}
	key := c.apiKey
	if c.keys != nil {
		k, err := c.keys.Key(ctx, c.keyTTL)
		if err != nil {
			return // the request reports it; try again then
		}
		key = k
	}
	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	info, ok := lookupModel(lctx, c.baseURL, key, c.model, c.hc)
	if !ok {
		if ctx.Err() != nil {
			return // the caller gave up; that says nothing about the server
		}
		if c.lookupFails++; c.lookupFails >= lookupTries {
			c.looked = true
		}
		return
	}
	c.looked = true
	if c.window == 0 && info.window > 0 {
		c.foundWindow.Store(int64(info.window))
	}
	if c.wireAPI == "auto" && !slices.Contains(info.endpoints, "/chat/completions") && slices.Contains(info.endpoints, "/responses") {
		c.responses.Store(true)
	}
	slog.Debug("model lookup", "model", c.model, "window", info.window, "endpoints", info.endpoints, "responses", c.responses.Load())
}

// respCap is the per-turn runaway cap: from the configured window, or from the
// one the model list gave when none was configured — as it would have been had
// that window been in the config.
func (c *OpenAIClient) respCap() int {
	if f := c.FoundWindow(); f > 0 {
		return max(c.maxRespTk, maxResponseTokens(f))
	}
	return c.maxRespTk
}

// FoundWindow is the context window the server's model list gave for this
// client's model when none was configured (0 when none was found or looked
// for) — so a run that starts before any probe could read it still knows
// when its context is filling up.
func (c *OpenAIClient) FoundWindow() int { return int(c.foundWindow.Load()) }

// maxResponseTokens is the per-turn generation cap: a generous 32k floor, or 4×
// the context window when that's larger (big-context models may legitimately
// write more). A turn beyond this is looping, not working.
func maxResponseTokens(ctxWindow int) int {
	limit := 32768
	if n := 4 * ctxWindow; n > limit {
		limit = n
	}
	return limit
}

// prefillCap bounds how long a server's keep-alive comments alone may hold a
// request open before the first token — the last one counted still buys one
// idle window, so the most is prefillCap plus that: long enough for a local
// model to read a long context, short enough that a server which only ever
// heartbeats does not hang the task.
const prefillCap = 10 * time.Minute

// maxSlower caps how often waitIdle doubles: four times the configured wait.
const maxSlower = 2

// waitIdle is the idle window a request gets now: the configured one, doubled
// for each request the server has let go silent for the whole window (up to
// maxSlower). Reported live: a small model behind a remote gateway took longer
// than 90s to read a ~27k-token prompt and sent nothing meanwhile; every retry
// waited the same 90s and was cut off the same way, four times, until the user
// gave up. The longer wait stays for this client's life — the next prompt is
// only longer.
func (c *OpenAIClient) waitIdle() time.Duration {
	return c.idle << c.slower.Load()
}

// silentError is a request the server gave no response to for the whole idle
// window — a server still reading the prompt, as far as the client can tell.
type silentError struct{ msg string }

func (e *silentError) Error() string { return e.msg }

// readTimedOut reports deadlineConn's own read deadline firing — the same
// silence as the watchdog's, whichever of the two noticed it first. Not any
// timeout: a dial that timed out is an unreachable server, not a quiet one.
func readTimedOut(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// startIdleWatchdog cancels the request if neither the response nor any stream
// chunk arrives within waitIdle. It returns a tick func the reader calls on each
// chunk to push the deadline back; the goroutine exits when ctx is done.
func (c *OpenAIClient) startIdleWatchdog(ctx context.Context, cancel context.CancelFunc) func() {
	d := c.waitIdle()
	reset := make(chan struct{}, 1)
	go func() {
		t := time.NewTimer(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-reset:
				if !t.Stop() {
					select {
					case <-t.C:
					default:
					}
				}
				t.Reset(d)
			case <-t.C:
				cancel() // gone silent — abort so the caller can retry
				return
			}
		}
	}()
	return func() {
		select {
		case reset <- struct{}{}:
		default:
		}
	}
}

// argString decodes a tool call's "arguments" field. Per the OpenAI spec it's a
// JSON-encoded STRING — but some gateways (e.g. an Anthropic→OpenAI converter
// passing tool_use.input through) emit it as a raw OBJECT. Rejecting that made
// the whole chunk unparseable, silently dropping the arguments: the model then
// looked like it called the tool with no action at all. Accept both shapes;
// either way the value becomes the raw JSON text the tool-args parser expects.
// Marshals back as a plain string, so outgoing requests are unchanged.
type argString string

func (s *argString) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' { // spec shape: a JSON string
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		*s = argString(str)
		return nil
	}
	if string(data) == "null" {
		*s = ""
		return nil
	}
	*s = argString(data) // object/array: keep its raw JSON text
	return nil
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string    `json:"name"`
		Arguments argString `json:"arguments"`
	} `json:"function"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
	// parts replaces Content with content parts when the message carries
	// images (see MarshalJSON).
	parts []map[string]any
}

// Chat sends the conversation (and tool catalog) and returns the model's reply.
func (c *OpenAIClient) Chat(ctx context.Context, msgs []Message, tools []map[string]any) (Message, error) {
	c.lookup(ctx)
	t := c.tuning.Load()
	if t == nil { // a client not made by NewOpenAIClient
		t = &tuning{retryAttempts: retryAttempts(0)}
	}
	// Read once: the body and the path it goes to must agree, even if a
	// concurrent call's lookup settles the format meanwhile.
	responses := c.responses.Load()
	var buf []byte
	var err error
	if responses {
		buf, err = c.responsesBody(msgs, tools, t)
	} else {
		buf, err = c.chatBody(msgs, tools, t)
	}
	if err != nil {
		return Message{}, err
	}
	return c.roundTrip(ctx, buf, t, responses)
}

// chatBody builds a /chat/completions request.
func (c *OpenAIClient) chatBody(msgs []Message, tools []map[string]any, t *tuning) ([]byte, error) {
	wm := make([]wireMessage, len(msgs))
	for i, m := range msgs {
		wm[i] = toWire(m)
	}

	body := map[string]any{
		"model":          c.model,
		"messages":       wm,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	// Only send temperature when explicitly set (> 0). Some newer hosted models
	// (e.g. OpenAI gpt-5.x / chat-latest) reject any non-default temperature with
	// a 400; omitting the field lets the server use its default and keeps them
	// working, while local models still honor a configured value.
	if t.temp > 0 {
		body["temperature"] = t.temp
	}
	// Same "only send when explicitly set" convention as temperature above.
	if t.topP > 0 {
		body["top_p"] = t.topP
	}
	if t.maxOutputTok > 0 {
		body["max_tokens"] = t.maxOutputTok
	}
	// Per-model reasoning controls (and any other extra params) — the user supplies
	// the provider's own shape; we just merge it in. Doesn't clobber core fields.
	for k, v := range t.extra {
		if _, core := body[k]; !core {
			body[k] = v
		}
	}
	if len(tools) > 0 {
		body["tools"] = tools
		body["tool_choice"] = "auto"
	}
	return json.Marshal(body)
}

// roundTrip sends a built request, retrying what is worth retrying.
func (c *OpenAIClient) roundTrip(ctx context.Context, buf []byte, t *tuning, responses bool) (Message, error) {
	// Local servers (LM Studio) hiccup with transient 5xx and need time to
	// reload a model unloaded by the idle timeout. Retry those (and network
	// errors) with exponential backoff instead of failing the whole task.
	maxAttempts := t.retryAttempts // ride out a network glitch before giving up
	var lastErr error
	serverErrs := 0 // sends the server itself failed mid-stream (see serverStreamError)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// reqCompl counts THIS attempt's own live per-delta bumps (c.bumpToken),
		// so a retriable failure can roll back exactly this attempt's own
		// contribution before the retry re-counts it (otherwise the failed
		// attempt's tokens are double-counted) — a delta, like the success-path
		// reconciliation below, not a snapshot-restore of the whole shared
		// counter (which would also wipe out a DIFFERENT concurrent Chat()
		// call's legitimate progress made while this attempt was in flight).
		var reqCompl int
		msg, err, retriable := c.send(ctx, buf, &reqCompl, responses)
		var ae *authError
		if c.keys != nil && errors.As(err, &ae) {
			// The key from api_key_cmd was refused — most likely it expired.
			// Get a fresh one and try once more; a second 401 is reported.
			c.keys.expire(ae.key)
			msg, err, retriable = c.send(ctx, buf, &reqCompl, responses)
		}
		if err == nil {
			return msg, nil
		}
		lastErr = err
		if IsDegenerateOutput(err) {
			// Not retried; the text written before the cut goes back with the
			// error (see streamText.cut).
			return msg, err
		}
		// Grown even when no retry follows: the next request — the next turn,
		// with an even longer prompt — would be cut off the same way.
		var quiet *silentError
		grew := false
		if errors.As(err, &quiet) && ctx.Err() == nil {
			if n := c.slower.Load(); n < maxSlower && c.slower.CompareAndSwap(n, n+1) {
				grew = true
			}
		}
		if !retriable || ctx.Err() != nil || attempt == maxAttempts {
			break
		}
		var se *serverStreamError
		if errors.As(err, &se) {
			// Counted apart from dropped connections: a drop before it must not
			// use up its retry.
			if serverErrs++; serverErrs >= serverErrorAttempts {
				break
			}
		}
		c.rollbackCompletionCount(reqCompl) // undo only this attempt's own bumped estimate
		wait := backoff(attempt)
		why := err.Error()
		if grew {
			why += fmt.Sprintf(" — the next try waits up to %s", c.waitIdle())
		}
		if c.OnRetry != nil {
			c.OnRetry(attempt, wait, why)
		}
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-time.After(wait):
		}
	}
	return Message{}, lastErr
}

// defaultRetryAttempts rides out a longer network glitch before giving up (it's
// the internet), and is what a 0 in config means.
const defaultRetryAttempts = 8

// retryAttempts resolves the configured count: 0 = the default, and at least one
// attempt always happens (a setting of 1 means "try once, don't retry").
func retryAttempts(n int) int {
	if n <= 0 {
		return defaultRetryAttempts
	}
	return n
}

// backoff grows exponentially (500ms, 1s, 2s, 4s…) capped at 8s.
func backoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << (attempt - 1)
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

// runawayError marks a token-cap runaway — the model looping in its own
// reasoning. Unlike a network error, retrying it won't help, so it's not
// retriable.
type runawayError struct{ max int }

func (e *runawayError) Error() string {
	return fmt.Sprintf("the model generated over %d tokens in one turn without finishing — it's looping in its own reasoning, not making progress. Try a stronger model, give it more context, or rephrase the task", e.max)
}

// degenerateRunThreshold is how many times the SAME rune must repeat back to
// back in the model's live output before it's treated as a stuck, degenerate
// loop rather than legitimate content — high enough that real output
// (a dashed separator, repeated braces/whitespace in code, ASCII art)
// essentially never crosses it, but far below runawayError's much larger
// token-count cap, catching it in seconds instead of the many minutes a
// model can spend looping on one character before that cap ever fires
// (observed live: 14m52s and 11.2k tokens in, still short of a 32k cap).
const degenerateRunThreshold = 300

// degenerateOutputError marks the model looping on a single repeated
// character — obviously worthless output from the very first run of
// repeats, not a legitimate long generation. Like runawayError, retrying
// won't help.
type degenerateOutputError struct {
	r rune
	n int
}

func (e *degenerateOutputError) Error() string {
	return fmt.Sprintf("the model got stuck repeating the same character (%q) %d times in a row instead of making progress — it's looping, not thinking. Try a stronger model, or rephrase the task", e.r, e.n)
}

// phraseRepeatMatchLen/phraseRepeatWindow catch a DIFFERENT collapse than
// degenerateRunThreshold: a model stuck re-emitting the same SENTENCE or
// phrase, not a single repeated character. Observed live: the same ~150-byte
// sentence ("We decided to use Q-Learning (Reinforcement Learning) instead
// of a simple Perceptron...") repeating back to back in the live output. An
// exact match this long, found this close to where it just occurred, is
// essentially never legitimate — a genuinely repeated code idiom or prose
// phrase is either much shorter than this or spaced much further apart in
// real content; requiring the match to be found within a short, IMMEDIATE
// trailing window (not just "somewhere earlier in the whole response") is
// what tells a true degenerate loop apart from normal reuse.
const (
	phraseRepeatMatchLen = 80
	phraseRepeatWindow   = 400
)

// ErrDegenerateForTest is a degenerate-output error other packages can use to
// exercise the recovery path without reproducing a real model collapse.
var ErrDegenerateForTest error = &phraseRepeatError{phrase: "the same sentence over and over"}

// IsDegenerateOutput reports whether err is the model collapsing into
// repetition — a runaway length, a repeated character, or a repeated phrase —
// rather than a transport or protocol failure.
//
// The distinction matters to the caller: a transport error is about the
// connection and ends the run, while this is about ONE generation. Reported
// live: a 5-step run against a 128-step budget died because the fifth
// generation repeated a phrase, at 11% of the context window, with a standing
// goal — and the caller could not tell that apart from the server going away,
// so it ended the whole task.
func IsDegenerateOutput(err error) bool {
	var re *runawayError
	var de *degenerateOutputError
	var pe *phraseRepeatError
	return errors.As(err, &re) || errors.As(err, &de) || errors.As(err, &pe)
}

// phraseRepeatError marks the model looping on a repeated phrase/sentence.
// Like runawayError and degenerateOutputError, retrying won't help.
type phraseRepeatError struct{ phrase string }

func (e *phraseRepeatError) Error() string {
	shown, _ := textutil.Clip(e.phrase, 60)
	return fmt.Sprintf("the model got stuck repeating the same phrase over and over instead of making progress — it's looping, not thinking (%q…). Try a stronger model, or rephrase the task", shown)
}

// checkPhraseRepeat reports a degenerate loop when the trailing
// phraseRepeatMatchLen bytes of ONE CHANNEL's live output so far (reasoning
// text or content text — never both mixed together) also occur earlier
// within that same channel's preceding phraseRepeatWindow bytes, and the
// text between the two copies has just been written twice in a row.
func checkPhraseRepeat(all string) error {
	if len(all) < phraseRepeatMatchLen*2 {
		return nil
	}
	tail := all[len(all)-phraseRepeatMatchLen:]
	if isSingleRune(tail) {
		// A run of one repeated character (a dashed separator, a row of "=")
		// trivially "matches" any earlier same-length window of itself — that's
		// not a repeated PHRASE, and it's already degenerateRunThreshold's job
		// to catch it (at its own, much higher bar) if it's actually a loop.
		return nil
	}
	winStart := len(all) - phraseRepeatMatchLen - phraseRepeatWindow
	if winStart < 0 {
		winStart = 0
	}
	// A match alone is not a loop. Reported live: a JSON array of one record
	// per item, where only a short id changes from one record to the next, has
	// an 80-byte stretch between two ids that matches the record before it. A
	// loop repeats WHOLE periods: so take the distance to the nearest earlier
	// copy as the period and require the last two periods to be identical. A
	// list of records never passes, since each whole period holds its own id;
	// a real loop is caught one period later than a bare match would catch it.
	// The price: a loop that changes something every period (a counter,
	// "attempt 12", "attempt 13") is no longer caught here, only by the
	// per-turn generation cap (see respCap).
	n := len(all)
	haystack := all[winStart : n-phraseRepeatMatchLen]
	i := strings.LastIndex(haystack, tail)
	if i < 0 {
		return nil
	}
	p := n - phraseRepeatMatchLen - (winStart + i) // distance between the two copies
	if n >= 2*p && all[n-p:] == all[n-2*p:n-p] {
		return &phraseRepeatError{tail}
	}
	return nil
}

// isSingleRune reports whether s consists of a single rune repeated
// throughout (or is empty).
func isSingleRune(s string) bool {
	var first rune
	set := false
	for _, r := range s {
		if !set {
			first, set = r, true
			continue
		}
		if r != first {
			return false
		}
	}
	return true
}

// send makes one attempt; the bool reports whether the failure is worth a retry.
func (c *OpenAIClient) send(ctx context.Context, buf []byte, reqCompl *int, responses bool) (Message, error, bool) {
	// Before the idle watchdog starts: an api_key_cmd may wait minutes on a
	// sign-in, and that is not the server going quiet.
	key := c.apiKey
	if c.keys != nil {
		k, err := c.keys.Key(ctx, c.keyTTL)
		if err != nil {
			return Message{}, err, false
		}
		key = k
	}
	c.mu.Lock()
	c.live.Reset() // this attempt's own live output, not a dropped attempt's leftovers
	c.liveReasoning.Reset()
	c.liveContent.Reset()
	c.mu.Unlock()

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := c.waitIdle()
	tick := c.startIdleWatchdog(reqCtx, cancel)

	// stalled reports a watchdog-induced cancel (vs. the user cancelling ctx), so
	// the caller knows to retry rather than abort.
	stalled := func() bool { return reqCtx.Err() != nil && ctx.Err() == nil }

	path := "/chat/completions"
	if responses {
		path = "/responses"
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return Message{}, err, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	setUserAgent(req)
	if strings.Contains(c.baseURL, "openrouter.ai") {
		// OpenRouter uses these to attribute traffic to the app (rankings, some
		// free-tier access). Harmless elsewhere, so only set for OpenRouter.
		req.Header.Set("HTTP-Referer", "https://github.com/ipsupport-llc/ipsupport-code")
		req.Header.Set("X-Title", "ipsupport-code")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		if stalled() || readTimedOut(err) {
			return Message{}, &silentError{fmt.Sprintf("llm timed out (no response for %s)", idle)}, true
		}
		return Message{}, err, true // network hiccup — retry
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 500:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Message{}, fmt.Errorf("llm server error (http %d)", resp.StatusCode), true
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout:
		// Rate-limit / request-timeout is transient — back off and retry rather
		// than aborting the task (the common failure on hosted providers).
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Message{}, fmt.Errorf("llm rate-limited (http %d)", resp.StatusCode), true
	case resp.StatusCode >= 400:
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("llm http %d: %s", resp.StatusCode, oneLine(redactKey(string(data), key)))
		if resp.StatusCode == http.StatusUnauthorized {
			err = &authError{err: err, key: key}
		}
		return Message{}, err, false
	}
	// Estimate of the prompt we just sent (~4 bytes/token, this codebase's usual
	// rough conversion — see e.g. the tool catalog budget) — the fallback below
	// when a server never reports real usage numbers at all.
	promptEstimate := estimatePrompt(buf)
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		start := time.Now()
		var heard atomic.Bool // anything after the headers, data or keep-alive
		data := func() { heard.Store(true); tick() }
		alive := func() {
			heard.Store(true)
			if time.Since(start) < prefillCap {
				tick()
			}
		}
		parse := c.parseStream
		if responses {
			parse = c.parseResponsesStream
		}
		m, err := parse(resp.Body, data, alive, c.respCap(), reqCompl, promptEstimate)
		if err != nil {
			var re *runawayError
			var de *degenerateOutputError
			var pe *phraseRepeatError
			switch {
			case errors.As(err, &re), errors.As(err, &de), errors.As(err, &pe):
				return m, err, false // model looping — a retry won't help
			case (stalled() || readTimedOut(err)) && !heard.Load():
				// Headers, then nothing: a gateway that answers at once and
				// streams only when the model starts — still reading the prompt.
				return Message{}, &silentError{fmt.Sprintf("llm timed out (no response for %s)", idle)}, true
			case stalled() || readTimedOut(err):
				// Not a silentError: a stream that started and then stopped is a
				// server that went away mid-reply, which a longer wait won't fix.
				return Message{}, fmt.Errorf("llm stream stalled (no data for %s)", idle), true
			default:
				// A mid-stream read error (connection reset, unexpected EOF) is a
				// transient network problem — retry, unless the USER cancelled.
				return Message{}, err, ctx.Err() == nil
			}
		}
		return m, nil, false
	}
	if responses {
		m, err := c.parseResponsesJSON(resp.Body, promptEstimate)
		return m, err, false
	}
	m, err := c.parseJSON(resp.Body, promptEstimate) // server ignored stream (e.g. a test fake)
	return m, err, false
}

// serverStreamError is an error the server itself put in the stream: it is up
// and answering, and says this generation failed. Unlike a dropped connection or
// a stall, that is rarely transient — an over-long prompt fails the same way
// every time, and each retry pays for the whole prompt again — so it gets
// serverErrorAttempts, not the full retry budget. The one retry covers a server
// that was swapping the model out.
type serverStreamError struct{ msg string }

func (e *serverStreamError) Error() string {
	return "llm stream: the server reported an error mid-stream: " + e.msg
}

// serverErrorAttempts is how many times a request is sent when the server keeps
// reporting an error mid-stream (see serverStreamError).
const serverErrorAttempts = 2

// transientStreamWords mark a mid-stream server error as the server being busy
// rather than the request failing: those keep the full retry budget. Specific
// conditions only — a generic type like "server_error" says nothing about
// whether sending the same request again can work.
var transientStreamWords = []string{"rate_limit", "rate limit", "overload", "busy", "loading", "unavailable",
	"timeout", "timed out", "try again"}

// permanentStreamWords mark the request itself as the problem; they win over
// any transient word, so "server_error: context length exceeded" stays capped.
var permanentStreamWords = []string{"context", "too long", "too many tokens", "exceed", "invalid", "not supported"}

// transientStreamError reports whether a mid-stream error reads as the server
// being busy, by its type, code or message.
func transientStreamError(typ, code any, msg string) bool {
	text := strings.ToLower(fmt.Sprint(typ) + " " + fmt.Sprint(code) + " " + msg)
	for _, w := range permanentStreamWords {
		if strings.Contains(text, w) {
			return false
		}
	}
	for _, w := range transientStreamWords {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// authError is a 401: the server refused the key sent with the request.
type authError struct {
	err error
	key string
}

func (e *authError) Error() string { return e.err.Error() }
func (e *authError) Unwrap() error { return e.err }

// oneLine collapses a (possibly HTML) error body to a short single line.
func oneLine(s string) string { return textutil.OneLine(s, 150) }

// parseStream reads an SSE stream, accumulating content and tool calls, and ticks
// the live completion-token counter as deltas arrive so the UI updates in real
// time (LM Studio sends roughly one token per chunk). The final usage chunk
// reconciles the estimate with the real count. promptEstimate is the fallback
// used when the server never sends one at all (see below).
//
// alive is called for an SSE comment (": keepalive") before the first token —
// a local server still reading a long prompt; nil ignores them.
func (c *OpenAIClient) parseStream(r io.Reader, tick, alive func(), maxTk int, reqCompl *int, promptEstimate int) (Message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	calls := map[int]*ToolCall{}
	var order []int
	// chunks/finishReason are diagnostics only: chunks counts every "data:"
	// line seen (parsed or not) so a mid-stream failure's error can say how
	// much actually happened before it died, instead of a bare "didn't
	// complete" that's indistinguishable from "died before a single byte
	// arrived". finishReason is the server's own stated reason for stopping
	// (once a real reply is returned) — surfaced so a debug log showing empty
	// content can say the model quietly matched "stop" vs. got cut off.
	chunks, dropped := 0, 0
	var finishReason string
	var served string // the model the server says answered (first chunk that names one)
	// progress marks a REAL token delta: it counts it and pushes the idle deadline
	// back. Only real progress resets the watchdog — SSE heartbeats / keep-alive
	// comments (": ping", blank lines from proxies) must NOT, or a wedged-but-
	// heartbeating stream would "think" forever without ever producing a token.
	// *reqCompl is this attempt's own bump count, owned by the caller (Chat's
	// retry loop) so a retriable failure can roll back exactly this attempt's
	// contribution to the shared c.complTk — see Chat.
	started := false
	progress := func() {
		started = true
		(*reqCompl)++
		c.bumpToken()
		tick()
	}
	text := &streamText{c: c, progress: progress}
	done := false      // only set at a real "[DONE]" — see the check after the loop
	usageSeen := false // did the server ever send a real (nonzero) usage chunk this call?
	// A real usage report is accumulated into these LOCAL variables as it
	// arrives, not committed to c.promptTk/c.complTk/c.lastPromptTk until the
	// stream is confirmed done (mirrors promptEstimate's own placement below) —
	// see the commit block after the sc.Err()/!done checks for why.
	var usagePromptTk, usageComplDelta, usageLastPromptTk int
	for sc.Scan() {
		// reqCompl counts stream deltas, not true tokens (there's no per-chunk token
		// count mid-stream). LM Studio sends ~1 token/chunk so the cap is accurate
		// there; a server that batches many tokens per chunk trips it late. It's a
		// runaway backstop, not a billing meter — the usage chunk reconciles the real
		// count — so an approximate trigger point is acceptable.
		if maxTk > 0 && *reqCompl > maxTk {
			return Message{}, &runawayError{maxTk}
		}
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			// Before the first token a keep-alive comment is a server reading
			// the prompt (prefill takes minutes for a long context on a local
			// model): it holds the request open — within prefillCap, see send.
			// After it, a heartbeat without tokens is a wedged generation and
			// counts for nothing, as above.
			if !started && alive != nil && strings.HasPrefix(line, ":") {
				alive()
			}
			continue
		}
		payload := strings.TrimSpace(line[len("data:"):])
		if payload == "[DONE]" {
			done = true
			break
		}
		chunks++
		var ch streamChunk
		if err := json.Unmarshal([]byte(payload), &ch); err != nil {
			// A chunk we can't parse is DROPPED — if that ever bites again (a
			// gateway inventing a new shape), IPS_LOG=debug shows the evidence.
			// Counted: in a turn with tool calls it may have held part of their
			// arguments (see the check after the loop).
			slog.Debug("stream chunk unparsed", "err", err, "payload", textutil.OneLine(payload, 240))
			dropped++
			continue
		}
		if served == "" {
			served = ch.Model
		}
		if ch.Error != nil {
			// The server said the generation failed. What streamed before this
			// is not an answer (found by review: it was returned as one).
			if transientStreamError(ch.Error.Type, ch.Error.Code, ch.Error.Message) {
				// Busy, overloaded, loading: the same as a 503 before the stream,
				// and retried with the same full budget.
				return Message{}, fmt.Errorf("llm stream: the server reported a transient error mid-stream: %s", ch.Error.Message)
			}
			return Message{}, &serverStreamError{msg: ch.Error.Message}
		}
		if len(ch.Choices) > 0 {
			if fr := ch.Choices[0].FinishReason; fr != "" {
				finishReason = fr
			}
			d := ch.Choices[0].Delta
			if err := text.addContent(d.Content); err != nil {
				return text.cut(), err
			}
			rc := d.ReasoningContent
			if rc == "" {
				rc = d.Reasoning
			}
			if err := text.addReasoning(rc); err != nil {
				return text.cut(), err
			}
			for _, tc := range d.ToolCalls {
				cur, ok := calls[tc.Index]
				if !ok {
					cur = &ToolCall{}
					calls[tc.Index] = cur
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Function.Name != "" {
					cur.Name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					cur.Arguments += string(tc.Function.Arguments)
					progress()
				}
			}
		}
		// A real usage report (PromptTokens > 0 — an empty/zero usage object,
		// e.g. "usage":{}, is NOT one; match parseJSON's own convention) is
		// staged into the local vars above, not applied to shared state yet:
		// applying it here, inline, would let a stream that later fails (no
		// "[DONE]", a dropped connection) leave c.complTk holding a
		// reconciliation for an attempt the retry loop is about to discard —
		// rollbackCompletionCount only undoes reqCompl's own per-delta bumps,
		// not a real-usage commit. Treating a zero usage object as real would
		// also subtract this attempt's own in-flight progress from c.complTk
		// via (0 - *reqCompl).
		if ch.Usage != nil && ch.Usage.PromptTokens > 0 {
			usageSeen = true
			usagePromptTk += ch.Usage.PromptTokens
			usageComplDelta += ch.Usage.CompletionTokens - *reqCompl
			usageLastPromptTk = ch.Usage.PromptTokens
		}
	}
	if err := sc.Err(); err != nil {
		return Message{}, err
	}
	if !done {
		// The connection closed cleanly (bufio.Scanner's own EOF, not an error)
		// before a "[DONE]" ever arrived — a proxy or the server itself cut the
		// stream mid-generation. Without this check, whatever partial content/
		// tool-call arguments had accumulated so far was returned as a normal,
		// complete answer: a truncated final message, or a half-formed tool
		// call argument string, executed as if the model had actually finished.
		// The caller's retry classification (client.go's roundTrip) already
		// treats a plain error like this as a transient, retriable mid-stream
		// failure — same bucket as a connection reset.
		var argsLen int
		for _, idx := range order {
			argsLen += len(calls[idx].Arguments)
		}
		return Message{}, fmt.Errorf("llm stream ended without completing (no [DONE]): %d chunks, %d content bytes, %d reasoning bytes, %d tool-call arg bytes accumulated before it cut off",
			chunks, text.content.Len(), text.reasoning.Len(), argsLen)
	}
	if dropped > 0 && len(order) > 0 {
		// A dropped chunk in a turn with tool calls may have carried part of
		// their arguments, and what is left can still be valid JSON — a file
		// write with its content cut short, run as if whole (found by review).
		// Retry the turn instead. A text-only turn stays lenient.
		return Message{}, fmt.Errorf("llm stream: %d unparseable chunk(s) in a turn with tool calls — not running arguments that may be incomplete", dropped)
	}
	// Only now — stream confirmed complete — commit to shared state.
	c.mu.Lock()
	if usageSeen {
		c.promptTk += usagePromptTk
		c.complTk += usageComplDelta
		c.lastPromptTk = usageLastPromptTk
	} else {
		// A server that never reports usage at all (some local runtimes, e.g.
		// MLX-based ones, omit it entirely despite stream_options.include_usage)
		// would otherwise leave lastPromptTk at 0 forever — silently disabling
		// auto-compact, since it never sees the context filling up. Completion
		// tokens already have a reporting-independent estimate (bumpToken, one
		// per streamed delta); prompt tokens don't, so fall back to the
		// request-size estimate here. A real report, when one does arrive,
		// always overwrites this.
		c.promptTk += promptEstimate
		c.lastPromptTk = promptEstimate
	}
	c.mu.Unlock()
	msg := Message{Role: "assistant", Content: stripChannelTokens(text.content.String()), Reasoning: text.reasoning.String(), FinishReason: finishReason}
	for _, idx := range order {
		c := *calls[idx]
		c.Arguments = validArgs(c.Arguments)
		msg.ToolCalls = append(msg.ToolCalls, c)
	}
	c.checkServed(served)
	return msg, nil
}

// streamText is one reply's text as it streams in, whichever wire format
// carries it: kept for the returned Message, mirrored into the live view (see
// Live), checked for a collapse into repetition, and counted as progress.
type streamText struct {
	c        *OpenAIClient
	progress func()
	content  strings.Builder
	// reasoning is the model's thinking text — never sent back to the model
	// (toWire only maps the fields it explicitly lists), but surfaced on the
	// returned Message so a debug log can show WHAT the model was thinking when
	// it ends up with empty content: a refusal, a trailed-off thought, or
	// nothing at all are very different failures that empty content alone
	// can't tell apart.
	reasoning strings.Builder
	// The degenerate-repetition detector runs across content and reasoning
	// alike (whichever the model is emitting) — see degenerateRunThreshold.
	lastRune rune
	runLen   int
}

// addContent takes a piece of the answer. The live view shows it too: a plain
// model with no separate reasoning phase (most local models, e.g. gemma) never
// sends reasoning at all, so the live view has to fall back to the answer text
// as it streams, or it would show nothing while tokens are visibly still
// ticking up (reported live: "counter grows, screen empty — Open WebUI shows
// what it's doing" for exactly this model).
func (s *streamText) addContent(d string) error {
	if d == "" {
		return nil
	}
	s.content.WriteString(d)
	return s.live(d, &s.c.liveContent)
}

// addReasoning takes a piece of the model's thinking: counted toward live
// progress (reconciled to the server's real total by the usage report) and
// shown live, never sent to the model.
func (s *streamText) addReasoning(d string) error {
	if d == "" {
		return nil
	}
	s.reasoning.WriteString(d)
	return s.live(d, &s.c.liveReasoning)
}

// cut is the answer text written before a repetition check stopped the
// stream: returned with the error, so a caller with nothing else to show can
// still hand over what the model had written.
func (s *streamText) cut() Message { return Message{Content: stripChannelTokens(s.content.String())} }

// live mirrors d into the live view and its own channel's buffer, runs the
// repetition checks against that channel alone, and counts the progress.
func (s *streamText) live(d string, channel *strings.Builder) error {
	c := s.c
	c.mu.Lock()
	c.live.WriteString(d)
	channel.WriteString(d)
	chanAll := channel.String()
	c.mu.Unlock()
	if !c.loopDetectionOff() {
		for _, r := range d {
			if r == s.lastRune {
				s.runLen++
			} else {
				s.lastRune, s.runLen = r, 1
			}
			if s.runLen >= degenerateRunThreshold {
				return &degenerateOutputError{s.lastRune, s.runLen}
			}
		}
		if err := checkPhraseRepeat(chanAll); err != nil {
			return err
		}
	}
	s.progress()
	return nil
}

func (c *OpenAIClient) parseJSON(r io.Reader, promptEstimate int) (Message, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Message{}, err
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message      wireMessage `json:"message"`
			FinishReason string      `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Message{}, fmt.Errorf("decode llm response: %w", err)
	}
	if len(out.Choices) == 0 {
		return Message{}, fmt.Errorf("llm returned no choices")
	}
	c.mu.Lock()
	if out.Usage.PromptTokens > 0 {
		c.promptTk += out.Usage.PromptTokens
		c.complTk += out.Usage.CompletionTokens
		c.lastPromptTk = out.Usage.PromptTokens
	} else {
		// No usage at all (this path has no per-delta estimate to fall back on
		// the way streaming does) — see parseStream's matching fallback for why
		// this matters: without it, lastPromptTk stays 0 forever and auto-compact
		// never fires for a server that doesn't report usage.
		c.promptTk += promptEstimate
		c.lastPromptTk = promptEstimate
		c.complTk += len(data) / 4
	}
	c.mu.Unlock()
	msg := fromWire(out.Choices[0].Message)
	msg.Content = stripChannelTokens(msg.Content)
	msg.FinishReason = out.Choices[0].FinishReason
	c.checkServed(out.Model)
	return msg, nil
}

// checkServed reports a reply that came from a model other than the one asked
// for. See OnModelMismatch.
func (c *OpenAIClient) checkServed(served string) {
	if c.OnModelMismatch != nil && !SameModel(c.model, served) {
		c.OnModelMismatch(c.model, served)
	}
}

func (c *OpenAIClient) bumpToken() {
	c.mu.Lock()
	c.complTk++
	c.mu.Unlock()
}

// rollbackCompletionCount undoes a failed attempt's own contribution to the
// running completion estimate: a delta of exactly what THAT attempt bumped via
// bumpToken, not a snapshot-restore of the whole shared counter — the same
// delta pattern parseStream's success-path reconciliation uses, applied to the
// failure path too (see Chat's retry loop).
func (c *OpenAIClient) rollbackCompletionCount(n int) {
	c.mu.Lock()
	c.complTk -= n
	c.mu.Unlock()
}

// channelTokenPattern matches OpenAI Harmony-style control tokens
// (<|start|>, <|end|>, <|message|>, <|channel|>, <|constrain|>, <|return|>,
// <|call|>, <|refusal|>) — including the leading-pipe-dropped form some
// quantized local models emit (e.g. "<channel|>" instead of "<|channel|>").
// A server/template that properly separates the model's reasoning/final
// channels never puts these in the plain content field; one that doesn't
// leaks them verbatim into what the user sees. The vocabulary is small and
// fixed and never occurs in ordinary prose, so stripping it can't eat real
// content.
var channelTokenPattern = regexp.MustCompile(`<\|?(start|end|message|channel|constrain|return|call|refusal)\|>`)

// stripChannelTokens removes leaked Harmony-style control tokens from model
// output. See channelTokenPattern.
func stripChannelTokens(s string) string {
	if !strings.Contains(s, "|>") {
		return s // fast path: this exact substring never appears in normal prose
	}
	return channelTokenPattern.ReplaceAllString(s, "")
}

type streamChunk struct {
	// Model is the model the server says produced this chunk.
	Model string `json:"model"`
	// Error is a server-side failure reported inside the stream, as a data
	// chunk of its own (some servers do this and still end with [DONE]).
	Error *struct {
		Message string `json:"message"`
		// Type and Code say what kind of failure it was; any, because servers
		// disagree on whether a code is a string or a number, and a chunk that
		// fails to decode is dropped whole.
		Type any `json:"type"`
		Code any `json:"code"`
	} `json:"error"`
	Choices []struct {
		// FinishReason is the server's own stated reason for stopping this
		// choice (e.g. "stop", "length", "tool_calls", "content_filter") — only
		// ever present on the last chunk of a choice, if at all. Surfaced
		// purely for diagnostics (see agent.go's "model turn" debug log): an
		// empty final Content is a lot less mysterious once you know whether
		// the server called that "stop" or "length".
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content string `json:"content"`
			// Reasoning models stream their hidden thinking here before any
			// content/tool calls (xAI: reasoning_content; OpenRouter: reasoning).
			// We don't show it, but we count it so the UI shows live progress
			// instead of looking frozen for minutes.
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string    `json:"name"`
					Arguments argString `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// Usage returns cumulative prompt/completion tokens reported by the server
// across this client's lifetime (zero if the server omits usage).
func (c *OpenAIClient) Usage() (prompt, completion int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.promptTk, c.complTk
}

// Live returns the output streamed so far for the most recent call — live, so
// a caller can poll it on a UI tick to show what the model is currently doing
// while it's still generating. This is reasoning text for a model that
// streams a separate reasoning phase (reasoning_content/reasoning); for a
// plain model with no such phase (most local models), it's the answer text
// itself as it's generated — otherwise the live view would show nothing while
// tokens are visibly still ticking up. Reset at the start of every send
// attempt, so a retry doesn't mix a dropped attempt's partial text into the
// next one's.
func (c *OpenAIClient) Live() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live.String()
}

// SeedUsage carries the running token totals from a previous client, so
// rebuilding the stack (a /skills or /permissions toggle, /login) doesn't zero
// the session's cumulative count.
func (c *OpenAIClient) SeedUsage(prompt, completion int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.promptTk, c.complTk = prompt, completion
}

// Context returns the prompt size of the most recent request — a proxy for how
// full the model's context window is right now.
func (c *OpenAIClient) Context() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPromptTk
}

func toWire(m Message) wireMessage {
	w := wireMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, Name: m.Name}
	if len(m.Images) > 0 {
		w.parts = chatParts(m)
	}
	for _, tc := range m.ToolCalls {
		var wtc wireToolCall
		wtc.ID = tc.ID
		wtc.Type = "function"
		wtc.Function.Name = tc.Name
		wtc.Function.Arguments = argString(tc.Arguments)
		w.ToolCalls = append(w.ToolCalls, wtc)
	}
	return w
}

func fromWire(w wireMessage) Message {
	m := Message{Role: w.Role, Content: w.Content, ToolCallID: w.ToolCallID, Name: w.Name}
	for _, tc := range w.ToolCalls {
		m.ToolCalls = append(m.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: validArgs(string(tc.Function.Arguments))})
	}
	return m
}

// validArgs normalizes a tool call's arguments to valid JSON. Small models
// sometimes emit empty or malformed arguments; echoing those back in the
// conversation can break a server's chat template (LM Studio 500s), so coerce
// them to "{}" — the dispatcher then reports the missing action/params normally.
func validArgs(s string) string {
	if json.Valid([]byte(s)) {
		return s
	}
	return "{}"
}
