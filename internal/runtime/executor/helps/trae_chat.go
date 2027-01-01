package helps

import (
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

func traeSessionCandidate(src *ojson.Doc, headers http.Header) string {
	session := strings.TrimSpace(src.Get("session_id").String())
	if session == "" && headers != nil {
		session = strings.TrimSpace(headers.Get("Session-Id"))
	}
	if session == "" && headers != nil {
		session = strings.TrimSpace(headers.Get("X-Session-Id"))
	}
	if session == "" {
		session = strings.TrimSpace(src.Get("prompt_cache_key").String())
	}
	return session
}

// traeFlattenContent concatenates the text parts of a message content value.
func traeFlattenContent(content ojson.Result) string {
	if content.Type == ojson.String {
		return content.String()
	}
	if content.IsArray() {
		var out strings.Builder
		for _, part := range content.Array() {
			if part.Type == ojson.String {
				out.WriteString(part.String())
				continue
			}
			if part.Get("type").String() == "text" {
				out.WriteString(part.Get("text").String())
			}
		}
		return out.String()
	}
	if content.IsObject() && content.Get("type").String() == "text" {
		return content.Get("text").String()
	}
	return ""
}
