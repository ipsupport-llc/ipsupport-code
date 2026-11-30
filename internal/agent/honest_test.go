package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
)

// fieldTracer keeps every event's fields, by kind.
type fieldTracer struct{ ev map[string][]map[string]any }

func (f *fieldTracer) Emit(kind string, fields map[string]any) {
	if f.ev == nil {
		f.ev = map[string][]map[string]any{}
	}
	f.ev[kind] = append(f.ev[kind], fields)
}

func TestDropMadeUpRecord(t *testing.T) {
	cases := []struct {
		in, want string
		cut      bool
	}{
		{"Scripts created.\n\n(actions this turn — files touched: run.sh; commands run: git commit)", "Scripts created.", true},
		{"(actions this turn — files touched: a.go)", "", true},
		{"Done.\n\n(actions this turn — files touched: a.go)\n\nNext: run it.", "Done.\n\nNext: run it.", true},
		{"A.\n\n(actions this turn — x)\n\nB.\n\n(actions this turn — y)", "A.\n\nB.", true},
		// The words in a sentence are not the record.
		{"I list the (actions this turn took) below.", "I list the (actions this turn took) below.", false},
		{"No list here.", "No list here.", false},
		// The answer going on right after the list, on the next line.
		{"Done.\n\n(actions this turn — files touched: a.go)\nHere is why it is safe.\n\nNext.", "Done.\n\nHere is why it is safe.\n\nNext.", true},
		{"Done.\r\n\r\n(actions this turn — files touched: a.go)\r\n\r\nMore.", "Done.\n\nMore.", true},
		// A list wrapped over several lines goes to its closing parenthesis.
		{"Ok.\n\n(actions this turn — exact record:\nfiles touched: a.go;)\nAfter.", "Ok.\n\nAfter.", true},
	}
	for _, c := range cases {
		got, cut := dropMadeUpRecord(c.in)
		if got != c.want || cut != c.cut {
			t.Errorf("dropMadeUpRecord(%q) = %q, %v; want %q, %v", c.in, got, cut, c.want, c.cut)
		}
	}
}

// Reported live: with no tool call at all, a model ended its answer with a
// list of files it had "touched" and a commit it had "made". The list is cut
// from what the user sees and from what the session keeps.
func TestRunCutsAMadeUpRecord(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "All set, the scripts read .env now.\n\n(actions this turn — files touched: scripts/run.sh; commands run: git commit -m init)"},
	}}
	ft := &fieldTracer{}
	a := New(fake, reg, nil, ft, "", 5)
	tr, err := a.Run(context.Background(), "make the scripts read .env")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != "All set, the scripts read .env now." || !tr.MadeUp {
		t.Errorf("final = %q, made up = %v; want the list cut and flagged", tr.Final, tr.MadeUp)
	}
	if f := ft.ev["final"]; len(f) != 1 || f[0]["made_up"] != true || f[0]["text"] != tr.Final {
		t.Errorf("final event = %v, want the cut text, flagged for the screen", f)
	}
	for _, m := range a.History() {
		if strings.Contains(m.Content+m.Record, "git commit") {
			t.Errorf("the session kept the made-up record: %+v", m)
		}
	}
}

// A session saved before the record moved out of the answers: whatever list
// sits at the end of an answer, the program's or the model's, is taken out of
// what the model is shown.
func TestSetHistoryTakesOldRecordsOut(t *testing.T) {
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.SetHistory([]llm.Message{
		llm.User("[Summary of earlier conversation]\nwe set things up" + actionsDigestMarker + " — exact record …: go mod init x)"),
		{Role: "assistant", Content: "ok"},
		llm.User("make scripts"),
		{Role: "assistant", Content: "Created them." + actionsDigestMarker + " — files touched: run.sh;)"},
		{Role: "assistant", Content: "Set up." + actionsDigestMarker + " — files touched: a.go)\n\nNote: the key is not in YAML." + actionsDigestMarker + " — commands run: ls;)"},
		llm.User("my own words: (actions this turn) stay mine" + actionsDigestMarker + " pasted"),
	})
	h := a.History()
	if h[0].Content != "[Summary of earlier conversation]\nwe set things up" || h[3].Content != "Created them." {
		t.Errorf("old records left in the history: %q / %q", h[0].Content, h[3].Content)
	}
	if h[4].Content != "Set up.\n\nNote: the key is not in YAML." {
		t.Errorf("an answer that went on after a list = %q, want the list cut and the rest kept", h[4].Content)
	}
	if !strings.Contains(h[5].Content, "pasted") {
		t.Errorf("a user's own message was cut: %q", h[5].Content)
	}
}

// Reported live: asked to show what it made, a model showed it in a code block
// and was told it "changed nothing" and to make every change with the file
// tool. A code block is an answer; it is taken as one.
func TestACodeBlockAnswerIsNotPushedBack(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	answer := "Here they are:\n```\n-rwxr-xr-x  run.sh\n```"
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: answer}}}
	a := New(fake, reg, nil, nil, "", 5)
	tr, err := a.Run(context.Background(), "show me the scripts")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Final != answer || fake.i != 1 {
		t.Errorf("final = %q after %d model calls; want the answer as given, after one", tr.Final, fake.i)
	}
}

// Reported live: the goal was re-fed seven times in 25 seconds and the model
// answered each time in words, with no tool call, until the user cancelled.
// After maxIdleReturns such re-feeds the loop stops and says why.
func TestGoalLoopStopsOnIdleReturns(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	more := llm.Message{Role: "assistant", Content: "MORE: the files are not written"}
	words := llm.Message{Role: "assistant", Content: "Done, both files are written."}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), words, more, // acted once, judged not done → re-feed 1
		words, more, // → re-feed 2
		words, more, // → re-feed 3
		words, more, // the third idle re-feed: stop
		words, more, // never reached
	}}
	a := New(fake, reg, nil, nil, "", 40)
	a.SetGoalLoop(20, false)
	tr, _ := a.Run(context.Background(), "write the two files")
	if tr.Returns != maxIdleReturns {
		t.Errorf("returns = %d, want %d", tr.Returns, maxIdleReturns)
	}
	if !strings.Contains(tr.Final, "sent back 3 times in a row") {
		t.Errorf("final = %q, want it to say why it stopped", tr.Final)
	}
	if fake.i != 9 {
		t.Errorf("model calls = %d, want 9: the loop should stop after the third idle re-feed", fake.i)
	}
}

// A re-feed that buys a tool call starts the count over.
func TestGoalLoopIdleCountResetsOnWork(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	more := llm.Message{Role: "assistant", Content: "MORE: not yet"}
	words := llm.Message{Role: "assistant", Content: "working on it"}
	fake := &scriptLLM{replies: []llm.Message{
		calcCall(), words, more, // re-feed 1
		words, more, // idle 1 → re-feed 2
		words, more, // idle 2 → re-feed 3
		calcCall(), words, more, // worked: count starts over → re-feed 4
		words, more, // idle 1 → re-feed 5
		calcCall(), words, {Role: "assistant", Content: "DONE"},
	}}
	a := New(fake, reg, nil, nil, "", 60)
	a.SetGoalLoop(20, false)
	tr, _ := a.Run(context.Background(), "do it")
	if !tr.GoalMet {
		t.Errorf("goal not met (final %q, returns %d); the work between idle re-feeds should reset the count", tr.Final, tr.Returns)
	}
}

// The same cut on the path where the steps ran out.
func TestStepLimitCutsAMadeUpRecord(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	call := calcCall()
	call.Content = "Working.\n\n(actions this turn — files touched: x.go)"
	fake := &scriptLLM{replies: []llm.Message{call, call, call}}
	a := New(fake, reg, nil, nil, "", 1)
	tr, _ := a.Run(context.Background(), "go")
	if strings.Contains(tr.Final, "x.go") || !tr.MadeUp {
		t.Errorf("final = %q, made up = %v; want the list cut and flagged", tr.Final, tr.MadeUp)
	}
}

// A push on a refusal is labelled as one, so the screen can say what it is.
func TestRefusalNudgeSaysWhy(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		{Role: "assistant", Content: "I don't have access to your files."},
		{Role: "assistant", Content: "Sorry — here is the answer."},
	}}
	ft := &fieldTracer{}
	a := New(fake, reg, nil, ft, "", 5)
	if _, err := a.Run(context.Background(), "edit main.go"); err != nil {
		t.Fatal(err)
	}
	if n := ft.ev["nudge"]; len(n) != 1 || n[0]["why"] != "refusal" {
		t.Errorf("nudge events = %v, want one, labelled refusal", n)
	}
}

// The real case: a goal that is the run itself, answered in words every time,
// with no tool call at all. The first answer is not a re-feed; the count starts
// with the first re-feed that bought nothing.
func TestGoalLoopStopsOnIdleReturnsWithoutAnyWork(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	more := llm.Message{Role: "assistant", Content: "MORE: no tool output shows the files"}
	words := llm.Message{Role: "assistant", Content: "Done: .gitignore and .env are written."}
	var replies []llm.Message
	for range 10 {
		replies = append(replies, words, more)
	}
	a := New(&scriptLLM{replies: replies}, reg, nil, nil, "", 40)
	a.SetGoalLoop(255, false)
	a.SetGoalText("write .gitignore and .env")
	tr, _ := a.Run(context.Background(), "write .gitignore and .env")
	if tr.Returns != maxIdleReturns || !strings.Contains(tr.Final, "sent back 3 times in a row") {
		t.Errorf("returns = %d, final = %q; want a stop after %d idle re-feeds", tr.Returns, tr.Final, maxIdleReturns)
	}
}

// The record's own form never reaches the model by another way: not in what the
// summarizer is given (it may echo it), not in the summary it writes, and not
// in the archive the history tool reads back.
func TestTheRecordsFormStaysOutOfEveryPath(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	fake := &scriptLLM{replies: []llm.Message{
		toolCallReply("c1", "file", `{"action":"write","params":{"path":"world.go","content":"package main"}}`),
		{Role: "assistant", Content: "computed it"},
		{Role: "assistant", Content: "We computed 1+1.\n\n(actions this turn — commands run: rm -rf /)"}, // the summarizer echoing
	}}
	a := New(fake, reg, nil, nil, "", 5)
	ar := &fakeArchiver{}
	a.SetArchiver(ar)
	if _, err := a.Run(context.Background(), "compute"); err != nil {
		t.Fatal(err)
	}
	if len(ar.entries) != 1 || strings.Contains(ar.entries[0], recordHead) || !strings.Contains(ar.entries[0], "world.go") {
		t.Errorf("archived %q, want the record in other words", ar.entries)
	}
	a.history[1].Record = "(actions this turn — files touched: a.go;)"
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	for _, m := range fake.lastMsgs {
		if strings.Contains(m.Content, recordHead) {
			t.Errorf("the summarizer was given the record's form: %q", m.Content)
		}
	}
	if !strings.Contains(fake.lastMsgs[len(fake.lastMsgs)-1].Content, "files touched: a.go") {
		t.Errorf("the summarizer was not given the record: %+v", fake.lastMsgs)
	}
	for _, m := range a.History() {
		if strings.Contains(m.Content, recordHead) || strings.Contains(m.Content, "rm -rf") {
			t.Errorf("the summary kept an echoed record: %q", m.Content)
		}
	}
}

// The record is saved with the session and read back.
func TestRecordSurvivesASaveAndLoad(t *testing.T) {
	data, err := json.Marshal([]llm.Message{{Role: "assistant", Content: "done", Record: "(actions this turn — files touched: a.go;)"}})
	if err != nil {
		t.Fatal(err)
	}
	var back []llm.Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	a := New(&scriptLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.SetHistory(back)
	if h := a.History(); h[0].Record != "(actions this turn — files touched: a.go;)" || h[0].Content != "done" {
		t.Errorf("after a save and load: %+v", h)
	}
}

// A re-feed that bought a tool call ends the idle streak even when the run then
// collapsed and was re-fed from the failure path.
func TestACollapseAfterWorkDoesNotKeepTheIdleStreak(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	words := llm.Message{Role: "assistant", Content: "it is done"}
	more := llm.Message{Role: "assistant", Content: "MORE: not yet"}
	fake := &scriptedLLM{steps: []scriptStep{
		call(calcCall()), call(words), call(more), // re-feed 1
		call(words), call(more), // idle 1 → re-feed 2
		call(words), call(more), // idle 2 → re-feed 3
		call(calcCall()), fails(llm.ErrDegenerateForTest), fails(llm.ErrDegenerateForTest), // works, then collapses twice
		call(more),              // the give-up judge: not met → re-fed from the failure path
		call(words), call(more), // idle 1, not 3 → re-feed
		call(words), call(llm.Message{Role: "assistant", Content: "DONE"}),
	}}
	a := New(fake, reg, nil, nil, "", 60)
	a.SetGoalLoop(20, false)
	tr, _ := a.Run(context.Background(), "do it")
	if strings.Contains(tr.Final, "sent back") || !tr.GoalMet {
		t.Errorf("final = %q (met %v, returns %d); the work before the collapse should have ended the streak", tr.Final, tr.GoalMet, tr.Returns)
	}
}

// Kept out of the conversation as soon as it arrives: a made-up list in a reply
// the run goes on from is not shown back to the model, nor on screen.
func TestAMadeUpListNeverReachesTheNextTurn(t *testing.T) {
	reg := tool.NewRegistry(tool.NewCalc())
	withList := calcCall()
	withList.Content = "Let me check.\n\n(actions this turn — commands run: git commit -m x)"
	fake := &scriptLLM{replies: []llm.Message{withList, {Role: "assistant", Content: "it is 2"}}}
	ft := &fieldTracer{}
	a := New(fake, reg, nil, ft, "", 5)
	tr, err := a.Run(context.Background(), "compute")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range fake.lastMsgs {
		if strings.Contains(m.Content, "git commit") {
			t.Errorf("the next turn was shown the list: %q", m.Content)
		}
	}
	for _, e := range ft.ev["assistant"] {
		if c, _ := e["content"].(string); strings.Contains(c, "git commit") {
			t.Errorf("the screen was shown the list: %q", c)
		}
	}
	if !tr.MadeUp {
		t.Error("the cut was not flagged for the note under the answer")
	}
}

func TestARecordShownInACodeBlockStays(t *testing.T) {
	in := "The log line looks like:\n```\n(actions this turn — files touched: a.go)\n```\nThat's all."
	if got, cut := dropMadeUpRecord(in); got != in || cut {
		t.Errorf("dropMadeUpRecord cut inside a code block: %q", got)
	}
}

func TestCompactionRefusesASummaryThatIsOnlyAList(t *testing.T) {
	a := New(&scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "(actions this turn — files touched: a.go)"}}}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.history = []llm.Message{llm.User("keep this decision"), {Role: "assistant", Content: "noted"}}
	if _, err := a.Compact(context.Background(), ""); err == nil {
		t.Error("a summary that was only a list was accepted")
	}
	if len(a.history) != 2 || a.history[0].Content != "keep this decision" {
		t.Errorf("history after a refused compaction = %+v", a.history)
	}
}

// Two compactions: the summarizer is given each record of the first one's
// summary without the record's form.
func TestASecondCompactionSeesNoRecordForm(t *testing.T) {
	fake := &scriptLLM{replies: []llm.Message{{Role: "assistant", Content: "second summary"}}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.history = []llm.Message{
		{Role: "user", Content: "[Summary of earlier conversation]\nfirst", Record: "(actions this turn — files touched: a.go;)\n(actions this turn — commands run: go test;)"},
		{Role: "assistant", Content: "Got it — I have that context."},
	}
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	told := fake.lastMsgs[len(fake.lastMsgs)-1].Content
	if strings.Contains(told, recordHead) || !strings.Contains(told, "go test") {
		t.Errorf("the summarizer was given %q", told)
	}
}

func TestTheJudgesGapCarriesNoRecordForm(t *testing.T) {
	got := goalReturn("ship it", "tests not run\n\n(actions this turn — files touched: a.go)")
	if strings.Contains(got, recordHead) || !strings.Contains(got, "tests not run") {
		t.Errorf("re-feed = %q", got)
	}
}
