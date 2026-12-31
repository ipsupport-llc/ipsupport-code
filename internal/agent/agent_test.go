package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipsupport-llc/ipsupport-code/internal/knowledge"
	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
)

// scriptLLM returns a fixed sequence of replies and records the last messages
// it was given.
type scriptLLM struct {
	replies  []llm.Message
	i        int
	lastMsgs []llm.Message
}

func (s *scriptLLM) Chat(_ context.Context, msgs []llm.Message, _ []map[string]any) (llm.Message, error) {
	s.lastMsgs = msgs
	if s.i >= len(s.replies) {
		return llm.Message{Role: "assistant", Content: "(no more replies)"}, nil
	}
	m := s.replies[s.i]
	s.i++
	return m, nil
}

func toolCallReply(id, name, args string) llm.Message {
	return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Name: name, Arguments: args}}}
}

func toolObservation(msgs []llm.Message) []llm.Message {
	var out []llm.Message
	for _, m := range msgs {
		if m.Role == "tool" {
			out = append(out, m)
		}
	}
	return out
}

func TestRunFiresToolThenFinal(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`),
		{Role: "assistant", Content: "the answer is 4"},
	}}
	a := New(fake, reg, nil, nil, "", 5)

	tr, err := a.Run(context.Background(), "what is 2+2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tr.Final != "the answer is 4" {
		t.Errorf("final = %q", tr.Final)
	}
	if tr.Steps != 2 {
		t.Errorf("steps = %d, want 2", tr.Steps)
	}
	obs := toolObservation(tr.Messages)
	if len(obs) != 1 || !strings.Contains(obs[0].Content, "4") {
		t.Errorf("tool observation = %+v, want result containing 4", obs)
	}
}

// The "model turn" debug log is the main tool for diagnosing a degenerate
// empty reply (empty content, no tool calls, no clue why) — it must actually
// show the model's own reasoning text, the server's stated finish_reason, and
// the current context fullness, not just the (possibly blank) final content.
func TestModelTurnDebugLogIncludesReasoningFinishReasonAndContext(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "", Reasoning: "thinking it over", FinishReason: "stop"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	if _, err := a.Run(context.Background(), "do something"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	logged := buf.String()
	if !strings.Contains(logged, `reasoning="thinking it over"`) {
		t.Errorf("debug log missing the model's reasoning text, got: %s", logged)
	}
	if !strings.Contains(logged, "finish_reason=stop") {
		t.Errorf("debug log missing finish_reason, got: %s", logged)
	}
	if !strings.Contains(logged, "context_tokens=") {
		t.Errorf("debug log missing context_tokens, got: %s", logged)
	}
}

func TestRunInjectsPitfall(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{
		Domain: "calc", ErrorPattern: "unknown function",
		Context: "using calc", ProvenFix: "only use whitelisted functions",
	})
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"foo(2)"}}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, reg, kb, nil, "", 5)

	tr, _ := a.Run(context.Background(), "compute foo(2)")
	if got := toolObservation(tr.Messages); len(got) == 0 ||
		!strings.Contains(got[0].Content, "only use whitelisted functions") {
		t.Errorf("pitfall hint not injected: %+v", got)
	}
}

// trimIfNearWindow must never touch the system prompt, the original goal, or
// assistant text — only large, OLD tool-result content — and must never touch
// the most recent trimKeepRecent messages regardless of size, since the model
// is actively working with those right now.
func TestTrimIfNearWindowProtectsRecentAndNonToolMessages(t *testing.T) {
	big := strings.Repeat("x", trimMinResultSize*4)
	msgs := []llm.Message{
		{Role: "system", Content: big},          // never touched
		{Role: "user", Content: "do the thing"}, // never touched
		{Role: "assistant", Content: big},       // never touched — not a tool result
		{Role: "tool", Content: big},            // old + big + tool → eligible
		{Role: "tool", Content: "tiny"},         // too small to bother trimming
		{Role: "assistant", Content: ""},        // recent — protected regardless
		{Role: "tool", Content: big},            // recent — protected regardless
		{Role: "assistant", Content: ""},        // recent
		{Role: "tool", Content: big},            // recent
		{Role: "assistant", Content: ""},        // recent
		{Role: "tool", Content: big},            // recent (index 10, within last 6 of 11)
	}
	// Small enough to force trimming, but not so extreme that the main pass
	// alone can't get under budget — that "protected zone still doesn't fit"
	// case is the overflow-fallback pass's job, covered separately by
	// TestTrimIfNearWindowOverflowFallback (which does reach into this zone).
	freed := trimIfNearWindow(msgs, 3500, 0, 0)
	if freed <= 0 {
		t.Fatal("expected trimIfNearWindow to free something")
	}
	if msgs[0].Content != big {
		t.Error("system prompt must never be trimmed")
	}
	if msgs[1].Content != "do the thing" {
		t.Error("the user goal must never be trimmed")
	}
	if msgs[2].Content != big {
		t.Error("assistant text must never be trimmed")
	}
	if msgs[3].Content == big {
		t.Error("the old, large, eligible tool result should have been trimmed")
	}
	if msgs[4].Content != "tiny" {
		t.Error("a tool result under trimMinResultSize must be left alone")
	}
	for i := 6; i <= 10; i += 2 { // the recent tool messages (protected zone)
		if msgs[i].Content != big {
			t.Errorf("recent tool message at index %d must be protected, got %q", i, msgs[i].Content)
		}
	}
}

// Below inTaskTrimRatio of the window, trimIfNearWindow must be a no-op —
// it's a rare backstop, not everyday routine.
func TestTrimIfNearWindowNoopWhenUnderThreshold(t *testing.T) {
	msgs := []llm.Message{
		{Role: "system", Content: "short"},
		{Role: "tool", Content: strings.Repeat("x", trimMinResultSize*2)},
	}
	before := append([]llm.Message(nil), msgs...)
	if freed := trimIfNearWindow(msgs, 1_000_000, 0, 0); freed != 0 {
		t.Errorf("freed = %d, want 0 (well under threshold)", freed)
	}
	for i := range msgs {
		if msgs[i].Content != before[i].Content {
			t.Errorf("message %d changed when nothing should have been trimmed", i)
		}
	}
}

// A single task with many large tool results must actually complete (not
// error or hang) even when its own tool-call trail alone would organically
// exceed a small context window — and the request sent for the FINAL turn
// must show early results trimmed, proving the mid-task mechanism actually
// engaged during a real Run(), not just in isolation.
func TestRunTrimsOldLargeToolResultsMidTask(t *testing.T) {
	blobSize := trimMinResultSize * 6
	bigBlob := func(ctx context.Context, a tool.Args) tool.Result { return tool.Ok(strings.Repeat("x", blobSize)) }
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "big", Summary: "test-only: returns a large fixed blob",
		Actions: []tool.Action{{Name: "get", Run: bigBlob}},
	}))

	const rounds = 8
	var replies []llm.Message
	for i := 0; i < rounds; i++ {
		// Each call's params differ (n=i) so the loop-detector's "repeating the
		// exact same call" check doesn't trip — this test is isolating the
		// context-window trim mechanism, not the (separate, already-correct)
		// stuck-loop nudge.
		args := fmt.Sprintf(`{"action":"get","params":{"n":%d}}`, i)
		replies = append(replies, toolCallReply(fmt.Sprintf("c%d", i), "big", args))
	}
	replies = append(replies, llm.Message{Role: "assistant", Content: "done"})
	fake := &scriptLLM{replies: replies}

	a := New(fake, reg, nil, nil, "", rounds+2)
	a.SetContextWindow(1000) // tiny relative to rounds*blobSize of raw tool output

	tr, err := a.Run(context.Background(), "fetch the big thing repeatedly")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tr.Final != "done" {
		t.Fatalf("final = %q, the task must still complete cleanly", tr.Final)
	}

	trimmedCount := 0
	for _, m := range fake.lastMsgs {
		if m.Role == "tool" && strings.Contains(m.Content, "trimmed") {
			trimmedCount++
		}
	}
	if trimmedCount == 0 {
		t.Error("expected at least one early tool result to have been trimmed by the time of the final request")
	}
}

// windowFinder is a client that found its model's window itself, before the
// first request — the only window a run has when the key comes from a command.
type windowFinder struct {
	*scriptLLM
	window int
}

func (w windowFinder) FoundWindow() int { return w.window }

// With no window set on the agent, a run trims against the one its client
// found: a run that started before any probe could read the window still
// keeps its own trail inside it.
func TestRunTrimsAgainstTheClientsFoundWindow(t *testing.T) {
	blobSize := trimMinResultSize * 6
	bigBlob := func(ctx context.Context, a tool.Args) tool.Result { return tool.Ok(strings.Repeat("x", blobSize)) }
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "big", Summary: "test-only: returns a large fixed blob",
		Actions: []tool.Action{{Name: "get", Run: bigBlob}},
	}))
	const rounds = 8
	var replies []llm.Message
	for i := 0; i < rounds; i++ {
		replies = append(replies, toolCallReply(fmt.Sprintf("c%d", i), "big", fmt.Sprintf(`{"action":"get","params":{"n":%d}}`, i)))
	}
	replies = append(replies, llm.Message{Role: "assistant", Content: "done"})
	fake := &scriptLLM{replies: replies}

	a := New(windowFinder{fake, 1000}, reg, nil, nil, "", rounds+2) // no SetContextWindow
	if _, err := a.Run(context.Background(), "fetch the big thing repeatedly"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	trimmed := 0
	for _, m := range fake.lastMsgs {
		if m.Role == "tool" && strings.Contains(m.Content, "trimmed") {
			trimmed++
		}
	}
	if trimmed == 0 {
		t.Error("nothing trimmed: the client's found window was not used")
	}
}

// Bug repro: a tool call's Arguments (e.g. a file.write's large embedded
// "content" param) gets resent verbatim on every subsequent request — see
// client.go's toWire(), which copies ToolCall.Arguments into the wire
// message's Function.Arguments — so estimateMsgTokens must count it, not
// just m.Content, or a huge write/edit/run payload is an invisible blind spot.
func TestEstimateMsgTokensCountsToolCallArguments(t *testing.T) {
	bigArgs := fmt.Sprintf(`{"action":"write","params":{"path":"f.txt","content":%q}}`, strings.Repeat("x", 50_000))
	msgs := []llm.Message{
		{Role: "user", Content: "write a big file"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "file", Arguments: bigArgs}}},
	}
	want := (len("write a big file") + len(bigArgs)) / 4
	if got := estimateMsgTokens(msgs); got != want {
		t.Errorf("estimateMsgTokens = %d, want %d — must count ToolCalls[].Arguments as well as Content", got, want)
	}
}

// Bug repro: when len(msgs) <= trimKeepRecent, protectFrom <= 0 and the main
// pass trims nothing at all — so a handful of "recent" messages that alone
// exceed the whole context window (e.g. a single large file.read result, no
// bigger than the file tool's own maxReadBytes cap) go completely unaddressed.
// The overflow-fallback pass must still make progress here, sparing only the
// single most recent message.
func TestTrimIfNearWindowOverflowFallback(t *testing.T) {
	huge := strings.Repeat("x", 200_000) // matches the file tool's maxReadBytes cap
	msgs := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "do the thing"},
		{Role: "assistant", Content: ""},
		{Role: "tool", Content: huge}, // oversized but "recent" — index 3
		{Role: "assistant", Content: ""},
		{Role: "tool", Content: "small final result"}, // the single most recent message
	}
	contextWindow := 8192
	if protectFrom := len(msgs) - trimKeepRecent; protectFrom > 0 {
		t.Fatalf("test setup: expected len(msgs) <= trimKeepRecent so the main pass is a no-op (protectFrom=%d)", protectFrom)
	}

	freed := trimIfNearWindow(msgs, contextWindow, 0, 0)
	if freed <= 0 {
		t.Fatal("expected the overflow fallback to free something")
	}
	if msgs[3].Content == huge {
		t.Error("the oversized 'recent' tool result must be trimmed by the overflow fallback")
	}
	if msgs[5].Content != "small final result" {
		t.Error("the single most recent message must still be spared")
	}
	if limit := int(float64(contextWindow) * inTaskTrimRatio); estimateMsgTokens(msgs) >= limit {
		t.Errorf("estimate still over limit after overflow fallback: %d >= %d", estimateMsgTokens(msgs), limit)
	}
}

// One result bigger than the whole window, arriving as the newest message: both
// passes spare the newest message, so nothing was freed and the request went out
// over the window. It is cut from the middle instead — not replaced with a
// "re-run the call" placeholder, which would send the model to fetch it again.
func TestTrimIfNearWindowCutsAnOversizedNewestResult(t *testing.T) {
	page := "HEAD-OF-PAGE " + strings.Repeat("x", 60_000) + " END-OF-PAGE"
	msgs := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "read the page"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "w", Name: "web", Arguments: `{"action":"fetch"}`}}},
		{Role: "tool", Content: page},
	}
	contextWindow := 8192
	if freed := trimIfNearWindow(msgs, contextWindow, 0, 0); freed <= 0 {
		t.Fatal("nothing was freed — the request goes out over the window")
	}
	got := msgs[3].Content
	if limit := int(float64(contextWindow) * inTaskTrimRatio); estimateMsgTokens(msgs) >= limit {
		t.Errorf("estimate still over limit: %d >= %d", estimateMsgTokens(msgs), limit)
	}
	if !strings.HasPrefix(got, "HEAD-OF-PAGE") || !strings.HasSuffix(got, "END-OF-PAGE") {
		t.Error("the cut lost the head or the tail of the result")
	}
	if strings.Contains(got, "re-run the call") {
		t.Error("the newest result was replaced with a re-run placeholder — the model would fetch it again")
	}

	// When the rest of the request already fills the window, a small result is
	// left alone: cutting it could only make it longer.
	small := strings.Repeat("y", 520)
	msgs = []llm.Message{
		{Role: "system", Content: strings.Repeat("s", 40_000)},
		{Role: "tool", Content: small},
	}
	trimIfNearWindow(msgs, contextWindow, 0, 0)
	if len(msgs[1].Content) > len(small) {
		t.Errorf("a %d-byte result grew to %d bytes", len(small), len(msgs[1].Content))
	}
}

// Bug repro: trimIfNearWindow's placeholder must preserve enough of a FAILED
// run result's content that runFailureReason — which actionsDigest (called by
// remember() at the end of Run(), to build the durable cross-task digest)
// uses to find the "— FAILED: ..." tag — still finds the failure after the
// trim. The placeholder alone has no "\n" at all, so runFailureReason's
// strings.Cut(content, "\n") failed and it silently returned "".
func TestTrimIfNearWindowPreservesFailureSignal(t *testing.T) {
	body := "go: cannot find module providing package foo\n" + strings.Repeat("more build output\n", 40)
	failContent := "exit 1\n" + body
	if len(failContent) < trimMinResultSize {
		t.Fatalf("test setup: failContent too small to be trim-eligible (%d bytes)", len(failContent))
	}
	msgs := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "fix the build"},
		toolCallReply("c0", "run", `{"action":"shell","params":{"command":"go test ./..."}}`),
		{Role: "tool", Content: failContent}, // old, big, FAILED — index 3, eligible for trimming
	}
	// Pad with enough small recent turns to push the failing pair (indices 2,3)
	// outside the protected trimKeepRecent window — 16 messages total, matching
	// the confirmed repro.
	for i := 0; i < trimKeepRecent; i++ {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: fmt.Sprintf("thinking %d", i)})
		msgs = append(msgs, llm.Message{Role: "tool", Content: "ok"})
	}
	if protectFrom := len(msgs) - trimKeepRecent; protectFrom <= 3 {
		t.Fatalf("test setup: the failing result at index 3 must be outside the protected zone (protectFrom=%d)", protectFrom)
	}

	freed := trimIfNearWindow(msgs, 10, 0, 0) // tiny window forces trimming
	if freed <= 0 {
		t.Fatal("test setup: expected trimIfNearWindow to trim something")
	}
	if !strings.Contains(msgs[3].Content, "trimmed") {
		t.Fatalf("test setup: expected the old failing result at index 3 to have been trimmed, got %q", msgs[3].Content)
	}

	digest := actionsDigest(msgs, nil)
	if !strings.Contains(digest, "FAILED") {
		t.Errorf("digest lost the FAILED marker after mid-task trim: %q", digest)
	}
}

func TestHintsRequireErrorPatternMatch(t *testing.T) {
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{
		Domain: "file", ErrorPattern: "missing required param(s): path",
		Context: "file: edit", ProvenFix: "include the path param",
	})
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewCalc()), kb, nil, "", 5)

	// An unrelated error (e.g. "no action") must NOT surface the path pitfall.
	if h := a.hints("file", "", `file: no action given — set "action" to one of: read, write`); h != "" {
		t.Errorf("irrelevant hint injected: %q", h)
	}
	// The same error recurring, for the SAME action it was learned on, does.
	if h := a.hints("file", "edit", "edit failed: missing required param(s): path"); !strings.Contains(h, "include the path param") {
		t.Errorf("relevant hint not injected: %q", h)
	}
}

// A dead-end lesson (knowledge.KindAvoid) records an approach that kept failing
// to the end of the run. Introducing it as "this worked" would hand the model the
// exact behaviour the lesson exists to stop — and the model is reading this
// precisely when it's already stuck and least able to tell good advice from bad.
func TestHintsDoNotPresentADeadEndAsSomethingThatWorked(t *testing.T) {
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{
		Domain: "file", Kind: knowledge.KindAvoid, ErrorPattern: "you gave {}",
		Context: "file: write", ProvenFix: "send params as a JSON object, never a JSON-encoded string",
	})
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewFile(nil, nil, nil)), kb, nil, "", 5)

	h := a.hints("file", "write", "missing required param(s): path — file.write needs {path}; you gave {}")
	if h == "" {
		t.Fatal("dead-end lesson not surfaced at all")
	}
	if strings.Contains(h, "this worked") {
		t.Errorf("a dead end was introduced as a fix that worked: %q", h)
	}
	if !strings.Contains(h, "did NOT work") || !strings.Contains(h, "send params as a JSON object") {
		t.Errorf("hint = %q, want it to say the approach failed and give the alternative", h)
	}
}

// A lesson stored before Kind existed has Kind == "" and must keep the original
// "this worked" wording — the field is additive, not a reinterpretation of every
// lesson already on disk.
func TestHintsKeepTheOriginalWordingForAFixThatWorked(t *testing.T) {
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{
		Domain: "file", ErrorPattern: "missing required param(s): path",
		Context: "file: edit", ProvenFix: "include the path param",
	})
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewFile(nil, nil, nil)), kb, nil, "", 5)

	if h := a.hints("file", "edit", "missing required param(s): path"); !strings.Contains(h, "this worked: include the path param") {
		t.Errorf("hint = %q, want the original fix wording", h)
	}
}

// A domain often reuses the exact same generic validation text across
// different actions (file's "missing required param(s): path" fires for
// write, edit, AND append alike) — a lesson learned on one action must not
// surface as guidance for a different action's identical error, or it
// actively misleads (e.g. pointing a failed "write" at edit's find/replace
// params, which don't exist on write).
func TestHintsDontCrossActionsWithSharedErrorText(t *testing.T) {
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{
		Domain: "file", ErrorPattern: "missing required param(s): path",
		Context: "file: edit", ProvenFix: "include the path param in the edit action",
	})
	reg := tool.NewRegistry(tool.NewFile(nil, nil, nil))
	a := New(&scriptLLM{}, reg, kb, nil, "", 5)

	// A write hitting the identical generic error must NOT get the edit-specific hint.
	if h := a.hints("file", "write", "missing required param(s): path"); h != "" {
		t.Errorf("edit's hint leaked into a write failure: %q", h)
	}
	// The same lesson, for the action it was actually learned on, still fires.
	if h := a.hints("file", "edit", "missing required param(s): path"); !strings.Contains(h, "include the path param in the edit action") {
		t.Errorf("hint not shown for its own action: %q", h)
	}
}

// A pitfall keyed on a bare "exit N" pattern (the run tool's own generic
// wrapper prefix on every failed command) must never surface as a hint — it
// "matches" (and misleads on) any unrelated failure. Live case that surfaced
// this: a stale KB entry learned from a python dependency error kept showing
// up on an unrelated "go.mod already exists" failure.
func TestHintsNeverSurfacesGenericExitCodePattern(t *testing.T) {
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{
		Domain: "run", ErrorPattern: "exit 1",
		Context: "a python module missing a dependency", ProvenFix: "install the required system library",
	})
	reg := tool.NewRegistry(tool.NewCalc())
	a := New(&scriptLLM{}, reg, kb, nil, "", 5)

	if h := a.hints("run", "shell", "exit 1\ngo: /Users/roman220/rl_hero_go/go.mod already exists"); h != "" {
		t.Errorf("generic exit-code pitfall leaked into an unrelated go.mod failure: %q", h)
	}
}

// SetMaxHistory overrides the default trim cap (16) — memory "raw" callers
// raise it a lot so the FIFO cut, which breaks a local server's KV-cache
// prefix just like a summary compact does, stays a rare backstop instead of
// firing on every turn.
func TestSetMaxHistoryOverridesTrimCap(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "answer 1"},
		{Role: "assistant", Content: "answer 2"},
		{Role: "assistant", Content: "answer 3"},
		{Role: "assistant", Content: "answer 4"},
		{Role: "assistant", Content: "answer 5"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetMaxHistory(4) // 2 turns' worth (goal + final each)
	if a.MaxHistory() != 4 {
		t.Fatalf("MaxHistory() = %d, want 4", a.MaxHistory())
	}

	for i := range fake.replies {
		if _, err := a.Run(context.Background(), fake.replies[i].Content+" goal"); err != nil {
			t.Fatal(err)
		}
	}
	if a.SessionLen() != 4 {
		t.Errorf("SessionLen = %d, want 4 (cap enforced at the overridden value, not the default 16)", a.SessionLen())
	}
}

// remember()'s routine FIFO trim must count every message it drops into
// FrontTrimCount, but — unlike Reset/SetHistory/Compact — must NOT bump
// HistoryGen: a routine trim only shifts a prefix, it doesn't replace history
// wholesale, so a checkpoint indexing into it should be remappable (see
// cmd/agent's checkpointValid/effectiveHistLen) instead of invalidated
// outright.
func TestFrontTrimCountTracksRoutineTrimNotHistoryGen(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "answer 1"},
		{Role: "assistant", Content: "answer 2"},
		{Role: "assistant", Content: "answer 3"},
		{Role: "assistant", Content: "answer 4"},
		{Role: "assistant", Content: "answer 5"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetMaxHistory(4) // 2 turns' worth (goal + final each)
	startGen := a.HistoryGen()

	if a.FrontTrimCount() != 0 {
		t.Fatalf("FrontTrimCount() = %d before any trim, want 0", a.FrontTrimCount())
	}
	for i := range fake.replies {
		if _, err := a.Run(context.Background(), fake.replies[i].Content+" goal"); err != nil {
			t.Fatal(err)
		}
	}
	// Runs 1-2 fill the cap exactly (no trim); runs 3-5 each push 2 over the
	// cap and trim exactly 2 back off — 3 trims × 2 dropped = 6.
	if got := a.FrontTrimCount(); got != 6 {
		t.Errorf("FrontTrimCount() = %d after 5 runs at maxHistory=4, want 6", got)
	}
	if got := a.HistoryGen(); got != startGen {
		t.Errorf("HistoryGen() = %d after routine trims only, want unchanged at %d — routine trims must "+
			"not be conflated with a genuine reshape (Reset/SetHistory/Compact)", got, startGen)
	}
}

func TestSessionMemoryCarriesAcrossRuns(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "the answer is 4"},   // run 1 final
		{Role: "assistant", Content: "we computed 2+2=4"}, // run 2 final
	}}
	a := New(fake, reg, nil, nil, "", 5)

	if _, err := a.Run(context.Background(), "what is 2+2"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), "what did we just do?"); err != nil {
		t.Fatal(err)
	}

	// The second Run's prompt must contain the first goal AND its answer.
	var sawGoal, sawAnswer bool
	for _, m := range fake.lastMsgs {
		if strings.Contains(m.Content, "what is 2+2") {
			sawGoal = true
		}
		if strings.Contains(m.Content, "the answer is 4") {
			sawAnswer = true
		}
	}
	if !sawGoal || !sawAnswer {
		t.Errorf("session memory missing in 2nd run: goal=%v answer=%v msgs=%+v", sawGoal, sawAnswer, fake.lastMsgs)
	}

	a.Reset()
	if a.SessionLen() != 0 {
		t.Errorf("after Reset SessionLen = %d, want 0", a.SessionLen())
	}
}

func TestActionsDigest(t *testing.T) {
	msgs := []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"world.go","content":"package main"}}`),
		{Role: "tool", Content: "ok"},
		toolCallReply("c2", "file", `{"action":"read","params":{"path":"world.go"}}`), // read-only — must be skipped
		{Role: "tool", Content: "package main"},
		toolCallReply("c3", "run", `{"action":"shell","params":{"command":"go build ./..."}}`),
		{Role: "tool", Content: "ok"},
	}
	got := actionsDigest(msgs, nil)
	if strings.Count(got, "world.go") != 1 {
		t.Errorf("digest should list the written file exactly once (read must be skipped): %q", got)
	}
	if !strings.Contains(got, "go build ./...") {
		t.Errorf("digest missing the command run: %q", got)
	}
	if got := actionsDigest([]llm.Message{{Role: "assistant", Content: "just talk, no tools"}}, nil); got != "" {
		t.Errorf("no mutating tool calls → want empty digest, got %q", got)
	}
}

// A digest that only says a command was "run" — never that it failed, or why
// — gives the NEXT task no signal to avoid blindly repeating it; that's
// exactly what let a stuck-loop task's failure repeat itself one task later
// (live case: "go mod init" kept re-running across tasks because nothing ever
// told the model "go.mod already exists").
func TestActionsDigestIncludesFailureReason(t *testing.T) {
	msgs := []llm.Message{
		toolCallReply("c1", "run", `{"action":"shell","params":{"command":"go mod init rl_hero_go"}}`),
		llm.ToolResult("c1", "run", "exit 1\ngo: /Users/roman220/rl_hero_go/go.mod already exists"),
		toolCallReply("c2", "run", `{"action":"shell","params":{"command":"go build ./..."}}`),
		llm.ToolResult("c2", "run", "exit 0\nbuild ok"),
	}
	got := actionsDigest(msgs, nil)
	if !strings.Contains(got, "go mod init rl_hero_go") || !strings.Contains(got, "FAILED") || !strings.Contains(got, "go.mod already exists") {
		t.Errorf("digest missing the failure reason for the failed command: %q", got)
	}
	if strings.Contains(got, "go build ./... — FAILED") {
		t.Errorf("a SUCCESSFUL command must not be tagged as failed: %q", got)
	}
}

// Caught live: the FAILED tag showed up on some retries of the exact same
// failure but not others. Root cause — a weak local model's OpenAI-compat
// endpoint often leaves ToolCall.ID empty, or reuses the same one across
// calls in a batch; the original ID-based result lookup silently found
// nothing (or the wrong result) whenever that happened. Correlation must work
// by POSITION — the message right after an assistant tool call is always its
// own result — regardless of what's in the ID field.
func TestActionsDigestFindsFailureReasonWithoutReliableToolCallIDs(t *testing.T) {
	msgs := []llm.Message{
		// Every call below shares the same (empty) ID, exactly like a weak
		// local model that never fills in tool_call ids.
		toolCallReply("", "run", `{"action":"shell","params":{"command":"go mod init rl_hero_go"}}`),
		llm.ToolResult("", "run", "exit 1\ngo: /Users/roman220/rl_hero_go/go.mod already exists"),
		toolCallReply("", "run", `{"action":"shell","params":{"command":"go mod init rl_hero_go"}}`), // repeated verbatim, same empty ID
		llm.ToolResult("", "run", "exit 1\ngo: /Users/roman220/rl_hero_go/go.mod already exists"),
	}
	got := actionsDigest(msgs, nil)
	if !strings.Contains(got, "FAILED") || !strings.Contains(got, "go.mod already exists") {
		t.Errorf("digest missing the failure reason when tool-call IDs are all empty: %q", got)
	}
}

// Live case: "mkdir -p rl_hero_go && cd rl_hero_go && go mod init rl_hero_go"
// (62 bytes) was cut to "...go mod init rl_hero_" by the old 60-byte clip —
// losing the "go" that's the only thing distinguishing this command from any
// other "go mod init" call.
func TestActionsDigestDoesNotTruncateTheDistinguishingPartOfACommand(t *testing.T) {
	cmd := "mkdir -p rl_hero_go && cd rl_hero_go && go mod init rl_hero_go"
	msgs := []llm.Message{
		toolCallReply("c1", "run", fmt.Sprintf(`{"action":"shell","params":{"command":%q}}`, cmd)),
		llm.ToolResult("c1", "run", "exit 1\ngo: /Users/roman220/rl_hero_go/go.mod already exists"),
	}
	if got := actionsDigest(msgs, nil); !strings.Contains(got, cmd) {
		t.Errorf("digest truncated the command before its distinguishing suffix: %q", got)
	}
}

// Live case: "go test ./..." fails on a compile error, the agent fixes the
// code, then runs the identical command again later in the SAME task and it
// passes. The dedup must keep the LATEST outcome, not freeze on the first
// (now-stale) failure — otherwise Compact strengthens that stale record into
// "never repeat this command", which is actively wrong once it's fixed.
func TestActionsDigestKeepsLatestOutcomeOnRetry(t *testing.T) {
	msgs := []llm.Message{
		toolCallReply("c1", "run", `{"action":"shell","params":{"command":"go test ./..."}}`),
		llm.ToolResult("c1", "run", "exit 1\n# foo\n./foo.go:1:1: syntax error"),
		toolCallReply("c2", "run", `{"action":"shell","params":{"command":"go test ./..."}}`),
		llm.ToolResult("c2", "run", "exit 0\nok  \tfoo\t0.002s"),
	}
	got := actionsDigest(msgs, nil)
	if strings.Contains(got, "FAILED") {
		t.Errorf("digest still shows the stale FAILED outcome after a later success: %q", got)
	}
	if !strings.Contains(got, "go test ./...") {
		t.Errorf("digest missing the retried command entirely: %q", got)
	}
	if strings.Count(got, "go test ./...") != 1 {
		t.Errorf("digest should list the retried command exactly once (latest outcome only): %q", got)
	}
}

// The program keeps its record of what a turn did with the session, but never
// shows it to the model. Reported live: a model shown that record at the end of
// its own past answers began writing one itself, for actions it never took.
func TestTheRecordStaysOffTheModelsPrompt(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"world.go","content":"package main"}}`),
		{Role: "assistant", Content: "created world.go"}, // run 1 final — doesn't restate the path
		{Role: "assistant", Content: "yes, it exists"},   // run 2 final
	}}
	a := New(fake, reg, nil, nil, "", 5)

	if _, err := a.Run(context.Background(), "build the world module"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), "did you create world.go?"); err != nil {
		t.Fatal(err)
	}

	for _, m := range fake.lastMsgs {
		if strings.Contains(m.Content, "actions this turn") {
			t.Errorf("2nd run's prompt shows the model the program's record: %q", m.Content)
		}
	}
	var kept bool
	for _, m := range a.History() {
		if m.Role == "assistant" && strings.Contains(m.Record, "world.go") {
			kept = true
		}
	}
	if !kept {
		t.Errorf("the session lost run 1's record of writing world.go: %+v", a.History())
	}
}

type fakeArchiver struct{ goals, entries []string }

func (f *fakeArchiver) Archive(goal, entry string) {
	f.goals = append(f.goals, goal)
	f.entries = append(f.entries, entry)
}

// The archiver must see every entry remember() commits — including its
// digest — so a "history" tool built on it can recall what a later Compact
// has since folded away, and it must NOT fire for a detached (orphaned) agent.
func TestArchiverReceivesEveryRememberedTurn(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"world.go","content":"package main"}}`),
		{Role: "assistant", Content: "created it"}, // the path only in the program's record
	}}
	a := New(fake, reg, nil, nil, "", 5)
	ar := &fakeArchiver{}
	a.SetArchiver(ar)

	if _, err := a.Run(context.Background(), "build the world module"); err != nil {
		t.Fatal(err)
	}
	if len(ar.goals) != 1 || ar.goals[0] != "build the world module" {
		t.Fatalf("archiver goals = %+v", ar.goals)
	}
	if !strings.Contains(ar.entries[0], "world.go") {
		t.Errorf("archived entry missing the digest: %q", ar.entries[0])
	}

	a.Detach()
	a.Run(context.Background(), "second task") // a detached agent stops at once (cancelled)
	if len(ar.goals) != 1 {
		t.Errorf("a detached agent must not archive: goals = %+v", ar.goals)
	}
}

type recTracer struct {
	kinds           []string
	toolCallRisk    string // the risk note carried on the last tool_call event
	finalSuggest    string
	sawJudge        bool
	judgeDone       bool
	judgeMissing    string
	continueMissing string   // last "continue" event's missing text
	judgingWhy      string   // last "judging" event's reason
	told            []string // what each push (continue, nudge) said it told the model
}

func (r *recTracer) Emit(kind string, f map[string]any) {
	r.kinds = append(r.kinds, kind)
	if kind == "judging" {
		r.judgingWhy, _ = f["why"].(string)
	}
	if kind == "tool_call" {
		r.toolCallRisk, _ = f["risk"].(string)
	}
	if kind == "final" {
		r.finalSuggest, _ = f["suggest"].(string)
	}
	if kind == "continue" {
		r.continueMissing, _ = f["missing"].(string)
	}
	if kind == "continue" || kind == "nudge" {
		told, _ := f["told"].(string)
		r.told = append(r.told, told)
	}
	if kind == "judge" {
		r.sawJudge = true
		r.judgeDone, _ = f["done"].(bool)
		r.judgeMissing, _ = f["missing"].(string)
	}
}

func (r *recTracer) has(kind string) bool {
	for _, k := range r.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func TestNoDuplicateFinalEmit(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "hi there"}}}
	a := New(fake, reg, nil, rt, "", 5)

	if _, err := a.Run(context.Background(), "say hi"); err != nil {
		t.Fatal(err)
	}
	var assistant, final int
	for _, k := range rt.kinds {
		switch k {
		case "assistant":
			assistant++
		case "final":
			final++
		}
	}
	if final != 1 || assistant != 0 {
		t.Errorf("emitted %v, want exactly 1 final and 0 assistant for a no-tool answer", rt.kinds)
	}
}

func TestCompactSummarizesSession(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "answer A"},
		{Role: "assistant", Content: "answer B"},
		{Role: "assistant", Content: "SUMMARY: we did A and B"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.Run(context.Background(), "task 1")
	a.Run(context.Background(), "task 2")
	if a.SessionLen() != 4 {
		t.Fatalf("SessionLen before compact = %d, want 4", a.SessionLen())
	}

	n, err := a.Compact(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("compacted %d messages, want 4", n)
	}
	if a.SessionLen() != 2 {
		t.Errorf("SessionLen after compact = %d, want 2 (summary pair)", a.SessionLen())
	}
	var found bool
	for _, m := range a.history {
		if strings.Contains(m.Content, "SUMMARY: we did A and B") {
			found = true
		}
	}
	if !found {
		t.Error("summary not stored in the compacted history")
	}
}

// Caught live: a weak model asked to summarize many retries of the same
// failing command blurred or dropped the specific failure reason — the
// compacted history read like a fresh start, and the very next task blindly
// repeated the exact command that had already failed every time. The
// deterministic actions-digest facts (see actionsDigest/TestActionsDigest*)
// must survive Compact verbatim, regardless of what the LLM's own summary
// says — even a summary that says nothing useful at all.
func TestCompactPreservesActionDigestsVerbatim(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "run", `{"action":"shell","params":{"command":"go mod init rl_hero_go"}}`),
		{Role: "assistant", Content: "Stopped — it kept repeating the same tool calls."}, // run 1 final
		{Role: "assistant", Content: "a summary that mentions nothing about go.mod"},     // Compact's own (lossy) summary
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.Run(context.Background(), "по плану идем")

	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	var told string
	for _, m := range fake.lastMsgs {
		told += m.Content
	}
	if !strings.Contains(told, "go mod init rl_hero_go") {
		t.Errorf("the summarizer was not given the record to summarize from: %q", told)
	}
	var got string
	for _, m := range a.history {
		got += m.Content + m.Record
	}
	if !strings.Contains(got, "go mod init rl_hero_go") {
		t.Errorf("compacted history lost the action digest entirely: %q", got)
	}
	if !strings.Contains(got, "a summary that mentions nothing about go.mod") {
		t.Errorf("compacted history should still include the LLM's own summary: %q", got)
	}
}

// Compact's OWN digest block (embedded in a "user"-role summary message) must
// survive a SECOND Compact call too, not just the first — otherwise it only
// ever survives one compaction, and a task two compactions later loses the
// exact command record entirely once the LLM's own prose drops it. The second
// compaction's scripted summarizer here deliberately omits the specific
// command detail, so the ONLY way it can survive is via the re-harvested
// digest block, not the summary text.
func TestCompactDigestSurvivesSecondCompaction(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "run", `{"action":"shell","params":{"command":"rm -rf build"}}`),
		{Role: "assistant", Content: "cleaned the build directory"},                            // run 1 final
		{Role: "assistant", Content: "first summary — mentions the cleanup"},                   // 1st Compact's summary
		{Role: "assistant", Content: "second summary — says nothing about any command at all"}, // 2nd Compact's (lossy) summary
	}}
	a := New(fake, reg, nil, nil, "", 5)
	if _, err := a.Run(context.Background(), "clean up the build dir"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}

	var got string
	for _, m := range a.history {
		got += m.Content + m.Record
	}
	if !strings.Contains(got, "rm -rf build") {
		t.Errorf("exact command record lost after a second compaction: %q", got)
	}
	if !strings.Contains(got, "second summary — says nothing about any command at all") {
		t.Errorf("compacted history should still include the 2nd Compact's own summary: %q", got)
	}
}

func TestSplitSuggestion(t *testing.T) {
	clean, sug := splitSuggestion("Wrote hello.sh and ran it.\nNEXT: add a test")
	if clean != "Wrote hello.sh and ran it." {
		t.Errorf("clean = %q", clean)
	}
	if sug != "add a test" {
		t.Errorf("suggestion = %q, want 'add a test'", sug)
	}
	if c, s := splitSuggestion("just an answer"); c != "just an answer" || s != "" {
		t.Errorf("no-NEXT case = %q,%q", c, s)
	}
	// A placeholder-shaped suggestion must be unwrapped, not shown with brackets.
	if _, s := splitSuggestion("done\nNEXT: <run the test script>"); s != "run the test script" {
		t.Errorf("bracketed suggestion = %q, want unwrapped", s)
	}
	// A "NEXT:" in the MIDDLE must stay part of the answer, not be extracted.
	mid := "Here is a script:\nNEXT: do X\nand it ends here"
	if c, s := splitSuggestion(mid); c != mid || s != "" {
		t.Errorf("mid-answer NEXT wrongly peeled: clean=%q sug=%q", c, s)
	}
	// Markdown/bullet-decorated NEXT must still be peeled (the reported bug).
	for _, in := range []string{
		"Done.\n**NEXT:** add a test",
		"Done.\n- NEXT: add a test",
		"Done.\n**NEXT: add a test**",
	} {
		c, s := splitSuggestion(in)
		if c != "Done." || s != "add a test" {
			t.Errorf("decorated NEXT %q → clean=%q sug=%q", in, c, s)
		}
	}
	// The prompt says to skip the line when nothing fits, but a model can fill
	// it with an honest "nothing to suggest" statement instead (reported live:
	// shown as a real Tab-acceptable suggestion, which it isn't). Any such
	// "no suggestion" phrasing must come back empty, not offered as one.
	for _, in := range []string{
		"Привет! Чем могу помочь?\nNEXT: — (no specific next step)",
		"done\nNEXT: none",
		"done\nNEXT: n/a",
		"done\nNEXT: -",
	} {
		if _, s := splitSuggestion(in); s != "" {
			t.Errorf("no-suggestion placeholder %q → suggestion=%q, want empty", in, s)
		}
	}
}

func TestParseArgsFoldsTopLevel(t *testing.T) {
	// Small models often omit the "params" wrapper.
	action, params, _ := parseArgs(`{"action":"calculate","expression":"2+2"}`)
	if action != "calculate" {
		t.Errorf("action = %q, want calculate", action)
	}
	if params["expression"] != "2+2" {
		t.Errorf("params = %v, want folded expression", params)
	}
	if _, leaked := params["action"]; leaked {
		t.Error("action leaked into folded params")
	}
}

func TestParseArgsStringifiedParams(t *testing.T) {
	// The most common malformation: params double-encoded as a JSON string.
	action, params, _ := parseArgs(`{"action":"write","params":"{\"path\":\"main.py\",\"content\":\"x\"}"}`)
	if action != "write" {
		t.Errorf("action = %q, want write", action)
	}
	if params["path"] != "main.py" || params["content"] != "x" {
		t.Errorf("params = %v, want decoded path+content", params)
	}
	// Action nested inside the stringified blob, none at top level.
	action, params, _ = parseArgs(`{"params":"{\"action\":\"write\",\"path\":\"a.txt\",\"content\":\"hi\"}"}`)
	if action != "write" || params["path"] != "a.txt" {
		t.Errorf("nested-action: action=%q params=%v", action, params)
	}
	if _, leaked := params["action"]; leaked {
		t.Error("action leaked into decoded params")
	}
}

// Reported live, ten turns in a row: a model sent params as a JSON *string* whose
// inner JSON was cut off mid-document, so nothing could be decoded out of it and
// the call reached dispatch with EMPTY params. The resulting error — "file.write
// needs {path}; you gave {}" — was accurate about what arrived but said nothing
// about why, and the model, looking at the path it had plainly just sent, read it
// as nonsense ("the error says I'm giving {} but I am passing path") and re-sent
// the identical broken shape until the run died. parseArgs must hand back a
// diagnostic naming the real problem.
func TestParseArgsFlagsAnUnreadableStringifiedParamsBlob(t *testing.T) {
	// Valid outer JSON; the stringified params inside it is truncated (no closing
	// brace), so neither the strict decode nor decodeObj's brace-scan fallback
	// can recover anything — exactly the live shape.
	action, params, warn := parseArgs(`{"action":"write","params":"{\"path\": \"LAB_REPORT.md\", \"content\": \"# Lab Report"}`)
	if action != "write" {
		t.Errorf("action = %q, want write (the outer object still parsed)", action)
	}
	if len(params) != 0 {
		t.Errorf("params = %v, want empty (nothing was recoverable)", params)
	}
	if warn == "" {
		t.Fatal("warn is empty — an unreadable params string must be reported, not silently dropped")
	}
	if !strings.Contains(warn, "not valid JSON") || !strings.Contains(warn, "LAB_REPORT.md") {
		t.Errorf("warn = %q, want it to name the problem and echo what actually arrived", warn)
	}
}

// The same blob, but recoverable: a well-formed stringified params must NOT
// produce a warning — the diagnostic is for the unrecoverable case only, and
// firing it on every double-encoded call would bury real errors in noise.
func TestParseArgsDoesNotWarnWhenTheStringifiedParamsDecodeFine(t *testing.T) {
	if _, _, warn := parseArgs(`{"action":"write","params":"{\"path\":\"a.txt\",\"content\":\"hi\"}"}`); warn != "" {
		t.Errorf("warn = %q, want empty for a params string that decoded cleanly", warn)
	}
}

// End to end: the diagnostic is worthless unless it reaches the MODEL. It must
// land in the tool result, ahead of the "you gave {}" dispatch error it exists to
// explain — and without swallowing that error, which still carries the schema.
func TestRunSendsTheUnreadableParamsDiagnosticBackToTheModel(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c", "calc", `{"action":"calculate","params":"{\"expression\": \"2+2"}`),
		{Role: "assistant", Content: "gave up"},
	}}
	a := New(fake, reg, nil, nil, "", 10)

	tr, err := a.Run(context.Background(), "add two numbers")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	result := ""
	for _, m := range tr.Messages {
		if m.Role == "tool" {
			result = m.Content
		}
	}
	if !strings.Contains(result, "not valid JSON") {
		t.Errorf("tool result = %q, want the unreadable-params diagnostic in it", result)
	}
	if !strings.Contains(result, "missing required param") {
		t.Errorf("tool result = %q, want the original dispatch error kept too", result)
	}
}

// Reported live: a reasoning model spent its whole output budget thinking and
// never reached Content — the server cut it off (finish_reason=length) at a
// prompt size nowhere near the context window. The run ended telling the user to
// rephrase or pick a stronger model, both of which are wrong: rephrasing doesn't
// move an output cap, and a stronger model burns more of it. Name the real knob.
func TestRunNamesTheOutputCapWhenTheModelWasCutOffMidReply(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", FinishReason: "length"},
		{Role: "assistant", FinishReason: "length"}, // still nothing after the one nudge
	}}
	a := New(fake, reg, nil, nil, "", 10)

	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(tr.Final, "max output") {
		t.Errorf("final = %q, want it to name the output cap and the /config knob that raises it", tr.Final)
	}
}

func TestLooksLikeRefusal(t *testing.T) {
	refusals := []string{
		"I don't have access to your files, copy them manually.",
		"Как языковая модель, я не имею доступа к файловой системе.",
	}
	for _, s := range refusals {
		if !looksLikeRefusal(s) {
			t.Errorf("looksLikeRefusal(%q) = false, want true", s)
		}
	}
	ok := []string{"Added a /health endpoint; tests pass.", "Done — wrote main.py and ran the tests.",
		// What "show me the scripts" asks for — a code block is an answer, not a dodge.
		"Here they are:\n```\n-rwxr-xr-x  run.sh\n-rwxr-xr-x  setup.sh\n```"}
	for _, s := range ok {
		if looksLikeRefusal(s) {
			t.Errorf("looksLikeRefusal(%q) = true, want false", s)
		}
	}
}

// A chat model that dodges an action task (pastes files / "I can't access your
// filesystem") with no tool calls gets nudged once, then proceeds to use tools.
func TestRunNudgesRefusalThenActs(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "I don't have access to your filesystem. Here are the files:\n```py\nx=1\n```"},
		toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`),
		{Role: "assistant", Content: "done — 4"},
	}}
	a := New(fake, reg, nil, nil, "", 6)
	tr, err := a.Run(context.Background(), "edit the files")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "done — 4" {
		t.Errorf("final = %q, want it to proceed past the refusal", tr.Final)
	}
	if len(toolObservation(tr.Messages)) != 1 {
		t.Error("expected the tool to run after the refusal nudge")
	}
}

// Reported live: a single genuinely empty reply (no content, no tool calls) on
// the very first turn used to finalize the whole run immediately — even a
// goal-pursuing one — with no retry at all. It must now get one push first,
// then proceed normally once the model actually does something.
func TestRunNudgesEmptyFirstReplyThenActs(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: ""}, // totally blank — no content, no tool calls
		toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`),
		{Role: "assistant", Content: "done — 4"},
	}}
	a := New(fake, reg, nil, nil, "", 6)
	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "done — 4" {
		t.Errorf("final = %q, want it to proceed past the empty reply", tr.Final)
	}
	if len(toolObservation(tr.Messages)) != 1 {
		t.Error("expected the tool to run after the empty-reply nudge")
	}
}

// The empty-reply nudge fires at most once: a model that stays blank twice in a
// row has the second empty reply accepted as the final answer (no infinite
// loop) — and for a goal-pursuing run, that must NOT be silently treated as a
// finished goal (finishGoal marks it incomplete, not done).
func TestRunAcceptsEmptyReplyAfterOneNudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	blank := llm.Message{Role: "assistant", Content: ""}
	fake := &scriptLLM{replies: []llm.Message{blank, blank}}
	a := New(fake, reg, nil, nil, "", 6)
	// No goal in force: with goal mode ON the judge decides instead, and an
	// empty reply is re-fed rather than accepted (see the test below).
	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tr.Final, "empty reply") {
		t.Errorf("final = %q, want the 2nd empty reply accepted with its usual message", tr.Final)
	}
	if tr.Steps != 2 {
		t.Errorf("steps = %d, want 2 (blank → nudge → blank-accept)", tr.Steps)
	}
	if tr.GoalMet {
		t.Error("GoalMet = true on two blank replies, want false — nothing productive ever happened")
	}
}

// Reported live: a weak model that had genuinely finished kept re-announcing
// it by repeatedly running a shell echo of "TASK COMPLETE"/"EXIT 0" instead of
// just answering with no tool call. The done tool gives it a real, correct
// channel for that: a turn whose ONLY tool call is "done" must finalize using
// that same turn's Content, exactly like a plain no-tool-call reply would.
func TestRunDoneOnlyCallFinalizesLikeAPlainReply(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "all done here", ToolCalls: []llm.ToolCall{{ID: "d1", Name: "done", Arguments: "{}"}}},
	}}
	a := New(fake, reg, nil, nil, "", 6)
	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "all done here" {
		t.Errorf("final = %q, want the done-turn's own Content", tr.Final)
	}
	// done is answered but never DISPATCHED: no registry call, no side effect —
	// the reply is synthesized here precisely because the call is intercepted.
	if !everyToolCallAnswered(tr.Messages) {
		t.Error("a tool call was left without a result — a strict backend rejects the next request")
	}
}

// everyToolCallAnswered checks the protocol invariant: each assistant tool call
// is followed by a tool message answering it.
func everyToolCallAnswered(msgs []llm.Message) bool {
	answered := map[string]bool{}
	var want []string
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			want = append(want, tc.ID)
		}
		if m.Role == "tool" {
			answered[m.ToolCallID] = true
		}
	}
	for _, id := range want {
		if !answered[id] {
			return false
		}
	}
	return true
}

// isDoneOnly keys ONLY on the call's Name — it never parses Arguments at all,
// so a model that stuffs garbled/non-JSON text in there (a summary, a random
// "why" note, anything) must still be recognized and finalize normally.
func TestRunDoneOnlyInterceptsEvenWithGarbledArguments(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "all done here", ToolCalls: []llm.ToolCall{{ID: "d1", Name: "done", Arguments: "why would it say that, not even json"}}},
	}}
	a := New(fake, reg, nil, nil, "", 6)
	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "all done here" {
		t.Errorf("final = %q, want the done-turn's own Content despite garbled Arguments", tr.Final)
	}
}

// done arriving ALONGSIDE a real tool call in the same turn must NOT
// intercept — that other call still needs normal dispatch.
func TestRunDoneAlongsideRealCallDoesNotIntercept(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "calc", Arguments: `{"action":"calculate","params":{"expression":"1+1"}}`},
			{ID: "d1", Name: "done", Arguments: "{}"},
		}},
		{Role: "assistant", Content: "the real final answer"},
	}}
	a := New(fake, reg, nil, nil, "", 6)
	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "the real final answer" {
		t.Errorf("final = %q, want it to keep going past the mixed turn", tr.Final)
	}
	if len(toolObservation(tr.Messages)) != 2 {
		t.Errorf("want both calls (calc and done) dispatched normally, got %d observations", len(toolObservation(tr.Messages)))
	}
}

// Independent of the MAIN model's done tool: the standing goal is still only
// ever confirmed met by the JUDGE's own verdict, never by the mere fact that
// the model called done instead of replying with plain text.
func TestRunDoneOnlyCallStillGoesThroughTheGoalJudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all done", ToolCalls: []llm.ToolCall{{ID: "d1", Name: "done", Arguments: "{}"}}},
		{Role: "assistant", Content: "MORE: needs a test"}, // judge: not actually done
		{Role: "assistant", Content: "still nothing"},      // after the re-feed; TTL is spent, so this stands
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(1, false) // one return, so the run ends on the TTL rather than on reply exhaustion

	tr, _ := a.Run(context.Background(), "do the thing")
	if tr.GoalMet {
		t.Error("GoalMet = true despite the judge saying MORE — calling done must not bypass judgment")
	}
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 — the judge's MORE must still re-feed normally", tr.Returns)
	}
}

// The refusal nudge fires at most once: a model that refuses twice has its second
// refusal accepted as the final answer (no infinite loop).
func TestRunAcceptsRefusalAfterOneNudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	refusal := llm.Message{Role: "assistant", Content: "As a language model I cannot modify files. Copy:\n```\nx\n```"}
	fake := &scriptLLM{replies: []llm.Message{refusal, refusal}}
	a := New(fake, reg, nil, nil, "", 6)
	tr, err := a.Run(context.Background(), "edit the files")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tr.Final, "cannot modify files") {
		t.Errorf("final = %q, want the 2nd refusal accepted", tr.Final)
	}
	if tr.Steps != 2 {
		t.Errorf("steps = %d, want 2 (refuse → nudge → refuse-accept)", tr.Steps)
	}
}

// A model that keeps making the exact same (succeeding) tool call makes no
// progress; the loop guard nudges once, then stops instead of running forever.
func TestRunStopsOnRepeatedIdenticalCalls(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	call := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`)
	replies := make([]llm.Message, 12)
	for i := range replies {
		replies[i] = call
	}
	a := New(&scriptLLM{replies: replies}, reg, nil, nil, "", 20)
	tr, err := a.Run(context.Background(), "spin on the same call")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tr.Final, "Stopped") {
		t.Errorf("final = %q, want the loop guard to stop it", tr.Final)
	}
	if tr.Steps >= 20 {
		t.Errorf("steps = %d, want the guard to stop well before maxSteps", tr.Steps)
	}
}

// Reported live: a task that burns its whole step budget on turns that keep
// succeeding at DIFFERENT things (so neither the "all failed" nor the
// "repeating" stuck-guard ever fires) but never write any chat content ended
// in TOTAL SILENCE in the TUI — nothing on screen, nothing in the log
// distinguishing it from any other ending, because tr.Final was simply "".
// The plain (one-shot) path already had its own fallback for this; the TUI
// path had none, since it only ever sees this same emitted "final" event.
func TestRunStepBudgetExhaustedWithNoContentGetsAFallbackMessage(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	replies := []llm.Message{
		toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`),
		toolCallReply("c2", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`),
		toolCallReply("c3", "calc", `{"action":"calculate","params":{"expression":"3+3"}}`),
	}
	a := New(&scriptLLM{replies: replies}, reg, nil, nil, "", 3) // maxSteps=3, exactly len(replies)

	tr, err := a.Run(context.Background(), "keep calculating")
	if err != nil {
		t.Fatal(err)
	}
	if !tr.Stopped {
		t.Error("want Stopped=true — ran out of steps")
	}
	if !strings.Contains(tr.Final, "step budget exhausted") {
		t.Errorf("final = %q, want a fallback message naming the step budget, not silence", tr.Final)
	}
}

func TestUnwrapEnvelope(t *testing.T) {
	// nested content.text (the reported leak)
	if got := unwrapEnvelope(`{"role":"assistant","content":{"text":"hello there"}}`); got != "hello there" {
		t.Errorf("nested = %q, want 'hello there'", got)
	}
	// content as a plain string
	if got := unwrapEnvelope(`{"role":"assistant","content":"hi"}`); got != "hi" {
		t.Errorf("string content = %q, want 'hi'", got)
	}
	// a normal answer is untouched, even one that contains JSON
	for _, s := range []string{
		"Here is the plan: do X then Y.",
		"```json\n{\"role\":\"assistant\"}\n```", // a JSON code block in prose
		`{"role":"user","content":"x"}`,          // not an assistant envelope
		`{"some":"object","without":"role"}`,     // no role
	} {
		if got := unwrapEnvelope(s); got != s {
			t.Errorf("unwrapEnvelope(%q) = %q, want unchanged", s, got)
		}
	}
}

func TestParseArgsNestedObject(t *testing.T) {
	action, params, _ := parseArgs(`{"action":"edit","params":{"path":"a","find":"x","replace":"y"}}`)
	if action != "edit" || params["find"] != "x" || params["replace"] != "y" {
		t.Errorf("nested object: action=%q params=%v", action, params)
	}
	// Mixed shape: path at the top level, the rest under params — fold them together.
	action, params, _ = parseArgs(`{"action":"edit","path":"main.go","params":{"find":"x","replace":"y"}}`)
	if action != "edit" || params["path"] != "main.go" || params["find"] != "x" {
		t.Errorf("mixed shape dropped a sibling: action=%q params=%v", action, params)
	}
}

// A model can wrap the params object in a needless singleton array — reported
// live (twice, real debug logs, LM Studio/nemotron): args was literally
// `{"action":"write","params":[{"path":"README.md","content":"..."}]}`. Before
// this fix, the params switch only matched map[string]any/string, so a []any
// fell through to the flattened-top-level branch and silently produced an
// EMPTY params map — action="write" survived but path/content vanished,
// dispatch failed with a missing-param error, and the model had to burn a
// whole extra step reasoning "I need to provide the path parameter properly.
// Let me try again..." (verbatim from the log) before self-correcting. A
// singleton array wrapping one object is unambiguous — there is exactly one
// way to read it — so unwrapping it is a safe shape fix, not a guess.
func TestParseArgsUnwrapsSingletonArrayParams(t *testing.T) {
	action, params, _ := parseArgs(`{"action":"write","params":[{"path":"README.md","content":"x"}]}`)
	if action != "write" || params["path"] != "README.md" || params["content"] != "x" {
		t.Errorf("array-wrapped params: action=%q params=%v, want write/README.md/x", action, params)
	}
	// A multi-element array has no single unambiguous reading — must NOT guess,
	// leave params empty so the tool's own "missing param" error fires normally.
	action, params, _ = parseArgs(`{"action":"write","params":[{"path":"a"},{"path":"b"}]}`)
	if action != "write" || len(params) != 0 {
		t.Errorf("multi-element array params: action=%q params=%v, want action=write and empty params", action, params)
	}
}

// A model can wrap the whole arguments string in its own tool-call convention
// instead of emitting bare JSON — reported live: the raw arguments string was
// literally "<parameter=params>\n{\"url\": \"...\"}\n</parameter>", which fails
// json.Unmarshal outright (doesn't even start with "{"). decodeObj falls back
// to the embedded object instead of giving up and losing the params entirely.
func TestParseArgsRecoversObjectWrappedInModelOwnTags(t *testing.T) {
	action, params, _ := parseArgs("<parameter=params>\n{\"url\": \"https://example.com\"}\n</parameter>")
	if params["url"] != "https://example.com" {
		t.Errorf("action=%q params=%v, want url recovered from the tag-wrapped JSON", action, params)
	}
}

// A model can also leak the same "<parameter=NAME>value</parameter>" tag
// convention into just the "action" field's own value, inside otherwise
// perfectly valid JSON — reported live, twice: a bare action name
// ("<parameter=action>\nlist\n</parameter>") and a whole params object
// mislabeled as the action ("<parameter=params>\n{\"command\": \"ls -la\", ...}").
// decodeObj's own recovery doesn't help here, since the OUTER JSON parses
// just fine — the garbled text is a normal string value, not a parse failure.
// Before this fix the entire tag text became the action's value verbatim;
// for run (single action, single required param) garbledActionAsParam then
// ran the literal tag text as a shell command ("sh: syntax error"), and for
// file it surfaced as an unknown action.
func TestParseArgsRecoversActionFieldWrappedInModelOwnTags(t *testing.T) {
	action, params, _ := parseArgs(`{"action":"<parameter=action>\nlist\n</parameter>","params":{"path":"."}}`)
	if action != "list" || params["path"] != "." {
		t.Errorf("bare tag: action=%q params=%v, want action=list params.path=.", action, params)
	}

	action, params, _ = parseArgs(`{"action":"<parameter=params>\n{\"command\": \"ls -la\", \"cwd\": \"/Users/roman220/test\"}\n</parameter>"}`)
	if action != "" || params["command"] != "ls -la" || params["cwd"] != "/Users/roman220/test" {
		t.Errorf("object tag: action=%q params=%v, want action=\"\" command=\"ls -la\" cwd=\"/Users/roman220/test\"", action, params)
	}

	// Same object-tag shape, reported live for file (a multi-action domain):
	// no "action" key inside the recovered object, so parseArgs alone can't
	// pick which of file's 8 actions was meant — that's the registry's job
	// (inferAction, or the terse "no action given" error), not parseArgs'.
	// This just confirms the params (path=".") still come through clean.
	action, params, _ = parseArgs(`{"action":"<parameter=params>\n{\"path\": \".\"}\n</parameter>"}`)
	if action != "" || params["path"] != "." {
		t.Errorf("file object tag: action=%q params=%v, want action=\"\" path=\".\"", action, params)
	}
}

// End-to-end version of the object-tag case above: parseArgs alone recovers
// the params but leaves action="" (no "action" key inside the mislabeled
// object); the registry's empty-action soleRequiredParam fallback (internal/
// tool) must then resolve that empty action to calc's one action
// ("calculate") for the whole pipeline to actually work, matching what a
// real Agent.Run does with a real Registry — not just parseArgs in isolation.
func TestRunRecoversActionTagWrappedAroundParamsEndToEnd(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	call := toolCallReply("c1", "calc", `{"action":"<parameter=params>\n{\"expression\": \"2+2\"}\n</parameter>"}`)
	fake := &scriptLLM{replies: []llm.Message{call, {Role: "assistant", Content: "done"}}}
	a := New(fake, reg, nil, nil, "", 5)

	tr, err := a.Run(context.Background(), "what is 2+2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	obs := toolObservation(tr.Messages)
	if len(obs) != 1 || !strings.Contains(obs[0].Content, "4") {
		t.Errorf("observation = %+v, want a successful calculate of 2+2=4", obs)
	}
}

func TestRunConcurrentToolCallsStayOrdered(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	twoCalls := llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
		{ID: "c1", Name: "calc", Arguments: `{"action":"calculate","params":{"expression":"2+2"}}`},
		{ID: "c2", Name: "calc", Arguments: `{"action":"calculate","params":{"expression":"10*10"}}`},
	}}
	fake := &scriptLLM{replies: []llm.Message{twoCalls, {Role: "assistant", Content: "done"}}}
	a := New(fake, reg, nil, nil, "", 5)

	tr, _ := a.Run(context.Background(), "two sums")
	obs := toolObservation(tr.Messages)
	if len(obs) != 2 {
		t.Fatalf("observations = %d, want 2", len(obs))
	}
	if obs[0].ToolCallID != "c1" || !strings.Contains(obs[0].Content, "4") {
		t.Errorf("first observation = %+v, want c1=4", obs[0])
	}
	if obs[1].ToolCallID != "c2" || !strings.Contains(obs[1].Content, "100") {
		t.Errorf("second observation = %+v, want c2=100", obs[1])
	}
}

// A cancellation mid-batch (esc during a multi-call turn) must stop the REST
// of a SEQUENTIAL batch too — the loop only checked ctx on each individual
// execOne call, so a run cancelled after call 1 still dispatched every
// remaining mutation in that batch before returning.
func TestSequentialBatchStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ran := 0
	mutTool := tool.NewDomain(tool.DomainSpec{
		Name: "file", Summary: "files",
		Actions: []tool.Action{
			{Name: "write", Mutates: true, Run: func(context.Context, tool.Args) tool.Result {
				ran++
				cancel() // simulate esc landing right as call 1 finishes
				return tool.Ok("wrote")
			}},
		},
	})
	reg := tool.NewRegistry(mutTool)
	twoWrites := llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
		{ID: "c1", Name: "file", Arguments: `{"action":"write","params":{}}`},
		{ID: "c2", Name: "file", Arguments: `{"action":"write","params":{}}`},
	}}
	fake := &scriptLLM{replies: []llm.Message{twoWrites, {Role: "assistant", Content: "done"}}}
	a := New(fake, reg, nil, nil, "", 5)

	tr, _ := a.Run(ctx, "two writes")
	obs := toolObservation(tr.Messages)
	if len(obs) != 2 {
		t.Fatalf("observations = %d, want 2", len(obs))
	}
	if !strings.Contains(obs[1].Content, "cancelled") {
		t.Errorf("second observation = %+v, want it short-circuited as cancelled", obs[1])
	}
	if ran != 1 {
		t.Errorf("the mutating tool actually ran %d time(s), want exactly 1 (the second call must be skipped, not executed)", ran)
	}
}

// planFileTool is a minimal file-like tool with one read-only and one mutating
// action, for exercising the plan-mode gate.
func planFileTool() tool.Tool {
	return tool.NewDomain(tool.DomainSpec{
		Name: "file", Summary: "files",
		Actions: []tool.Action{
			{Name: "read", Run: func(context.Context, tool.Args) tool.Result { return tool.Ok("content-of-x") }},
			{Name: "write", Mutates: true, Run: func(context.Context, tool.Args) tool.Result { return tool.Ok("wrote") }},
		},
	})
}

func TestPlanModeBlocksMutationAndInjectsDirective(t *testing.T) {
	reg := tool.NewRegistry(planFileTool())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"x","content":"y"}}`),
		{Role: "assistant", Content: "plan: 1. write x"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetPlanMode(true)

	tr, _ := a.Run(context.Background(), "make x")
	obs := toolObservation(tr.Messages)
	if len(obs) == 0 || !strings.Contains(obs[0].Content, "plan mode is ON") {
		t.Fatalf("write was not blocked in plan mode: %+v", obs)
	}
	// In an agent-note on the task's own message, not a second system message:
	// that one sat right after the system prompt, so every shift+tab rewrote the
	// prompt there and a local server prefilled the whole history again.
	var sawDirective bool
	systems := 0
	for _, m := range fake.lastMsgs {
		if m.Role == "system" {
			systems++
		}
		if m.Role == "user" && strings.Contains(m.Content, "<"+NoteTag+">") && strings.Contains(m.Content, "PLAN MODE is ON") {
			sawDirective = true
		}
	}
	if !sawDirective {
		t.Error("plan directive not in an agent-note on the task message")
	}
	if systems != 1 {
		t.Errorf("%d system messages, want exactly one", systems)
	}
}

// The next task's request must begin with exactly the messages the previous
// one did — that is what a server's prompt cache matches on. Neither switching
// plan mode nor learning a note may rewrite anything already sent.
func TestNotesAndModeSwitchesNeverRewriteThePrefix(t *testing.T) {
	reg := tool.NewRegistry(planFileTool())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "one"},
		{Role: "assistant", Content: "two"},
		{Role: "assistant", Content: "three"},
	}}
	a := New(fake, reg, nil, nil, "SYSTEM", 5)

	a.SetPlanMode(true)
	a.Run(context.Background(), "first")
	first := append([]llm.Message(nil), fake.lastMsgs...)

	a.SetPlanMode(false)
	a.AddNote("the tests run with make race")
	a.Run(context.Background(), "second")
	second := append([]llm.Message(nil), fake.lastMsgs...)

	a.Run(context.Background(), "third")
	third := fake.lastMsgs

	for i, m := range first { // everything the first task sent, the second repeats
		if second[i].Role != m.Role || second[i].Content != m.Content {
			t.Fatalf("message %d changed between tasks:\n  was %q\n  now %q", i, m.Content, second[i].Content)
		}
	}
	last := second[len(second)-1].Content
	for _, want := range []string{"PLAN MODE is now OFF", "make race", "second"} {
		if !strings.Contains(last, want) {
			t.Errorf("second task's message is missing %q:\n%s", want, last)
		}
	}
	// Said once: the third task carries neither the off-switch nor the note again.
	if l := third[len(third)-1].Content; strings.Contains(l, NoteTag) {
		t.Errorf("third task repeated a note:\n%s", l)
	}
	if third[0].Content != "SYSTEM" {
		t.Errorf("system prompt changed: %q", third[0].Content)
	}
}

// A rebuilt system prompt already carries what a queued note was going to say.
func TestSetSystemDropsQueuedNotes(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "ok"}}}
	a := New(fake, tool.NewRegistry(planFileTool()), nil, nil, "old", 5)
	a.AddNote("a fact")
	a.SetSystem("new, with the fact")
	a.Run(context.Background(), "go")
	if l := fake.lastMsgs[len(fake.lastMsgs)-1].Content; strings.Contains(l, NoteTag) {
		t.Errorf("a note survived SetSystem:\n%s", l)
	}
}

// Read-only mode refuses what plan mode does, but lets run through when its
// commands are sandboxed — and says which on the task's message.
func TestReadOnlyLetsOnlyASandboxedRunThrough(t *testing.T) {
	runTool := func(ran *int) tool.Tool {
		return tool.NewDomain(tool.DomainSpec{
			Name: "run", Summary: "shell",
			Actions: []tool.Action{{Name: "shell", Mutates: true, Run: func(context.Context, tool.Args) tool.Result {
				*ran++
				return tool.Ok("ran")
			}}},
		})
	}
	for _, sandboxed := range []bool{true, false} {
		ran := 0
		reg := tool.NewRegistry(planFileTool(), runTool(&ran))
		fake := &scriptLLM{replies: []llm.Message{
			toolCallReply("c1", "run", `{"action":"shell","params":{"command":"go test ./..."}}`),
			toolCallReply("c2", "file", `{"action":"write","params":{"path":"x","content":"y"}}`),
			{Role: "assistant", Content: "looks fine"},
		}}
		a := New(fake, reg, nil, nil, "", 5)
		a.SetReadOnly(sandboxed)

		tr, _ := a.Run(context.Background(), "review this")
		obs := toolObservation(tr.Messages)
		if len(obs) != 2 {
			t.Fatalf("sandboxed=%v: %d observations, want 2: %+v", sandboxed, len(obs), obs)
		}
		if want := map[bool]int{true: 1, false: 0}[sandboxed]; ran != want {
			t.Errorf("sandboxed=%v: run ran %d time(s), want %d", sandboxed, ran, want)
		}
		if !strings.Contains(obs[1].Content, "read-only mode") {
			t.Errorf("sandboxed=%v: write was not refused: %+v", sandboxed, obs[1])
		}
		var task llm.Message
		for i := len(fake.lastMsgs) - 1; i >= 0; i-- {
			if fake.lastMsgs[i].Role == "user" {
				task = fake.lastMsgs[i]
				break
			}
		}
		note := map[bool]string{true: readOnlyRunNote, false: readOnlyNoRunNote}[sandboxed]
		if !strings.Contains(task.Content, readOnlyDirective+note) || strings.Contains(task.Content, "PLAN MODE") {
			t.Errorf("sandboxed=%v: task message lacks the read-only directive:\n%s", sandboxed, task.Content)
		}
	}
}

func TestPlanModeAllowsReadOnly(t *testing.T) {
	reg := tool.NewRegistry(planFileTool())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"read","params":{"path":"x"}}`),
		{Role: "assistant", Content: "the file says X"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetPlanMode(true)

	tr, _ := a.Run(context.Background(), "read x")
	if obs := toolObservation(tr.Messages); len(obs) == 0 || !strings.Contains(obs[0].Content, "content-of-x") {
		t.Errorf("read-only call should run in plan mode: %+v", obs)
	}
}

// A model that keeps failing gets ONE rethink nudge; if it still fails, the run
// stops (bounded) and offers the user a steering suggestion.
func TestRunNudgesThenStops(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`) // empty action → always errors
	replies := make([]llm.Message, DefaultMaxStuckTurns+2)
	for i := range replies {
		replies[i] = bad
	}
	fake := &scriptLLM{replies: replies}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", DefaultMaxStuckTurns*3)

	tr, _ := a.Run(context.Background(), "do something")
	if tr.Steps > 2*DefaultMaxStuckTurns+1 {
		t.Errorf("ran %d steps, want it bounded (~2x stuck, after one nudge)", tr.Steps)
	}
	if !strings.Contains(tr.Final, "Stopped") {
		t.Errorf("final = %q, want the stuck stop", tr.Final)
	}
	if !rt.has("nudge") {
		t.Error("expected one rethink nudge before stopping")
	}
	if rt.finalSuggest == "" {
		t.Error("the stop should offer the user a steering suggestion")
	}
}

// Reported live: a pasted transcript showed a failing run, a file write, then
// a SUCCESSFUL run, immediately followed by the "Stopped — it kept
// repeating..." message with no visible nudge line in between — looking like
// a false trigger from the outside. There was no way to tell, from the debug
// log alone, whether stuck/nudged carried over from turns earlier than
// whatever got pasted, or whether the reset-on-progress logic actually ran.
// This "stuck check" debug line must appear every turn (not just when a
// stuck/nudge/stop decision is made) so the counter's whole history —
// including a reset back to 0 on real progress — is reconstructable.
func TestStuckCheckDebugLogShowsCounterHistory(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`) // empty action → always errors
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`)
	fake := &scriptLLM{replies: []llm.Message{bad, good, {Role: "assistant", Content: "done"}}}
	a := New(fake, reg, nil, nil, "", 5)

	if _, err := a.Run(context.Background(), "do something"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	logged := buf.String()
	if !strings.Contains(logged, `msg="stuck check" step=1 all_failed=true repeating=false stuck_before=0 nudged=false`) {
		t.Errorf("debug log missing the first (failing) turn's stuck state, got:\n%s", logged)
	}
	if !strings.Contains(logged, `msg="stuck check" step=2 all_failed=false repeating=false stuck_before=1 nudged=false`) {
		t.Errorf("debug log missing the second (successful) turn's stuck state (must show stuck_before=1 from the prior failure), got:\n%s", logged)
	}
}

// If the nudge unsticks the model (it answers), the run recovers instead of
// stopping.
func TestStuckNudgeRecovers(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	fake := &scriptLLM{replies: []llm.Message{
		bad, bad, bad, // 3 fails → nudge
		{Role: "assistant", Content: "I can't do that with calc — here's the answer in words."},
	}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 12)
	a.SetMaxStuckTurns(3) // this test is about the mechanism, not the default's exact value

	tr, _ := a.Run(context.Background(), "do x")
	if strings.Contains(tr.Final, "Stopped") {
		t.Errorf("should have recovered after the nudge, got: %q", tr.Final)
	}
	if !rt.has("nudge") {
		t.Error("expected a nudge before the recovery")
	}
	var injected bool
	for _, m := range fake.lastMsgs {
		if m.Role == "user" && strings.Contains(m.Content, "repeating the same tool") {
			injected = true
		}
	}
	if !injected {
		t.Error("the nudge message should be in the conversation sent to the model")
	}
}

// A model failing three DIFFERENT ways in a row (never repeating the same
// call) still trips the stuck counter (nErr == len(calls) each turn, with no
// repetition requirement) — but the nudge must not falsely tell it "you're
// repeating the same tool call" when it demonstrably isn't; that undermines
// the rest of the nudge (reported live: a model calling a hallucinated tool
// name, then a wrong action name, then the right call with empty params).
func TestStuckNudgeFramingForDistinctFailures(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "calc", `{"action":"nope1","params":{}}`),
		toolCallReply("c2", "calc", `{"action":"nope2","params":{}}`),
		toolCallReply("c3", "calc", `{"action":"nope3","params":{}}`),
		{Role: "assistant", Content: "I can't do that with calc — here's the answer in words."},
	}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 12)
	a.SetMaxStuckTurns(3) // this test is about the mechanism, not the default's exact value

	a.Run(context.Background(), "do x")
	if !rt.has("nudge") {
		t.Fatal("expected a nudge")
	}
	var nudgeText string
	for _, m := range fake.lastMsgs {
		if m.Role == "user" && strings.Contains(m.Content, "tool call") {
			nudgeText = m.Content
		}
	}
	if strings.Contains(nudgeText, "repeating") {
		t.Errorf("nudge falsely claims repetition for three distinct failing calls: %q", nudgeText)
	}
	if !strings.Contains(nudgeText, "different tool calls") {
		t.Errorf("nudge doesn't name what actually happened: %q", nudgeText)
	}
}

type cancelLLM struct {
	calls  int
	cancel context.CancelFunc
}

func (c *cancelLLM) Chat(ctx context.Context, _ []llm.Message, _ []map[string]any) (llm.Message, error) {
	c.calls++
	if c.calls == 1 {
		c.cancel() // simulate the user pressing esc after the first action
		return toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`), nil
	}
	return llm.Message{}, ctx.Err()
}

// Cancelling (esc) mid-run keeps the partial work: the run ends cleanly (no error),
// is marked Cancelled, and is remembered so a follow-up can continue.
func TestRunCancelKeepsProgress(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	ctx, cancel := context.WithCancel(context.Background())
	a := New(&cancelLLM{cancel: cancel}, reg, nil, nil, "", 10)

	tr, err := a.Run(ctx, "do the thing")
	if err != nil {
		t.Fatalf("a cancel should end cleanly, got error: %v", err)
	}
	if !tr.Cancelled {
		t.Error("transcript should be marked Cancelled")
	}
	if a.SessionLen() == 0 {
		t.Error("a cancelled run with work done should be remembered so it can continue")
	}
}

// Progress between failure streaks earns a fresh nudge: a successful tool call
// clears the "already nudged" latch, so a couple of stumbles after good work don't
// insta-stop the run (the reported bug — a success didn't reset the error state).
func TestProgressResetsNudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	fake := &scriptLLM{replies: []llm.Message{
		bad, bad, bad, // streak 1 → nudge #1
		good,          // progress → clears the nudged latch
		bad, bad, bad, // streak 2 → must nudge again, NOT insta-stop
		good,
		{Role: "assistant", Content: "done"},
	}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 30)
	a.SetMaxStuckTurns(3) // this test is about the mechanism, not the default's exact value

	tr, _ := a.Run(context.Background(), "do x")
	if strings.Contains(tr.Final, "Stopped") {
		t.Errorf("progress should reset the nudge latch, not stop: %q", tr.Final)
	}
	nudges := 0
	for _, k := range rt.kinds {
		if k == "nudge" {
			nudges++
		}
	}
	if nudges < 2 {
		t.Errorf("expected ≥2 nudges (one per streak, after a progress reset), got %d", nudges)
	}
}

func calcCall() llm.Message {
	return toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
}

// ctxLLM wraps scriptLLM with a Context() reading that changes after every
// Chat call, mirroring OpenAIClient's real last-write-wins Context() field —
// so a test can prove Run() snapshots Transcript.PromptTokens from the MAIN
// turn's own Chat call, before a later same-iteration call (judgeGoal, which
// shares the same Chatter absent a dedicated judge model) gets a chance to
// overwrite that reading with its own, much shorter prompt.
type ctxLLM struct {
	scriptLLM
	ctxByCall []int // Context() reading to report after each Chat call, indexed by call order (0-based)
	ctx       int
}

func (c *ctxLLM) Chat(ctx context.Context, msgs []llm.Message, tools []map[string]any) (llm.Message, error) {
	msg, err := c.scriptLLM.Chat(ctx, msgs, tools)
	if i := c.scriptLLM.i - 1; i >= 0 && i < len(c.ctxByCall) {
		c.ctx = c.ctxByCall[i]
	}
	return msg, err
}

func (c *ctxLLM) Context() int { return c.ctx }

// Reproduces the bug: the goal judge (judgeGoal) calls a.llm.Chat again in the
// SAME iteration a final answer was produced, sharing the main client absent a
// dedicated judge model. Its own reply is much shorter, so it would otherwise
// leave the client's Context() reading far too low. Transcript.PromptTokens
// must reflect the MAIN turn's own reading (7000), not the judge's (1000).
func TestRunPromptTokensSnapshotBeforeJudgeClobbersContext(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &ctxLLM{
		scriptLLM: scriptLLM{replies: []llm.Message{
			calcCall(),                             // step 1: act — call index 0
			{Role: "assistant", Content: "did it"}, // step 2: finalize (MAIN turn) — call index 1
			{Role: "assistant", Content: "DONE"},   // judgeGoal's own call — call index 2
		}},
		ctxByCall: []int{500, 7000, 1000},
	}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, err := a.Run(context.Background(), "do it")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tr.Final != "did it" || !tr.GoalMet {
		t.Fatalf("final = %q, GoalMet = %v — want %q / true (judge said DONE)", tr.Final, tr.GoalMet, "did it")
	}
	if tr.PromptTokens != 7000 {
		t.Errorf("PromptTokens = %d, want 7000 (the MAIN turn's own Context(), not the judge's clobbered 1000)", tr.PromptTokens)
	}
}

// Reported live: neither the judge's own decision (a separate LLM call, only
// its FAILURE was logged before this) nor a run's overall ending (stopped,
// goal_met, steps, final text) had any debug log trace — a tool_calls=[]
// turn's true fate was unreadable from the log alone. Both must be logged
// for every real verdict/every return path, not just the error cases.
func TestGoalJudgeAndRunEndDebugLogsShowTheDecisions(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "did part 1"},
		{Role: "assistant", Content: "MORE: still need pt2"}, // judge #1: more
		calcCall(),
		{Role: "assistant", Content: "all done"},
		{Role: "assistant", Content: "DONE"}, // judge #2: done
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, err := a.Run(context.Background(), "do part 1 and part 2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	logged := buf.String()
	if !strings.Contains(logged, `msg="goal judge" verdict=more missing="still need pt2" return=0 of=3`) {
		t.Errorf("debug log missing the first (more) judge verdict, got:\n%s", logged)
	}
	if !strings.Contains(logged, `msg="goal judge" verdict=done missing="" return=1 of=3`) {
		t.Errorf("debug log missing the second (done) judge verdict, got:\n%s", logged)
	}
	want := fmt.Sprintf(`msg="run end" steps=%d stopped=%v cancelled=%v goal_met=%v returns=%d productive=%v err=<nil> final="all done"`,
		tr.Steps, tr.Stopped, tr.Cancelled, tr.GoalMet, tr.Returns, tr.Productive)
	if !strings.Contains(logged, want) {
		t.Errorf("debug log missing the run-end summary %q, got:\n%s", want, logged)
	}
}

// The goal loop re-feeds the goal when the judge says it isn't met, then accepts it
// once the judge says DONE. Returns counts the re-feeds; GoalMet records the verdict.
func TestRunGoalLoopRefeedsUntilJudgeSaysDone(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), // act
		{Role: "assistant", Content: "did part 1"},           // finalize #1
		{Role: "assistant", Content: "MORE: still need pt2"}, // judge: not met → re-feed
		calcCall(),                               // act again
		{Role: "assistant", Content: "all done"}, // finalize #2
		{Role: "assistant", Content: "DONE"},     // judge: met
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, err := a.Run(context.Background(), "do part 1 and part 2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tr.Final != "all done" {
		t.Errorf("final = %q, want %q", tr.Final, "all done")
	}
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1", tr.Returns)
	}
	if !tr.GoalMet {
		t.Error("GoalMet = false, want true (judge said DONE)")
	}
}

// A tool-less answer never triggers the judge (nothing was done to verify): the loop
// is gated on real progress, so a plain reply finalizes in one Chat call.
func TestRunGoalLoopSkipsToollessAnswer(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "just an answer"}}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "hi")
	if tr.Returns != 0 {
		t.Errorf("returns = %d, want 0 (no judge for a tool-less answer)", tr.Returns)
	}
	if fake.i != 1 {
		t.Errorf("Chat calls = %d, want 1 (the judge must not run)", fake.i)
	}
}

// When the judge never accepts, the loop stops at the TTL: the last finalize is taken
// as-is (no further judge call) and GoalMet stays false.
func TestRunGoalLoopStopsAtTTL(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	more := llm.Message{Role: "assistant", Content: "MORE: nope"}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), {Role: "assistant", Content: "f1"}, more, // re-feed 1
		calcCall(), {Role: "assistant", Content: "f2"}, more, // re-feed 2
		calcCall(), {Role: "assistant", Content: "f3"}, // returns==TTL → accept, no judge
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(2, false)

	tr, _ := a.Run(context.Background(), "loop")
	if tr.Returns != 2 {
		t.Errorf("returns = %d, want 2 (TTL)", tr.Returns)
	}
	if tr.GoalMet {
		t.Error("GoalMet = true, want false (TTL exhausted, never judged done)")
	}
	// The last finalize stands, with the honest "not confirmed" note appended.
	if !strings.Contains(tr.Final, "f3") || !strings.Contains(tr.Final, "not confirmed complete") {
		t.Errorf("final = %q, want f3 + the not-confirmed note", tr.Final)
	}
}

// A judge that can't produce a readable verdict has confirmed NOTHING, so it must
// not end the goal run. Reported live, with the debug log to prove it: both judge
// attempts came back empty (finish_reason=length — the judge's own reasoning ate
// its entire output budget), judgeUnclear was treated as "accept this final", and
// the goal was abandoned at "verdict=unclear return=1 of=255" — 254 returns still
// unspent. An unreadable verdict must re-feed the goal exactly like MORE does.
func TestRunGoalLoopUnclearJudgeReFeedsInsteadOfEndingTheGoal(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "I think that's everything"}, // finalize 1
		{Role: "assistant", Content: "hmm, hard to say really"},   // judge attempt 1: no DONE/MORE token
		{Role: "assistant", Content: "still can't tell honestly"}, // judge attempt 2 (the retry): also unclear
		calcCall(), // the re-feed put the model back to work
		{Role: "assistant", Content: "really done"}, // finalize 2
		{Role: "assistant", Content: "DONE"},        // judge: readable this time
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do the thing")
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 (an unreadable verdict must re-feed the goal, not accept the final)", tr.Returns)
	}
	if !tr.GoalMet {
		t.Error("GoalMet = false, want true — the run kept going and the judge did eventually say DONE")
	}
	if tr.Final != "really done" {
		t.Errorf("final = %q, want the SECOND finalize (the first was not the end of the run)", tr.Final)
	}
}

// ...and an unreadable verdict still never counts as success on its own: with the
// judge unreadable all the way to the TTL, the run ends on the budget (the only
// bound besides an explicit DONE and the user), GoalMet stays false, and the final
// says so instead of reading like a confirmed finish.
func TestRunGoalLoopUnclearJudgeNeverMarksTheGoalMet(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "first pass done"},  // finalize 1
		{Role: "assistant", Content: "hmm, hard to say"}, // judge attempt 1: unclear
		{Role: "assistant", Content: "still can't tell"}, // judge attempt 2 (retry): unclear → re-feed
		calcCall(), // work after the re-feed
		{Role: "assistant", Content: "I think that's every"}, // finalize 2 — returns == TTL, no judge call
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(1, false)

	tr, _ := a.Run(context.Background(), "do the thing")
	if tr.GoalMet {
		t.Error("GoalMet = true on an unreadable judge verdict, want false")
	}
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 (the TTL)", tr.Returns)
	}
	if !strings.HasPrefix(tr.Final, "I think that's every") || !strings.Contains(tr.Final, "/goal go") {
		t.Errorf("final = %q, want the model's text plus a not-confirmed note pointing at /goal go", tr.Final)
	}
}

// Reported live: "goal judge unparseable reply=\"\"" — a weak local judge model
// occasionally returns a totally empty/unparseable reply, permanently stalling
// the goal as "incomplete" on pure noise. judgeGoal must retry once: if the
// FIRST attempt is unclear but the SECOND says DONE, the goal must end up met.
func TestJudgeGoalRetriesOnceAndCanRecoverFromAnUnclearFirstAttempt(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all done"}, // finalize
		{Role: "assistant", Content: ""},         // judge attempt 1: empty/unparseable
		{Role: "assistant", Content: "DONE"},     // judge attempt 2 (the retry): confirms it
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do the thing")
	if !tr.GoalMet {
		t.Error("want GoalMet=true — the retry's DONE must be honored, not just the first empty reply")
	}
}

// Reported live: from the TUI, the isolated judge call was indistinguishable
// from the main model still "thinking" — nothing on screen said a separate
// check was even happening. judgeGoal must emit "judging" right before it
// calls out, exactly once per judgeGoal call — the internal retry on an
// unclear first attempt (see above) is plumbing, not a second visible event.
func TestJudgeGoalEmitsJudgingExactlyOnceEvenAcrossARetry(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all done"}, // finalize
		{Role: "assistant", Content: ""},         // judge attempt 1: empty/unparseable
		{Role: "assistant", Content: "DONE"},     // judge attempt 2 (the retry): confirms it
	}}
	a := New(fake, reg, nil, rt, "", 20)
	a.SetGoalLoop(3, false)

	if _, err := a.Run(context.Background(), "do the thing"); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, k := range rt.kinds {
		if k == "judging" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("\"judging\" emitted %d times, want exactly 1 (not once per internal retry)", n)
	}
}

// The judging event says how the run got there: the model called done, or it
// replied without — the screen tells "it says it's done" from "it stopped".
func TestJudgingSaysWhetherTheModelCalledDone(t *testing.T) {
	for _, tc := range []struct {
		finish llm.Message
		want   string
	}{
		{toolCallReply("d1", "done", `{"action":"done","params":{}}`), "done"},
		{llm.Message{Role: "assistant", Content: "all done"}, "stopped"},
	} {
		reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
		rt := &recTracer{}
		fake := &scriptLLM{replies: []llm.Message{calcCall(), tc.finish, {Role: "assistant", Content: "DONE"}}}
		a := New(fake, reg, nil, rt, "", 20)
		a.SetGoalLoop(3, false)
		if _, err := a.Run(context.Background(), "do the thing"); err != nil {
			t.Fatal(err)
		}
		if rt.judgingWhy != tc.want {
			t.Errorf("judging why = %q, want %q", rt.judgingWhy, tc.want)
		}
	}
}

// A give-up's reason reaches the judging event as its why.
func TestJudgingCarriesTheGiveUpReason(t *testing.T) {
	for _, reason := range []string{"stuck_stop", "step_exhaustion", "turn_failed"} {
		rt := &recTracer{}
		a := New(&scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "DONE"}}}, tool.NewRegistry(tool.NewCalc()), nil, rt, "", 5)
		a.SetGoalLoop(3, false)
		_, _, _ = a.judgeOnGiveUp(context.Background(), "do it", 0, true, reason, "did some", nil)
		if rt.judgingWhy != reason {
			t.Errorf("judging why = %q, want %q", rt.judgingWhy, reason)
		}
	}
}

// The judge can express its verdict as a structured tool call instead of
// plain text — OR, not instead of, the existing "DONE"/"MORE: ..." text
// convention (see judgeSystem/parseJudgeReply). A judge model that's itself
// habituated to always call something should be just as able to finish.
func TestJudgeAcceptsDoneAsAToolCall(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all done"}, // finalize
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "j1", Name: "done", Arguments: "{}"}}}, // judge: tool call, not text
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do the thing")
	if !tr.GoalMet {
		t.Error("want GoalMet=true — a done tool call from the judge must count exactly like text \"DONE\"")
	}
}

// Same as above for a "more" tool call — the missing gap must be extracted
// from its params, re-fed exactly like the text "MORE: ..." convention would,
// and the loop must actually continue (returns increments) instead of ending.
func TestJudgeAcceptsMoreAsAToolCallAndExtractsMissing(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all done"}, // finalize
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "j1", Name: "more", Arguments: `{"missing":"needs a test"}`}}}, // judge: tool call
		toolCallReply("c2", "calc", `{"action":"calculate","params":{"expression":"3+3"}}`),                               // the re-fed turn does more work
		{Role: "assistant", Content: "now really done"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "j2", Name: "done", Arguments: "{}"}}},
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do the thing")
	if !tr.GoalMet {
		t.Error("want GoalMet=true after the re-fed turn")
	}
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 (one MORE re-feed)", tr.Returns)
	}
	found := false
	for _, m := range tr.Messages {
		if strings.Contains(m.Content, "needs a test") {
			found = true
		}
	}
	if !found {
		t.Error("the more tool call's missing param never reached the re-fed goal text")
	}
}

// Reported live: a debug log's "run start"/"run end" pair couldn't be
// attributed with certainty to the top-level run vs. a spawned sub-agent —
// unlike a.emit's UI events (already tagged "agent": a.label for a sub-agent),
// the raw slog.Debug calls carried no such tag. debugArgs must add one
// whenever a.label is set, and add nothing when it isn't (the top-level run).
func TestDebugArgsTagsSubAgentRunLogsButNotTopLevel(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())

	var subBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&subBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	sub := New(&scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "done"}}}, reg, nil, nil, "", 5)
	sub.SetLabel("sub1")
	if _, err := sub.Run(context.Background(), "delegated task"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(subBuf.String(), `agent=sub1`) {
		t.Errorf("sub-agent's run start/end not tagged with its label:\n%s", subBuf.String())
	}

	var topBuf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&topBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)
	top := New(&scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "done"}}}, reg, nil, nil, "", 5)
	if _, err := top.Run(context.Background(), "a task"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(topBuf.String(), "agent=") {
		t.Errorf("top-level run must not be tagged, got:\n%s", topBuf.String())
	}
}

// With nudgeIdle OFF, a model that re-reads the goal after a re-feed but then
// finishes without doing any work is accepted immediately — and the final says the
// goal wasn't confirmed (not a misleading "done").
func TestRunGoalIdleNudgeOff(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), {Role: "assistant", Content: "did some"}, // act, finalize #1
		{Role: "assistant", Content: "MORE: not done"}, // judge → re-feed
		{Role: "assistant", Content: "I'll stop here"}, // idle finalize (no tool) after re-feed
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false) // idle-nudge off

	tr, _ := a.Run(context.Background(), "do it all")
	if tr.GoalMet {
		t.Error("GoalMet = true, want false (never confirmed)")
	}
	if !strings.Contains(tr.Final, "not confirmed complete") {
		t.Errorf("final = %q, want the goal-not-confirmed note", tr.Final)
	}
}

// With nudgeIdle ON, that same no-work finish gets ONE push; the model then does
// the work and the goal completes.
func TestRunGoalIdleNudgeOn(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), {Role: "assistant", Content: "did some"}, // act, finalize #1
		{Role: "assistant", Content: "MORE: not done"}, // judge → re-feed
		{Role: "assistant", Content: "I'll stop here"}, // idle finalize → nudged (no judge)
		calcCall(), {Role: "assistant", Content: "now done"}, // acts after the nudge, finalize #2
		{Role: "assistant", Content: "DONE"}, // judge: met
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, true) // idle-nudge on

	tr, _ := a.Run(context.Background(), "do it all")
	// Reaching "now done" + DONE is only possible if the idle finish was nudged and
	// the model then worked (without the nudge it would stop at the stalled note).
	if !tr.GoalMet || tr.Final != "now done" {
		t.Errorf("idle nudge didn't recover: final=%q met=%v", tr.Final, tr.GoalMet)
	}
}

// A /btw side question is answered in its own no-tools turn between steps, and
// that answer does NOT become the task's final — the task keeps going.
func TestRunAnswersAside(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "coverage is about 80%"}, // consumed by the aside answer
		{Role: "assistant", Content: "task finished"},         // the main task's finish
	}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 10)
	asked := false
	a.SetAsides(func() []string {
		if asked {
			return nil
		}
		asked = true
		return []string{"what's the test coverage?"}
	})

	tr, _ := a.Run(context.Background(), "do the thing")
	if !rt.has("aside") {
		t.Error("no aside event emitted for the /btw question")
	}
	if tr.Final != "task finished" {
		t.Errorf("final = %q — the aside answer must not become the task's final", tr.Final)
	}
}

// A model that double-encodes params as a JSON string AND puts a param at the top
// level (e.g. path) must not lose the top-level one.
func TestParseArgsStringParamsKeepsSiblings(t *testing.T) {
	action, params, _ := parseArgs(`{"action":"write","path":"x.txt","params":"{\"content\":\"y\"}"}`)
	if action != "write" {
		t.Errorf("action = %q, want write", action)
	}
	if params["path"] != "x.txt" {
		t.Errorf("top-level path lost: %+v", params)
	}
	if params["content"] != "y" {
		t.Errorf("content = %v, want y", params["content"])
	}
}

// A verdict must be COMMITTED to — a line that begins with the token — not
// merely mentioned. The old rule was "any bare done token as long as no more
// token appears anywhere", which read a judge saying the work is NOT done as
// saying it is. That is the one direction a mistake here must be impossible in:
// a wrong DONE closes a goal on unfinished work, a wrong unclear just keeps it
// going.
func TestParseVerdict(t *testing.T) {
	cases := []struct {
		in       string
		want     judgeVerdict
		wantMiss string
	}{
		{"DONE", judgeDone, ""},
		{"**DONE**", judgeDone, ""},
		{"DONE — no more work remains", judgeDone, ""}, // a committed DONE, not a MORE
		{"MORE: add the tests", judgeMore, "add the tests"},
		// Negation, quotation and echo: all previously accepted as a met goal.
		{"The task is not done yet.", judgeUnclear, ""},
		{"The agent said \"DONE\", but the report is absent.", judgeUnclear, ""},
		{"The task is DONE.", judgeUnclear, ""},
		{"The plan needs MORE work: no tests yet", judgeUnclear, ""},
		{"MOREOVER, it looks done", judgeUnclear, ""},
		{"yeah looks fine to me", judgeUnclear, ""},
		{"", judgeUnclear, ""},
		// Both present: the skeptical one wins, wherever it sits.
		{"DONE\nMORE: tests are still failing", judgeMore, "tests are still failing"},
	}
	for _, tc := range cases {
		got, miss := parseVerdict(tc.in)
		if got != tc.want || miss != tc.wantMiss {
			t.Errorf("parseVerdict(%q) = (%d,%q), want (%d,%q)", tc.in, got, miss, tc.want, tc.wantMiss)
		}
	}
}

// Raised live, from an earlier, more aggressive 3: reported live, a model
// working through the workspace jail from a few different angles (an
// absolute path, then a couple of cwd variants) got cut off before it had
// room to work through the problem. New Agents must tolerate
// DefaultMaxStuckTurns consecutive unproductive turns (not the old 3) before
// even the FIRST nudge, when SetMaxStuckTurns is never called.
func TestNewDefaultsToTheRaisedStuckTolerance(t *testing.T) {
	if DefaultMaxStuckTurns != 8 {
		t.Fatalf("DefaultMaxStuckTurns = %d, want 8", DefaultMaxStuckTurns)
	}

	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	// A LITERAL 6 here, not derived from DefaultMaxStuckTurns — otherwise a
	// regression back to the old default would still pass (fewer replies than
	// whatever the constant currently says is a tautology, not a real check).
	// 6 is past the OLD aggressive default (3, would have nudged by turn 3)
	// but short of the new one (8).
	fake := &scriptLLM{replies: []llm.Message{
		bad, bad, bad, bad, bad, bad,
		toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`),
	}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 30) // no SetMaxStuckTurns call — real default in effect

	a.Run(context.Background(), "do x")
	if rt.has("nudge") {
		t.Error("a nudge fired within 6 consecutive failures — the old, lower default (3) is still in effect")
	}
}

// After the rethink nudge, a single further unproductive turn stops the run — the
// counter isn't reset on the nudge, so a degenerate model (which may think for
// minutes per turn) can't flail for another full budget before stopping.
func TestStuckStopsOneTurnAfterNudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	fake := &scriptLLM{replies: []llm.Message{bad, bad, bad, bad, bad, bad}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 30)
	a.SetMaxStuckTurns(3) // this test is about the mechanism, not the default's exact value

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.Stopped || !strings.Contains(tr.Final, "Stopped") {
		t.Fatalf("want a stuck-stop, got stopped=%v final=%q", tr.Stopped, tr.Final)
	}
	if tr.Steps != 4 { // 3 turns to the nudge, 1 more dud turn to stop
		t.Errorf("steps = %d, want 4", tr.Steps)
	}
	nudges := 0
	for _, k := range rt.kinds {
		if k == "nudge" {
			nudges++
		}
	}
	if nudges != 1 {
		t.Errorf("nudges = %d, want 1", nudges)
	}
}

// Requested: "the whole point of goal mode is a judge checks whether it
// actually finished or gave up, and if it gave up, on what" — a stuck-stop
// is a give-up just as much as a clean finalize is, so if real progress
// happened first (hadProductiveTurn), the judge must still get a chance to
// confirm the goal was ACTUALLY met despite the run technically stopping —
// GoalMet must be true even though Stopped is also true.
func TestStuckStopJudgesRealProgressAndCanConfirmGoalMet(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	fake := &scriptLLM{replies: []llm.Message{
		good,               // step1: real progress → hadProductiveTurn=true
		bad, bad, bad, bad, // steps 2-5: stuck (nudge at 4, stop at 5)
		{Role: "assistant", Content: "DONE"}, // the judge call the stuck-stop now triggers
	}}
	a := New(fake, reg, nil, nil, "", 30)
	a.SetMaxStuckTurns(3)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.Stopped {
		t.Fatal("want a stuck-stop (Stopped=true)")
	}
	if !tr.GoalMet {
		t.Error("want GoalMet=true — the judge, triggered by real progress before the stall, said DONE")
	}
}

// judgeGoal is an ISOLATED side call — it never sees msgs, only the "result"
// text it's handed. The stuck-stop path used to hand it a canned sentence
// ("assess whatever real progress is visible above") describing content the
// judge could never actually see. It must instead get something real:
// actionsDigest's own record of files touched / commands run.
func TestStuckStopJudgeSeesRealActionsDigestNotACannedSentence(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	badRun := toolCallReply("c", "run", `{"action":"shell","params":{"command":"go test ./..."}}`)
	fake := &scriptLLM{replies: []llm.Message{
		good,                           // step1: real progress → hadProductiveTurn=true
		badRun, badRun, badRun, badRun, // steps 2-5: stuck — "run" isn't registered, every call fails
		{Role: "assistant", Content: "DONE"}, // the judge call the stuck-stop triggers
	}}
	a := New(fake, reg, nil, nil, "", 30)
	a.SetMaxStuckTurns(3)
	a.SetGoalLoop(3, false)

	if _, err := a.Run(context.Background(), "do x"); err != nil {
		t.Fatal(err)
	}
	if len(fake.lastMsgs) == 0 {
		t.Fatal("judge never ran")
	}
	prompt := fake.lastMsgs[len(fake.lastMsgs)-1].Content
	if strings.Contains(prompt, "assess whatever real progress is visible above") {
		t.Errorf("judge prompt still claims it can see \"above\" — it's an isolated call, it never could:\n%s", prompt)
	}
	if !strings.Contains(prompt, "commands run") || !strings.Contains(prompt, "go test ./...") {
		t.Errorf("judge prompt missing the real actions digest, got:\n%s", prompt)
	}
}

// Same gap, for the NORMAL (non-give-up) judge call this time: reported live,
// a run that did real file/run work but then finalized with a BLANK final
// turn (no written summary) fed the judge only that empty string — the judge
// had nothing to go on and almost certainly can't confirm anything. It must
// get actionsDigest's real record too, not just this turn's own content.
func TestNormalJudgeSeesRealActionsDigestEvenWithBlankFinalContent(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fileWrite := toolCallReply("c", "file", `{"action":"write","params":{"path":"x.txt","content":"hi"}}`)
	fake := &scriptLLM{replies: []llm.Message{
		fileWrite,
		{Role: "assistant", Content: ""},     // blank finalize — real work happened, but no summary
		{Role: "assistant", Content: "DONE"}, // the judge call
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	if _, err := a.Run(context.Background(), "do x"); err != nil {
		t.Fatal(err)
	}
	if len(fake.lastMsgs) == 0 {
		t.Fatal("judge never ran")
	}
	prompt := fake.lastMsgs[len(fake.lastMsgs)-1].Content
	if !strings.Contains(prompt, "files touched") || !strings.Contains(prompt, "x.txt") {
		t.Errorf("normal-path judge prompt missing the real actions digest, got:\n%s", prompt)
	}
}

// The stuck-stop judge call must NOT fire when nothing ever actually
// succeeded — a run where every turn failed or repeated from the very start
// has an obvious answer ("not done"); spending an extra judge call on it adds
// nothing.
func TestStuckStopSkipsJudgeWithNoProductiveTurn(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	fake := &scriptLLM{replies: []llm.Message{bad, bad, bad, bad}}
	a := New(fake, reg, nil, nil, "", 30)
	a.SetMaxStuckTurns(3)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.Stopped || tr.GoalMet {
		t.Errorf("stopped=%v goalMet=%v, want stopped=true goalMet=false", tr.Stopped, tr.GoalMet)
	}
	if strings.Contains(buf.String(), "goal judge") {
		t.Errorf("judge ran despite no productive turn ever happening:\n%s", buf.String())
	}
}

// Reported live: a single bad tool call, repeated from the very first turn
// until the stuck-stop, read as having killed the whole standing goal
// ("неправильный вызов тула - разорвал гоал") — the judge is correctly skipped
// here (no productive turn ever happened, see the test above), but the goal
// itself is NOT abandoned: it stays "incomplete" and resumable. The final
// message must say so, not just report the generic stuck-stop.
func TestStuckStopWithoutProductiveTurnStillPointsAtGoalResume(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	fake := &scriptLLM{replies: []llm.Message{bad, bad, bad, bad}}
	a := New(fake, reg, nil, nil, "", 30)
	a.SetMaxStuckTurns(3)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.Stopped || tr.GoalMet {
		t.Fatalf("stopped=%v goalMet=%v, want stopped=true goalMet=false", tr.Stopped, tr.GoalMet)
	}
	if !strings.Contains(tr.Final, "/goal go") {
		t.Errorf("stuck-stop with an active goal loop must still point at /goal go, got:\n%s", tr.Final)
	}
}

// A resume (/goal go) that stumbles again immediately — same bad tool call
// from turn 1, zero productive turns THIS run — must still let the judge run
// when an EARLIER attempt at the same standing goal made real progress
// (SetPriorGoalProgress(true), what cmd/agent's finishGoal/setGoal persist and
// replay). Without this, hadProductiveTurn resetting to false on every single
// Run call meant a resume could stumble forever and never once reach a judge,
// even though real work happened before. Contrast with
// TestStuckStopSkipsJudgeWithNoProductiveTurn, which has no prior progress at
// all and correctly skips the judge.
func TestStuckStopCreditsPriorGoalProgressOnResume(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	fake := &scriptLLM{replies: []llm.Message{
		bad, bad, bad, bad,
		{Role: "assistant", Content: "DONE"}, // the judge call this resume now triggers
	}}
	a := New(fake, reg, nil, nil, "", 30)
	a.SetMaxStuckTurns(3)
	a.SetGoalLoop(3, false)
	a.SetPriorGoalProgress(true)

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.Stopped {
		t.Fatal("want a stuck-stop (Stopped=true)")
	}
	if !tr.GoalMet {
		t.Error("want GoalMet=true — prior progress must let the judge run even with zero productive turns this run")
	}
}

// Same reasoning as the stuck-stop case, for the OTHER give-up path: running
// out of the step budget is just as much a give-up, and real progress before
// that must still get a judge chance — here the judge says MORE, which must
// surface as tr.Missing for the caller to persist.
func TestStepExhaustionJudgesRealProgressAndRecordsMissing(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	fake := &scriptLLM{replies: []llm.Message{
		good, good, good, // 3 tool-call turns exactly fill maxSteps=3 — never reaches a clean finalize
		{Role: "assistant", Content: "MORE: needs step two"}, // the judge call step-exhaustion now triggers
	}}
	a := New(fake, reg, nil, nil, "", 3) // maxSteps=3: exhausted right after the 3rd tool-call turn
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.Stopped {
		t.Fatal("want Stopped=true — ran out of steps")
	}
	if tr.GoalMet {
		t.Error("want GoalMet=false — the judge said MORE, not DONE")
	}
	if tr.Missing != "needs step two" {
		t.Errorf("Missing = %q, want %q", tr.Missing, "needs step two")
	}
	if !strings.Contains(tr.Final, "/goal go") || !strings.Contains(tr.Final, "needs step two") {
		t.Errorf("Final must point at /goal go and repeat the missing gap, got:\n%s", tr.Final)
	}
}

// judgeOnGiveUp must not just decide tr.GoalMet silently — it emits a "judge"
// trace event too, the same on-screen signal the normal re-feed path already
// gives on a confirmed DONE. Reported live: /goal gave no visible indication of
// what the judge decided when a run gave up early (stuck-stop or step-exhaustion)
// — the verdict only ever reached goalState.Missing, surfaced later via /goal or
// /status.
func TestJudgeOnGiveUpEmitsATraceEvent(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	bad := toolCallReply("c", "calc", `{"action":"","params":{}}`)
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{
		good,
		bad, bad, bad, bad,
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, rt, "", 30)
	a.SetMaxStuckTurns(3)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do x")
	if !tr.GoalMet {
		t.Fatal("want GoalMet=true")
	}
	if !rt.sawJudge || !rt.judgeDone {
		t.Errorf("want a \"judge\" event with done=true, got sawJudge=%v done=%v kinds=%v", rt.sawJudge, rt.judgeDone, rt.kinds)
	}
}

// Same as above for the step-exhaustion give-up path, and for a MORE verdict:
// the emitted event must carry the missing gap, not just a bare done=false.
func TestJudgeOnGiveUpEmitsMissingGapOnMoreVerdict(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	good := toolCallReply("c", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{
		good, good, good, // fills maxSteps=3 — never reaches a clean finalize
		{Role: "assistant", Content: "MORE: needs step two"},
	}}
	a := New(fake, reg, nil, rt, "", 3)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "do x")
	if tr.GoalMet {
		t.Fatal("want GoalMet=false")
	}
	if !rt.sawJudge || rt.judgeDone || rt.judgeMissing != "needs step two" {
		t.Errorf("want a \"judge\" event with done=false missing=%q, got sawJudge=%v done=%v missing=%q",
			"needs step two", rt.sawJudge, rt.judgeDone, rt.judgeMissing)
	}
}

// An empty-action error must stay a single clean line — no full schema dump, no
// learned hints piled on (that buries the example for a weak model).
func TestEmptyActionErrorStaysTerse(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	kb.Add(knowledge.Pitfall{Domain: "calc", ErrorPattern: "no action given", Context: "calc", ProvenFix: "provide an action"})
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c", "calc", `{"action":"","params":{}}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, reg, kb, nil, "", 5)

	tr, _ := a.Run(context.Background(), "x")
	obs := toolObservation(tr.Messages)
	if len(obs) == 0 {
		t.Fatal("no observation")
	}
	c := obs[0].Content
	if !strings.Contains(c, "no action given") {
		t.Errorf("want the no-action message, got: %s", c)
	}
	if strings.Contains(c, "usage:") || strings.Contains(c, "Hints from past runs") {
		t.Errorf("empty-action error should stay terse, got:\n%s", c)
	}
}

func TestRunWrongToolHint(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewWeb(nil, false))
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "calc", `{"action":"search","params":{"query":"x"}}`),
		{Role: "assistant", Content: "ok"},
	}}
	a := New(fake, reg, nil, nil, "", 5)

	tr, _ := a.Run(context.Background(), "search for x")
	if got := toolObservation(tr.Messages); len(got) == 0 ||
		!strings.Contains(got[0].Content, `belongs to tool "web"`) {
		t.Errorf("wrong-tool correction not surfaced: %+v", got)
	}
}

// TestBeforeTurnInjectsBetweenTurns proves the /btw seam: a hook registered via
// SetBeforeTurn feeds messages into the working set BETWEEN turns of a live run,
// so a note dropped after the first turn reaches the model on the next one —
// without interrupting the loop.
func TestBeforeTurnInjectsBetweenTurns(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	calls := 0
	a.SetBeforeTurn(func() []llm.Message {
		calls++
		if calls == 2 { // a note dropped after the first turn, mid-run
			return []llm.Message{llm.User("[by the way] use tabs")}
		}
		return nil
	})
	if _, err := a.Run(context.Background(), "compute"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, m := range fake.lastMsgs { // messages the model saw on the final (2nd) turn
		if m.Role == "user" && strings.Contains(m.Content, "[by the way] use tabs") {
			found = true
		}
	}
	if !found {
		t.Fatalf("beforeTurn note never reached the model on the next turn")
	}
	if calls < 2 {
		t.Errorf("beforeTurn called %d times, want it fired each turn", calls)
	}
}

// TestAnswerAsideSnapshotDoesNotRaceWithReset reproduces the idle /btw data
// race: the caller (mirroring tui.go's stIdle handler) launches AnswerAside on
// its own goroutine while the user is free to run Reset() (/clear) from the
// idle prompt. Before the fix, AnswerAside read a.history/a.system live from
// that goroutine, racing Reset()'s unsynchronized write. The fix has the
// caller capture base (System()+History()) synchronously, BEFORE starting the
// goroutine, so the goroutine never touches Agent fields at all. Run with
// -race: this must stay clean.
func TestAnswerAsideSnapshotDoesNotRaceWithReset(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})

	// Captured synchronously, before the goroutine starts — the snapshot the
	// fix requires.
	base := append([]llm.Message{llm.System(a.System())}, a.History()...)

	done := make(chan struct{})
	go func() {
		a.AnswerAside(context.Background(), base, "what happened?")
		close(done)
	}()
	a.Reset() // the idle /clear equivalent, run concurrently with the aside
	<-done
}

// Reported live: "(goal not confirmed complete — stopped after 3/255 continues;
// the model finished without further progress.)" — a goal run ended with 252
// returns unspent and no judge call at all. The old switch only judged when the
// model had acted SINCE the last re-feed, so a model that idled, got its one
// nudge, and idled again matched neither case and fell straight out to the
// final. Same disease as an unclear verdict ending the run: the goal died
// neither on an explicit DONE, nor on the TTL, nor on the user turning it off.
// The nudge is a cheaper first move, not a replacement for judgment.
func TestRunJudgesAModelThatIdlesAgainAfterItsNudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "first pass done"}, // finalize 1
		{Role: "assistant", Content: "MORE: no report"}, // judge → re-feed (returns=1)
		{Role: "assistant", Content: "I'm finished"},    // idle: nothing done since the re-feed → nudge
		{Role: "assistant", Content: "really finished"}, // idle AGAIN, nudge spent → must still judge
		{Role: "assistant", Content: "MORE: still no report"},
		calcCall(), // the second re-feed put it back to work
		{Role: "assistant", Content: "report written"}, // finalize
		{Role: "assistant", Content: "DONE"},           // judge confirms
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(5, true) // idle nudge on — the dead end needed it to be spent first

	tr, _ := a.Run(context.Background(), "write the report")
	if tr.Returns != 2 {
		t.Errorf("returns = %d, want 2 — a second idle finalize must reach the judge, not end the run", tr.Returns)
	}
	if !tr.GoalMet {
		t.Error("GoalMet = false, want true — the run kept going and the judge eventually said DONE")
	}
	if tr.Final != "report written" {
		t.Errorf("final = %q, want the run to have continued past the idle turns", tr.Final)
	}
}

// The idle nudge still comes FIRST, though: it costs no judge call and spends no
// return, so a model that just needs one push shouldn't burn budget to get it.
func TestRunStillNudgesAnIdleModelBeforeSpendingAReturn(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "first pass done"}, // finalize 1
		{Role: "assistant", Content: "MORE: no report"}, // judge → re-feed (returns=1)
		{Role: "assistant", Content: "I'm finished"},    // idle → nudge, NOT a judge call
		calcCall(), // the nudge worked
		{Role: "assistant", Content: "report written"}, // finalize
		{Role: "assistant", Content: "DONE"},           // judge confirms
	}}
	a := New(fake, reg, nil, rt, "", 20)
	a.SetGoalLoop(5, true)

	tr, _ := a.Run(context.Background(), "write the report")
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 — the idle nudge must not spend a return", tr.Returns)
	}
	if !tr.GoalMet {
		t.Error("GoalMet = false, want true")
	}
	judgings := 0
	for _, k := range rt.kinds {
		if k == "judging" {
			judgings++
		}
	}
	if judgings != 2 {
		t.Errorf("judge ran %d time(s), want 2 — the idle turn must be nudged, not judged", judgings)
	}
}

// …but when the run IS the standing goal, a prose answer may be the whole job
// ("explain X"). Skipping the judge there left the goal open for good.
func TestAProseAnswerToTheGoalItselfIsJudged(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "X works like this: …"},
		{Role: "assistant", Content: "DONE"}, // the judge
	}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetGoalLoop(3, true)
	a.SetGoalText("explain how X works" + CorrectionsBlock([]string{"keep it short"}))

	tr, _ := a.Run(context.Background(), "explain how X works")
	if !tr.GoalMet {
		t.Errorf("goal met = false after %d call(s) — a prose answer to the goal itself was never judged", fake.i)
	}

	// An errand while that goal stands is still a plain answer, not judged.
	fake = &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "it's 4"}}}
	a = New(fake, reg, nil, nil, "", 10)
	a.SetGoalLoop(3, true)
	a.SetGoalText("explain how X works")
	if tr, _ := a.Run(context.Background(), "what is 2+2"); tr.Returns != 0 || fake.i != 1 {
		t.Errorf("errand: returns=%d calls=%d — want one call, no judge", tr.Returns, fake.i)
	}

	// Nor is an errand that happens to be the goal's first paragraph.
	fake = &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "here's A"},
		{Role: "assistant", Content: "DONE"}, // what a judge asked here would say
	}}
	a = New(fake, reg, nil, nil, "", 10)
	a.SetGoalLoop(3, true)
	a.SetGoalText("explain A\n\nthen explain B")
	if tr, _ := a.Run(context.Background(), "explain A"); tr.GoalMet || fake.i != 1 {
		t.Errorf("first-paragraph errand: met=%v calls=%d — want one call, no judge", tr.GoalMet, fake.i)
	}
}

// A question back to the user is the judge's call, not the agent's: a weak model
// given a way to ask would ask instead of working. The judge hands control back
// on ASK — the goal stands, no return is spent — and re-feeds on MORE, a
// question the agent could have answered itself. After tool use too.
func TestTheJudgeDecidesWhetherAQuestionGoesToTheUser(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	run := func(judge llm.Message, rest ...llm.Message) (Transcript, *scriptLLM) {
		replies := append([]llm.Message{
			calcCall(), // it looked at something first
			{Role: "assistant", Content: "Should the report go to staging or prod?"},
			judge,
		}, rest...)
		fake := &scriptLLM{replies: replies}
		a := New(fake, reg, nil, nil, "", 20)
		a.SetGoalLoop(3, true)
		a.SetGoalText("ship the report")
		tr, _ := a.Run(context.Background(), "ship the report")
		return tr, fake
	}

	tr, _ := run(llm.Message{Role: "assistant", Content: "ASK: staging or prod"})
	if tr.Returns != 0 || tr.GoalMet || tr.Asked != "staging or prod" || tr.Final != "Should the report go to staging or prod?" {
		t.Errorf("ASK: returns=%d met=%v asked=%q final=%q — want control back with the question, the goal standing", tr.Returns, tr.GoalMet, tr.Asked, tr.Final)
	}
	if strings.Contains(tr.Final, "not confirmed") {
		t.Errorf("a question back is not a stalled goal: %q", tr.Final)
	}

	tr, _ = run(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "j", Name: "ask_user", Arguments: `{"question":"staging or prod"}`}}})
	if tr.Asked != "staging or prod" || tr.Returns != 0 {
		t.Errorf("ask_user(): asked=%q returns=%d — want the same as ASK", tr.Asked, tr.Returns)
	}

	tr, _ = run(llm.Message{Role: "assistant", Content: "MORE: the deploy config says staging — read it"},
		toolCallReply("c2", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`), llm.Message{Role: "assistant", Content: "sent to staging"}, llm.Message{Role: "assistant", Content: "DONE"})
	if tr.Returns != 1 || !tr.GoalMet || tr.Asked != "" {
		t.Errorf("MORE: returns=%d met=%v asked=%q — want the goal re-fed and then met", tr.Returns, tr.GoalMet, tr.Asked)
	}
}

// The user's reply to that question carries the goal on: it is judged like the
// goal itself even when the model only acknowledges it in prose, and the judge
// is told the question was asked and this is the answer.
func TestTheAnswerToAQuestionCarriesTheGoalOn(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "Understood, staging it is."},
		{Role: "assistant", Content: "MORE: nothing sent yet"}, // the judge
		calcCall(),
		{Role: "assistant", Content: "sent to staging"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetGoalLoop(3, true)
	a.SetGoalText("ship the report")
	a.SetPendingQuestion("staging or prod")
	tr, _ := a.Run(context.Background(), "staging")
	if !tr.GoalMet || tr.Returns != 1 {
		t.Errorf("met=%v returns=%d — the answer was taken as a side question, not the goal going on", tr.GoalMet, tr.Returns)
	}
}

// /goal go while a question stands is a resume, not the answer: the judge must
// not be told the user replied.
func TestAResumeIsNotTheAnswer(t *testing.T) {
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetGoalText("ship the report")
	a.SetGoalGap("your answer: staging or prod")
	a.SetPendingQuestion("staging or prod")
	if note := a.priorGapNote(0, "ship the report"); strings.Contains(note, "is their answer") || !strings.Contains(note, "your answer: staging or prod") {
		t.Errorf("resume note = %q — want the question still standing", note)
	}
	if note := a.priorGapNote(0, "staging"); !strings.Contains(note, "is their answer") {
		t.Errorf("answer note = %q — want the judge told this is the answer", note)
	}
}

// A question the run gave up on (steps ran out mid-question) is still a question:
// the goal waits on the user, it is not "not confirmed — /goal go".
func TestAGiveUpOnAQuestionWaitsForTheUser(t *testing.T) {
	ask := toolCallReply("c1", "calc", `{"action":"calculate","params":{"expression":"1+1"}}`)
	ask.Content = "Should the report go to staging or prod?"
	fake := &scriptLLM{replies: []llm.Message{
		ask,
		toolCallReply("c2", "calc", `{"action":"calculate","params":{"expression":"2+2"}}`),
		{Role: "assistant", Content: "ASK: staging or prod"}, // the give-up judge
	}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 2)
	a.SetGoalLoop(3, true)
	a.SetGoalText("ship the report")
	tr, _ := a.Run(context.Background(), "ship the report")
	if tr.Asked != "staging or prod" {
		t.Fatalf("asked = %q, final = %q — the give-up lost the question", tr.Asked, tr.Final)
	}
	if !strings.Contains(tr.Final, "waiting for your answer") || strings.Contains(tr.Final, "/goal go") {
		t.Errorf("final = %q — want it waiting on the answer, not pushing /goal go", tr.Final)
	}
}

// ASK on a reply that asks nothing is the judge misreading or being steered:
// handing back control would leave the user nothing to answer.
func TestAskOnAReplyWithNoQuestionIsNoVerdict(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "Report deployed."},
		{Role: "assistant", Content: "ASK: confirm it looks right"}, // the judge, steered
		{Role: "assistant", Content: "ASK: confirm it looks right"}, // its retry
		calcCall(),
		{Role: "assistant", Content: "checked the output"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetGoalLoop(3, true)
	a.SetGoalText("ship the report")
	tr, _ := a.Run(context.Background(), "ship the report")
	if tr.Asked != "" || tr.Returns != 1 || !tr.GoalMet {
		t.Errorf("asked=%q returns=%d met=%v — want no hand-back, the goal re-fed and then met", tr.Asked, tr.Returns, tr.GoalMet)
	}
}

// A prose reply to the goal itself that the judge finds incomplete is re-fed,
// with no tool use at all — the v0.71.0 rule that handed every such reply back
// is gone; only ASK hands back.
func TestAProseReplyJudgedMoreIsReFed(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "X is a thing."},
		{Role: "assistant", Content: "MORE: no example"},
		{Role: "assistant", Content: "X is a thing, e.g. this."},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetGoalLoop(3, true)
	a.SetGoalText("explain X")
	tr, _ := a.Run(context.Background(), "explain X")
	if tr.Returns != 1 || !tr.GoalMet {
		t.Errorf("returns=%d met=%v — want one re-feed, then met", tr.Returns, tr.GoalMet)
	}
}

func TestJudgeAskVerdictParsing(t *testing.T) {
	cases := []struct {
		reply llm.Message
		want  judgeVerdict
		q     string
	}{
		{llm.Message{Content: "ASK: which database"}, judgeAsk, "which database"},
		{llm.Message{Content: "**ASK:** which database"}, judgeAsk, "which database"},
		{llm.Message{Content: "Ask the agent to read the config.\nMORE: config unread"}, judgeMore, "config unread"},
		{llm.Message{Content: "Ask yourself whether it works"}, judgeUnclear, ""}, // no colon: prose, not a verdict
		{llm.Message{Content: "**ASK:**"}, judgeUnclear, ""},                      // formatting is not a question
		{llm.Message{Content: "ASK: ___"}, judgeUnclear, ""},
		{llm.Message{Content: "ASK: which database\nMORE: tests"}, judgeMore, "tests"},
		{llm.Message{Content: "ASK: staging or prod — MORE: tests were never run"}, judgeMore, "tests were never run"},
		{llm.Message{Content: "DONE\nASK: which database"}, judgeAsk, "which database"},
		{llm.Message{Reasoning: "ASK: which database"}, judgeUnclear, ""}, // never from a draft
		{llm.Message{ToolCalls: []llm.ToolCall{{Name: "ask_user", Arguments: `{"question":""}`}}}, judgeUnclear, ""},
		{llm.Message{Content: "DONE", ToolCalls: []llm.ToolCall{{Name: "ask_user", Arguments: `{"question":""}`}}}, judgeDone, ""}, // an empty ask doesn't hide a DONE
		{llm.Message{ToolCalls: []llm.ToolCall{{Name: "ask_user", Arguments: `{"question":"q"}`}, {Name: "more", Arguments: `{"missing":"m"}`}}}, judgeMore, "m"},
		{llm.Message{ToolCalls: []llm.ToolCall{{Name: "done", Arguments: `{}`}, {Name: "ask_user", Arguments: `{"question":"q"}`}}}, judgeAsk, "q"},
		{llm.Message{Content: "ASK: q", ToolCalls: []llm.ToolCall{{Name: "done", Arguments: `{}`}}}, judgeAsk, "q"},
	}
	for i, c := range cases {
		c.reply.Role = "assistant"
		v, q, _ := parseJudgeReply(c.reply)
		if v != c.want || q != c.q {
			t.Errorf("case %d: %v %q, want %v %q", i, v, q, c.want, c.q)
		}
	}
}

// A wrong call is answered with a filled-in correct one ahead of the schema: a
// weak model copies an example far more reliably than it builds a call from types.
func TestAMisusedToolGetsACopyableExample(t *testing.T) {
	wrote := ""
	file := tool.NewDomain(tool.DomainSpec{
		Name: "file", Summary: "Files.",
		Actions: []tool.Action{{Name: "write", Mutates: true,
			Params: []tool.Param{tool.Req("path", "str"), tool.Req("content", "str")},
			Run: func(_ context.Context, a tool.Args) tool.Result {
				wrote = a.Str("path") + "=" + a.Str("content")
				return tool.Ok("written")
			}}},
	})
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("1", "file", `{"action":"write","params":{"path":"notes.txt","text":"hi"}}`),
		{Role: "assistant", Content: "ok"},
	}}
	a := New(fake, tool.NewRegistry(file), nil, nil, "", 5)
	tr, _ := a.Run(context.Background(), "write notes")
	var result string
	for _, m := range tr.Messages {
		if m.Role == "tool" {
			result = m.Content
		}
	}
	want := `{"action":"write","params":{"path":"notes.txt","content":"<content>"}}`
	if !strings.Contains(result, want) {
		t.Errorf("the error reply carries no copyable call:\n%s", result)
	}
	if i, j := strings.Index(result, want), strings.Index(result, "file usage:"); i < 0 || j < 0 || i > j {
		t.Error("the example does not lead the schema")
	}
	if wrote != "" {
		t.Errorf("the wrong call ran: %q", wrote)
	}

	// An action of another tool gets that tool's example, the one the error
	// sends the model to — even when nothing else about the call was wrong.
	web := tool.NewDomain(tool.DomainSpec{
		Name: "web", Summary: "Web.",
		Actions: []tool.Action{{Name: "fetch",
			Params: []tool.Param{tool.Req("url", "str")},
			Run:    func(context.Context, tool.Args) tool.Result { return tool.Ok("page") }}},
	})
	fake = &scriptLLM{replies: []llm.Message{
		toolCallReply("1", "file", `{"action":"fetch","params":{"url":"https://example.com"}}`),
		{Role: "assistant", Content: "ok"},
	}}
	a = New(fake, tool.NewRegistry(file, web), nil, nil, "", 5)
	tr, _ = a.Run(context.Background(), "fetch it")
	for _, m := range tr.Messages {
		if m.Role == "tool" {
			result = m.Content
		}
	}
	if !strings.Contains(result, "A correct web call") || !strings.Contains(result, `{"action":"fetch","params":{"url":"https://example.com"}}`) {
		t.Errorf("an action of another tool got no example for that tool:\n%s", result)
	}
}

// A tool-less reply still never reaches the judge. The goal loop is in force for
// EVERY prompt while a goal stands (see the host's goalLoopBudget), so judging a
// plain conversational turn against the goal and re-feeding it would trap an
// ordinary question in the loop.
func TestRunStillSkipsTheJudgeForAToollessReply(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "just an answer"}}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetGoalLoop(3, true)

	tr, _ := a.Run(context.Background(), "hi")
	if tr.Returns != 0 {
		t.Errorf("returns = %d, want 0", tr.Returns)
	}
	if fake.i != 1 {
		t.Errorf("Chat calls = %d, want 1 (no judge, no nudge for a tool-less answer)", fake.i)
	}
}

// A compaction steer must actually reach the model's instruction, and must read
// as "prioritize this", not "discard the rest" — a recap that obeys "only keep
// X" literally strands the next task without what it needs to continue.
func TestCompactFocusReachesTheSummaryInstruction(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "answer A"},
		{Role: "assistant", Content: "answer B"},
		{Role: "assistant", Content: "SUMMARY"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.Run(context.Background(), "task 1")
	a.Run(context.Background(), "task 2")

	if _, err := a.Compact(context.Background(), "keep which trunk failed"); err != nil {
		t.Fatal(err)
	}
	sys := ""
	for _, m := range fake.lastMsgs {
		if m.Role == "system" {
			sys = m.Content
		}
	}
	if !strings.Contains(sys, "keep which trunk failed") {
		t.Errorf("system prompt = %q, want the caller's focus in it", sys)
	}
	if !strings.Contains(sys, "still keep whatever is needed to continue") {
		t.Errorf("system prompt = %q, want the steer framed as priority, not as discarding the rest", sys)
	}
}

// With no focus the instruction is exactly what it always was — an empty steer
// must not quietly reshape every automatic compaction.
func TestCompactWithoutFocusKeepsTheOriginalInstruction(t *testing.T) {
	plain, steered := compactSystem(""), compactSystem("  ")
	if plain != steered {
		t.Errorf("a whitespace-only focus changed the instruction:\n%q\nvs\n%q", plain, steered)
	}
	if strings.Contains(plain, "focus on") {
		t.Errorf("unfocused instruction mentions a focus: %q", plain)
	}
}

// The records are kept by the program, not written by the summarizer, so no
// focus, however aggressive, can drop the record of what was actually done.
func TestCompactFocusCannotDropTheActionDigests(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	a := New(&scriptLLM{}, reg, nil, nil, "", 5)
	a.history = []llm.Message{
		llm.User("set the module up"),
		{Role: "assistant", Content: "done",
			Record: "(actions this turn — commands run: go mod init x — FAILED: go.mod already exists;)"},
	}
	if _, err := a.Compact(context.Background(), "only mention the HTTP handler, nothing else"); err != nil {
		t.Fatal(err)
	}
	joined := ""
	for _, m := range a.history {
		joined += m.Record
	}
	if !strings.Contains(joined, "go.mod already exists") {
		t.Errorf("a focus dropped the verbatim action record:\n%s", joined)
	}
}

// The judge prompt must not send the checker after verification it cannot do —
// that was the live failure: "verify that it compiles" repeated forever by a
// checker with no tools.
func TestJudgeSystemForbidsAskingForChecksItCannotRun(t *testing.T) {
	if !strings.Contains(judgeSystem, "EVIDENCE") {
		t.Error("the judge prompt never mentions the evidence it is given")
	}
	if !strings.Contains(judgeSystem, "never ask for a check you are unable to perform") {
		t.Error("the judge prompt doesn't rule out demanding a check it has no tools for")
	}
}

// Reported live, with the debug log to prove it: a run on a 32.8k-token window
// went 5k → 20k → 44k tokens in two steps and blew past the window, and
// trimIfNearWindow never fired. Its arithmetic was self-consistent and wrong —
// two captured HTML pages estimate at 4 bytes/token to ~25k, just under the
// 27 880 trigger, while the server reported 43 816 for the same messages. HTML
// and minified JS tokenize at roughly half that assumed density, and that is
// exactly the content that blows a window up. The real figure is snapshotted
// every turn; the decision must be made against it.
func TestTrimUsesTheServersRealTokenCountNotAByteGuess(t *testing.T) {
	// Two "HTML pages" at the per-call byte cap, which the byte estimate reads
	// as ~25k tokens against a 27 880 trigger — not enough to trim on its own.
	page := strings.Repeat("<div class=\"x\">y</div>", 50_000/22)
	build := func() []llm.Message {
		msgs := []llm.Message{llm.System("sys"), llm.User("fix the app")}
		for i := 0; i < 2; i++ {
			msgs = append(msgs,
				toolCallReply(fmt.Sprintf("%d", i), "run", `{"action":"shell","params":{"command":"curl -s https://example.com"}}`),
				llm.Message{Role: "tool", Name: "run", Content: page})
		}
		for i := 0; i < trimKeepRecent; i++ { // the protected tail, all small
			msgs = append(msgs, llm.Message{Role: "assistant", Content: "ok"})
		}
		return msgs
	}

	const window = 32_800
	if freed := trimIfNearWindow(build(), window, 0, 0); freed != 0 {
		t.Fatalf("freed %d bytes with no real reading — this case is meant to sit just under the byte-estimate trigger", freed)
	}
	if freed := trimIfNearWindow(build(), window, estimateMsgTokens(build()), 43_816); freed == 0 {
		t.Error("nothing trimmed although the server reported 43816 tokens against a 32800 window")
	}
}

// The calibration folds the server's truth back into the byte proxy, and is
// clamped so a single odd reading can't send it trimming a whole run away.
func TestTokenScaleCalibratesAndIsClamped(t *testing.T) {
	msgs := []llm.Message{{Role: "tool", Content: strings.Repeat("x", 4000)}} // estimates as 1000 tokens
	if got := tokenScale(estimateMsgTokens(msgs), 2000); got != 2 {
		t.Errorf("scale = %v, want 2 (the server charged double the byte estimate)", got)
	}
	if got := tokenScale(estimateMsgTokens(msgs), 0); got != 1 {
		t.Errorf("scale with no reading = %v, want 1 (behave exactly as before)", got)
	}
	if got := tokenScale(estimateMsgTokens(msgs), 100_000); got != 4 {
		t.Errorf("scale = %v, want it clamped to 4", got)
	}
	if got := tokenScale(estimateMsgTokens(msgs), 1); got != 0.5 {
		t.Errorf("scale = %v, want it clamped to 0.5", got)
	}
}

// The agent's own prompt figure must move on MAIN turns and on nothing else:
// the judge, the reflection pass, Compact and /btw asides all share the client,
// so anything reading client.Context() gets repainted by whichever of them ran
// last. Reported live: right after /compact the UI meter fell from 134% to 1%,
// which was the size of the compaction request.
func TestPromptTokensTracksMainTurnsAndSurvivesACompact(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &ctxLLM{
		scriptLLM: scriptLLM{replies: []llm.Message{
			calcCall(),
			{Role: "assistant", Content: "all set"},
			{Role: "assistant", Content: "a recap"}, // Compact's own call
		}},
		// The main turns sit at 7000/7200; Compact's own request is tiny, exactly
		// the shape that repainted the live meter from 134% to 1%.
		ctxByCall: []int{7000, 7200, 439},
	}
	a := New(fake, reg, nil, nil, "", 20)

	if a.PromptTokens() != 0 {
		t.Errorf("PromptTokens = %d before any turn, want 0", a.PromptTokens())
	}
	if _, err := a.Run(context.Background(), "add two numbers"); err != nil {
		t.Fatal(err)
	}
	afterRun := a.PromptTokens()
	if afterRun == 0 {
		t.Fatal("PromptTokens stayed 0 after a run")
	}
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if got := a.PromptTokens(); got != afterRun {
		t.Errorf("PromptTokens = %d after /compact, want it unchanged at %d — a side call must not repaint the session's size", got, afterRun)
	}
}

// Reported live: eleven judge calls in one run, every one "reply=\"\"
// reasoning=<long>". The judge shares the main model's connection AND its
// reasoning settings, so on a reasoning model it thought as hard about a yes/no
// acceptance check as the main model did about the task, spent its whole output
// budget in reasoning_content, and never reached Content. Its conclusion was in
// that text the whole time — logged, and thrown away.
func TestParseReasonedVerdictRecoversAVerdictFromTheThinking(t *testing.T) {
	cases := []struct {
		name      string
		reasoning string
		want      judgeVerdict
		missing   string
	}{
		// DONE is never taken from thinking, however deliberate the line looks.
		// Caught live: a run where the model read the code, ran it, found the API
		// it depends on dead, and was then cut off mid-sentence came back
		// "verdict=done … goal_met=true" with nothing fixed. "Done." inside a
		// draft is a checklist entry, not a verdict, and no anchoring can tell
		// those apart because in thinking they are the same thing.
		{"plain done is NOT taken", "Let me check the evidence.\nThe report exists and the build passed.\nDONE", judgeUnclear, ""},
		{"decorated done is NOT taken", "Looks complete.\n**DONE**", judgeUnclear, ""},
		{"checklist done is NOT taken", "Progress so far:\nDone: read the code\nDone: ran it", judgeUnclear, ""},
		{"more with reason", "The report is there.\nMORE: no test results recorded", judgeMore, "no test results recorded"},
		{"more still recovered past a done", "DONE\nActually no.\nMORE: the build was never run", judgeMore, "the build was never run"},
		// Free-running thought is full of these words; only a line that BEGINS
		// with one is a verdict. Reading them loosely would turn "the task is not
		// done" into a false "goal met" — the one direction that must be
		// impossible.
		{"incidental done", "The task is not done yet and I am unsure.", judgeUnclear, ""},
		{"moreover", "Moreover, the report seems fine. I cannot tell.", judgeUnclear, ""},
		{"more mid-sentence", "I think MORE work is needed here", judgeUnclear, ""},
		{"nothing", "", judgeUnclear, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, missing := parseReasonedVerdict(c.reasoning)
			if got != c.want {
				t.Errorf("verdict = %v, want %v", got, c.want)
			}
			if missing != c.missing {
				t.Errorf("missing = %q, want %q", missing, c.missing)
			}
		})
	}
}

// Content still wins when it has a verdict: the thinking is a fallback, not a
// second opinion that can override what the judge actually committed to.
func TestJudgeContentWinsOverTheReasoning(t *testing.T) {
	reply := llm.Message{Role: "assistant", Content: "MORE: no report", Reasoning: "DONE"}
	v, missing, source := parseJudgeReply(reply)
	if v != judgeMore || missing != "no report" {
		t.Errorf("verdict = %v (%q), want more/\"no report\" — Content must win", v, missing)
	}
	if source != "content" {
		t.Errorf("source = %q, want \"content\"", source)
	}
}

// Caught live, within the hour of shipping the reasoning fallback: a run where
// the model read the code, ran it, found the API it depends on dead, and was
// then cut off mid-sentence (finish_reason=length, no content, no tool calls)
// came back "goal judge verdict=done … goal_met=true". Nothing had been fixed.
// A "DONE" inside a draft must never end a goal — only Content or a done() call
// is an explicit confirmation.
func TestRunNeverMarksAGoalMetFromAWordInTheJudgesThinking(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all set"},
		{Role: "assistant", Content: "", Reasoning: "Let me weigh this up.\nDONE"},
		{Role: "assistant", Content: "", Reasoning: "Still thinking.\nDONE"}, // the retry
	}}
	a := New(fake, reg, nil, nil, "", 2)
	a.SetGoalLoop(2, false)

	tr, _ := a.Run(context.Background(), "add two numbers")
	if tr.GoalMet {
		t.Error("GoalMet = true from a DONE found in the judge's draft — only Content or done() may end a goal")
	}
}

// A push shows what the model was told, and that is what it was told: the
// re-feed's opening is in the message the model got next.
func TestAPushCarriesWhatTheModelWasTold(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all set"},
		{Role: "assistant", Content: "MORE: the report is missing"},
		calcCall(),
		{Role: "assistant", Content: "now done"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, rt, "", 20)
	a.SetGoalLoop(3, false)
	tr, _ := a.Run(context.Background(), "write the report")
	if len(rt.told) != 1 || !strings.HasPrefix(rt.told[0], goalReturnPush) {
		t.Fatalf("told = %q, want the re-feed", rt.told)
	}
	var sent bool
	for _, m := range tr.Messages {
		sent = sent || m.Role == "user" && m.Content == rt.told[0]
	}
	if !sent {
		t.Error("what the screen says the model was told is not what it was sent")
	}
}

// A MORE is still worth recovering from the thinking: it cannot end anything,
// and it carries the "what's still missing" text that steers the next round —
// which is otherwise empty on every unreadable verdict.
func TestRunRecoversAMoreFromTheJudgesThinking(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	rt := &recTracer{}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all set"},
		{Role: "assistant", Content: "", Reasoning: "Weighing it up.\nMORE: the report is missing"},
		calcCall(),
		{Role: "assistant", Content: "now done"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, rt, "", 20)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "write the report")
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1", tr.Returns)
	}
	if !strings.Contains(rt.continueMissing, "the report is missing") {
		t.Errorf("re-feed missing-text = %q, want the text recovered from the judge's thinking", rt.continueMissing)
	}
}

// The judge's own connection, when one is configured.
func TestSetJudgeLLMRoutesJudgeCallsAwayFromTheMainModel(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	main := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all set"},
	}}
	judge := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "DONE"}}}
	a := New(main, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)
	a.SetJudgeLLM(judge)

	tr, _ := a.Run(context.Background(), "add two numbers")
	if judge.i != 1 {
		t.Errorf("judge connection saw %d call(s), want 1", judge.i)
	}
	if !tr.GoalMet {
		t.Error("GoalMet = false — the judge's own connection said DONE")
	}
}

// The judge log clipped the reasoning from the FRONT, which showed the goal
// being restated every time and never whether a verdict was reached. A verdict
// is at the end.
func TestClipTailKeepsTheEnd(t *testing.T) {
	if got := clipTail("abcdef", 3); got != "…def" {
		t.Errorf("clipTail = %q, want \"…def\"", got)
	}
	if got := clipTail("ab", 5); got != "ab" {
		t.Errorf("clipTail = %q, want it untouched when short enough", got)
	}
}

// Reported live: nine judge calls in one run, every one "finish_reason=length",
// and no way to tell from the log whether the cut came from the request's own
// max_tokens (raise it) or from the context window filling up (raising it
// changes nothing) — the two look identical without the completion size.
func TestJudgeCallLogsWhatItSpent(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &usageLLM{scriptLLM: scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all set"},
		{Role: "assistant", Content: "DONE"},
	}}, perCall: [2]int{300, 40}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	if _, err := a.Run(context.Background(), "add two numbers"); err != nil {
		t.Fatal(err)
	}
	// Three Chat calls happened; the judge's own spend must be the DELTA around
	// its call, not the cumulative total.
	p, c := judgeSpend(fake, 2*300, 2*40)
	if p != 300 || c != 40 {
		t.Errorf("judge spend = %d/%d, want 300/40 (one call's delta)", p, c)
	}
}

// A chatter with no usage counters reports nothing rather than breaking.
func TestJudgeUsageToleratesAChatterWithoutCounters(t *testing.T) {
	if p, c := judgeUsage(&scriptLLM{}); p != 0 || c != 0 {
		t.Errorf("usage = %d/%d, want 0/0", p, c)
	}
}

// usageLLM is a scriptLLM that also reports cumulative token counters, like the
// real client does.
type usageLLM struct {
	scriptLLM
	perCall     [2]int
	prompt, com int
}

func (u *usageLLM) Chat(ctx context.Context, msgs []llm.Message, tools []map[string]any) (llm.Message, error) {
	m, err := u.scriptLLM.Chat(ctx, msgs, tools)
	u.prompt += u.perCall[0]
	u.com += u.perCall[1]
	return m, err
}

func (u *usageLLM) Usage() (int, int) { return u.prompt, u.com }

// A reply carrying both done() and more() is a judge that has not settled, not a
// confirmation with a caveat. Taking whichever came first meant the verdict
// flipped with the order of the array.
func TestJudgeContradictoryToolCallsAreNotAConfirmation(t *testing.T) {
	doneCall := llm.ToolCall{ID: "1", Name: "done", Arguments: "{}"}
	moreCall := llm.ToolCall{ID: "2", Name: "more", Arguments: `{"missing":"tests fail"}`}
	for _, order := range [][]llm.ToolCall{{doneCall, moreCall}, {moreCall, doneCall}} {
		v, missing, _ := parseJudgeReply(llm.Message{Role: "assistant", ToolCalls: order})
		if v != judgeMore || missing != "tests fail" {
			t.Errorf("order %v → verdict %v (%q), want more/\"tests fail\"", order[0].Name+","+order[1].Name, v, missing)
		}
	}
	// done() while the text says otherwise is the same unsettled answer.
	v, missing, _ := parseJudgeReply(llm.Message{
		Role: "assistant", Content: "MORE: tests fail", ToolCalls: []llm.ToolCall{doneCall},
	})
	if v != judgeMore || missing != "tests fail" {
		t.Errorf("done() with contradicting text → %v (%q), want more", v, missing)
	}
}

// The judge has exactly two tools. Anything else is it trying to go and look at
// something it wasn't shown — which happened live, three calls running, the
// judge saying "I need to check the current state of main.go after the edit".
// It must not be read as a verdict.
func TestJudgeStrayToolCallIsNotAVerdict(t *testing.T) {
	v, _, source := parseJudgeReply(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
		{ID: "1", Name: "file", Arguments: `{"action":"read","params":{"path":"main.go"}}`},
	}})
	if v != judgeUnclear || source != "" {
		t.Errorf("stray tool call → %v (source %q), want unclear", v, source)
	}
	// done() next to that same request for evidence: the judge declared the
	// goal met while asking to see something it had not been shown.
	v, _, source = parseJudgeReply(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
		{ID: "1", Name: "done", Arguments: "{}"},
		{ID: "2", Name: "file", Arguments: `{"action":"read","params":{"path":"main.go"}}`},
	}})
	if v != judgeUnclear || source != "" {
		t.Errorf("done() plus a stray tool call → %v (source %q), want unclear", v, source)
	}
	// The same unsettled answer with DONE written in the text.
	v, _, source = parseJudgeReply(llm.Message{Role: "assistant", Content: "DONE", ToolCalls: []llm.ToolCall{
		{ID: "2", Name: "file", Arguments: `{"action":"read","params":{"path":"main.go"}}`},
	}})
	if v != judgeUnclear || source != "" {
		t.Errorf("DONE text plus a stray tool call → %v (source %q), want unclear", v, source)
	}
}

// Reported live: with "implement authentication and tests" outstanding, a
// follow-up "read README.md" was judged AS IF reading the README were the goal.
// The judge correctly said DONE, and the caller closed the authentication goal
// on the strength of it. The acceptance target must be the goal, not the errand.
func TestJudgeAcceptsAgainstTheStandingGoalNotTheRunsErrand(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "read it"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)
	a.SetGoalText("implement authentication and tests")

	if _, err := a.Run(context.Background(), "read README.md"); err != nil {
		t.Fatal(err)
	}
	sent := ""
	for _, m := range fake.lastMsgs { // the judge's own call
		if m.Role == "user" {
			sent = m.Content
		}
	}
	if !strings.Contains(sent, "implement authentication and tests") {
		t.Errorf("the judge was given the wrong acceptance target:\n%s", clip(sent, 300))
	}
	if strings.Contains(sent, "GOAL:\nread README.md") {
		t.Errorf("the run's errand was passed as the GOAL:\n%s", clip(sent, 300))
	}
}

// Without a standing goal the run's own request IS the goal.
func TestAcceptanceTargetFallsBackToTheRunsRequest(t *testing.T) {
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	if got := a.acceptanceTarget("do the thing"); got != "do the thing" {
		t.Errorf("target = %q, want the run's own request", got)
	}
	a.SetGoalText("  the standing goal  ")
	if got := a.acceptanceTarget("do the thing"); got != "the standing goal" {
		t.Errorf("target = %q, want the standing goal", got)
	}
}

// The calibration must divide the reading by the estimate of what was SENT. Using
// the current, larger set produced a ratio below 1 and shrank the very number it
// was meant to correct.
func TestTokenScaleUsesTheEstimateOfWhatWasActuallySent(t *testing.T) {
	// 6000 real tokens for a request that estimated at 6000 → no correction.
	if got := tokenScale(6000, 6000); got != 1 {
		t.Errorf("scale = %v, want 1", got)
	}
	// The same reading against the now-doubled set must NOT read as 0.5 — that
	// was the bug; the caller passes the sent estimate, so this stays 1.
	if got := tokenScale(6000, 6000); got < 1 {
		t.Errorf("scale = %v, want no shrinking", got)
	}
	if got := tokenScale(3000, 6000); got != 2 {
		t.Errorf("scale = %v, want 2 (the server charged double the sent estimate)", got)
	}
}

// The TTL bounds how many times a goal may be RE-FED, not whether the attempt it
// paid for gets graded. With ttl 1 the model's one re-feed could finish the work
// and the run still ended "not confirmed", because returns had hit the cap and
// the judge was skipped.
func TestTheAttemptTheTTLPaidForIsStillJudged(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "first pass"},
		{Role: "assistant", Content: "MORE: no report"}, // → the one re-feed
		calcCall(), // the model finishes the work
		{Role: "assistant", Content: "report written"},
		{Role: "assistant", Content: "DONE"}, // the judge on the final attempt
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(1, false)

	tr, _ := a.Run(context.Background(), "write the report")
	if !tr.GoalMet {
		t.Error("the attempt the TTL funded was never judged — goal left unconfirmed although it was finished")
	}
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 (the judge must not buy another attempt past the TTL)", tr.Returns)
	}
}

// Project acceptance criteria add to what counts as done; they must never be
// able to redefine, replace or excuse the goal. The goal stays the thing being
// accepted, the criteria only say what else to look for, and the evidence stays
// what the decision is made from.
func TestJudgeCriteriaAddToTheGoalWithoutReplacingIt(t *testing.T) {
	plain := judgeSystemWith("")
	if plain != judgeSystem {
		t.Error("empty criteria changed the instruction")
	}
	if judgeSystemWith("   ") != judgeSystem {
		t.Error("whitespace-only criteria changed the instruction")
	}
	with := judgeSystemWith("a fix is not done until the tests were actually RUN")
	if !strings.HasPrefix(with, judgeSystem) {
		t.Error("the criteria displaced the base instruction instead of adding to it")
	}
	if !strings.Contains(with, "tests were actually RUN") {
		t.Error("the criteria never reach the judge")
	}
	if !strings.Contains(with, "never replace the goal") {
		t.Error("nothing tells the judge the criteria cannot override the goal")
	}
}

// End to end: the criteria must land in the judge's own system message, and the
// goal must still be the acceptance target alongside them.
func TestJudgeCallCarriesTheCriteriaAndStillTheGoal(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "all set"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)
	a.SetGoalText("ship the parser")
	a.SetJudgeCriteria("tests must have been RUN, not just written")

	if _, err := a.Run(context.Background(), "do it"); err != nil {
		t.Fatal(err)
	}
	var system, user string
	for _, m := range fake.lastMsgs { // the judge's own call
		switch m.Role {
		case "system":
			system = m.Content
		case "user":
			user = m.Content
		}
	}
	if !strings.Contains(system, "tests must have been RUN") {
		t.Errorf("criteria missing from the judge's instruction:\n%s", clipTail(system, 300))
	}
	if !strings.Contains(user, "ship the parser") {
		t.Errorf("the goal is no longer the acceptance target:\n%s", clip(user, 200))
	}
}

// Everything the harness injects arrives as role "user". The learning pass was
// told all of it was the user's intent.
func TestIsHarnessMessageSpotsOurOwnInjections(t *testing.T) {
	ours := []string{goalReturn("ship it", "no tests"), idleNudge, refusalNudge, emptyReplyNudge, stuckNudgeRepeat, stuckNudgeFailing}
	for _, m := range ours {
		if !IsHarnessMessage(m) {
			t.Errorf("harness message not recognized: %q", clip(m, 60))
		}
	}
	theirs := []string{"fix the parser", "The GOAL is a moving target, please help", "why is this failing?"}
	for _, m := range theirs {
		if IsHarnessMessage(m) {
			t.Errorf("a real user message was taken for harness text: %q", m)
		}
	}
}

// The eligibility gates must be applied BEFORE the cut to three. Query ranks on
// loose word overlap, while the real gates are an exact substring and a matching
// action — so lessons that merely share vocabulary could take all three slots and
// then each fail the substring test, leaving no hint at all.
func TestHintsFilterBeforeTruncatingToThree(t *testing.T) {
	kb, _ := knowledge.Open(filepath.Join(t.TempDir(), "k.json"))
	// Four decoys that share words with the error but cannot substring-match,
	// plus the one lesson that does. All are ranked by overlap first.
	for i, decoy := range []string{
		"missing required param(s) for the alpha action",
		"missing required param(s) for the beta action",
		"missing required param(s) for the gamma action",
		"missing required param(s) for the delta action",
	} {
		kb.Add(knowledge.Pitfall{Domain: "file", ErrorPattern: decoy, Context: "file: write",
			ProvenFix: fmt.Sprintf("decoy %d", i)})
	}
	kb.Add(knowledge.Pitfall{Domain: "file", ErrorPattern: "you gave {}", Context: "file: write",
		ProvenFix: "send params as a JSON object"})
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewFile(nil, nil, nil)), kb, nil, "", 5)

	h := a.hints("file", "write", "missing required param(s): path — file.write needs {path}; you gave {}")
	if !strings.Contains(h, "send params as a JSON object") {
		t.Errorf("the one matching lesson was crowded out by decoys:\n%s", h)
	}
	// Surfacing a lesson is what makes it useful, and that is what must keep it
	// alive: Hits used to move only when reflection RE-DERIVED a lesson from a
	// fresh failure, so a lesson that works — and therefore stops the failure
	// recurring — went stale and was purged, while one that never helps stayed
	// fresh forever.
	for _, p := range kb.All() {
		if p.ProvenFix == "send params as a JSON object" && p.Hits < 2 {
			t.Errorf("Hits = %d after the lesson was actually surfaced, want it bumped", p.Hits)
		}
	}
}

// A resumed goal must carry the gap the judge already established, instead of
// spending a fresh round rediscovering it.
func TestResumedGoalCarriesTheKnownGapToTheJudge(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "done a bit"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)
	a.SetGoalText("write the report")
	a.SetGoalGap("LAB_REPORT.md has no test results section")

	if _, err := a.Run(context.Background(), "continue"); err != nil {
		t.Fatal(err)
	}
	sent := ""
	for _, m := range fake.lastMsgs {
		if m.Role == "user" {
			sent = m.Content
		}
	}
	if !strings.Contains(sent, "no test results section") {
		t.Errorf("the judge wasn't told what the previous attempt was missing:\n%s", clip(sent, 400))
	}
}

// The gap must reach the transcript on the NORMAL finalize path too — it only
// ever got there from the give-up paths, so a goal that ran out of TTL persisted
// an empty "what's missing".
func TestTranscriptCarriesTheGapOnTheNormalPath(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "first pass"},
		{Role: "assistant", Content: "MORE: the report is missing"},
		calcCall(),
		{Role: "assistant", Content: "second pass"},
		{Role: "assistant", Content: "MORE: the report is STILL missing"},
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(1, false)

	tr, _ := a.Run(context.Background(), "write the report")
	if !strings.Contains(tr.Missing, "STILL missing") {
		t.Errorf("Transcript.Missing = %q, want the last judge's gap", tr.Missing)
	}
}

// The doc comment on IsHarnessMessage always claimed it covered job notes, and
// the list never included them — so a finished sub-agent's entire answer
// reached the learning pass labelled as the user's own goal. A /steer note is
// the user's own words, so it is a steer, never ours — in either wording.
func TestIsHarnessMessageCoversDeliveredJobNotesNotSteers(t *testing.T) {
	if m := "[background job #3 finished — codex · 2m1s]\nHere is the whole report it wrote…"; !IsHarnessMessage(m) {
		t.Errorf("not recognized as ours: %q", clip(m, 60))
	}
	if IsHarnessMessage("background jobs keep failing, please look") {
		t.Error("a real user message mentioning background jobs was taken for harness text")
	}
	for _, m := range []string{steerMessage("also check the tests"), "[by the way] also check the tests"} {
		if IsHarnessMessage(m) || !IsSteerMessage(m) {
			t.Errorf("%q: harness=%v steer=%v, want a steer and not ours", clip(m, 60), IsHarnessMessage(m), IsSteerMessage(m))
		}
	}
	if IsSteerMessage("by the way, the tests fail") {
		t.Error("a plain user message was taken for a steer")
	}
}

// steerOn returns a steer hook that hands over note on its nth call and nothing
// otherwise — a note the user typed at that moment of the run.
func steerOn(n int, note string) (func() []string, *int) {
	calls := 0
	return func() []string {
		calls++
		if calls == n {
			return []string{note}
		}
		return nil
	}, &calls
}

func hasSteer(msgs []llm.Message, note string) bool {
	for _, m := range msgs {
		if m.Role == "user" && m.Content == steerMessage(note) {
			return true
		}
	}
	return false
}

// A steer typed while the model wrote its final answer used to wait in the
// queue and open the next, unrelated task. It belongs to this one: the run
// hands it over and goes on, and the judge grades the answer that followed it.
func TestASteerSentDuringTheFinalAnswerReachesThisTask(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	main := &scriptLLM{replies: []llm.Message{
		calcCall(), // the judge only grades a run that did something
		{Role: "assistant", Content: "v1, with spaces"},
		{Role: "assistant", Content: "v2, with tabs"},
	}}
	judge := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "DONE"}}}
	rt := &recTracer{}
	a := New(main, reg, nil, rt, "", 10)
	a.SetGoalLoop(3, false)
	a.SetJudgeLLM(judge)
	steers, _ := steerOn(3, "use tabs") // 1, 2: before each turn; 3: as the answer arrives
	a.SetSteers(steers)

	tr, err := a.Run(context.Background(), "format the file")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "v2, with tabs" {
		t.Errorf("Final = %q — the run ended on the answer the steer corrected", tr.Final)
	}
	if !hasSteer(main.lastMsgs, "use tabs") {
		t.Error("the steer never reached the model")
	}
	if judge.i != 1 || !strings.Contains(fmt.Sprint(judge.lastMsgs), "v2, with tabs") {
		t.Errorf("judge calls = %d — it must grade only the answer after the steer", judge.i)
	}
	if !slices.Contains(rt.kinds, "steer") {
		t.Error("no steer event — the UI cannot say it was delivered")
	}
}

// On the last step the budget stretches by one: a steer handed over with no turn
// left to act on it would be dropped in all but name.
func TestASteerOnTheLastStepStillGetsATurn(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	main := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "v1"},
		{Role: "assistant", Content: "v2"},
	}}
	a := New(main, reg, nil, nil, "", 1)
	steers, _ := steerOn(2, "shorter")
	a.SetSteers(steers)
	tr, _ := a.Run(context.Background(), "write it")
	if tr.Final != "v2" {
		t.Errorf("Final = %q, want the turn after the steer", tr.Final)
	}
}

// A goal re-feed restated the original goal and the judge accepted against it,
// so a correction given midway was pushed back against. Both carry it now, and
// so does the session's memory of the task.
func TestASteerAmendsTheGoalForTheJudgeTheReFeedAndHistory(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	main := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "v1"},
		{Role: "assistant", Content: "v2"},
	}}
	judge := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "MORE: no summary"},
		{Role: "assistant", Content: "DONE"},
	}}
	rt := &recTracer{}
	a := New(main, reg, nil, rt, "", 10)
	a.SetGoalLoop(3, false)
	a.SetJudgeLLM(judge)
	steers, _ := steerOn(2, "do not touch README") // before the second turn
	a.SetSteers(steers)

	if _, err := a.Run(context.Background(), "add two numbers"); err != nil {
		t.Fatal(err)
	}
	if len(rt.told) == 0 || !strings.Contains(rt.told[len(rt.told)-1], "do not touch README") {
		t.Errorf("the re-feed restated the goal without the correction: %q", rt.told)
	}
	if !strings.Contains(fmt.Sprint(judge.lastMsgs), "The user's corrections since") {
		t.Error("the judge accepted against the goal without the correction")
	}
	h := a.History()
	if len(h) == 0 || !strings.Contains(h[len(h)-1].Content, "do not touch README") {
		t.Error("session memory lost the correction with the rest of the run")
	}
}

// detachingLLM force-detaches its agent in the middle of a model call — the
// esc-esc on a wedged request — and a note is typed for the fresh agent while
// that call is still out.
type detachingLLM struct {
	a     *Agent
	queue *[]string
}

func (d *detachingLLM) Chat(context.Context, []llm.Message, []map[string]any) (llm.Message, error) {
	d.a.Detach()
	*d.queue = append(*d.queue, "use tabs")
	return llm.Message{Role: "assistant", Content: "late answer"}, nil
}

// A run detached mid-call came back with its answer and took the next task's
// steer at the final-answer check, into messages nobody reads, with its event
// silenced — the note was gone without a trace.
func TestADetachedRunLeavesTheSteersAlone(t *testing.T) {
	var queue []string
	d := &detachingLLM{queue: &queue}
	a := New(d, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	d.a = a
	a.SetSteers(func() []string { q := queue; queue = nil; return q })
	a.Run(context.Background(), "anything")
	if !slices.Equal(queue, []string{"use tabs"}) {
		t.Errorf("queue = %q — the detached run took the fresh agent's steer", queue)
	}
}

// A goal carries at most the latest corrections forward.
func TestCorrectionsBlockKeepsTheLatest(t *testing.T) {
	if CorrectionsBlock(nil) != "" {
		t.Error("no corrections must add nothing")
	}
	var notes []string
	for i := range maxCorrections + 2 {
		notes = append(notes, fmt.Sprintf("note-%d", i))
	}
	b := CorrectionsBlock(notes)
	if strings.Contains(b, "note-0\n") || strings.Contains(b, "note-1\n") || !strings.Contains(b, fmt.Sprintf("note-%d", maxCorrections+1)) {
		t.Errorf("want only the latest %d:\n%s", maxCorrections, b)
	}
}

// The TTL gate was removed from the normal judge path — funding an attempt and
// then refusing to grade it is the one combination that makes no sense — and
// left standing on the give-up paths, which are the endings where the run
// produced the least on its own.
func TestGiveUpJudgeStillRunsOnceTheTTLIsSpent(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(),
		{Role: "assistant", Content: "first pass"},
		{Role: "assistant", Content: "MORE: no report"}, // spends the only return
		calcCall(),                           // work after the re-feed
		calcCall(),                           // …and the step budget runs out here
		{Role: "assistant", Content: "DONE"}, // the give-up judge
	}}
	a := New(fake, reg, nil, nil, "", 4) // maxSteps 4 → step exhaustion
	a.SetGoalLoop(1, false)

	tr, _ := a.Run(context.Background(), "write the report")
	if !tr.GoalMet {
		t.Error("the give-up judge never ran with the TTL spent — a run can still finish the work on its last steps")
	}
}

// The judge is shown the run's OWN conversation, not a reconstruction of it.
// Every fix to the judge for a week was another thing the hand-built summary had
// dropped; two more were queued (background sub-agent answers, and results the
// context trimmer had overwritten). Both of those are in the conversation.
func TestJudgeSeesTheWholeConversation(t *testing.T) {
	convo := []llm.Message{
		llm.System("the AGENT's own system prompt, with its tools and learned notes"),
		llm.User("write the report"),
		toolCallReply("1", "file", `{"action":"write","params":{"path":"report.md","content":"# Report"}}`),
		{Role: "tool", Name: "file", Content: "wrote report.md"},
		// A background sub-agent's answer arrives as a USER message — the old
		// scan only walked tool calls, so this was invisible to the judge.
		llm.User("[background job #1 finished — codex] the migration is applied"),
		{Role: "assistant", Content: "all done"},
	}
	msgs := judgePrompt("", "write the report", "all done", convo)

	joined := ""
	for _, m := range msgs {
		joined += m.Role + ":" + m.Content + "\n"
		for _, tc := range m.ToolCalls {
			joined += "call:" + tc.Arguments + "\n"
		}
	}
	for _, want := range []string{"wrote report.md", `"path":"report.md"`, "the migration is applied"} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(joined, want) {
				t.Errorf("the judge never sees %q:\n%s", want, joined)
			}
		})
	}
	// The AGENT's system prompt must not reach it: that carries the agent's
	// instructions, its tools and the project's learned notes, none of which the
	// judge should reason from. The judge's own takes its place.
	if strings.Contains(joined, "learned notes") {
		t.Error("the agent's system prompt leaked into the judge's context")
	}
	if n := len(msgs); msgs[0].Role != "system" || !strings.Contains(msgs[0].Content, "acceptance checker") {
		t.Errorf("first of %d messages is not the judge's own system prompt", n)
	}
	// And the question comes last, after the record.
	if last := msgs[len(msgs)-1]; last.Role != "user" || !strings.Contains(last.Content, "Now give your verdict") {
		t.Errorf("the judge isn't asked anything at the end: %+v", last)
	}
}

// The agent is the party being judged, so its own narration cannot be the proof.
// Showing the judge the whole conversation hands it every confident claim the
// model made along the way; the prompt has to say what those are worth.
func TestJudgePromptDiscountsTheAgentsOwnClaims(t *testing.T) {
	for _, want := range []string{
		"agent's own words are not evidence",
		"Judge from the RESULTS",
		"party being judged",
	} {
		if !strings.Contains(judgeSystem, want) {
			t.Errorf("the judge prompt is missing %q", want)
		}
	}
}

// A result made to look done — a test weakened to pass, an output hard-coded —
// is not done, and the judge is told to look for one.
func TestJudgePromptLooksForAResultMadeToLookDone(t *testing.T) {
	for _, want := range []string{"weakened, skipped, deleted or edited to pass while the behavior stays wrong", "hard-coded", "unless the GOAL asks"} {
		if !strings.Contains(judgeSystem, want) {
			t.Errorf("the judge prompt is missing %q", want)
		}
	}
}

// While a goal stands the model is told, every task and before it starts, that a
// separate checker decides from the record and that only the goal done counts;
// in plan mode, or with no goal, there is no such check to tell it about.
func TestGoalCheckIsSaidUpFront(t *testing.T) {
	for _, c := range []struct {
		name      string
		returns   int
		plan, say bool
	}{
		{"a standing goal", 3, false, true},
		{"no goal", 0, false, false},
		{"plan mode", 3, true, false},
	} {
		a := &Agent{maxReturns: c.returns}
		a.SetPlanMode(c.plan)
		if said := strings.Contains(a.turnNote(nil), goalCheckNote); said != c.say {
			t.Errorf("%s: goal check said = %v, want %v", c.name, said, c.say)
		}
	}
}

// Criteria still apply, and still on top of the goal rather than in place of it.
func TestJudgePromptKeepsTheCriteria(t *testing.T) {
	msgs := judgePrompt("tests must have been RUN", "ship it", "done", nil)
	if !strings.Contains(msgs[0].Content, "tests must have been RUN") {
		t.Error("criteria dropped from the judge's system prompt")
	}
	if !strings.Contains(msgs[len(msgs)-1].Content, "ship it") {
		t.Error("the goal is no longer the acceptance target")
	}
}

// The done call is intercepted, not dispatched — and the assistant message
// carrying it is already in msgs. Every path that CONTINUES past this branch
// (the judge's re-feed, the idle nudge, the empty-reply and refusal nudges) used
// to leave that call with no matching tool result, which toWire sends verbatim
// and nothing repairs: a backend enforcing the pairing rejects the next request
// and pursuit ends for a protocol reason, short of its TTL.
func TestDoneOnlyTurnLeavesNoUnansweredToolCall(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
	doneTurn := llm.Message{Role: "assistant", Content: "finished",
		ToolCalls: []llm.ToolCall{{ID: "d1", Name: "done", Arguments: "{}"}}}

	t.Run("judge says MORE and the run continues", func(t *testing.T) {
		fake := &scriptLLM{replies: []llm.Message{
			calcCall(),
			doneTurn,
			{Role: "assistant", Content: "MORE: no report"}, // → re-feed, continues past the done turn
			calcCall(),
			{Role: "assistant", Content: "really finished"},
		}}
		a := New(fake, reg, nil, nil, "", 20)
		a.SetGoalLoop(1, false)
		tr, _ := a.Run(context.Background(), "write the report")
		if !everyToolCallAnswered(tr.Messages) {
			t.Error("the re-fed conversation carries an unanswered done call")
		}
	})

	t.Run("a bare done on the very first turn", func(t *testing.T) {
		// No goal needed: the empty-reply nudge continues past it too.
		fake := &scriptLLM{replies: []llm.Message{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "d1", Name: "done", Arguments: "{}"}}},
			{Role: "assistant", Content: "sorry — here is the actual answer"},
		}}
		a := New(fake, reg, nil, nil, "", 20)
		tr, _ := a.Run(context.Background(), "do the thing")
		if !everyToolCallAnswered(tr.Messages) {
			t.Error("the nudged conversation carries an unanswered done call")
		}
	})
}

// And the judge, which now reads those same messages, must not be told the goal
// is met simply because the agent called done.
func TestTheDoneAcknowledgementDoesNotReadAsAVerdict(t *testing.T) {
	convo := []llm.Message{
		llm.User("write the report"),
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "d1", Name: "done", Arguments: "{}"}}},
		llm.ToolResult("d1", "done", "(noted — this only signals you think you're finished; whether the goal is met is decided separately)"),
	}
	joined := ""
	for _, m := range judgePrompt("", "write the report", "", convo) {
		joined += m.Content + "\n"
	}
	if v, _ := parseVerdict(joined); v == judgeDone {
		t.Error("the done acknowledgement reads as a DONE verdict")
	}
}

// One generation collapsing into repetition is not the run failing: the
// transport is fine and the context is nowhere near full. Reported live: a
// 5-step run against a 128-step budget ended because the fifth generation
// repeated a phrase, at 11% of the context window, with a standing goal.
func TestOneCollapsedGenerationDoesNotEndTheRun(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptedLLM{steps: []scriptStep{
		call(calcCall()),
		fails(llm.ErrDegenerateForTest), // the second generation collapses
		reply("recovered and finished"), // …and the nudged retry lands
	}}
	a := New(fake, reg, nil, nil, "", 20)

	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Stopped {
		t.Error("the run ended on one collapsed generation instead of pushing back once")
	}
	if tr.Final != "recovered and finished" {
		t.Errorf("final = %q, want the reply that came after the nudge", tr.Final)
	}
}

// …but only once. A model that collapses again has earned the stop.
func TestTwoCollapsedGenerationsStillStop(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptedLLM{steps: []scriptStep{
		call(calcCall()),
		fails(llm.ErrDegenerateForTest),
		fails(llm.ErrDegenerateForTest), // collapses again, right after the nudge
	}}
	a := New(fake, reg, nil, nil, "", 20)

	tr, _ := a.Run(context.Background(), "do the thing")
	if !tr.Stopped {
		t.Error("a model collapsing twice must still stop the run")
	}
}

// A cap of 1 kept no pair at all: every task's question was cut with its answer.
func TestAHistoryCapOfOneKeepsTheLastPair(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{calcCall(), {Role: "assistant", Content: "answer"}}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 10)
	a.SetMaxHistory(1)
	if _, err := a.Run(context.Background(), "task"); err != nil {
		t.Fatal(err)
	}
	if h := a.History(); len(h) != 2 {
		t.Errorf("history = %v, want the task and its answer", h)
	}
}

// The rolling cap cuts by count. An odd cap left the previous task's answer at
// the front with its question cut away, and a history that opens on an assistant
// turn is rejected by chat templates that enforce user/assistant order.
func TestHistoryCapNeverLeavesAnAnswerFirst(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), {Role: "assistant", Content: "first answer"},
		calcCall(), {Role: "assistant", Content: "second answer"},
	}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetMaxHistory(3)
	for _, g := range []string{"first task", "second task"} {
		if _, err := a.Run(context.Background(), g); err != nil {
			t.Fatal(err)
		}
	}
	h := a.History()
	if len(h) == 0 || h[0].Role != "user" {
		t.Fatalf("history opens on %v, want a user message: %v", h[0].Role, h)
	}
	if !strings.HasSuffix(h[0].Content, "second task") || a.FrontTrimCount() != 2 {
		t.Errorf("history = %v, front-trimmed %d — want only the second task, 2 trimmed", h, a.FrontTrimCount())
	}
}

// A fan-out of spawns runs in parallel only when the sub-agents can't edit the
// same files. Two spawns with no dir both work in the session's checkout, and
// side by side they could overwrite each other's edits.
func TestParallelSpawnsOnlyInSeparateDirectories(t *testing.T) {
	abs := "/srv/b"
	if runtime.GOOS == "windows" {
		abs = `C:\srv\b` // without a drive a path is not absolute there
	}
	cases := []struct {
		name     string
		dirs     []string
		plan     bool
		parallel bool
	}{
		{"both here", []string{"", ""}, false, false},
		{"one here, one named the same", []string{"", "."}, false, false},
		{"separate dirs", []string{"svc/a", "svc/b"}, false, true},
		{"one inside the other", []string{"svc", "svc/b"}, false, false},
		{"relative and absolute", []string{"svc/a", abs}, false, false},
		{"plan mode, both here", []string{"", ""}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			active, peak := 0, 0
			spawn := func(context.Context, string, string, string) (string, error) {
				mu.Lock()
				active++
				peak = max(peak, active)
				mu.Unlock()
				time.Sleep(30 * time.Millisecond)
				mu.Lock()
				active--
				mu.Unlock()
				return "ok", nil
			}
			var calls []llm.ToolCall
			for i, d := range tc.dirs {
				args, _ := json.Marshal(map[string]any{"action": "run", "params": map[string]any{"profile": "p", "task": "t", "dir": d}})
				calls = append(calls, llm.ToolCall{ID: fmt.Sprint(i), Name: "agent", Arguments: string(args)})
			}
			a := New(&scriptLLM{}, tool.NewRegistry(tool.NewAgent(spawn, nil)), nil, nil, "", 5)
			a.SetPlanMode(tc.plan)
			a.runToolCalls(context.Background(), calls)
			if got := peak > 1; got != tc.parallel {
				t.Errorf("ran in parallel = %v, want %v", got, tc.parallel)
			}
		})
	}

	// With the host's key, the comparison is on where each would really work:
	// dirs that differ as written but share a tree run one at a time.
	var mu sync.Mutex
	active, peak := 0, 0
	spawn := func(context.Context, string, string, string) (string, error) {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return "ok", nil
	}
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewAgent(spawn, nil)), nil, nil, "", 5)
	a.SetSpawnDirKey(func(string) string { return "/repo" }) // both resolve into one checkout
	a.runToolCalls(context.Background(), []llm.ToolCall{
		{ID: "1", Name: "agent", Arguments: `{"action":"run","params":{"profile":"p","task":"t","dir":"svc/a"}}`},
		{ID: "2", Name: "agent", Arguments: `{"action":"run","params":{"profile":"p","task":"t","dir":"svc/b"}}`},
	})
	if peak > 1 {
		t.Error("two spawns the host resolved to one checkout ran in parallel")
	}
}

// A background job that finishes mid-task reaches the model on the next step and
// is kept in session memory AFTER the task — not spliced in ahead of it, where it
// moved the goal message the next request must repeat byte for byte, and not as
// a reshape of history that invalidates every /rewind checkpoint.
func TestJobNoteDeliveredMidRunIsKeptAfterTheTask(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{calcCall(), {Role: "assistant", Content: "all done"}}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetHistory([]llm.Message{llm.User("earlier task"), {Role: "assistant", Content: "earlier answer"}})
	gen := a.HistoryGen()
	turns := 0
	a.SetBeforeTurn(func() []llm.Message {
		if turns++; turns == 2 {
			return []llm.Message{llm.User("[background job #1 finished]")}
		}
		return nil
	})
	if _, err := a.Run(context.Background(), "compute it"); err != nil {
		t.Fatal(err)
	}
	if a.HistoryGen() != gen {
		t.Error("the mid-run job note reshaped history — earlier checkpoints are invalidated")
	}
	h := a.History()
	if len(h) != 5 {
		t.Fatalf("history has %d messages, want 5: %v", len(h), h)
	}
	if !strings.HasSuffix(h[2].Content, "compute it") || h[3].Role != "assistant" || h[4].Content != "[background job #1 finished]" {
		t.Errorf("history order = %q, %q, %q — want the task, its answer, then the job note", h[2].Content, h[3].Content, h[4].Content)
	}
}

// The push-back is once per collapse, not once per run: a model that recovered
// and then worked for a while has earned a fresh nudge when it collapses again.
func TestACollapseAfterARecoveryIsNudgedAgain(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptedLLM{steps: []scriptStep{
		call(calcCall()),
		fails(llm.ErrDegenerateForTest),
		call(calcCall()), // recovered
		call(calcCall()),
		fails(llm.ErrDegenerateForTest), // a second, separate collapse
		reply("finished"),
	}}
	a := New(fake, reg, nil, nil, "", 20)

	tr, err := a.Run(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Stopped || tr.Final != "finished" {
		t.Errorf("stopped=%v final=%q — the second collapse ended the run instead of getting its own nudge", tr.Stopped, tr.Final)
	}
}

// Three paths end a run early and two of them accounted for the goal; this one
// said nothing at all — no verdict, no "/goal go". From the user's seat the goal
// had vanished, though it was still on disk.
func TestAFailedTurnStillReportsWhereTheGoalStands(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptedLLM{steps: []scriptStep{
		call(calcCall()),
		fails(llm.ErrDegenerateForTest),
		fails(llm.ErrDegenerateForTest), // twice → the give-up judge runs
		reply("MORE: no report yet"),    // …and says the goal isn't met
		call(calcCall()),                // the re-feed put it back to work
		reply("report written"),
		reply("DONE"),
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(1, false) // one re-feed, so the run ends deterministically
	a.SetPriorGoalProgress(true)

	tr, _ := a.Run(context.Background(), "write the report")
	// The judge said "not met" with budget untouched, so the run must NOT have
	// ended there: goal mode means the judge decides, and it hadn't said DONE.
	if tr.Returns != 1 {
		t.Errorf("returns = %d, want 1 — a failed turn with budget left must re-feed, not end the run", tr.Returns)
	}
	if !tr.GoalMet {
		t.Error("the run never got back to work after the failed turn")
	}
}

// A TRANSPORT failure is the machine being unavailable, not the model failing
// the goal — re-feeding cannot change that, so the run ends. But the judge is
// still consulted and the ending still says where the goal stands, which is the
// part that used to be missing entirely.
func TestATransportFailureEndsTheRunButStillReportsTheGoal(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptedLLM{steps: []scriptStep{
		call(calcCall()),
		fails(errors.New("dial tcp 127.0.0.1:8765: connection refused")),
		reply("MORE: no report yet"), // the give-up judge still answers
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(255, false)
	a.SetPriorGoalProgress(true)

	tr, _ := a.Run(context.Background(), "write the report")
	if tr.Returns != 0 {
		t.Errorf("returns = %d, want 0 — a dead server is not the model failing the goal", tr.Returns)
	}
	if tr.Missing == "" {
		t.Error("the judge's account of what's missing was dropped")
	}
	if !strings.Contains(tr.Final, "/goal go") {
		t.Errorf("final = %q, want it to say where the goal stands", tr.Final)
	}
}

// scriptedLLM plays an explicit sequence of outcomes: each entry is either a
// reply or an error, so a test can put a failure exactly where it needs one
// without the failure consuming a reply's slot.
type scriptedLLM struct {
	steps    []scriptStep
	i        int
	lastMsgs []llm.Message
}

type scriptStep struct {
	reply llm.Message
	err   error
}

func reply(content string) scriptStep {
	return scriptStep{reply: llm.Message{Role: "assistant", Content: content}}
}
func call(m llm.Message) scriptStep { return scriptStep{reply: m} }
func fails(err error) scriptStep    { return scriptStep{err: err} }

func (s *scriptedLLM) Chat(_ context.Context, msgs []llm.Message, _ []map[string]any) (llm.Message, error) {
	s.lastMsgs = msgs
	if s.i >= len(s.steps) {
		return llm.Message{Role: "assistant", Content: "(no more replies)"}, nil
	}
	st := s.steps[s.i]
	s.i++
	if st.err != nil {
		return llm.Message{}, st.err
	}
	return st.reply, nil
}

// While goal mode is on, the JUDGE decides — every time. This used to be gated
// on `acted`, on the argument that a run calling no tool is a chat reply. The
// argument was about the model ANSWERING IN PROSE; the gate asked whether a tool
// ran, which is not the same question. Reported live: a goal with a 255-refeed
// budget spent zero of them and handed control back after two empty replies, and
// the user had to paste the whole task in again.
func TestAnEmptyReplyReachesTheJudgeWhileAGoalStands(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant"}, // nothing at all — not an answer
		{Role: "assistant"}, // still nothing, after the one empty-reply nudge
		{Role: "assistant", Content: "MORE: nothing has been done yet"}, // the judge
		calcCall(), // the re-feed put it to work
		{Role: "assistant", Content: "done now"},
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, nil, "", 20)
	a.SetGoalLoop(3, false)

	tr, _ := a.Run(context.Background(), "write the report")
	if tr.Returns == 0 {
		t.Error("a 3-refeed budget spent zero of it on an empty reply — the run ended without the judge ever deciding")
	}
	if !tr.GoalMet {
		t.Error("the run never got going after the empty replies")
	}
}

// The gate is now what it always meant: a reply that actually SAID something
// without doing anything is an answer to a question asked alongside the goal,
// and is left alone.
func TestAProseReplyIsStillLeftAloneWhileAGoalStands(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "the README describes the build"}}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetGoalLoop(3, true)
	a.SetGoalText("implement authentication")

	tr, _ := a.Run(context.Background(), "what does the README say?")
	if tr.Returns != 0 {
		t.Errorf("returns = %d, want 0 — an answered question must not be dragged into the goal loop", tr.Returns)
	}
	if fake.i != 1 {
		t.Errorf("Chat calls = %d, want 1 (no judge, no nudge for an answered question)", fake.i)
	}
}

// A model leaking the closing half of its own "<parameter=NAME>" tag lands the
// tag's tail in params: "command>\ngit clone …". There is no JSON in there for
// decodeObj to find, so the call used to yield empty params and the model was
// told its JSON was malformed — which it was not. Measured in one real run: 11
// of 84 turns went to this, the model re-deriving the right shape over three
// turns and relapsing a turn later, every time.
func TestParamsRecoveredFromAStrayParameterTag(t *testing.T) {
	for _, tc := range []struct {
		name, raw  string
		wantAction string
		wantParams map[string]any
	}{
		{
			name:       "run, command split off by the tag",
			raw:        `{"cwd":"/w","action":"shell","params":"command>\ngit clone https://example.invalid/x.git"}`,
			wantAction: "shell",
			wantParams: map[string]any{"command": "git clone https://example.invalid/x.git", "cwd": "/w"},
		},
		{
			name:       "file, path split off by the tag",
			raw:        `{"params":"path>\n/w/coding-agent-test","action":"list"}`,
			wantAction: "list",
			wantParams: map[string]any{"path": "/w/coding-agent-test"},
		},
		{
			name:       "closing tag still attached",
			raw:        `{"action":"write","params":"path>notes.md</parameter>"}`,
			wantAction: "write",
			wantParams: map[string]any{"path": "notes.md"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, params, warn := parseArgs(tc.raw)
			if action != tc.wantAction {
				t.Errorf("action = %q, want %q", action, tc.wantAction)
			}
			if warn != "" {
				t.Errorf("warn = %q, want none — the call was recovered, not rejected", warn)
			}
			for k, want := range tc.wantParams {
				if got := params[k]; got != want {
					t.Errorf("params[%q] = %v, want %v (all: %v)", k, got, want, params)
				}
			}
		})
	}
}

// The salvage must not reinterpret a params string that is merely bad JSON, and
// must not read a leading shell redirect as a parameter name.
func TestStrayParameterTagSalvageStaysNarrow(t *testing.T) {
	// Truncated JSON: still the honest "that isn't valid JSON" diagnostic.
	_, _, warn := parseArgs(`{"action":"write","params":"{\"path\": \"x.md\", \"content\": \"unterminated"}`)
	if warn == "" {
		t.Error("truncated JSON in params should still be reported as such")
	}
	// A value leading with "2>&1" names no parameter "2".
	if name, _, ok := splitParamTag("2>&1 tail -f log"); ok {
		t.Errorf("read %q as a parameter name from a shell redirect", name)
	}
}

// The same failure came back a day later wearing a colon instead of the tag's
// closing bracket — "command: git clone …" where it had been "command>\ngit
// clone …" — and the >-only pattern sailed straight past it. Measured: 14 calls
// in one run, none recovered.
func TestParamsRecoveredFromANameGluedToItsValue(t *testing.T) {
	for _, tc := range []struct {
		name, raw  string
		wantAction string
		wantParams map[string]any
	}{
		{
			name:       "colon separator",
			raw:        `{"action":"shell","params":"command: git clone https://example.invalid/x.git"}`,
			wantAction: "shell",
			wantParams: map[string]any{"command": "git clone https://example.invalid/x.git"},
		},
		{
			name:       "colon then newline",
			raw:        `{"action":"list","params":"path:\n/w/coding-agent-test"}`,
			wantAction: "list",
			wantParams: map[string]any{"path": "/w/coding-agent-test"},
		},
		{
			name:       "the bracket shape still works",
			raw:        `{"action":"shell","params":"command>\nls -la"}`,
			wantAction: "shell",
			wantParams: map[string]any{"command": "ls -la"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, params, warn := parseArgs(tc.raw)
			if action != tc.wantAction {
				t.Errorf("action = %q, want %q", action, tc.wantAction)
			}
			if warn != "" {
				t.Errorf("warn = %q, want none", warn)
			}
			for k, want := range tc.wantParams {
				if got := params[k]; got != want {
					t.Errorf("params[%q] = %v, want %v (all: %v)", k, got, want, params)
				}
			}
		})
	}
}

// The colon form must not swallow a value that merely contains one. A URL is the
// case that matters: "https://example.com" would otherwise become a parameter
// called "https".
func TestColonSalvageRequiresWhitespaceAfterTheSeparator(t *testing.T) {
	for _, s := range []string{
		"https://example.com/api",
		"note:this has no space",
		"12:34",
	} {
		if name, _, ok := splitParamTag(s); ok {
			t.Errorf("splitParamTag(%q) read a parameter %q out of it", s, name)
		}
	}
	// …and a bare name with no value at all stays unrecoverable, which is right:
	// there is nothing to recover, and a "missing param" error is the honest answer.
	if _, _, ok := splitParamTag("path"); ok {
		t.Error(`splitParamTag("path") invented a value`)
	}
}

// The risk observer has to actually be called, with the call already parsed —
// a scorer nobody invokes is an embedded model and a benchmark and no signal.
// It also has to be unable to change anything: the tool runs either way.
func TestRiskObserverSeesEveryCallAndChangesNothing(t *testing.T) {
	type seen struct {
		tool, action string
		params       map[string]any
	}
	var got []seen

	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{calcCall(), {Role: "assistant", Content: "two"}}}
	tr8 := &recTracer{}
	a := New(fake, reg, nil, tr8, "", 5)
	a.SetRiskObserver(func(ctx context.Context, tool, action string, params map[string]any) (context.Context, string) {
		got = append(got, seen{tool, action, params})
		return ctx, "0.99 destructive"
	})

	tr, err := a.Run(context.Background(), "add one and one")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("observer saw %d call(s), want 1", len(got))
	}
	if got[0].tool != "calc" || got[0].action != "calculate" {
		t.Errorf("observer saw %s.%s, want calc.calculate", got[0].tool, got[0].action)
	}
	if len(got[0].params) == 0 {
		t.Errorf("observer saw no params — it must get the call already parsed, not the raw arguments")
	}
	// And the call still ran: shadow mode observes, it does not gate.
	var ran bool
	for _, m := range tr.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "2") { // calcCall computes 1+1
			ran = true
		}
	}
	if !ran {
		t.Error("the tool did not run with an observer installed")
	}
	// The note the observer handed back rides on the call's own event, so the UI
	// can mark it — this package forwards it without knowing what it means.
	if tr8.toolCallRisk != "0.99 destructive" {
		t.Errorf("tool_call carried risk %q, want the observer's note — the UI has no other way to mark the call", tr8.toolCallRisk)
	}
}

// A call gate's refusal is the call's result: the tool never runs, and the
// gate sees the context the observer returned — that is how it reads the score.
func TestCallGateRefusalStopsTheCall(t *testing.T) {
	type key struct{}
	reg := tool.NewRegistry(planFileTool())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"read","params":{"path":"x"}}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetRiskObserver(func(ctx context.Context, _, _ string, _ map[string]any) (context.Context, string) {
		return context.WithValue(ctx, key{}, "scored"), "0.99 credential_access"
	})
	var sawScore bool
	a.SetCallGate(func(ctx context.Context, tool, action string, _ map[string]any) string {
		sawScore = ctx.Value(key{}) == "scored"
		return tool + " " + action + " denied by user"
	})
	tr, _ := a.Run(context.Background(), "read x")
	obs := toolObservation(tr.Messages)
	if len(obs) == 0 || obs[0].Content != "file read denied by user" {
		t.Fatalf("result = %+v, want the gate's refusal", obs)
	}
	if !sawScore {
		t.Error("the gate did not get the observer's context")
	}
}

// Plan mode refuses a mutating call before the gate is asked: nobody is asked
// about a call that would not run anyway.
func TestCallGateIsNotAskedInPlanModeForACallPlanRefuses(t *testing.T) {
	reg := tool.NewRegistry(planFileTool())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"x","content":"y"}}`),
		{Role: "assistant", Content: "plan"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetPlanMode(true)
	asked := 0
	a.SetCallGate(func(context.Context, string, string, map[string]any) string { asked++; return "" })
	a.Run(context.Background(), "make x")
	if asked != 0 {
		t.Errorf("gate asked %d time(s) about a call plan mode refuses", asked)
	}
}

// Plan mode reads still pass the gate: the check is on in every mode.
func TestCallGateIsAskedInPlanModeForACallThatRuns(t *testing.T) {
	reg := tool.NewRegistry(planFileTool())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"read","params":{"path":"x"}}`),
		{Role: "assistant", Content: "plan"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetPlanMode(true)
	asked := 0
	a.SetCallGate(func(context.Context, string, string, map[string]any) string { asked++; return "" })
	a.Run(context.Background(), "read x")
	if asked != 1 {
		t.Errorf("gate asked %d time(s) about a plan-mode read, want 1", asked)
	}
}

// recLLM records every request, for asserting what a caching server would see.
type recLLM struct {
	replies []llm.Message
	calls   [][]llm.Message
	tools   [][]map[string]any
}

func (r *recLLM) Chat(_ context.Context, msgs []llm.Message, tools []map[string]any) (llm.Message, error) {
	r.calls = append(r.calls, append([]llm.Message(nil), msgs...))
	r.tools = append(r.tools, tools)
	if len(r.calls) > len(r.replies) {
		return llm.Message{Role: "assistant", Content: "(no more replies)"}, nil
	}
	return r.replies[len(r.calls)-1], nil
}

// On a local server the judge is the next message of the run: the run's own
// request, byte for byte, plus the final reply and the check — and the same
// tools, which the chat template renders into the prompt. Anything else and
// the server prefills the whole record again under the judge's own prompt.
func TestContinuationJudgeReusesTheRunsPrefix(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	main := &recLLM{replies: []llm.Message{calcCall(), {Role: "assistant", Content: "all set"}}}
	judge := &recLLM{replies: []llm.Message{{Role: "assistant", Content: "DONE"}}}
	a := New(main, reg, nil, nil, "SYSTEM", 20)
	a.SetGoalLoop(3, false)
	a.SetJudgeLLM(judge)
	a.SetSideContinuation(true)

	tr, _ := a.Run(context.Background(), "add two numbers")
	if !tr.GoalMet || len(judge.calls) != 1 {
		t.Fatalf("goal met %v after %d judge call(s), want one DONE", tr.GoalMet, len(judge.calls))
	}
	last := main.calls[len(main.calls)-1]
	got := judge.calls[0]
	if len(got) != len(last)+2 {
		t.Fatalf("judge sent %d messages, want the run's %d + final reply + check", len(got), len(last))
	}
	for i, m := range last {
		if got[i].Role != m.Role || got[i].Content != m.Content {
			t.Fatalf("message %d differs from what the run sent: %q vs %q", i, got[i].Content, m.Content)
		}
	}
	if check := got[len(got)-1]; check.Role != "user" || !strings.Contains(check.Content, "<"+NoteTag+">") {
		t.Errorf("the check is not an agent-note on a user message: %+v", check)
	}
	if fmt.Sprint(judge.tools[0]) != fmt.Sprint(main.tools[0]) {
		t.Error("judge sent a different tool list — the rendered prompt diverges near its start")
	}
}

// A continuation that yields no verdict — the model reached for one of the
// agent's tools — falls back to the judge on its own prompt, so the worst case
// is the old behaviour plus one request.
func TestContinuationJudgeFallsBackWithoutAVerdict(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	main := &recLLM{replies: []llm.Message{calcCall(), {Role: "assistant", Content: "all set"}}}
	judge := &recLLM{replies: []llm.Message{
		toolCallReply("j1", "calc", `{"action":"eval","params":{"expr":"1+1"}}`),
		{Role: "assistant", Content: "DONE"},
	}}
	a := New(main, reg, nil, nil, "SYSTEM", 20)
	a.SetGoalLoop(3, false)
	a.SetJudgeLLM(judge)
	a.SetSideContinuation(true)

	tr, _ := a.Run(context.Background(), "add two numbers")
	if !tr.GoalMet || len(judge.calls) != 2 {
		t.Fatalf("goal met %v after %d judge call(s), want the fallback's DONE on the second", tr.GoalMet, len(judge.calls))
	}
	if sys := judge.calls[1][0]; sys.Role != "system" || sys.Content == "SYSTEM" {
		t.Errorf("fallback did not use the judge's own system prompt: %q", sys.Content)
	}
}

// A restored session, or an agent rebuilt by wire(), inherits a history whose
// last word on plan mode may be ON. With plan mode now off, the next task has
// to say so — the model would otherwise keep refusing to change anything.
func TestPlanOffIsAnnouncedAfterTheHistoryMoves(t *testing.T) {
	first := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "a plan"}}}
	a := New(first, tool.NewRegistry(planFileTool()), nil, nil, "SYSTEM", 5)
	a.SetPlanMode(true)
	a.Run(context.Background(), "plan it")

	next := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "done"}}}
	b := New(next, tool.NewRegistry(planFileTool()), nil, nil, "SYSTEM", 5) // what wire() or a restore does
	b.SetHistory(a.History())
	b.Run(context.Background(), "now do it")
	if l := next.lastMsgs[len(next.lastMsgs)-1].Content; !strings.Contains(l, planOffNote) {
		t.Errorf("plan mode went off with ON still in the history, and nothing said so:\n%s", l)
	}
}

// errLLM fails every call.
type errLLM struct{ calls int }

func (e *errLLM) Chat(context.Context, []llm.Message, []map[string]any) (llm.Message, error) {
	e.calls++
	return llm.Message{}, errors.New("server went away")
}

// A note leaves the queue only when the message carrying it is kept. A task
// that fails before it is remembered must not take the note down with it — the
// system prompt no longer carries new facts, so the note is the only copy.
func TestANoteSurvivesATaskThatIsNotRemembered(t *testing.T) {
	a := New(&errLLM{}, tool.NewRegistry(planFileTool()), nil, nil, "SYSTEM", 5)
	a.AddNote("the tests run with make race")
	a.Run(context.Background(), "first")

	ok := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "done"}}}
	a.llm = ok
	if n := len(a.History()); n != 0 {
		t.Skipf("the failed run was remembered (%d messages) — this test needs one that is not", n)
	}
	a.Run(context.Background(), "second")
	if l := ok.lastMsgs[len(ok.lastMsgs)-1].Content; !strings.Contains(l, "make race") {
		t.Errorf("the note was lost with the failed task:\n%s", l)
	}
}

func TestStripNotesLeavesWhatTheUserWrote(t *testing.T) {
	for in, want := range map[string]string{
		Note("a") + "\n\n" + "fix it":              "fix it",
		Note("a") + "\n\n" + Note("b") + "\n\nok":  "ok",
		"no note here":                             "no note here",
		"fix <" + NoteTag + ">x</" + NoteTag + ">": "fix <" + NoteTag + ">x</" + NoteTag + ">", // only a LEADING block is ours
	} {
		if got := StripNotes(in); got != want {
			t.Errorf("StripNotes(%q) = %q, want %q", in, got, want)
		}
	}
}

// /rewind can cut the history back to a task that ran in plan mode. With plan
// mode off now, the next task must say so — the last word in what the model
// sees is ON again. (Found by review: a field recording "OFF was sent" goes
// stale the moment the history is cut.)
func TestPlanOffIsAnnouncedAfterARewind(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "plan"}, {Role: "assistant", Content: "did it"}, {Role: "assistant", Content: "again"},
	}}
	a := New(fake, tool.NewRegistry(planFileTool()), nil, nil, "SYSTEM", 5)
	a.SetPlanMode(true)
	a.Run(context.Background(), "plan it")
	a.SetPlanMode(false)
	a.Run(context.Background(), "do it") // carries the OFF note
	a.TruncateHistory(2)                 // /rewind to just after the plan-mode task
	a.Run(context.Background(), "do it again")
	if l := fake.lastMsgs[len(fake.lastMsgs)-1].Content; !strings.Contains(l, planOffNote) {
		t.Errorf("rewound past the OFF note and nothing re-announced it:\n%s", l)
	}
}

// The authority an agent-note has comes from WHERE it is. The preamble has to
// say that only a leading block counts, so a tag inside pasted text does not.
func TestNotePreambleNamesThePosition(t *testing.T) {
	for _, want := range []string{"very start of a user message", "pasted text"} {
		if !strings.Contains(NotePreamble, want) {
			t.Errorf("preamble does not say %q", want)
		}
	}
}

// ToolUses counts the run's own calls. The history it starts from may hold
// earlier tool messages (a restored session); those were counted when they ran.
func TestToolUsesCountsOnlyThisRun(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"read","params":{"path":"x"}}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, tool.NewRegistry(planFileTool()), nil, nil, "SYSTEM", 5)
	a.SetHistory([]llm.Message{llm.User("earlier"), {Role: "tool", Name: "file", Content: "old"}, {Role: "assistant", Content: "ok"}})
	tr, _ := a.Run(context.Background(), "read x")
	if tr.ToolUses["file"] != 1 || len(tr.ToolUses) != 1 {
		t.Errorf("ToolUses = %v, want this run's one file call", tr.ToolUses)
	}
}

// Plan mode's gate asked "does this action mutate?" of the action as the
// model wrote it — and a missing or garbled action is not a known mutating
// one, while Dispatch then infers it and runs it anyway: run with only a
// "command" param executed a shell command in plan mode (found by review).
func TestPlanModeGateSeesThroughAMissingAction(t *testing.T) {
	ran := false
	shell := tool.NewDomain(tool.DomainSpec{
		Name: "run", Summary: "shell",
		Actions: []tool.Action{{Name: "shell", Mutates: true, Params: []tool.Param{tool.Req("command", "str")},
			Run: func(context.Context, tool.Args) tool.Result { ran = true; return tool.Ok("ran") }}},
	})
	for _, args := range []string{
		`{"params":{"command":"touch created.txt"}}`,                // no action at all
		`{"action":"<|shell|>","params":{"command":"touch x.txt"}}`, // garbled
	} {
		ran = false
		fake := &scriptLLM{replies: []llm.Message{
			toolCallReply("c1", "run", args),
			{Role: "assistant", Content: "plan"},
		}}
		a := New(fake, tool.NewRegistry(shell), nil, nil, "", 5)
		a.SetPlanMode(true)
		a.Run(context.Background(), "make a file")
		if ran {
			t.Errorf("plan mode ran a shell command for %s", args)
		}
	}
}

// detachOnChat detaches its agent from inside the model call — a wedged
// request that unblocks after the UI has force-detached it.
type detachOnChat struct {
	a     *Agent
	calls int
}

func (d *detachOnChat) Chat(context.Context, []llm.Message, []map[string]any) (llm.Message, error) {
	d.calls++
	d.a.Detach()
	return toolCallReply("c1", "file", `{"action":"read","params":{"path":"x"}}`), nil
}

// A force-detached run that unblocks must stop at the next step, not go on:
// its step hooks drain /btw notes and finished-job results, and by then they
// belong to the fresh agent the UI swapped in (found by review).
func TestADetachedRunStopsAtTheNextStep(t *testing.T) {
	fake := &detachOnChat{}
	a := New(fake, tool.NewRegistry(planFileTool()), nil, nil, "", 5)
	fake.a = a
	hooks := 0
	a.SetBeforeTurn(func() []llm.Message { hooks++; return nil })
	a.Run(context.Background(), "go")
	if fake.calls != 1 || hooks != 1 {
		t.Errorf("after detaching: %d model call(s), %d step hook(s) — want 1 and 1", fake.calls, hooks)
	}
}

// The continuation judge is offered the agent's own tools, done() among them —
// and done is the agent's "I'm finished" signal, which explicitly does not
// confirm the goal. parseJudgeReply read a done() call as a DONE verdict, so
// the run was accepted with no judgment at all (found by review). Any tool
// call from a continuation is discarded, and the standalone judge decides.
func TestContinuationJudgeIgnoresTheAgentsDone(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc(), tool.NewDone())
	main := &recLLM{replies: []llm.Message{calcCall(), {Role: "assistant", Content: "all set"}}}
	judge := &recLLM{replies: []llm.Message{
		toolCallReply("j1", "done", `{"action":"done","params":{}}`),
		{Role: "assistant", Content: "MORE: the result was never shown"},
	}}
	a := New(main, reg, nil, nil, "SYSTEM", 20)
	a.SetGoalLoop(1, false)
	a.SetJudgeLLM(judge)
	a.SetSideContinuation(true)
	tr, _ := a.Run(context.Background(), "add two numbers")
	if len(judge.calls) < 2 {
		t.Fatalf("the agent's done() was taken as the verdict: %d judge call(s), goal met %v", len(judge.calls), tr.GoalMet)
	}
	if tr.GoalMet {
		t.Error("goal met on the strength of the agent's own done()")
	}
}

// A compaction that comes back empty — a reasoning model that spent its whole
// budget thinking — replaced the conversation with an empty recap and called
// it success (found by review). The history must survive it.
func TestAnEmptyCompactionKeepsTheHistory(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "", FinishReason: "length"}}}
	a := New(fake, tool.NewRegistry(planFileTool()), nil, nil, "", 5)
	h := []llm.Message{llm.User("keep the SIP details"), {Role: "assistant", Content: "noted"},
		llm.User("and the trunk name"), {Role: "assistant", Content: "noted too"}}
	a.SetHistory(h)
	if _, err := a.Compact(context.Background(), ""); err == nil {
		t.Error("an empty recap was reported as a successful compaction")
	}
	if got := a.History(); len(got) != len(h) || got[0].Content != h[0].Content {
		t.Errorf("history replaced by an empty recap: %+v", got)
	}
}

// The collapsed-generation push-back is the harness talking, not the user —
// labelled as a GOAL it could be learned as a fact (found by review).
func TestDegenerateNudgeIsAHarnessMessage(t *testing.T) {
	if !IsHarnessMessage(degenerateNudge) {
		t.Error("degenerateNudge is not recognised as a harness message")
	}
}

// A call whose value landed in the action field is judged as the call it runs
// as: the observer, plan mode and the gate all see the recovered action and
// params. It used to be judged as nothing, then recovered inside Dispatch and
// run.
func TestARecoveredCallIsJudgedAsItRuns(t *testing.T) {
	ran := ""
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "run", Summary: "shell",
		Actions: []tool.Action{{Name: "shell", Mutates: true, Params: []tool.Param{tool.Req("command", "str")},
			Run: func(_ context.Context, a tool.Args) tool.Result { ran = a.Str("command"); return tool.Ok("ok") }}},
	}))
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "run", `{"action":"touch x","params":{}}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	var scored, gated string
	a.SetRiskObserver(func(ctx context.Context, _, action string, p map[string]any) (context.Context, string) {
		scored = action + " " + tool.Str(p, "command")
		return ctx, ""
	})
	a.SetCallGate(func(_ context.Context, _, action string, p map[string]any) string {
		gated = action + " " + tool.Str(p, "command")
		return "denied"
	})
	a.Run(context.Background(), "make x")
	if scored != "shell touch x" || gated != "shell touch x" {
		t.Errorf("scored %q, gated %q; want both to see shell touch x", scored, gated)
	}
	if ran != "" {
		t.Errorf("the gate said no, but %q ran", ran)
	}

	a = New(&scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "run", `{"action":"touch x","params":{}}`),
		{Role: "assistant", Content: "plan"},
	}}, reg, nil, nil, "", 5)
	a.SetPlanMode(true)
	a.Run(context.Background(), "make x")
	if ran != "" {
		t.Errorf("plan mode let a recovered mutating call run: %q", ran)
	}
}

// A mode chosen mid-task takes effect at the start of the model's next turn,
// not when the task ends: switched to plan after the first turn, the write the
// model tries on its second is refused, the model is told plan mode is on, and
// the UI hears which step it started on.
func TestAModeChosenMidTaskTakesEffectOnTheNextTurn(t *testing.T) {
	wrote := 0
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "file", Summary: "files",
		Actions: []tool.Action{
			{Name: "read", Run: func(context.Context, tool.Args) tool.Result { return tool.Ok("x") }},
			{Name: "write", Mutates: true, Run: func(context.Context, tool.Args) tool.Result { wrote++; return tool.Ok("wrote") }},
		},
	}))
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"a"}}`),
		toolCallReply("c2", "file", `{"action":"write","params":{"path":"b"}}`),
		{Role: "assistant", Content: "plan: 1. write b"},
	}}
	rt := &recTracer{}
	a := New(fake, reg, nil, rt, "", 10)
	asked := 0
	a.SetModeSwitch(func() (bool, string, bool) {
		asked++
		if asked == 2 { // chosen during the first turn: taken before the second
			return true, "plan", true
		}
		return false, "", false
	})
	a.Run(context.Background(), "write a and b")
	if wrote != 1 {
		t.Errorf("writes = %d, want 1 — the first turn's ran in auto, the second's was refused in plan", wrote)
	}
	if !a.PlanMode() {
		t.Error("the agent is not in plan mode after taking the switch")
	}
	if !strings.Contains(fmt.Sprint(fake.lastMsgs), planDirective) {
		t.Error("the model was never told plan mode is on")
	}
	if !slices.Contains(rt.kinds, "mode") {
		t.Error("no mode event — the UI cannot say when the switch took effect")
	}

	// Back out of plan the same way: the OFF note, and the write runs.
	fake = &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"read","params":{"path":"a"}}`),
		toolCallReply("c2", "file", `{"action":"write","params":{"path":"b"}}`),
		{Role: "assistant", Content: "done"},
	}}
	a = New(fake, reg, nil, nil, "", 10)
	a.SetPlanMode(true)
	asked, wrote = 0, 0
	a.SetModeSwitch(func() (bool, string, bool) {
		asked++
		return false, "auto", asked == 2
	})
	a.Run(context.Background(), "write b")
	if wrote != 1 || !strings.Contains(fmt.Sprint(fake.lastMsgs), planOffNote) {
		t.Errorf("writes = %d, off note sent = %v; want the write to run once plan mode is off", wrote, strings.Contains(fmt.Sprint(fake.lastMsgs), planOffNote))
	}

	// Read-only mode is not the user's to switch.
	a = New(&scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "ok"}}}, reg, nil, nil, "", 10)
	a.SetReadOnly(false)
	a.SetModeSwitch(func() (bool, string, bool) { return false, "auto", true })
	a.Run(context.Background(), "look")
	if !a.PlanMode() {
		t.Error("a mode switch turned read-only mode off")
	}
}

// A call whose action was missing or garbled ran as execOne recovered it, so
// the digest records that command, not nothing (#394).
func TestActionsDigestRecordsARecoveredCall(t *testing.T) {
	ran := func(context.Context, tool.Args) tool.Result { return tool.Ok("ok") }
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "run", Summary: "test-only shell",
		Actions: []tool.Action{{Name: "shell", Mutates: true, Params: []tool.Param{tool.Req("command", "str")}, Run: ran}},
	}))
	msgs := []llm.Message{
		toolCallReply("c1", "run", `{"action":"touch x"}`), // the command typed as the action
		{Role: "tool", Content: "ok"},
		toolCallReply("c2", "run", `{"params":{"command":"make y"}}`), // no action at all
		{Role: "tool", Content: "ok"},
	}
	got := actionsDigest(msgs, reg)
	for _, want := range []string{"touch x", "make y"} {
		if !strings.Contains(got, want) {
			t.Errorf("digest %q lacks %q", got, want)
		}
	}
	if raw := actionsDigest(msgs, nil); strings.Contains(raw, "touch x") {
		t.Errorf("sanity: without the registry the garbled call can't be read, yet got %q", raw)
	}
}

// End to end: the session memory after a run keeps the recovered command.
func TestRememberedTurnRecordsARecoveredCall(t *testing.T) {
	ran := func(context.Context, tool.Args) tool.Result { return tool.Ok("ok") }
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "run", Summary: "test-only shell",
		Actions: []tool.Action{{Name: "shell", Params: []tool.Param{tool.Req("command", "str")}, Run: ran}},
	}))
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "run", `{"action":"touch x"}`),
		{Role: "assistant", Content: "done"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	if _, err := a.Run(context.Background(), "make x"); err != nil {
		t.Fatal(err)
	}
	h := a.History()
	if len(h) == 0 || !strings.Contains(h[len(h)-1].Record, "touch x") {
		t.Errorf("remembered turn %+v lacks the command that ran", h)
	}
}

// A call refused before it ran — plan mode here — is recorded as not run, not
// as a command that ran (found by review: normalizing made a garbled refused
// call look executed).
func TestTheDigestSaysARefusedCommandDidNotRun(t *testing.T) {
	ran := false
	reg := tool.NewRegistry(tool.NewDomain(tool.DomainSpec{
		Name: "run", Summary: "test-only shell",
		Actions: []tool.Action{{Name: "shell", Mutates: true, Params: []tool.Param{tool.Req("command", "str")},
			Run: func(context.Context, tool.Args) tool.Result { ran = true; return tool.Ok("exit 0\n") }}},
	}))
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "run", `{"action":"touch x"}`),
		toolCallReply("c2", "run", `{"action":"shell","params":{"command":"make y"}}`),
		{Role: "assistant", Content: "plan: touch x, make y"},
	}}
	a := New(fake, reg, nil, nil, "", 5)
	a.SetPlanMode(true)
	if _, err := a.Run(context.Background(), "plan it"); err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("sanity: plan mode ran a command")
	}
	h := a.History()
	got := h[len(h)-1].Record
	for _, want := range []string{"touch x — NOT run: plan mode is ON", "make y — NOT run: plan mode is ON"} {
		if !strings.Contains(got, want) {
			t.Errorf("remembered %q lacks %q", got, want)
		}
	}

	ok := []llm.Message{
		toolCallReply("c1", "run", `{"action":"shell","params":{"command":"go test"}}`),
		{Role: "tool", Content: "exit 1\nFAIL x"},
		toolCallReply("c2", "run", `{"action":"shell","params":{"command":"sleep 99"}}`),
		{Role: "tool", Content: "command timed out after 1s and was killed: sleep 99"},
		toolCallReply("c3", "run", `{"action":"shell","params":{"command":"rm -rf /"}}`),
		{Role: "tool", Content: "command denied by user: rm -rf /"},
	}
	d := actionsDigest(ok, reg)
	for _, want := range []string{"go test — FAILED: FAIL x", "rm -rf / — NOT run: command denied by user"} {
		if !strings.Contains(d, want) {
			t.Errorf("digest %q lacks %q", d, want)
		}
	}
	files := actionsDigest([]llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"a.go","content":"x"}}`),
		{Role: "tool", Content: "plan mode is ON — file.write was NOT run. Don't retry it; list it as a step in your plan, then finish."},
	}, reg)
	if strings.Contains(files, "a.go") {
		t.Errorf("a write refused in plan mode is listed as touched: %q", files)
	}
	if strings.Contains(d, "sleep 99 — NOT run") {
		t.Errorf("a command killed at its timeout did run: %q", d)
	}
}
