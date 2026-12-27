package llm

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// MaxImageBytes is the largest image file a message carries.
const MaxImageBytes = 20 << 20

// imageDataURL reads an image file into a data: URL, the form both request
// shapes take an image in.
func imageDataURL(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if fi.Size() > MaxImageBytes {
		return "", fmt.Errorf("%s is %d MB, over the %d MB an image may be", path, fi.Size()>>20, MaxImageBytes>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return "", fmt.Errorf("%s is not an image (%s)", path, mime)
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// imageParts is a message's text and images as content parts, in the shape
// textPart and imagePart give; an image that can't be read becomes a line of
// text saying so, so the model isn't left guessing what was meant.
func imageParts(m Message, textPart func(string) map[string]any, imagePart func(string) map[string]any) []map[string]any {
	parts := []map[string]any{}
	if m.Content != "" {
		parts = append(parts, textPart(m.Content))
	}
	for _, p := range m.Images {
		url, err := imageDataURL(p)
		if err != nil {
			parts = append(parts, textPart("[an image was attached here but could not be read: "+err.Error()+"]"))
			continue
		}
		parts = append(parts, imagePart(url))
	}
	return parts
}

// chatParts is the /chat/completions shape of a message with images.
func chatParts(m Message) []map[string]any {
	return imageParts(m,
		func(s string) map[string]any { return map[string]any{"type": "text", "text": s} },
		func(u string) map[string]any {
			return map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}}
		})
}

// responsesParts is the /responses shape of a message with images.
func responsesParts(m Message) []map[string]any {
	return imageParts(m,
		func(s string) map[string]any { return map[string]any{"type": "input_text", "text": s} },
		func(u string) map[string]any { return map[string]any{"type": "input_image", "image_url": u} })
}

// MarshalJSON sends content as parts when the message carries images, and as
// the plain string otherwise.
func (w wireMessage) MarshalJSON() ([]byte, error) {
	type plain wireMessage
	if len(w.parts) == 0 {
		return json.Marshal(plain(w))
	}
	return json.Marshal(struct {
		plain
		Content []map[string]any `json:"content"`
	}{plain(w), w.parts})
}
