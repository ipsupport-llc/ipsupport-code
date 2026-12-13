package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
)

// leafRegistry is a file tool over a fresh workspace, with the Leaf tool set on.
func leafRegistry(t *testing.T) (*tool.Registry, string) {
	t.Helper()
	dir := t.TempDir()
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	pol, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry(tool.NewFile(pol, nil, nil), tool.NewCalc())
	reg.SetLeaf(true)
	return reg, dir
}

func toolResults(msgs []llm.Message) []llm.Message {
	var out []llm.Message
	for _, m := range msgs {
		if m.Role == "tool" {
			out = append(out, m)
		}
	}
	return out
}

// With the Leaf tool set a Write call writes the file, under the name the model
// used; a call to a tool the catalog doesn't have, or one missing a required
// parameter, runs nothing and says why in the Leaf tool's terms.
func TestLeafCallsRun(t *testing.T) {
	reg, dir := leafRegistry(t)
	fake := &scriptedLLM{steps: []scriptStep{
		call(toolCallReply("1", "Write", `{"file_path":"notes.txt","content":"hello\n"}`)),
		call(toolCallReply("2", "file", `{"action":"write","params":{"path":"other.txt","content":"x"}}`)),
		call(toolCallReply("3", "Write", `{"content":"no path"}`)),
		call(toolCallReply("4", "Write", `{"file_path":"ghost.txt"}`)),
		reply("written"),
	}}
	ft := &fieldTracer{}
	a := New(fake, reg, nil, ft, "", 10)
	tr, err := a.Run(context.Background(), "write notes")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "notes.txt")); err != nil || string(b) != "hello\n" {
		t.Errorf("notes.txt = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "other.txt")); !os.IsNotExist(err) {
		t.Error("a fat file call ran with the Leaf tool set on")
	}
	res := toolResults(tr.Messages)
	if len(res) != 4 {
		t.Fatalf("tool results = %d, want 4", len(res))
	}
	if res[0].Name != "Write" {
		t.Errorf("result name = %q, want the model's Write", res[0].Name)
	}
	if !strings.Contains(res[1].Content, `unknown tool "file"`) || !strings.Contains(res[1].Content, "Read, Write, Edit, Glob") {
		t.Errorf("fat call result = %q", res[1].Content)
	}
	if res[2].Content != "Write: missing required parameter(s): file_path" {
		t.Errorf("missing-param result = %q", res[2].Content)
	}
	// The record of what ran is the file action behind the call.
	calls := ft.ev["tool_call"]
	if len(calls) == 0 || calls[0]["tool"] != "file" || calls[0]["action"] != "write" {
		t.Errorf("first tool_call event = %v, want file.write", calls)
	}
	if res[3].Content != "Write: missing required parameter(s): content" {
		t.Errorf("missing-content result = %q", res[3].Content)
	}
	if d := actionsDigest(tr.Messages, reg); !strings.Contains(d, "notes.txt") || strings.Contains(d, "other.txt") || strings.Contains(d, "ghost.txt") {
		t.Errorf("digest = %q, want notes.txt only", d)
	}
}

// Plan mode refuses a Leaf write under the name the model knows it by.
func TestLeafPlanModeNamesTheLeafTool(t *testing.T) {
	reg, dir := leafRegistry(t)
	fake := &scriptedLLM{steps: []scriptStep{
		call(toolCallReply("1", "Write", `{"file_path":"x.txt","content":"x"}`)),
		reply("plan: write x.txt"),
	}}
	a := New(fake, reg, nil, nil, "", 10)
	a.SetPlanMode(true)
	tr, err := a.Run(context.Background(), "plan it")
	if err != nil {
		t.Fatal(err)
	}
	res := toolResults(tr.Messages)
	if len(res) != 1 || !strings.HasPrefix(res[0].Content, "plan mode is ON — Write was NOT run") {
		t.Errorf("result = %v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); !os.IsNotExist(err) {
		t.Error("plan mode let a Leaf write through")
	}
}

// A collapsed reply that was the answer itself gets asked for the answer again;
// one in the middle of tool work goes back to the last tool result.
func TestCollapseNudgeFitsTheTurn(t *testing.T) {
	answer := []llm.Message{llm.System("s"), llm.User("give me the JSON")}
	if got := collapseNudge(answer); got != degenerateAnswerNudge {
		t.Errorf("after a user message: %q", got)
	}
	work := append(answer, toolCallReply("1", "calc", `{}`), llm.ToolResult("1", "calc", "2"))
	if got := collapseNudge(work); got != degenerateNudge {
		t.Errorf("after a tool result: %q", got)
	}
	for _, n := range []string{degenerateNudge, degenerateAnswerNudge} {
		if !IsHarnessMessage(n) {
			t.Errorf("%q is not recognised as the harness's own", n[:30])
		}
	}
}

// A one-shot answer cut off twice for repeating itself ends the run with an
// error, and keeps the text written before the cut.
func TestCollapsedAnswerKeepsThePartial(t *testing.T) {
	collapse := scriptStep{reply: llm.Message{Content: "[1, 2, 3"}, err: llm.ErrDegenerateForTest}
	fake := &partialLLM{steps: []scriptStep{collapse, collapse}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 10)
	tr, err := a.Run(context.Background(), "list")
	if err == nil || !llm.IsDegenerateOutput(errors.Unwrap(err)) {
		t.Fatalf("err = %v, want the collapse", err)
	}
	if tr.Partial != "[1, 2, 3" {
		t.Errorf("Partial = %q", tr.Partial)
	}
	if len(fake.seen) < 2 || fake.seen[1][len(fake.seen[1])-1].Content != degenerateAnswerNudge {
		t.Errorf("the push-back was not the answer one")
	}
}

// partialLLM is scriptedLLM returning the reply WITH the error, as the client
// does for a collapsed stream.
type partialLLM struct {
	steps []scriptStep
	i     int
	seen  [][]llm.Message
}

func (p *partialLLM) Chat(_ context.Context, msgs []llm.Message, _ []map[string]any) (llm.Message, error) {
	p.seen = append(p.seen, append([]llm.Message(nil), msgs...))
	if p.i >= len(p.steps) {
		return llm.Message{Role: "assistant", Content: "(no more replies)"}, nil
	}
	st := p.steps[p.i]
	p.i++
	return st.reply, st.err
}

// An error from the file tool behind a Leaf call comes back without the fat
// tool form's schema and example: the model was never offered that form.
func TestLeafErrorsCarryNoFatSchema(t *testing.T) {
	reg, _ := leafRegistry(t)
	fake := &scriptedLLM{steps: []scriptStep{
		call(toolCallReply("1", "Glob", `{"pattern":""}`)),
		reply("ok"),
	}}
	tr, err := New(fake, reg, nil, nil, "", 10).Run(context.Background(), "edit")
	if err != nil {
		t.Fatal(err)
	}
	res := toolResults(tr.Messages)
	if len(res) != 1 || strings.Contains(res[0].Content, `"action"`) || strings.Contains(res[0].Content, "usage:") {
		t.Errorf("result = %v", res)
	}
	if !strings.Contains(res[0].Content, "missing required") {
		t.Errorf("result = %q, want the file tool's own error", res[0].Content)
	}
}
