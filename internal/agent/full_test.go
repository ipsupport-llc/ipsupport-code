package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
)

// recorder replies in turn and keeps every request it got.
type recorder struct {
	replies []llm.Message
	reqs    [][]llm.Message
}

func (r *recorder) Chat(_ context.Context, msgs []llm.Message, _ []map[string]any) (llm.Message, error) {
	r.reqs = append(r.reqs, append([]llm.Message(nil), msgs...))
	if len(r.reqs) > len(r.replies) {
		return llm.Message{Role: "assistant", Content: "done"}, nil
	}
	return r.replies[len(r.reqs)-1], nil
}

func writeCall(id, path string) llm.Message {
	m := toolCallReply(id, "file", `{"action":"write","params":{"path":"`+path+`","content":"x"}}`)
	m.Content, m.Reasoning, m.FinishReason = "writing "+path, "secret thoughts", "tool_calls"
	return m
}

func sameOnWire(a, b llm.Message) bool {
	a.Past, b.Past, a.Reasoning, b.Reasoning, a.FinishReason, b.FinishReason = false, false, "", "", "", ""
	a.Record, b.Record, a.IsError, b.IsError = "", "", false, false
	return reflect.DeepEqual(a, b)
}

// With full memory the next task's prompt repeats the last one's to the
// letter, tool calls and results included, without the thinking.
func TestFullMemoryKeepsTheWholeTurn(t *testing.T) {
	fake := &recorder{replies: []llm.Message{writeCall("c1", "a.go"), {Role: "assistant", Content: "wrote a.go"}, writeCall("c2", "b.go"), {Role: "assistant", Content: "wrote b.go"}}}
	a := New(fake, fileRegistry(t), nil, nil, "sys", 20)
	a.SetMaxHistory(0)
	a.SetFullHistory(true)
	a.Run(context.Background(), "first")
	b, _ := json.Marshal(a.History())
	if strings.Contains(string(b), "secret thoughts") {
		t.Error("the model's thinking was saved")
	}
	tr, _ := a.Run(context.Background(), "second")

	last, next := fake.reqs[1], fake.reqs[2]
	if len(next) != len(last)+2 { // the first answer and the second question
		t.Fatalf("next prompt has %d messages after one of %d", len(next), len(last))
	}
	for i := range last {
		if !sameOnWire(last[i], next[i]) {
			t.Errorf("message %d changed between tasks:\n%+v\n%+v", i, last[i], next[i])
		}
	}
	// What the first task did isn't the second's.
	if got := changedFiles(tr.Messages, a.reg, true); !reflect.DeepEqual(got, []string{"b.go"}) {
		t.Errorf("second task changed %v, want only b.go", got)
	}
	h := a.History()
	if r := h[len(h)-1].Record; strings.Contains(r, "a.go") || !strings.Contains(r, "b.go") {
		t.Errorf("second task's record = %q", r)
	}
	for _, m := range h {
		if m.Past {
			t.Fatal("a stored message is still marked Past")
		}
	}
}

// Off by default: only the question and the answer are kept.
func TestSummaryMemoryKeepsOnlyTheAnswer(t *testing.T) {
	fake := &recorder{replies: []llm.Message{writeCall("c1", "a.go")}}
	a := New(fake, fileRegistry(t), nil, nil, "", 20)
	a.SetProgress(func([]llm.Message) { t.Error("progress reported without full memory") })
	a.Run(context.Background(), "first")
	if n := len(a.History()); n != 2 {
		t.Fatalf("history has %d messages, want 2", n)
	}
}

// Before each turn the session so far is handed out, complete enough to go on
// from; an abandoned run can leave it to the next agent.
func TestFullMemoryProgress(t *testing.T) {
	var saved [][]llm.Message
	fake := &recorder{replies: []llm.Message{writeCall("c1", "a.go")}}
	a := New(fake, fileRegistry(t), nil, nil, "", 20)
	a.SetFullHistory(true)
	a.SetProgress(func(h []llm.Message) { saved = append(saved, h) })
	a.Run(context.Background(), "first")
	if len(saved) != 2 {
		t.Fatalf("progress saved %d times, want once a turn", len(saved))
	}
	h := saved[1]
	var roles []string
	for _, m := range h {
		roles = append(roles, m.Role)
	}
	if got := strings.Join(roles, " "); got != "user assistant tool assistant" || h[3].Content != closedMidTask {
		t.Fatalf("saved mid-task: %s, last %q", got, h[len(h)-1].Content)
	}

	b := New(fake, fileRegistry(t), nil, nil, "", 20)
	b.SetFullHistory(true)
	b.saveProgress([]llm.Message{llm.System("s"), llm.User("q"), writeCall("c9", "z.go")})
	b.Detach()
	b.KeepProgress()
	if n := len(b.History()); n != 4 {
		t.Fatalf("an abandoned run left %d messages, want 4", n)
	}
}

// A call the run was stopped in gets an answer: servers refuse one without.
func TestWholeTurnAnswersEveryCall(t *testing.T) {
	two := llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "x", Name: "file"}, {ID: "y", Name: "run"}}}
	got := wholeTurn([]llm.Message{llm.User("q"), two, llm.ToolResult("x", "file", "ok")}, "stopped", "")
	if len(got) != 5 || got[3].ToolCallID != "y" || got[3].Role != "tool" || got[4].Content != "stopped" {
		t.Fatalf("got %+v", got)
	}
}

// With full memory off again only questions and answers stay, alternating.
func TestPlainHistoryDropsTheSteps(t *testing.T) {
	full := []llm.Message{
		llm.User("q1"), writeCall("c1", "a.go"), llm.ToolResult("c1", "file", "ok"), llm.User(Note("keep going")), {Role: "assistant", Content: "a1", Record: "r1"},
		llm.User("q2"), writeCall("c2", "b.go"), llm.ToolResult("c2", "file", "ok"), llm.User("a correction"), {Role: "assistant", Content: "a2"},
	}
	want := []llm.Message{llm.User("q1"), {Role: "assistant", Content: "a1", Record: "r1"}, llm.User("q2\n\na correction"), {Role: "assistant", Content: "a2"}}
	if got := PlainHistory(full); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := PlainHistory(want); !reflect.DeepEqual(got, want) {
		t.Fatalf("a plain history changed: %+v", got)
	}
}

// A run let go of can't change what it left behind.
func TestDetachedRunSavesNoProgress(t *testing.T) {
	a := New(&recorder{}, fileRegistry(t), nil, nil, "", 20)
	a.SetFullHistory(true)
	a.SetProgress(func([]llm.Message) { t.Error("a detached run wrote the session") })
	a.Detach()
	a.saveProgress([]llm.Message{llm.System("s"), llm.User("q")})
	if a.progress != nil {
		t.Error("a detached run left progress")
	}
}
