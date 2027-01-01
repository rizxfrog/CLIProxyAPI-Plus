package helps

import (
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
)

const LoomyVideoMaxBytes = 3 << 20

var (
	loomyVideoID      = regexp.MustCompile(`^video-[A-Za-z0-9_-]{1,180}$`)
	loomyVideoLimited = regexp.MustCompile(`(?i)(^|[^a-z])(fast|mini|flash)([^a-z]|$)`)
)

func ValidLoomyVideoID(id string) bool { return loomyVideoID.MatchString(id) }

// LoomyVideoBody builds only the fields supported by the gateway. User payload
// rules apply to this document, not to the downstream OpenAI request.
func LoomyVideoBody(model string, raw []byte) (*ojson.Doc, error) {
	root := ojson.ParseBytes(raw)
	if !ojson.ValidBytes(raw) || !root.IsObject() || model == "" {
		return nil, errors.New("expected a JSON object and video model")
	}
	for _, key := range []string{"last_frame", "reference_images", "reference_image_urls", "frame_images"} {
		if v := root.Get(key); v.Type != ojson.Null && !(v.IsArray() && v.Get("#").Int() == 0) && v.String() != "" {
			return nil, errors.New("Loomy only accepts a single first frame in input_reference")
		}
	}
	size := strings.ToLower(strings.TrimSpace(root.Get("size").String()))
	switch size {
	case "", "16:9":
		size = "720p"
	case "720p", "1280x720":
	case "1080p", "1920x1080":
		if loomyVideoLimited.MatchString(model) {
			return nil, errors.New("this Loomy video model only supports 720p")
		}
	default:
		return nil, errors.New("Loomy video size must be 720p or 1080p")
	}
	doc := ojson.NewDocString(`{"generate_audio":true}`)
	_ = doc.Set("model", model)
	_ = doc.Set("size", size)
	if seconds := root.Get("seconds"); seconds.Type != ojson.Null && seconds.String() != "" {
		n, err := strconv.Atoi(strings.TrimSpace(seconds.String()))
		if err != nil || (n != -1 && (n < 4 || n > 15)) {
			return nil, errors.New("Loomy video seconds must be an integer from 4 to 15 or -1")
		}
		_ = doc.Set("seconds", n)
	}
	if audio := root.Get("generate_audio"); audio.Type == ojson.False {
		_ = doc.Set("generate_audio", false)
	}
	if prompt := root.Get("prompt"); prompt.Type == ojson.String && strings.TrimSpace(prompt.String()) != "" {
		_ = doc.Set("prompt", strings.TrimSpace(prompt.String()))
	}
	if first := root.Get("input_reference"); first.Type != ojson.Null && first.String() != "" {
		if first.IsObject() {
			switch {
			case first.Get("image_url.url").Exists():
				first = first.Get("image_url.url")
			case first.Get("image_url").Exists():
				first = first.Get("image_url")
			default:
				first = first.Get("url")
			}
		}
		if first.Type != ojson.String || !loomyVideoFrameURL(first.String()) {
			return nil, errors.New("input_reference must be an image data URL or HTTPS URL")
		}
		_ = doc.SetRaw("frame_images", `[{"type":"image_url","image_url":{},"frame_type":"first_frame"}]`)
		_ = doc.Set("frame_images.0.image_url.url", first.String())
	} else if !doc.Get("prompt").Exists() {
		return nil, errors.New("Loomy video requires a prompt or first frame")
	}
	return doc, nil
}

func loomyVideoFrameURL(s string) bool {
	if len(s) > len("data:image/") && strings.EqualFold(s[:len("data:image/")], "data:image/") {
		meta, data, ok := strings.Cut(s[len("data:image/"):], ",")
		return ok && meta != "" && data != ""
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

// LoomyVideoTask distinguishes a terminal task error from an API rejection.
func LoomyVideoTask(raw []byte, expectedID string) ([]byte, bool) {
	if !ojson.ValidBytes(raw) {
		return nil, false
	}
	doc := ojson.NewDoc(raw)
	id := doc.Get("id").String()
	if !ValidLoomyVideoID(id) || (expectedID != "" && expectedID != id) {
		return nil, false
	}
	status := doc.Get("status").String()
	switch status {
	case "queued", "in_progress", "completed":
	case "acceptance_unknown":
		_ = doc.Set("status", "in_progress")
	case "cancelled", "expired", "failed":
		code := doc.Get("error.code").String()
		if code == "" {
			code = doc.Get("error.type").String()
		}
		if code == "" {
			code = status
		}
		message := doc.Get("error.message").String()
		if message == "" {
			message = "Loomy video task " + status
		}
		_ = doc.Set("status", "failed")
		_ = doc.SetRaw("error", `{}`)
		_ = doc.Set("error.code", code)
		_ = doc.Set("error.message", message)
	default:
		return nil, false
	}
	if doc.Get("object").Type == ojson.Null {
		_ = doc.Set("object", "video")
	}
	if seconds := doc.Get("seconds"); seconds.Type == ojson.Number {
		_ = doc.Set("seconds", seconds.String())
	}
	return doc.Bytes(), true
}
