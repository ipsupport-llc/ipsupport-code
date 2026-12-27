package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
)

// a 1×1 PNG
var tinyPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")

func writePNG(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(p, tinyPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A user message with an image goes as text and image_url parts; one without
// keeps the plain string content.
func TestChatSendsImagesAsParts(t *testing.T) {
	var body struct {
		Messages []map[string]any `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	c := NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "test"})
	withImage := User("what is on [image #1]?")
	withImage.Images = []string{writePNG(t)}
	if _, err := c.Chat(context.Background(), []Message{System("sys"), withImage}, nil); err != nil {
		t.Fatal(err)
	}
	if s, ok := body.Messages[0]["content"].(string); !ok || s != "sys" {
		t.Errorf("a message without images = %v, want the plain string", body.Messages[0]["content"])
	}
	parts, ok := body.Messages[1]["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %v, want a text and an image part", body.Messages[1]["content"])
	}
	text := parts[0].(map[string]any)
	img := parts[1].(map[string]any)
	if text["type"] != "text" || text["text"] != "what is on [image #1]?" {
		t.Errorf("text part = %v", text)
	}
	url, _ := img["image_url"].(map[string]any)["url"].(string)
	if img["type"] != "image_url" || !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Errorf("image part = %v", img)
	}
}

func TestResponsesSendsImagesAsParts(t *testing.T) {
	m := User("look")
	m.Images = []string{writePNG(t)}
	items := responsesInput([]Message{System("sys"), m})
	parts, ok := items[0]["content"].([]map[string]any)
	if !ok || len(parts) != 2 || parts[0]["type"] != "input_text" || parts[1]["type"] != "input_image" {
		t.Fatalf("items = %v", items)
	}
	if u, _ := parts[1]["image_url"].(string); !strings.HasPrefix(u, "data:image/png;base64,") {
		t.Errorf("image_url = %q", u)
	}
}

// An image that can't be read is said in text rather than dropped silently.
func TestUnreadableImageIsSaid(t *testing.T) {
	notImage := filepath.Join(t.TempDir(), "x.png")
	os.WriteFile(notImage, []byte("plain text"), 0o600)
	m := User("look")
	m.Images = []string{filepath.Join(t.TempDir(), "gone.png"), notImage}
	parts := chatParts(m)
	if len(parts) != 3 {
		t.Fatalf("parts = %v", parts)
	}
	for _, p := range parts[1:] {
		if p["type"] != "text" || !strings.Contains(p["text"].(string), "could not be read") {
			t.Errorf("part = %v, want a note that the image could not be read", p)
		}
	}
}
