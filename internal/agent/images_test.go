package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
)

// Images go with the run's message for the whole run, then neither the
// session nor the next run carries them.
func TestImagesGoWithOneRun(t *testing.T) {
	fake := &scriptedLLM{steps: []scriptStep{call(calcCall()), reply("it shows a cat"), reply("second")}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetImages([]string{"/tmp/shot.png"})
	if _, err := a.Run(context.Background(), "what is on [image #1]?"); err != nil {
		t.Fatal(err)
	}
	// The second turn of the same run still sends the image.
	var user llm.Message
	for _, m := range fake.lastMsgs {
		if m.Role == "user" {
			user = m
		}
	}
	if !slices.Equal(user.Images, []string{"/tmp/shot.png"}) {
		t.Fatalf("the run's later turn sent images %v", user.Images)
	}
	for _, m := range a.History() {
		if len(m.Images) > 0 {
			t.Fatalf("the session kept an image: %+v", m)
		}
	}
	if _, err := a.Run(context.Background(), "and now?"); err != nil {
		t.Fatal(err)
	}
	for _, m := range fake.lastMsgs {
		if len(m.Images) > 0 {
			t.Fatalf("the next run resent an image: %+v", m)
		}
	}
}

// A 400 on a message with an image says the model may not take images.
func TestImageRefusedIsExplained(t *testing.T) {
	fake := &scriptedLLM{steps: []scriptStep{fails(errors.New("llm http 400: invalid content type"))}}
	a := New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	a.SetImages([]string{"/tmp/shot.png"})
	_, err := a.Run(context.Background(), "look")
	if err == nil || !strings.Contains(err.Error(), "may not take") {
		t.Fatalf("err = %v, want it to say the model may not take images", err)
	}
	fake = &scriptedLLM{steps: []scriptStep{fails(errors.New("llm http 400: bad"))}}
	a = New(fake, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 20)
	if _, err := a.Run(context.Background(), "look"); err == nil || strings.Contains(err.Error(), "image") {
		t.Fatalf("err = %v, want no word about images when none was sent", err)
	}
}

// The standalone judge may be another model: it gets no images.
func TestJudgePromptDropsImages(t *testing.T) {
	m := llm.User("what is on [image #1]?")
	m.Images = []string{"/tmp/shot.png"}
	for _, j := range judgePrompt("", "goal", "result", []llm.Message{llm.System("s"), m}) {
		if len(j.Images) > 0 {
			t.Fatalf("judge message carries images: %+v", j)
		}
	}
}
