package main

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// A cancelled or cut-off task ends with "say 'continue'", and /continue is
// what people type: a command now, completed with Tab, that sends "continue"
// (and whatever follows) to the model. Reported: it went to the model as
// text and never completed.
func TestContinueIsACommandThatSendsContinue(t *testing.T) {
	if !knownCommand("/continue") {
		t.Fatal("/continue is not a known command")
	}
	m := newTestTUI(t)
	m.input.SetValue("/conti")
	m.completeCommand()
	if got := m.input.Value(); got != "/continue " {
		t.Errorf("Tab on /conti gave %q, want \"/continue \"", got)
	}
	for _, c := range []struct{ line, sent string }{
		{"/continue", "continue"},
		{"/continue but skip the tests", "continue but skip the tests"},
	} {
		m := newTestTUI(t)
		m.submit(c.line)
		if last := strings.TrimSpace(ansi.Strip(m.history[len(m.history)-1])); last != "❯ "+c.sent {
			t.Errorf("%q: the log shows %q, want the task %q", c.line, last, "❯ "+c.sent)
		}
	}
}
