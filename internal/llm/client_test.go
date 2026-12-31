package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
)

func TestChatToolCall(t *testing.T) {
	const resp = `{"choices":[{"message":{"role":"assistant","content":"",
		"tool_calls":[{"id":"call_1","type":"function","function":{
		"name":"calc","arguments":"{\"action\":\"calculate\",\"params\":{\"expression\":\"2+2\"}}"}}]}}]}`

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		io.WriteString(w, resp)
	}))
	defer srv.Close()

	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test"})
	msg, err := c.Chat(context.Background(), []Message{User("hi")}, []map[string]any{{"type": "function"}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Name != "calc" {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	if !strings.Contains(msg.ToolCalls[0].Arguments, "expression") {
		t.Errorf("arguments = %q", msg.ToolCalls[0].Arguments)
	}
	if gotBody["model"] != "test" {
		t.Errorf("request model = %v, want test", gotBody["model"])
	}
	if _, ok := gotBody["tools"]; !ok {
		t.Error("request did not include tools")
	}
}

// temperature and top_p follow the same "only send when explicitly set (>0)"
// convention: a zero value means the server's own default, so it must not
// appear in the request body at all (some hosted models reject an explicit
// default temperature/top_p with a 400).
func TestChatSendsTemperatureAndTopPOnlyWhenSet(t *testing.T) {
	const resp = `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		io.WriteString(w, resp)
	}))
	defer srv.Close()

	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test"})
	if _, err := c.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if _, ok := gotBody["temperature"]; ok {
		t.Errorf("unset temperature must be omitted, got %v", gotBody["temperature"])
	}
	if _, ok := gotBody["top_p"]; ok {
		t.Errorf("unset top_p must be omitted, got %v", gotBody["top_p"])
	}
	if _, ok := gotBody["max_tokens"]; ok {
		t.Errorf("unset max_tokens must be omitted, got %v", gotBody["max_tokens"])
	}

	c2 := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test", Temperature: 1.0, TopP: 0.95, MaxOutputTokens: 8000})
	if _, err := c2.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if gotBody["temperature"] != 1.0 {
		t.Errorf("temperature = %v, want 1.0", gotBody["temperature"])
	}
	if gotBody["top_p"] != 0.95 {
		t.Errorf("top_p = %v, want 0.95", gotBody["top_p"])
	}
	if gotBody["max_tokens"] != 8000.0 { // JSON numbers decode as float64
		t.Errorf("max_tokens = %v, want 8000", gotBody["max_tokens"])
	}
}

func TestChatContent(t *testing.T) {
	const resp = `{"choices":[{"message":{"role":"assistant","content":"the answer is 4"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, resp)
	}))
	defer srv.Close()

	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test"})
	msg, err := c.Chat(context.Background(), []Message{User("2+2?")}, nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if msg.Content != "the answer is 4" || len(msg.ToolCalls) != 0 {
		t.Errorf("msg = %+v", msg)
	}
}

func TestChatJSONCapturesFinishReason(t *testing.T) {
	const resp = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"length"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, resp)
	}))
	defer srv.Close()

	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test"})
	msg, err := c.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if msg.FinishReason != "length" {
		t.Errorf("FinishReason = %q, want length", msg.FinishReason)
	}
}

// A reasoning model's streamed thinking (reasoning/reasoning_content deltas)
// and the server's own finish_reason must reach the returned Message — an
// empty Content with no tool calls is otherwise indistinguishable in a debug
// log between "the model reasoned its way to nothing" and "no idea what
// happened".
func TestChatStreamingCapturesReasoningAndFinishReason(t *testing.T) {
	url := sseServer(t,
		`{"choices":[{"delta":{"reasoning":"let me think about this"}}]}`,
		`{"choices":[{"delta":{"content":"the answer"},"finish_reason":"stop"}]}`,
	)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Reasoning != "let me think about this" {
		t.Errorf("Reasoning = %q, want %q", msg.Reasoning, "let me think about this")
	}
	if msg.FinishReason != "stop" {
		t.Errorf("FinishReason = %q, want stop", msg.FinishReason)
	}
	if msg.Content != "the answer" {
		t.Errorf("Content = %q, want 'the answer'", msg.Content)
	}
}

// Also works via reasoning_content (the other real-world key some providers
// use instead of "reasoning" — see streamChunk's Delta).
func TestChatStreamingCapturesReasoningContentVariant(t *testing.T) {
	url := sseServer(t, `{"choices":[{"delta":{"reasoning_content":"thinking..."}}]}`)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Reasoning != "thinking..." {
		t.Errorf("Reasoning = %q, want %q", msg.Reasoning, "thinking...")
	}
}

// A stream that dies mid-generation (no "[DONE]") must report a diagnosable
// error — not just "didn't complete", which is indistinguishable between
// "died before a single byte arrived" and "died after a lengthy generation".
// Calls parseStream directly (bypassing Chat's retry loop, whose exponential
// backoff would make an always-failing case slow) since the error message
// itself, not the retry behavior, is under test here.
func TestParseStreamIncompleteErrorReportsDiagnostics(t *testing.T) {
	raw := "data: {\"choices\":[{\"delta\":{\"reasoning\":\"thinking a bit\"}}]}\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n"
	cl := NewOpenAIClient(config.LLM{BaseURL: "http://unused", Model: "fake"})
	var reqCompl int
	_, err := cl.parseStream(strings.NewReader(raw), func() {}, nil, 100000, &reqCompl, 0)
	if err == nil {
		t.Fatal("expected an error for a stream with no [DONE]")
	}
	msg := err.Error()
	for _, want := range []string{"2 chunks", "7 content bytes", "14 reasoning bytes", "0 tool-call arg bytes"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func sseServer(t *testing.T, chunks ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for _, c := range chunks {
			io.WriteString(w, "data: "+c+"\n\n")
			if fl != nil {
				fl.Flush()
			}
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestChatStreamingContent(t *testing.T) {
	url := sseServer(t,
		`{"choices":[{"delta":{"content":"Hello"}}]}`,
		`{"choices":[{"delta":{"content":" world"}}]}`,
		`{"choices":[{"delta":{}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`,
	)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != "Hello world" {
		t.Errorf("content = %q, want 'Hello world'", msg.Content)
	}
	if p, c := cl.Usage(); p != 7 || c != 2 {
		t.Errorf("usage = %d,%d want 7,2 (estimate reconciled to real)", p, c)
	}
}

func TestChatRunawayCapped(t *testing.T) {
	var chunks []string
	for i := 0; i < 50; i++ {
		chunks = append(chunks, `{"choices":[{"delta":{"content":"x"}}]}`)
	}
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t, chunks...), Model: "fake"})
	cl.maxRespTk = 10 // small cap so the 50-token stream trips the runaway guard
	if _, err := cl.Chat(context.Background(), []Message{User("go")}, nil); err == nil || !strings.Contains(err.Error(), "looping") {
		t.Errorf("expected a runaway abort, got %v", err)
	}
}

// A model stuck repeating a single character produces obviously worthless
// output well before the general token-count runaway cap ever fires —
// observed live: 14m52s and 11.2k tokens into a loop that was still short of
// a 32k-token cap. The degenerate-repetition detector catches this in a
// fraction of a second instead.
func TestChatAbortsOnDegenerateRepetition(t *testing.T) {
	var chunks []string
	for i := 0; i < degenerateRunThreshold+10; i++ {
		chunks = append(chunks, `{"choices":[{"delta":{"content":"0"}}]}`)
	}
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t, chunks...), Model: "fake"})
	_, err := cl.Chat(context.Background(), []Message{User("go")}, nil)
	if err == nil || !strings.Contains(err.Error(), "looping") {
		t.Errorf("expected a degenerate-repetition abort, got %v", err)
	}
	var de *degenerateOutputError
	if !errors.As(err, &de) {
		t.Fatalf("error = %v, want a *degenerateOutputError", err)
	}
	if de.r != '0' {
		t.Errorf("detected rune = %q, want '0'", de.r)
	}
}

// Legitimate content that happens to repeat a character — a dashed separator,
// repeated braces/indentation in code — must NOT trip the detector as long as
// it stays under the threshold and isn't the ENTIRE output.
func TestChatDoesNotFlagOrdinaryRepeatedCharacters(t *testing.T) {
	dashes := strings.Repeat("-", degenerateRunThreshold-1)
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t,
		`{"choices":[{"delta":{"content":"a table separator: "}}]}`,
		fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, dashes),
		`{"choices":[{"delta":{"content":" done"}}]}`,
	), Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("go")}, nil)
	if err != nil {
		t.Fatalf("ordinary repeated characters should not abort: %v", err)
	}
	if !strings.HasSuffix(msg.Content, " done") {
		t.Errorf("content = %q, want it to finish normally", msg.Content)
	}
}

// A model stuck re-emitting the same SENTENCE (not a single character) is a
// different collapse than the one degenerateRunThreshold catches — observed
// live: the exact same ~90-byte sentence about a "hero's path" simulation
// repeating back to back, dozens of times, in a model's live output.
func TestChatAbortsOnPhraseRepetition(t *testing.T) {
	sentence := `The user wants to build a "hero's path" simulation in Go with visible learning/weights. `
	var chunks []string
	for i := 0; i < 6; i++ {
		chunks = append(chunks, fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, sentence))
	}
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t, chunks...), Model: "fake"})
	_, err := cl.Chat(context.Background(), []Message{User("go")}, nil)
	if err == nil || !strings.Contains(err.Error(), "looping") {
		t.Errorf("expected a phrase-repetition abort, got %v", err)
	}
	var pe *phraseRepeatError
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want a *phraseRepeatError", err)
	}
}

// A realistic, short repeated code idiom (the same error-handling boilerplate
// appearing more than once in generated Go code) must NOT trip the detector —
// it's shorter than phraseRepeatMatchLen and/or spaced further apart than
// phraseRepeatWindow in real content, unlike a genuine back-to-back collapse.
func TestChatDoesNotFlagOrdinaryRepeatedCodeIdiom(t *testing.T) {
	idiom := "if err != nil {\n\treturn nil, err\n}\n"
	// Varied (not a single repeated character or a periodic pattern) filler,
	// long enough to push the idiom's 2nd copy outside the lookback window —
	// a homogeneous filler would itself risk tripping the OTHER detector.
	var fb strings.Builder
	for i := 0; fb.Len() < phraseRepeatWindow+50; i++ {
		fmt.Fprintf(&fb, "// unrelated comment line %d with some varying content\n", i)
	}
	filler := fb.String()
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t,
		fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, "func A() (int, error) {\n"+idiom),
		fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, filler),
		fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, "func B() (int, error) {\n"+idiom+"done"),
	), Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("go")}, nil)
	if err != nil {
		t.Fatalf("a short, widely-spaced repeated idiom should not abort: %v", err)
	}
	if !strings.HasSuffix(msg.Content, "done") {
		t.Errorf("content = %q, want it to finish normally", msg.Content)
	}
}

// A model's reasoning phase legitimately drafts its final sentence and then
// the content phase restates that EXACT sentence verbatim as the visible
// answer (a common CoT pattern: reasoning ends "So the answer is: '<sentence>'",
// then content emits "<sentence>"). Before the fix, checkPhraseRepeat ran on
// the single shared live buffer (reasoning+content concatenated), so the
// sentence's appearance in content matched its own earlier appearance in
// reasoning and falsely tripped phraseRepeatError — a legitimate channel
// handoff, not an actual loop. Reasoning and content must be compared only
// within their own channel.
func TestChatDoesNotFlagReasoningToContentHandoff(t *testing.T) {
	sentence := `The migration completes without downtime by draining connections before the cutover, then swapping the pool.`
	reasoning := "Let's work through the tradeoffs of each rollout strategy in detail before settling on one. " +
		"So the answer is: '" + sentence + "'"
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t,
		fmt.Sprintf(`{"choices":[{"delta":{"reasoning_content":%q}}]}`, reasoning),
		fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, sentence),
	), Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("go")}, nil)
	if err != nil {
		t.Fatalf("reasoning->content handoff repeating the same sentence should not abort: %v", err)
	}
	if msg.Content != sentence {
		t.Errorf("content = %q, want %q", msg.Content, sentence)
	}
}

// DisableLoopDetection (per-connection, config.LLM) opts a provider out of
// both repetition detectors entirely — a capable hosted provider (Claude,
// OpenAI) that a user trusts not to need this can turn it off, while it stays
// on by default for everyone, including a local connection prone to it.
func TestDisableLoopDetectionOptsOutOfBothDetectors(t *testing.T) {
	var chunks []string
	for i := 0; i < degenerateRunThreshold+10; i++ {
		chunks = append(chunks, `{"choices":[{"delta":{"content":"0"}}]}`)
	}
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t, chunks...), Model: "fake", DisableLoopDetection: true})
	if _, err := cl.Chat(context.Background(), []Message{User("go")}, nil); err != nil {
		t.Errorf("character repetition should be ignored when disabled: %v", err)
	}
}

func TestReasoningEffortSent(t *testing.T) {
	seen := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = strings.Contains(string(b), `"reasoning_effort":"low"`)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "m",
		Extra: map[string]any{"reasoning_effort": "low"}})
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Error("extra reasoning param was not merged into the request")
	}
}

func TestContextTracksLastPrompt(t *testing.T) {
	url := sseServer(t,
		`{"choices":[{"delta":{"content":"hi"}}]}`,
		`{"choices":[{"delta":{}}],"usage":{"prompt_tokens":4061,"completion_tokens":1}}`,
	)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	if cl.Context() != 4061 {
		t.Errorf("Context() = %d, want 4061 (last prompt size)", cl.Context())
	}
}

// A server that never reports usage at all (some local runtimes, e.g.
// MLX-based ones, omit it entirely despite stream_options.include_usage)
// must not leave Context() stuck at 0 forever — that would silently disable
// auto-compact, since it would never see the context filling up. Chat falls
// back to a request-size estimate (~4 bytes/token) in that case.
func TestContextFallsBackToEstimateWhenServerReportsNoUsage(t *testing.T) {
	url := sseServer(t, `{"choices":[{"delta":{"content":"hi"}}]}`) // no "usage" field at all
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	longPrompt := strings.Repeat("this is a fairly long user message ", 50)
	if _, err := cl.Chat(context.Background(), []Message{User(longPrompt)}, nil); err != nil {
		t.Fatal(err)
	}
	if cl.Context() <= 0 {
		t.Errorf("Context() = %d, want a positive fallback estimate (not stuck at 0 forever)", cl.Context())
	}
}

// A backend that sends "usage":{} (present, all fields zero) as its final
// chunk before [DONE] must be treated the same as never sending usage at all:
// the promptEstimate fallback must still fire (lastPromptTk/Context() must
// not be disabled), and the zero completion count must not be subtracted from
// the running completion tally (which already holds this call's own 2 real
// per-delta bumps).
func TestChatZeroUsageChunkFallsBackAndDoesNotCorruptCompletionCount(t *testing.T) {
	url := sseServer(t,
		`{"choices":[{"delta":{"content":"Hello"}}]}`,
		`{"choices":[{"delta":{"content":" world"}}]}`,
		`{"choices":[{"delta":{}}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`,
	)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	longPrompt := strings.Repeat("this is a fairly long user message ", 50)
	if _, err := cl.Chat(context.Background(), []Message{User(longPrompt)}, nil); err != nil {
		t.Fatal(err)
	}
	if cl.Context() <= 0 {
		t.Errorf("Context() = %d, want a positive fallback estimate — an empty/zero usage object must not disable the promptEstimate fallback", cl.Context())
	}
	if _, compl := cl.Usage(); compl != 2 {
		t.Errorf("completion tokens = %d, want 2 (this call's 2 real per-delta bumps) — a zero-usage chunk must not subtract from the completion count", compl)
	}
}

// Usage reconciliation must not be committed to shared state until the
// stream is confirmed fully complete. Exact repro: attempt 1 streams 2
// content deltas then a usage chunk reporting completion=10, but the
// connection is cut before "[DONE]" ever arrives (a truncated, retriable
// stream, same shape as TestChatRetriesOnPrematureCleanEOF) — that usage
// report must never reach c.complTk. The retry then streams its own 2 deltas
// and its own usage=10, completing normally. The only correct final total is
// the accepted retry's own 10, not some combination of both attempts.
func TestChatUsageChunkNotCommittedUntilStreamConfirmedDone(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n < 2 {
			// First attempt: 2 content deltas + a usage chunk reporting
			// completion=10, then a clean EOF with no "[DONE]" — a truncated
			// stream whose usage numbers must never reach shared state.
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\n")
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"b"}}]}`+"\n\n")
			io.WriteString(w, `data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":5,"completion_tokens":10}}`+"\n\n")
			fl.Flush()
			return // clean EOF, no [DONE] — retriable per TestChatRetriesOnPrematureCleanEOF
		}
		// Retry: completes normally with its own usage=10.
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"c"}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"d"}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":5,"completion_tokens":10}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatalf("Chat should retry past the truncated stream: %v", err)
	}
	if _, compl := cl.Usage(); compl != 10 {
		t.Errorf("completion tokens = %d, want 10 (only the accepted retry's usage — the discarded attempt's usage chunk must not have been committed)", compl)
	}
}

func TestChatStreamingToolCall(t *testing.T) {
	url := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"calc","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"action\":\"calculate\"}"}}]}}]}`,
	)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, []map[string]any{{"type": "function"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Name != "calc" {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	if !strings.Contains(msg.ToolCalls[0].Arguments, "calculate") {
		t.Errorf("arguments accumulated wrong: %q", msg.ToolCalls[0].Arguments)
	}
}

func TestChatRetriesOnServerError(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n < 2 { // first attempt 500s, like a transient LM Studio hiccup
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "<html>Internal Server Error</html>")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"recovered"}}]}`)
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	var notified int
	cl.OnRetry = func(_ int, _ time.Duration, _ string) { notified++ }

	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatalf("Chat should have retried past the 500: %v", err)
	}
	if msg.Content != "recovered" || n < 2 {
		t.Errorf("content=%q attempts=%d, want recovered after a retry", msg.Content, n)
	}
	if notified == 0 {
		t.Error("OnRetry was not called — the UI wouldn't show the backoff")
	}
}

// A connection dropped MID-STREAM (not an idle stall) is a transient network
// error — the client must retry it, not abort the whole task.
func TestChatRetriesOnMidStreamDrop(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n < 2 { // first attempt: start streaming, then drop the connection mid-body
			conn, bufrw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			bufrw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			data := "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n"
			fmt.Fprintf(bufrw, "%x\r\n%s\r\n", len(data), data) // one chunk, then NO terminating 0-chunk
			bufrw.Flush()
			conn.Close() // abrupt drop → client sees an unexpected EOF mid-stream
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"}}]}\n\n")
		fl.Flush()
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	var notified int
	cl.OnRetry = func(_ int, _ time.Duration, _ string) { notified++ }

	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatalf("Chat should retry past a mid-stream drop: %v", err)
	}
	if msg.Content != "recovered" || notified == 0 {
		t.Errorf("content=%q notified=%d, want recovered after a retry", msg.Content, notified)
	}
}

// An error the server puts in the stream is the server saying the generation
// failed, not the network dropping: an over-long prompt fails the same way every
// time. One retry, not the full budget of full-prompt resends.
func TestChatRetriesAServerReportedStreamErrorOnce(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n")
		io.WriteString(w, "data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	_, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err == nil || !strings.Contains(err.Error(), "context length exceeded") {
		t.Fatalf("err = %v, want the server's own error", err)
	}
	if n != 2 {
		t.Errorf("sent %d times, want 2 — one retry", n)
	}
}

// A mid-stream error that says the server is busy or loading is the same as a
// 503 before the stream: the full retry budget, not one retry.
func TestABusyServerMidStreamKeepsTheFullRetryBudget(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		if n < 3 {
			io.WriteString(w, "data: {\"error\":{\"message\":\"Model is loading\",\"type\":\"unavailable_error\",\"code\":503}}\n\n")
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil || msg.Content != "ok" {
		t.Errorf("content=%q err=%v after %d sends — a loading server got the one-retry cap", msg.Content, err, n)
	}
}

func TestTransientStreamErrorClassification(t *testing.T) {
	for _, c := range []struct {
		typ, msg string
		want     bool
	}{
		{"unavailable_error", "Model is loading", true},
		{"", "server busy, try again", true},
		{"server_error", "context length exceeded", false}, // a generic type is no reason to resend
		{"server_error", "something broke", false},
		{"overloaded_error", "input too long for this model", false},
	} {
		if got := transientStreamError(c.typ, nil, c.msg); got != c.want {
			t.Errorf("%q / %q → transient=%v, want %v", c.typ, c.msg, got, c.want)
		}
	}
}

// A dropped connection before the server's own error must not use up that
// error's retry: drop, server error, then success.
func TestAServerStreamErrorKeepsItsRetryAfterADrop(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		switch n {
		case 1: // a drop mid-stream: one chunk, then the connection goes
			conn, bufrw, _ := w.(http.Hijacker).Hijack()
			bufrw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			data := "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n"
			fmt.Fprintf(bufrw, "%x\r\n%s\r\n", len(data), data)
			bufrw.Flush()
			conn.Close()
			return
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"error\":{\"message\":\"generation failed\"}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil || msg.Content != "ok" {
		t.Errorf("content=%q err=%v after %d sends — the drop used up the server error's retry", msg.Content, err, n)
	}
}

// A stream that closes CLEANLY (a normal EOF, not a transport error) before
// "[DONE]" ever arrived is a truncated response, not a completed one — a
// proxy or the server itself cutting the connection mid-generation. Without
// treating this as retriable, whatever partial content had accumulated so
// far was silently accepted as a full, successful answer.
func TestChatRetriesOnPrematureCleanEOF(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n < 2 {
			// A normal (non-hijacked) handler return closes the body cleanly —
			// no [DONE], no transport error, just EOF.
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
			fl.Flush()
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"}}]}\n\n")
		fl.Flush()
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatalf("Chat should retry past a premature clean EOF: %v", err)
	}
	if msg.Content != "recovered" {
		t.Errorf("content = %q, want recovered (the truncated first attempt must be discarded, not accepted)", msg.Content)
	}
	if n < 2 {
		t.Errorf("attempts = %d, want at least 2 (a retry)", n)
	}
}

// The idle watchdog must be reset ONLY by real token progress — SSE heartbeats,
// comments, and empty deltas (which proxies emit) must not, or a stalled stream
// that keeps heartbeating would "think" forever without producing a token.
func TestParseStreamTicksOnlyOnProgress(t *testing.T) {
	cl := NewOpenAIClient(config.LLM{Model: "x"})
	ticks := 0
	tick := func() { ticks++ }

	// A comment/heartbeat, a blank data line, and an empty delta — no progress.
	heartbeats := ": ping\n\ndata: \n\ndata: {\"choices\":[{\"delta\":{}}]}\n\ndata: [DONE]\n\n"
	if _, err := cl.parseStream(strings.NewReader(heartbeats), tick, nil, 0, new(int), 0); err != nil {
		t.Fatal(err)
	}
	if ticks != 0 {
		t.Errorf("heartbeats/empty deltas reset the watchdog %d times, want 0", ticks)
	}

	// A real content delta does reset it.
	ticks = 0
	real := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	if _, err := cl.parseStream(strings.NewReader(real), tick, nil, 0, new(int), 0); err != nil {
		t.Fatal(err)
	}
	if ticks != 1 {
		t.Errorf("a real content delta reset the watchdog %d times, want 1", ticks)
	}
}

// Live() lets the TUI show what the model is currently doing while it's still
// generating — buffered as it streams in, never sent back to the model. Both
// the OpenAI-style "reasoning_content" key and OpenRouter's "reasoning" key
// must accumulate, AND plain content deltas must too: a model with no
// separate reasoning phase at all (most local models — gemma reported live:
// token counter climbing but the panel empty) has nothing else to show.
func TestParseStreamAccumulatesLiveOutput(t *testing.T) {
	cl := NewOpenAIClient(config.LLM{Model: "x"})
	sse := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"let me \"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"the answer\"}}]}\n\n" +
		"data: [DONE]\n\n"
	msg, err := cl.parseStream(strings.NewReader(sse), func() {}, nil, 0, new(int), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := cl.Live(); got != "let me thinkthe answer" {
		t.Errorf("Live() = %q, want %q (reasoning then content, in stream order)", got, "let me thinkthe answer")
	}
	if msg.Content != "the answer" {
		t.Errorf("Message.Content = %q, want just the answer (reasoning text must not leak in)", msg.Content)
	}

	// OpenRouter's alternate reasoning key.
	cl2 := NewOpenAIClient(config.LLM{Model: "x"})
	sse2 := "data: {\"choices\":[{\"delta\":{\"reasoning\":\"pondering\"}}]}\n\ndata: [DONE]\n\n"
	if _, err := cl2.parseStream(strings.NewReader(sse2), func() {}, nil, 0, new(int), 0); err != nil {
		t.Fatal(err)
	}
	if got := cl2.Live(); got != "pondering" {
		t.Errorf("Live() (OpenRouter key) = %q, want %q", got, "pondering")
	}

	// A model with no reasoning phase at all: plain content deltas alone must
	// still populate Live() — this is the case that was reported empty live.
	cl3 := NewOpenAIClient(config.LLM{Model: "x"})
	sse3 := "data: {\"choices\":[{\"delta\":{\"content\":\"plain answer\"}}]}\n\ndata: [DONE]\n\n"
	if _, err := cl3.parseStream(strings.NewReader(sse3), func() {}, nil, 0, new(int), 0); err != nil {
		t.Fatal(err)
	}
	if got := cl3.Live(); got != "plain answer" {
		t.Errorf("Live() (no reasoning phase) = %q, want %q", got, "plain answer")
	}
}

// A retry (or a fresh Chat call) must not mix a dropped attempt's live output
// into the next one's — the live view would show a confusing blend of two
// unrelated turns otherwise.
func TestLiveResetsOnEachSend(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n == 1 {
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"first call thinking\"}}]}\n\n")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first answer\"}}]}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"second call thinking\"}}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"second answer\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := cl.Live(); got != "first call thinkingfirst answer" {
		t.Errorf("after call 1, Live() = %q, want %q", got, "first call thinkingfirst answer")
	}
	if _, err := cl.Chat(context.Background(), []Message{User("hi again")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := cl.Live(); got != "second call thinkingsecond answer" {
		t.Errorf("after call 2, Live() = %q, want %q (must not carry over call 1's text)", got, "second call thinkingsecond answer")
	}
}

// stripChannelTokens must remove leaked Harmony-style control tokens — both
// well-formed and the leading-pipe-dropped form a quantized local model was
// observed to emit — without touching ordinary prose.
func TestStripChannelTokens(t *testing.T) {
	cases := []struct{ in, want string }{
		{"hello world", "hello world"},                                       // no tokens — untouched
		{"<channel|>I'll help you build this.", "I'll help you build this."}, // observed leak (dropped leading pipe)
		// Well-formed pair: both bracketed tokens are stripped. The bare
		// channel name ("final") sitting between them is plain text, not a
		// bracketed token, and isn't touched — a known, accepted gap, since
		// there's no safe way to tell it apart from ordinary prose.
		{"<|channel|>final<|message|>the answer is 4", "finalthe answer is 4"},
		{"a |> b", "a |> b"}, // "|>" alone, no known token name — untouched
	}
	for _, c := range cases {
		if got := stripChannelTokens(c.in); got != c.want {
			t.Errorf("stripChannelTokens(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A quantized local model was observed emitting a leaked, malformed channel
// tag directly in front of its real answer. The client must not show it.
func TestParseStreamStripsLeakedChannelToken(t *testing.T) {
	cl := NewOpenAIClient(config.LLM{Model: "x"})
	sse := `data: {"choices":[{"delta":{"content":"<channel|>I'll help you build this."}}]}` + "\n\ndata: [DONE]\n\n"
	msg, err := cl.parseStream(strings.NewReader(sse), func() {}, nil, 0, new(int), 0)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != "I'll help you build this." {
		t.Errorf("content = %q, want the leaked tag stripped", msg.Content)
	}
}

// Some gateways (an Anthropic→OpenAI converter passing tool_use.input through)
// emit tool-call "arguments" as a raw JSON OBJECT instead of the spec's string.
// That must not drop the arguments — the raw JSON text must reach the tool call.
func TestToolCallObjectArgumentsAccepted(t *testing.T) {
	// Streaming: name in one chunk, OBJECT arguments in another.
	url := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"file","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":{"action":"list","params":{"path":"."}}}}]}}]}`,
	)
	cl := NewOpenAIClient(config.LLM{BaseURL: url, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, []map[string]any{{"type": "function"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Name != "file" {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	if !strings.Contains(msg.ToolCalls[0].Arguments, `"action":"list"`) {
		t.Errorf("object arguments lost: %q", msg.ToolCalls[0].Arguments)
	}

	// Non-streaming JSON response with object arguments.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"",
			"tool_calls":[{"id":"c2","type":"function","function":{"name":"file","arguments":{"action":"read","params":{"path":"x.go"}}}}]}}]}`)
	}))
	defer srv.Close()
	cl2 := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	msg2, err := cl2.Chat(context.Background(), []Message{User("hi")}, []map[string]any{{"type": "function"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msg2.ToolCalls) != 1 || !strings.Contains(msg2.ToolCalls[0].Arguments, `"action":"read"`) {
		t.Errorf("non-stream object arguments lost: %+v", msg2.ToolCalls)
	}
}

func TestBackoffGrows(t *testing.T) {
	if backoff(1) != 500*time.Millisecond || backoff(2) != time.Second || backoff(3) != 2*time.Second {
		t.Errorf("backoff = %s,%s,%s want 500ms,1s,2s", backoff(1), backoff(2), backoff(3))
	}
	if backoff(10) != 8*time.Second {
		t.Errorf("backoff cap = %s, want 8s", backoff(10))
	}
}

func TestToolCallArgsSanitized(t *testing.T) {
	const resp = `{"choices":[{"message":{"role":"assistant","content":"",
		"tool_calls":[{"id":"c1","type":"function","function":{"name":"file","arguments":""}}]}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, resp)
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, []map[string]any{{"type": "function"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Arguments != "{}" {
		t.Errorf("empty args = %q, want {} after sanitizing", msg.ToolCalls[0].Arguments)
	}
}

func TestIdleWatchdogCancelsOnStall(t *testing.T) {
	c := NewOpenAIClient(config.LLM{})
	c.idle = 30 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.startIdleWatchdog(ctx, cancel) // no ticks → should cancel ctx

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("watchdog did not cancel on a silent stream")
	}
}

func TestIdleWatchdogStaysAliveWithTicks(t *testing.T) {
	c := NewOpenAIClient(config.LLM{})
	c.idle = 60 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tick := c.startIdleWatchdog(ctx, cancel)
	for i := 0; i < 5; i++ {
		time.Sleep(20 * time.Millisecond)
		tick()
	}
	if ctx.Err() != nil {
		t.Error("watchdog cancelled despite regular ticks")
	}
}

// A stalled attempt's live per-delta token estimate must be rolled back before the
// retry re-counts it — otherwise the failed attempt's tokens are double-counted.
func TestChatRollsBackTokensOnStallRetry(t *testing.T) {
	var mu sync.Mutex
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		first := hits == 1
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		if first { // stream 3 deltas (bumps the estimate), then go silent → stall
			for i := 0; i < 3; i++ {
				io.WriteString(w, `data: {"choices":[{"delta":{"content":"x"}}]}`+"\n\n")
			}
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(300 * time.Millisecond)
			return
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"done"}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	cl.idle = 40 * time.Millisecond
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatalf("Chat should recover after the stall: %v", err)
	}
	if _, compl := cl.Usage(); compl != 5 {
		t.Errorf("completion tokens = %d, want 5 (the stalled attempt's estimate must be rolled back, not added)", compl)
	}
}

// Two concurrent Chat() calls on the SAME client share one c.complTk counter.
// Before the fix, a retriable failure rolled the counter back to a snapshot
// taken at the start of ITS OWN attempt — an absolute restore, not a per-
// request delta. If a DIFFERENT concurrent Chat() call completed and
// reconciled its own tokens into the counter while the failing attempt was in
// flight, the restore wiped that other call's contribution out too.
//
// Here B starts first (so its pre-attempt snapshot would be 0), streams a
// couple of deltas, then blocks. While B is blocked, A runs an entire
// Chat() to completion, reconciling 100 real completion tokens. Only then is
// B's held connection allowed to fail (a retriable premature EOF, the same
// shape as TestChatRetriesOnPrematureCleanEOF); B retries and reconciles 7
// more. The correct final total is A's 100 + B's 7 = 107. The old snapshot-
// restore code reports 7 — A's 100 silently destroyed by B's rollback.
func TestChatConcurrentRetryRollbackDoesNotClobberOtherCall(t *testing.T) {
	var reqNum int32
	bStreamed := make(chan struct{}) // closed once B's first attempt has streamed its deltas
	letBFail := make(chan struct{})  // closed once A has fully completed — now let B's attempt fail

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch atomic.AddInt32(&reqNum, 1) {
		case 1:
			// B's first attempt: stream 2 deltas (bumps B's own live estimate by
			// 2), then hold the connection open — un-reconciled — until A has
			// fully completed elsewhere, then let this handler return, which
			// closes the body cleanly with no "[DONE]" (a retriable premature
			// EOF, per TestChatRetriesOnPrematureCleanEOF).
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"b"}}]}`+"\n\n")
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"b"}}]}`+"\n\n")
			fl.Flush()
			close(bStreamed)
			<-letBFail
		case 2:
			// A: completes immediately, reconciling to 100 real completion tokens.
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\n")
			fl.Flush()
			io.WriteString(w, `data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":1,"completion_tokens":100}}`+"\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			fl.Flush()
		case 3:
			// B's retry: succeeds, reconciling to 7 real completion tokens.
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"b2"}}]}`+"\n\n")
			fl.Flush()
			io.WriteString(w, `data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":1,"completion_tokens":7}}`+"\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			fl.Flush()
		}
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})

	var bErr, aErr error
	bDone := make(chan struct{})
	go func() {
		_, bErr = cl.Chat(context.Background(), []Message{User("b")}, nil)
		close(bDone)
	}()
	<-bStreamed // B is now blocked, holding its 2-bump estimate un-reconciled

	aDone := make(chan struct{})
	go func() {
		_, aErr = cl.Chat(context.Background(), []Message{User("a")}, nil)
		close(aDone)
	}()
	<-aDone // A has fully completed and reconciled its 100 real tokens

	close(letBFail) // now let B's held attempt fail, retry, and succeed
	<-bDone

	if aErr != nil {
		t.Fatalf("A: Chat failed: %v", aErr)
	}
	if bErr != nil {
		t.Fatalf("B: Chat failed: %v", bErr)
	}
	if _, compl := cl.Usage(); compl != 107 {
		t.Errorf("completion tokens = %d, want 107 (A's 100 + B's 7 — A's contribution must survive B's rollback)", compl)
	}
}

// A per-model idle_timeout_seconds overrides the 90s default.
func TestIdleTimeoutConfigurable(t *testing.T) {
	if c := NewOpenAIClient(config.LLM{IdleTimeoutSeconds: 5}); c.idle != 5*time.Second {
		t.Errorf("idle = %v, want 5s from config", c.idle)
	}
	if c := NewOpenAIClient(config.LLM{}); c.idle != 90*time.Second {
		t.Errorf("idle = %v, want the 90s default", c.idle)
	}
}

// A stalled stream (headers, then silence) must fail fast and be retriable, not
// hang — the "no ping, waits forever" bug.
func TestChatStalledStreamRetriable(t *testing.T) {
	var mu sync.Mutex
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		first := hits == 1
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if first {
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"o"}}]}`+"\n\n") // the reply has started…
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(500 * time.Millisecond) // …then goes silent → watchdog should fire
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})
	cl.idle = 150 * time.Millisecond // room for a slow first chunk: Windows timers tick at ~15ms
	var retried bool
	cl.OnRetry = func(_ int, _ time.Duration, reason string) {
		retried = true
		if !strings.Contains(reason, "stall") {
			t.Errorf("retry reason = %q, want a stall", reason)
		}
	}
	msg, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatalf("Chat should recover after the stall: %v", err)
	}
	if !retried || msg.Content != "ok" {
		t.Errorf("retried=%v content=%q, want recovery after a stall", retried, msg.Content)
	}
}

// compile-time guarantee the client satisfies the interface.
var _ Chatter = (*OpenAIClient)(nil)

// A local server reloading a model wants patience; an endpoint that simply is
// not running wants to fail fast. 0 keeps the built-in default.
func TestRetryAttemptsResolvesTheConfiguredCount(t *testing.T) {
	if got := retryAttempts(0); got != defaultRetryAttempts {
		t.Errorf("retryAttempts(0) = %d, want the built-in %d", got, defaultRetryAttempts)
	}
	if got := retryAttempts(-3); got != defaultRetryAttempts {
		t.Errorf("retryAttempts(-3) = %d, want the built-in", got)
	}
	// 1 means try once and give up — no backoff at all.
	if got := retryAttempts(1); got != 1 {
		t.Errorf("retryAttempts(1) = %d, want 1", got)
	}
	if got := retryAttempts(16); got != 16 {
		t.Errorf("retryAttempts(16) = %d, want 16", got)
	}
}

// A server can report an error inside the stream, as a data chunk, and still
// end with [DONE]. That error decoded into an empty chunk and the partial text
// before it came back as a complete answer (found by review).
func TestParseStreamSurfacesAnErrorChunk(t *testing.T) {
	raw := "data: {\"choices\":[{\"delta\":{\"content\":\"Results: \"}}]}\n" +
		"data: {\"error\":{\"message\":\"generation failed\"}}\n" +
		"data: [DONE]\n"
	cl := NewOpenAIClient(config.LLM{BaseURL: "http://unused", Model: "fake"})
	var n int
	if _, err := cl.parseStream(strings.NewReader(raw), func() {}, nil, 100000, &n, 0); err == nil || !strings.Contains(err.Error(), "generation failed") {
		t.Errorf("err = %v, want the server's error", err)
	}
}

// An unparseable chunk is dropped, and in a turn with tool calls it may have
// carried part of the arguments: the rest can still be valid JSON — shortened
// file content, dispatched as if whole (found by review). Such a turn is an
// error (retried); a plain-text turn stays lenient.
func TestParseStreamRefusesToolCallsAfterADroppedChunk(t *testing.T) {
	tc := func(args string) string {
		b, _ := json.Marshal(args)
		return `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"file","arguments":` + string(b) + `}}]}}]}` + "\n"
	}
	raw := tc(`{"action":"write","params":{"path":"a.txt","content":"`) + "data: {not json\n" + tc(`end"}}`) + "data: [DONE]\n"
	cl := NewOpenAIClient(config.LLM{BaseURL: "http://unused", Model: "fake"})
	var n int
	if _, err := cl.parseStream(strings.NewReader(raw), func() {}, nil, 100000, &n, 0); err == nil {
		t.Error("a tool call assembled around a dropped chunk was returned as whole")
	}
	text := "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\ndata: {not json\ndata: [DONE]\n"
	if m, err := cl.parseStream(strings.NewReader(text), func() {}, nil, 100000, &n, 0); err != nil || m.Content != "hello" {
		t.Errorf("a plain-text turn with a dropped chunk: %q, %v", m.Content, err)
	}
}

// A local server reads a long prompt for minutes before its first token, and
// says so with SSE comments (": keepalive"). Before the first token those keep
// the request alive; after it, only tokens do — a wedged generation that
// heartbeats must still be cut off.
func TestParseStreamKeepaliveCountsOnlyBeforeTheFirstToken(t *testing.T) {
	cl := NewOpenAIClient(config.LLM{Model: "x"})
	ticks, alive := 0, 0
	sse := ": keepalive\n\n: keepalive\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		": keepalive\n\n" +
		"data: [DONE]\n\n"
	if _, err := cl.parseStream(strings.NewReader(sse), func() { ticks++ }, func() { alive++ }, 0, new(int), 0); err != nil {
		t.Fatal(err)
	}
	if alive != 2 || ticks != 1 {
		t.Errorf("alive = %d, ticks = %d; want the 2 keepalives before the token to count, the one after not, and 1 token", alive, ticks)
	}
}

// End to end: a server that only sends keep-alives for longer than the idle
// window before its first token still gets its answer read — once, with no
// retry restarting the prompt from scratch.
func TestALongPrefillWithKeepalivesIsNotCutOff(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for i := 0; i < 6; i++ { // 3s of prefill against a 1s idle window
			io.WriteString(w, ": keepalive\n\n")
			f.Flush()
			time.Sleep(500 * time.Millisecond)
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test", IdleTimeoutSeconds: 1, RetryAttempts: 1})
	m, err := c.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil || m.Content != "done" {
		t.Fatalf("got %q, %v; want the answer after the long prefill", m.Content, err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d requests, want 1 — a retry restarts the prefill", n)
	}
}

// SetTuning changes what the next request is sent with, on the same client.
func TestSetTuningAppliesToTheNextRequest(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "m", Temperature: 0.2})
	c.SetTuning(config.LLM{Temperature: 0.7, MaxOutputTokens: 500, Extra: map[string]any{"reasoning_effort": "low"}})
	if _, err := c.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	if body["temperature"] != 0.7 || body["max_tokens"] != float64(500) || body["reasoning_effort"] != "low" {
		t.Fatalf("request body %v", body)
	}
}

// A server that takes longer than the idle window to say anything — a small
// model reading a long prompt — must not be cut off at the same point on every
// retry. Reported live: four retries, each waiting the same 90s, each ending
// the same way. Here every request needs ~70ms of silence; the window starts at
// 40ms, so the first try times out and the second, given 80ms, gets through.
func TestChatWaitsLongerAfterASilentTry(t *testing.T) {
	var reqs int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // the model list: none here
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&reqs, 1)
		select {
		case <-time.After(150 * time.Millisecond): // between one wait and two
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"done"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake", RetryAttempts: 3})
	cl.idle = 100 * time.Millisecond // wide margins: Windows timers tick at ~15ms
	var said []string
	cl.OnRetry = func(_ int, _ time.Duration, why string) { said = append(said, why) }
	m, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil {
		t.Fatalf("Chat: %v (retries said %q)", err, said)
	}
	if m.Content != "done" {
		t.Errorf("content = %q, want done", m.Content)
	}
	if n := atomic.LoadInt32(&reqs); n != 2 {
		t.Errorf("requests = %d, want 2: one cut off, one given a longer wait", n)
	}
	if len(said) != 1 || !strings.Contains(said[0], "next try waits up to 200ms") {
		t.Errorf("retry note = %q, want it to say the next try waits longer", said)
	}
	if got := cl.waitIdle(); got != 200*time.Millisecond {
		t.Errorf("wait after success = %v, want it kept at 200ms for the next, longer prompt", got)
	}
}

// The wait grows to four times the setting and no further.
func TestWaitIdleStopsGrowing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // the model list: none here
			http.NotFound(w, r)
			return
		}
		select { // never answers in time
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer srv.Close()

	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake", RetryAttempts: 4})
	cl.idle = 10 * time.Millisecond
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err == nil {
		t.Fatal("Chat against a server that never answers should fail")
	}
	if got := cl.waitIdle(); got != 40*time.Millisecond {
		t.Errorf("wait = %v, want 40ms (4× the setting, no more)", got)
	}
}

// Every bound on a quiet server follows the longer wait, not only the watchdog:
// the connection's own read deadline would otherwise cut a longer try off at
// the configured window, and so would the transport's header timeout.
func TestTheLongerWaitReachesTheConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			defer c.Close()
			time.Sleep(time.Second)
		}
	}()
	cl := NewOpenAIClient(config.LLM{IdleTimeoutSeconds: 10})
	tr := cl.hc.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout < cl.idle<<maxSlower {
		t.Errorf("header timeout %v would cut off a try given up to %v", tr.ResponseHeaderTimeout, cl.idle<<maxSlower)
	}
	conn, err := tr.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	dc := conn.(*deadlineConn)
	cl.slower.Store(1)
	if got := dc.idle(); got != 20*time.Second {
		t.Errorf("the connection's read deadline = %v after one silent try, want 20s", got)
	}
}

func TestReadTimedOut(t *testing.T) {
	if !readTimedOut(&url.Error{Op: "Post", URL: "x", Err: fmt.Errorf("read: %w", os.ErrDeadlineExceeded)}) {
		t.Error("a read deadline is the server going quiet")
	}
	if readTimedOut(&url.Error{Op: "Post", URL: "x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}}) {
		t.Error("a dial that timed out is not a quiet server")
	}
	if !readTimedOut(&url.Error{Op: "Post", URL: "x", Err: &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}}) {
		t.Error("a read that timed out is")
	}
}

// A stream that started and then went quiet is not a slow server: the wait
// does not grow for it.
func TestAStalledStreamDoesNotGrowTheWait(t *testing.T) {
	var reqs int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"he"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		if atomic.AddInt32(&reqs, 1) == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			return
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"llo"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake", RetryAttempts: 3})
	cl.idle = 40 * time.Millisecond
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := cl.waitIdle(); got != 40*time.Millisecond {
		t.Errorf("wait after a stalled stream = %v, want the setting", got)
	}
}

// A gateway that sends its headers at once and nothing until the model starts
// is still reading the prompt: that silence grows the wait like no response.
func TestHeadersThenSilenceGrowsTheWait(t *testing.T) {
	var reqs int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&reqs, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(70 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"done"}}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake", RetryAttempts: 3})
	cl.idle = 40 * time.Millisecond
	m, err := cl.Chat(context.Background(), []Message{User("hi")}, nil)
	if err != nil || m.Content != "done" {
		t.Fatalf("Chat = %q, %v", m.Content, err)
	}
	if n := atomic.LoadInt32(&reqs); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

// What the program keeps about a turn is never sent, in either wire format.
func TestTheRecordIsNeverSent(t *testing.T) {
	for _, wire := range []config.WireAPI{"chat", "responses"} {
		var body string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
			http.Error(w, "no", http.StatusBadRequest)
		}))
		cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake", WireAPI: wire, RetryAttempts: 1})
		cl.Chat(context.Background(), []Message{User("hi"), {Role: "assistant", Content: "done", Record: "SECRET-RECORD"}, User("next")}, nil)
		srv.Close()
		if body == "" || strings.Contains(body, "SECRET-RECORD") {
			t.Errorf("%s: request body %q, want it sent without the record", wire, body)
		}
	}
}

// With no retry left, the wait still grows for the next request: the next turn
// would be cut off the same way.
func TestTheWaitGrowsWithoutARetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer srv.Close()
	cl := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake", RetryAttempts: 1})
	cl.idle = 20 * time.Millisecond
	if _, err := cl.Chat(context.Background(), []Message{User("hi")}, nil); err == nil {
		t.Fatal("want the one try to time out")
	}
	if got := cl.waitIdle(); got != 40*time.Millisecond {
		t.Errorf("wait for the next request = %v, want 40ms", got)
	}
}

// streamPhraseCheck feeds s to checkPhraseRepeat the way the stream does, a
// few bytes at a time, and returns the first error.
func streamPhraseCheck(s string) error {
	for n := 7; ; n += 7 {
		if n > len(s) {
			n = len(s)
		}
		if err := checkPhraseRepeat(s[:n]); err != nil {
			return err
		}
		if n == len(s) {
			return nil
		}
	}
}

// Reported live: a JSON array with one record per question, where only a
// short id changes between records, tripped the phrase check — an 80-byte
// stretch between two ids matched the record before it — and the run ended
// as "stuck repeating the same phrase". A list of records is not a loop.
func TestPhraseRepeatSparesRecordLists(t *testing.T) {
	var long, short strings.Builder
	long.WriteString("[\n")
	short.WriteString("[\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&long, `  {"id": "topic-item-%03d", "answer": ["a"], "confidence": "high", "issue": ""},`+"\n", i)
		fmt.Fprintf(&short, `  {"id": "x%d", "answer": ["a"], "confidence": "high", "issue": ""},`+"\n", i)
	}
	for name, s := range map[string]string{"long ids": long.String(), "short ids": short.String()} {
		if err := streamPhraseCheck(s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The loops the check exists for are still caught: a sentence written back to
// back, and a record repeated whole.
func TestPhraseRepeatStillCatchesLoops(t *testing.T) {
	sentence := "We decided to use Q-Learning (Reinforcement Learning) instead of a simple Perceptron because the agent must learn from delayed rewards. "
	record := `  {"id": "topic-item-007", "answer": ["a"], "confidence": "high", "issue": ""},` + "\n"
	// Shorter than the 80-byte match: its period is caught as two records.
	short := `  {"id": "x7", "answer": ["a"], "confidence": "high", "issue": ""},` + "\n"
	for name, s := range map[string]string{
		"sentence":     "Plan:\n" + strings.Repeat(sentence, 3),
		"record":       "[\n" + strings.Repeat(record, 3),
		"short record": "[\n" + strings.Repeat(short, 5),
	} {
		var pe *phraseRepeatError
		if err := streamPhraseCheck(s); !errors.As(err, &pe) {
			t.Errorf("%s: err = %v, want a phraseRepeatError", name, err)
		}
	}
}

// A reply stopped for repeating itself comes back with the text written before
// the cut, so a caller with nothing else can still hand it over.
func TestChatReturnsTheCutText(t *testing.T) {
	sentence := `The user wants to build a "hero's path" simulation in Go with visible learning/weights. `
	chunks := []string{fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, "Answer: ")}
	for i := 0; i < 6; i++ {
		chunks = append(chunks, fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, sentence))
	}
	cl := NewOpenAIClient(config.LLM{BaseURL: sseServer(t, chunks...), Model: "fake"})
	msg, err := cl.Chat(context.Background(), []Message{User("go")}, nil)
	if !IsDegenerateOutput(err) {
		t.Fatalf("err = %v, want a collapse", err)
	}
	if !strings.HasPrefix(msg.Content, "Answer: "+sentence) {
		t.Errorf("content = %q, want the text before the cut", msg.Content)
	}
}

// The cut text is cleaned like a whole reply: leaked channel tokens don't
// reach the terminal through a printed partial answer.
func TestCutTextDropsChannelTokens(t *testing.T) {
	s := &streamText{}
	s.content.WriteString("<|channel|>final<|message|>[1, 2")
	if got := s.cut().Content; got != stripChannelTokens("<|channel|>final<|message|>[1, 2") || strings.Contains(got, "<|") {
		t.Errorf("cut = %q", got)
	}
}
