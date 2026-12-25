package helps

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// LoomyTraceparent starts an outbound span, retaining a valid W3C parent trace.
func LoomyTraceparent(parent string) string {
	var ids [24]byte
	rand.Read(ids[:])
	trace, flags := hex.EncodeToString(ids[:16]), "01"
	parts := strings.Split(parent, "-")
	valid := func(s string, size int) bool {
		return len(s) == size && strings.Trim(s, "0123456789abcdef") == "" && strings.Trim(s, "0") != ""
	}
	if len(parts) == 4 && parts[0] == "00" && valid(parts[1], 32) && valid(parts[2], 16) && (parts[3] == "00" || parts[3] == "01") {
		trace, flags = parts[1], parts[3]
	}
	return "00-" + trace + "-" + hex.EncodeToString(ids[16:]) + "-" + flags
}

// LoomyAttribution moves only caller-supplied attribution fields into headers.
// Do not synthesize conversation IDs or a purpose for unlabelled requests.
func LoomyAttribution(doc *ojson.Doc, headers http.Header) error {
	for _, pair := range [][2]string{
		{"chat_id", "ChatId"},
		{"msg_id", "MsgId"},
		{"turn_id", "TurnId"},
		{"request_purpose", "X-Loomy-Request-Purpose"},
	} {
		v := doc.Get(pair[0])
		if !v.Exists() {
			continue
		}
		if err := doc.Delete(pair[0]); err != nil {
			return err
		}
		value := strings.TrimSpace(v.String())
		if value == "" {
			continue
		}
		if (v.Type != ojson.String && v.Type != ojson.Number) || len(value) > 512 || strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return fmt.Errorf("loomy: invalid %s", pair[0])
		}
		headers.Set(pair[1], value)
	}
	return nil
}

// LoomyError extracts only explicit errors so assistant text never affects
// credential selection. Both numeric and string codes occur in proxy envelopes.
func LoomyError(data []byte) (code, message string, failed bool) {
	if !bytes.Contains(data, []byte(`"error"`)) && !bytes.Contains(data, []byte(`"code"`)) {
		return "", "", false
	}
	root := ojson.ParseBytes(data)
	nested := root.Get("error")
	code = strings.TrimSpace(nested.Get("code").String())
	if code == "" {
		code = strings.TrimSpace(root.Get("code").String())
	}
	if code == "" {
		code = strings.TrimSpace(nested.Get("type").String())
	}
	if code == "000000" || code == "0" {
		code = ""
	}
	explicitError := nested.IsObject() || (nested.Type == ojson.String && nested.String() != "") || root.Get("type").String() == "error"
	if code == "" && !explicitError {
		return "", "", false
	}
	for _, field := range []string{"error.message", "error.desc", "error", "desc", "message"} {
		v := root.Get(field)
		if v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
			return code, strings.TrimSpace(v.String()), true
		}
	}
	return code, "upstream rejection", true
}

// ScanLoomyResponse accepts a single JSON object (possibly pretty-printed)
// or an SSE stream. The scanner bounds the size of each token.
func ScanLoomyResponse(data []byte, atEOF bool) (int, []byte, error) {
	trimmed := bytes.TrimSpace(data)
	if bytes.HasPrefix(trimmed, []byte("{")) && !atEOF && !ojson.ValidBytes(trimmed) {
		return 0, nil, nil
	}
	if bytes.HasPrefix(trimmed, []byte("{")) {
		return len(data), trimmed, nil
	}
	return bufio.ScanLines(data, atEOF)
}

// LoomyStream retains an SSE error event until its data arrives. Comments
// and event names alone must not commit the downstream response.
type LoomyStream struct{ errorEvent bool }

func (s *LoomyStream) Frame(line []byte) (data []byte, terminal bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		s.errorEvent = false
		return nil, false
	}
	if event, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		s.errorEvent = bytes.Equal(bytes.TrimSpace(event), []byte("error"))
		return nil, false
	}
	if raw, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		line = bytes.TrimSpace(raw)
	} else if !bytes.HasPrefix(line, []byte("{")) {
		return nil, false
	}
	if s.errorEvent {
		s.errorEvent = false
		if _, _, failed := LoomyError(line); !failed {
			doc := ojson.NewDocString(`{"type":"error"}`)
			if ojson.ValidBytes(line) && bytes.HasPrefix(line, []byte("{")) {
				doc = ojson.NewDoc(line)
				_ = doc.Set("type", "error")
			} else {
				_ = doc.Set("message", string(line))
			}
			line = doc.Bytes()
		}
	}
	if bytes.Equal(line, []byte("[DONE]")) {
		return line, true
	}
	for _, choice := range ojson.GetBytes(line, "choices").Array() {
		if choice.Get("finish_reason").String() != "" {
			return line, true
		}
	}
	return line, false
}

// LoomyCompletionChunk lets a streaming caller consume a native JSON response
// when payload rules or the server select non-streaming transport.
func LoomyCompletionChunk(data []byte) []byte {
	doc := ojson.NewDoc(data)
	_ = doc.Set("object", "chat.completion.chunk")
	for index, choice := range doc.Get("choices").Array() {
		path := fmt.Sprintf("choices.%d.", index)
		message := choice.Get("message")
		if !message.IsObject() {
			return nil
		}
		_ = doc.SetRaw(path+"delta", message.Raw)
		_ = doc.Delete(path + "message")
		for i := range message.Get("tool_calls").Array() {
			_ = doc.Set(fmt.Sprintf("%sdelta.tool_calls.%d.index", path, i), i)
		}
	}
	return doc.Bytes()
}
