package helps

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// LobsterSession uses the same identity for preset resolution and turn attribution.
// Keep opaque CPA identities local when they cannot be sent as a session ID.
func LobsterSession(ctx context.Context, headers http.Header) string {
	id := strings.TrimSpace(headers.Get("X-Lobster-Session-Id"))
	if id == "" {
		id = util.SessionIDFromContext(ctx)
	}
	if id == "" {
		return ""
	}
	if len(id) > 128 || strings.Trim(id, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.:-") != "" {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	}
	return id
}

func lobsterHex(s string, size int) bool {
	return len(s) == size && strings.Trim(s, "0123456789abcdef") == "" && strings.Trim(s, "0") != ""
}

// LobsterTrace forwards a caller's W3C context. A new per-request trace
// does not identify a user turn. Never derive a message header from prompt text.
func LobsterTrace(out, in http.Header, session, preset string) {
	parts := strings.Split(in.Get("Traceparent"), "-")
	if len(parts) != 4 || parts[0] != "00" || !lobsterHex(parts[1], 32) || !lobsterHex(parts[2], 16) || (parts[3] != "01" && parts[3] != "00") {
		var ids [24]byte
		rand.Read(ids[:])
		out.Set("Traceparent", "00-"+hex.EncodeToString(ids[:16])+"-"+hex.EncodeToString(ids[16:])+"-01")
		return
	}
	out.Set("Traceparent", in.Get("Traceparent"))
	if session == "" || in.Get("X-Lobster-Turn-Id") != parts[1] {
		return
	}
	out.Set("X-Lobster-Session-Id", session)
	out.Set("X-Lobster-Turn-Id", parts[1])
	if preset != "" {
		out.Set("X-Lobster-Model-Preset", preset)
	}
}

func LobsterPreset(model string) string {
	switch model {
	case "yd-fast":
		return "balanced"
	case "yd-ultra":
		return "ultimate"
	}
	return ""
}

func LobsterRequiresImage(payload []byte) bool {
	root := ojson.ParseBytes(payload)
	for _, key := range []string{"messages", "input", "contents"} {
		for _, item := range root.Get(key).Array() {
			if lobsterImagePart(item) {
				return true
			}
		}
	}
	return false
}

func lobsterImagePart(item ojson.Result) bool {
	if !item.IsObject() {
		return false
	}
	switch item.Get("type").String() {
	case "image", "image_url", "input_image":
		return true
	}
	for _, path := range []string{"inlineData.mimeType", "fileData.mimeType", "inline_data.mime_type", "file_data.mime_type"} {
		if strings.HasPrefix(item.Get(path).String(), "image/") {
			return true
		}
	}
	for _, key := range []string{"content", "parts", "output"} {
		if parts := item.Get(key); parts.IsArray() {
			for _, part := range parts.Array() {
				if lobsterImagePart(part) {
					return true
				}
			}
		}
	}
	return false
}

// Preserve existing Gemini tool signatures in both supported locations.
func LobsterGeminiTools(doc *ojson.Doc) {
	for i, msg := range doc.Get("messages").Array() {
		for j, call := range msg.Get("tool_calls").Array() {
			paths := []string{"extra_content.google.thought_signature", "function.extra_content.google.thought_signature", "function.thought_signature"}
			if !call.Get("function").IsObject() {
				continue
			}
			for _, source := range paths {
				sig := strings.TrimSpace(call.Get(source).String())
				if sig == "" {
					continue
				}
				for _, target := range paths {
					_ = doc.Set(fmt.Sprintf("messages.%d.tool_calls.%d.%s", i, j, target), sig)
				}
				break
			}
		}
	}
}

// LobsterTerminal follows the gateway's terminal markers, including streams
// ending with a finish reason instead of a separate DONE packet.
func LobsterTerminal(line []byte) bool {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return false
	}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("[DONE]")) {
		return true
	}
	root := ojson.ParseBytes(data)
	if root.Get("type").String() == "message_stop" {
		return true
	}
	for _, choice := range root.Get("choices").Array() {
		if choice.Get("finish_reason").String() != "" {
			return true
		}
	}
	return false
}

// LobsterClaudeMessage folds native Messages SSE without translating through
// OpenAI, retaining thinking signatures and fragmented tool arguments.
func LobsterClaudeMessage(raw []byte) ([]byte, error) {
	var message *ojson.Doc
	var partial, signature strings.Builder
	block := ""
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		event := ojson.ParseBytes(bytes.TrimSpace(data))
		kind := event.Get("type").String()
		if kind == "message_start" && event.Get("message").IsObject() {
			message = ojson.NewDocString(event.Get("message").Raw)
			continue
		}
		if message == nil {
			continue
		}
		path := "content." + strconv.Itoa(int(event.Get("index").Int()))
		switch kind {
		case "content_block_start":
			if block != "" || event.Get("index").Int() != message.Get("content.#").Int() || !event.Get("content_block").IsObject() {
				return nil, fmt.Errorf("invalid content block")
			}
			_ = message.SetRaw(path, event.Get("content_block").Raw)
			block = path
			partial.Reset()
			signature.Reset()
		case "content_block_delta":
			if block != path {
				return nil, fmt.Errorf("unexpected content delta")
			}
			delta := event.Get("delta")
			switch delta.Get("type").String() {
			case "input_json_delta":
				partial.WriteString(delta.Get("partial_json").String())
			case "signature_delta":
				signature.WriteString(delta.Get("signature").String())
			case "text_delta":
				partial.WriteString(delta.Get("text").String())
			case "thinking_delta":
				partial.WriteString(delta.Get("thinking").String())
			}
		case "content_block_stop":
			if block != path {
				return nil, fmt.Errorf("unexpected content stop")
			}
			if signature.Len() > 0 {
				_ = message.Set(path+".signature", signature.String())
			}
			if partial.Len() > 0 {
				switch field := message.Get(path + ".type").String(); field {
				case "tool_use", "server_tool_use":
					if !ojson.Valid(partial.String()) {
						return nil, fmt.Errorf("invalid tool arguments")
					}
					_ = message.SetRaw(path+".input", partial.String())
				case "text", "thinking":
					_ = message.Set(path+"."+field, message.Get(path+"."+field).String()+partial.String())
				}
			}
			block = ""
		case "message_delta":
			for _, key := range []string{"stop_reason", "stop_sequence"} {
				if v := event.Get("delta." + key); v.Exists() {
					_ = message.SetRaw(key, v.Raw)
				}
			}
			event.Get("usage").ForEach(func(k, v ojson.Result) bool { _ = message.SetRaw("usage."+k.String(), v.Raw); return true })
		case "message_stop":
			if block == "" {
				return message.Bytes(), nil
			}
		}
	}
	return nil, fmt.Errorf("incomplete Messages stream")
}

func LobsterFormat(format string) sdktranslator.Format {
	if strings.EqualFold(format, "anthropic") {
		return sdktranslator.FormatClaude
	}
	return sdktranslator.FormatOpenAI
}
