package helps

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// LoomyChatBody projects the translated OpenAI request onto OFM's Loomy
// contract. Both client modes consume the same upstream stream.
func LoomyChatBody(src *ojson.Doc, model string, req cliproxyexecutor.Request) *ojson.Doc {
	body := ojson.NewDocString(`{"stream":true}`)
	_ = body.Set("model", model)
	if messages := src.Get("messages"); messages.IsArray() {
		_ = body.SetRaw("messages", messages.Raw)
		loomyLegacyImages(body, model, messages)
	}
	limit := src.Get("max_tokens")
	if limit.Type != ojson.Number {
		limit = src.Get("max_completion_tokens")
	}
	if limit.Type == ojson.Number {
		_ = body.SetRaw("max_tokens", limit.Raw)
	}
	if temp := src.Get("temperature"); temp.Type == ojson.Number {
		_ = body.SetRaw("temperature", temp.Raw)
	}
	if stop := src.Get("stop"); stop.IsArray() && len(stop.Array()) > 0 {
		_ = body.SetRaw("stop", stop.Raw)
	} else if stop.Type == ojson.String && stop.String() != "" {
		_ = body.Set("stop", []string{stop.String()})
	}
	if effort := src.Get("reasoning_effort").String(); effort != "" {
		info, ok := cliproxyauth.ResolvedModelInfo(req)
		if !ok {
			info = registry.GetGlobalRegistry().GetModelInfo(model, constant.Loomy)
		}
		if info == nil {
			info = registry.LookupStaticModelInfoByChannel(model, constant.Loomy)
		}
		if info != nil && info.Thinking != nil && slices.Contains(info.Thinking.Levels, effort) {
			_ = body.Set("reasoning_effort", effort)
		}
	}
	if src.Get("tool_choice").String() == "none" {
		return body
	}
	n := 0
	for _, tool := range src.Get("tools").Array() {
		fn := tool.Get("function")
		if tool.Get("type").String() != "function" || fn.Get("name").String() == "" {
			continue
		}
		path := "tools." + strconv.Itoa(n)
		_ = body.Set(path+".type", "function")
		_ = body.Set(path+".function.name", fn.Get("name").String())
		if desc := fn.Get("description").String(); desc != "" {
			_ = body.Set(path+".function.description", desc)
		}
		if params := fn.Get("parameters"); params.IsObject() {
			_ = body.SetRaw(path+".function.parameters", params.Raw)
		}
		n++
	}
	return body
}

// Only the two legacy Flash models use inline tags for data URLs. Walk
// backwards to preserve the positions of adjacent images during deletion.
func loomyLegacyImages(body *ojson.Doc, model string, messages ojson.Result) {
	switch strings.ToLower(model[strings.LastIndexByte(model, '/')+1:]) {
	case "deepseek-v4-flash", "deepseek-v4-flash-0731":
	default:
		return
	}
	for i, msg := range messages.Array() {
		content := msg.Get("content")
		if !content.IsArray() {
			continue
		}
		base := "messages." + strconv.Itoa(i) + ".content."
		parts := content.Array()
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j].Get("type").String() != "image_url" {
				continue
			}
			image := parts[j].Get("image_url")
			if image.IsObject() {
				image = image.Get("url")
			}
			if !strings.HasPrefix(image.String(), "data:") {
				continue
			}
			tag := "<image_base64>" + image.String() + "</image_base64>"
			path := base + strconv.Itoa(j)
			prev, next := base+strconv.Itoa(j-1), base+strconv.Itoa(j+1)
			switch {
			case j > 0 && body.Get(prev+".type").String() == "text":
				_ = body.Set(prev+".text", body.Get(prev+".text").String()+"\n"+tag)
				_ = body.Delete(path)
			case body.Get(next+".type").String() == "text":
				_ = body.Set(next+".text", tag+"\n"+body.Get(next+".text").String())
				_ = body.Delete(path)
			default:
				_ = body.Set(path, map[string]string{"type": "text", "text": tag})
			}
		}
	}
}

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
	for _, field := range []string{"error.message", "error.desc", "error.msg", "error", "desc", "message", "msg"} {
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
