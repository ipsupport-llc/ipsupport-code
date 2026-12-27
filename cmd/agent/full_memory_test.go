package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/knowledge"
)

// A program killed mid-task: the session on disk already holds the steps
// done, and a new start with full memory goes on from them.
func TestFullMemorySurvivesAKill(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	calls := 0
	var onDisk []byte
	var a *app
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		if calls++; calls == 1 {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"adding","tool_calls":[{"id":"c1","type":"function","function":{"name":"calc","arguments":"{\"action\":\"calculate\",\"params\":{\"expression\":\"40+2\"}}"}}]}}]}`)
			return
		}
		if calls == 2 { // as a kill here would leave it
			onDisk, _ = os.ReadFile(a.sessionPath())
			if fi, err := os.Stat(a.sessionPath()); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
				t.Errorf("session file mode = %v, want 0600", fi.Mode().Perm())
			}
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	start := func() *app {
		cfg := config.Default()
		cfg.Workspace, cfg.Memory, cfg.ReflectDisabled = ws, "full", true
		cfg.LLM.BaseURL, cfg.LLM.Type = srv.URL+"/v1", ""
		kb, _ := knowledge.Open("")
		n := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
		if err := n.wire(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a = start()
	a.runTaskStreaming(context.Background(), "what is 40+2", a.taskEpoch.Load())
	if len(onDisk) == 0 {
		t.Fatal("nothing on disk while the task ran")
	}
	if err := os.WriteFile(a.sessionPath(), onDisk, 0o600); err != nil {
		t.Fatal(err)
	}

	full := start()
	full.loadSession()
	b := start()
	b.loadSession()
	h := b.ag.History()
	if len(h) != 4 || len(h[1].ToolCalls) != 1 || h[2].Role != "tool" || !strings.Contains(h[2].Content, "42") {
		t.Fatalf("restored %+v", h)
	}
	// Turned off, live or for the next start, the steps go.
	b.cfg.Memory = ""
	gen := b.ag.HistoryGen()
	if err := b.wire(); err != nil {
		t.Fatal(err)
	}
	if n := len(b.ag.History()); n != 2 || b.ag.HistoryGen() == gen {
		t.Errorf("after turning full memory off: %d messages, gen %d → %d", n, gen, b.ag.HistoryGen())
	}
	c := start()
	c.cfg.Memory = ""
	c.loadSession()
	if n := len(c.ag.History()); n != 2 {
		t.Errorf("a full session loaded without full memory: %d messages, want 2", n)
	}

	// Last: idleTUI moves the home directory.
	m := idleTUI(t)
	m.app = full
	recap := stripAnsi(strings.Join(m.sessionRecap(), "\n"))
	if !strings.Contains(recap, "what is 40+2") || !strings.Contains(recap, "stopped mid-task") {
		t.Errorf("recap:\n%s", recap)
	}
}
