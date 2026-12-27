package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
)

// stopAfter replies with its replies in turn, then cancels the run (as esc
// does) and fails the next request.
type stopAfter struct {
	replies []llm.Message
	cancel  context.CancelFunc
	i       int
}

func (s *stopAfter) Chat(ctx context.Context, _ []llm.Message, _ []map[string]any) (llm.Message, error) {
	if s.i < len(s.replies) {
		s.i++
		return s.replies[s.i-1], nil
	}
	s.cancel()
	return llm.Message{}, ctx.Err()
}

func lastAssistant(t *testing.T, h []llm.Message) string {
	t.Helper()
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role == "assistant" {
			return h[i].Content
		}
	}
	t.Fatal("no assistant message in the session")
	return ""
}

// A run stopped mid-way leaves the session the files it changed and the
// model's last words, so "continue" doesn't start from nothing.
func TestStoppedRunKeepsFilesAndLastWords(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	write := toolCallReply("c1", "file", `{"action":"write","params":{"path":"world.go","content":"package main"}}`)
	write.Content = "Writing world.go first."
	fake := &stopAfter{cancel: cancel, replies: []llm.Message{
		write,
		{Role: "assistant", Content: "Found the bug in parse(): the index is off by one. Next: fix it and run the tests.",
			ToolCalls: []llm.ToolCall{{ID: "c2", Name: "file", Arguments: `{"action":"read","params":{"path":"parse.go"}}`}}},
	}}
	a := New(fake, fileRegistry(t), nil, nil, "", 20)
	a.SetHistory([]llm.Message{llm.User("earlier"), {Role: "assistant", Content: "an earlier answer"}})
	tr, _ := a.Run(ctx, "fix the parser")
	if !tr.Cancelled {
		t.Fatalf("run not cancelled: %+v", tr)
	}
	kept := lastAssistant(t, a.History())
	for _, want := range []string{"cancelled by you", "files changed: world.go", "Last said before the stop:\nFound the bug in parse()"} {
		if !strings.Contains(kept, want) {
			t.Errorf("session keeps:\n%s\nwant it to contain %q", kept, want)
		}
	}
	if strings.Contains(kept, "parse.go") {
		t.Error("a read counted as a changed file")
	}
	if strings.Contains(tr.Final, "Last said") {
		t.Error("the model's last words were repeated on screen in the stop note")
	}
}

// A run stopped before any tool ran still keeps what the model had said.
func TestStoppedRunWithoutToolsKeepsLastWords(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fake := &stopAfter{cancel: cancel}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetHistory([]llm.Message{llm.User("earlier"), {Role: "assistant", Content: "an earlier answer"}})
	a.Run(ctx, "think about it")
	// Nothing said in this run: the earlier answer is not taken for its words.
	if n := len(a.History()); n != 2 {
		t.Fatalf("a run that said and did nothing was remembered: %d messages", n)
	}
}

func TestLastWordsKeepsTheEnd(t *testing.T) {
	long := strings.Repeat("a", 5000) + "THE END"
	got := lastWords([]llm.Message{{Role: "assistant", Content: long}, {Role: "tool", Content: "x"}})
	if !strings.HasSuffix(got, "THE END") || len(got) > maxLastWords+10 {
		t.Fatalf("lastWords kept %d bytes ending %q", len(got), got[len(got)-10:])
	}
}

// fileRegistry is a file tool over a fresh workspace that allows writes.
func fileRegistry(t *testing.T) *tool.Registry {
	t.Helper()
	c := config.Default()
	c.Workspace = t.TempDir()
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	pol, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return tool.NewRegistry(tool.NewFile(pol, nil, nil))
}

// Only a change that went through is named: a failed edit changed nothing.
func TestStopNoteNamesOnlyChangesThatWent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fake := &stopAfter{cancel: cancel, replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"done.go","content":"package main"}}`),
		toolCallReply("c2", "file", `{"action":"edit","params":{"path":"done.go","find":"not there","replace":"x"}}`),
		toolCallReply("c3", "file", `{"action":"edit","params":{"path":"missing.go","find":"a","replace":"b"}}`),
		toolCallReply("c4", "file", `{"path":"noaction.go","content":"x"}`),
	}}
	a := New(fake, fileRegistry(t), nil, nil, "", 20)
	tr, _ := a.Run(ctx, "change things")
	if !strings.Contains(tr.Final, "files changed: done.go.") {
		t.Fatalf("stop note = %q, want only done.go named", tr.Final)
	}
	for _, f := range []string{"missing.go", "noaction.go"} {
		if strings.Contains(tr.Final, f) {
			t.Errorf("stop note names %s, which a failed call never changed: %q", f, tr.Final)
		}
	}
}
