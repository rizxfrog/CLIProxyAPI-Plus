package magpie

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Only Execute reconstructs a message. ExecuteStream does not accumulate
// deltas. Bound both total input and indices (Doc pads sparse arrays).
type resultAggregate struct {
	size   int
	doc    *ojson.Doc
	usage  *ojson.Doc
	claude helps.ClaudeContentStream
	parts  map[string]*strings.Builder
	output *ojson.Doc
}

func resultIndex(value ojson.Result) (int, bool) {
	if !value.Exists() {
		return 0, true
	}
	i, ok := util.ParseExactJSONInt64(value)
	return int(i), ok && i >= 0 && i < 512
}

func (a *resultAggregate) observeUsage(root ojson.Result) {
	for _, path := range []string{"message.usage", "response.usage", "usage"} {
		usage := root.Get(path)
		if !usage.IsObject() {
			continue
		}
		if a.usage == nil {
			a.usage = ojson.NewDocString(`{}`)
			_ = a.usage.SetRaw("usage", usage.Raw)
			continue
		}
		// Message start and message delta commonly supply disjoint counters.
		for key, value := range usage.All() {
			if key.Str != "" {
				_ = a.usage.SetRaw("usage."+ojson.Escape(key.Str), value.Raw)
			}
		}
	}
}

func (a *resultAggregate) failureUsage() []byte {
	if a.usage == nil {
		return nil
	}
	return a.usage.Bytes()
}

func (a *resultAggregate) add(format sdktranslator.Format, kind string, root ojson.Result) error {
	a.size += len(root.Raw)
	if a.size > maxResultBytes {
		return invalidResult("oversized aggregate response")
	}
	a.observeUsage(root)
	switch format {
	case sdktranslator.FormatOpenAI:
		return a.chat(root)
	case sdktranslator.FormatOpenAIResponse:
		return a.responses(kind, root)
	case sdktranslator.FormatClaude:
		a.claude.ObserveEvent(root)
		switch kind {
		case "message_start":
			a.doc = ojson.NewDocString(root.Get("message").Raw)
		case "message_delta":
			for _, key := range []string{"stop_reason", "stop_sequence", "stop_details", "container"} {
				if value := root.Get("delta." + key); value.Exists() {
					_ = a.doc.SetRaw(key, value.Raw)
				}
			}
		}
	}
	return nil
}

// Append into builders rather than repeatedly reading and rewriting growing
// strings (notably a long, token-by-token JSON function argument).
func (a *resultAggregate) appendPart(path string, value ojson.Result) {
	if value.Type != ojson.String {
		return
	}
	if a.parts == nil {
		a.parts = make(map[string]*strings.Builder)
	}
	b := a.parts[path]
	if b == nil {
		b = new(strings.Builder)
		a.parts[path] = b
	}
	b.WriteString(value.Str)
}

func (a *resultAggregate) chat(root ojson.Result) error {
	if a.doc == nil {
		a.doc = ojson.NewDocString(`{"object":"chat.completion","choices":[]}`)
	}
	for _, key := range []string{"id", "created", "model", "system_fingerprint", "service_tier"} {
		if value := root.Get(key); value.Exists() {
			_ = a.doc.SetRaw(key, value.Raw)
		}
	}
	for choice := range root.Get("choices").Values() {
		index, ok := resultIndex(choice.Get("index"))
		if !ok {
			return invalidResult("invalid choice index")
		}
		prefix := "choices." + strconv.Itoa(index)
		if !a.doc.Get(prefix).IsObject() {
			_ = a.doc.SetRaw(prefix, `{"message":{"role":"assistant","content":null},"finish_reason":null}`)
			_ = a.doc.Set(prefix+".index", index)
		}
		if finish := choice.Get("finish_reason"); finish.Type == ojson.String {
			_ = a.doc.Set(prefix+".finish_reason", finish.Str)
		}
		msg := prefix + ".message."
		delta := choice.Get("delta")
		if role := delta.Get("role"); role.Str != "" {
			_ = a.doc.Set(msg+"role", role.Str)
		}
		for _, field := range []string{"content", "reasoning_content", "reasoning", "refusal", "function_call.name", "function_call.arguments"} {
			a.appendPart(msg+field, delta.Get(field))
		}
		for _, field := range []string{"reasoning_details", "annotations"} {
			if values := delta.Get(field); values.IsArray() {
				for part := range values.Values() {
					_ = a.doc.SetRaw(msg+field+".-1", part.Raw)
				}
			}
		}
		tools := delta.Get("tool_calls")
		if tools.Type == ojson.Null {
			continue
		}
		if !tools.IsArray() {
			return invalidResult("invalid tool calls")
		}
		for tool := range tools.Values() {
			position, valid := resultIndex(tool.Get("index"))
			if !valid || !tool.IsObject() {
				return invalidResult("invalid tool call")
			}
			path := msg + "tool_calls." + strconv.Itoa(position) + "."
			for _, field := range []string{"id", "type", "extra_content"} {
				if v := tool.Get(field); v.Type != ojson.Null {
					if field == "id" {
						if id := a.doc.Get(path + field).Str; id != "" && id != v.Str {
							return invalidResult("conflicting tool call IDs")
						}
					}
					_ = a.doc.SetRaw(path+field, v.Raw)
				}
			}
			for _, field := range []string{"function.name", "function.arguments", "custom.name", "custom.input"} {
				a.appendPart(path+field, tool.Get(field))
			}
		}
	}
	return nil
}

// The terminal Responses object is authoritative. Some compatible servers
// omit output there; retain indexed items (including parallel tools) for that
// case. Item-done snapshots supersede every delta for that item.
func (a *resultAggregate) responses(kind string, root ojson.Result) error {
	if kind == "response.completed" || kind == "response.incomplete" {
		a.doc = ojson.NewDocString(root.Get("response").Raw)
		return nil
	}
	if kind == "response.created" || kind == "response.in_progress" || kind == "response.queued" {
		return nil
	}
	index, ok := resultIndex(root.Get("output_index"))
	if !ok {
		return invalidResult("invalid response item index")
	}
	if a.output == nil {
		a.output = ojson.NewDocString(`[]`)
	}
	item := strconv.Itoa(index)
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		value := root.Get("item")
		if !value.IsObject() {
			return invalidResult("invalid response item")
		}
		if kind == "response.output_item.done" {
			for key := range a.parts {
				if strings.HasPrefix(key, item+".") {
					delete(a.parts, key)
				}
			}
		}
		_ = a.output.SetRaw(item, value.Raw)
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		if !a.output.Get(item).IsObject() {
			_ = a.output.SetRaw(item, `{"type":"function_call"}`)
		}
		if name := root.Get("name"); name.Str != "" {
			_ = a.output.Set(item+".name", name.Str)
		}
		a.responsePart(item+".arguments", root, "arguments")
	case "response.output_text.delta", "response.output_text.done", "response.refusal.delta", "response.refusal.done", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_text.delta", "response.reasoning_text.done":
		list, part, field := "content", "output_text", "text"
		if strings.HasPrefix(kind, "response.reasoning_") {
			if !a.output.Get(item).IsObject() {
				_ = a.output.SetRaw(item, `{"type":"reasoning"}`)
			}
			part = "reasoning_text"
			if strings.HasPrefix(kind, "response.reasoning_summary_") {
				list, part = "summary", "summary_text"
			}
		} else {
			if !a.output.Get(item).IsObject() {
				_ = a.output.SetRaw(item, `{"type":"message","role":"assistant"}`)
			}
			if strings.HasPrefix(kind, "response.refusal.") {
				part, field = "refusal", "refusal"
			}
		}
		position, valid := resultIndex(root.Get(list + "_index"))
		if !valid {
			return invalidResult("invalid response part index")
		}
		path := item + "." + list + "." + strconv.Itoa(position) + "."
		_ = a.output.Set(path+"type", part)
		a.responsePart(path+field, root, field)
	}
	return nil
}

func (a *resultAggregate) responsePart(path string, root ojson.Result, field string) {
	if value := root.Get(field); value.Type == ojson.String {
		delete(a.parts, path)
		_ = a.output.Set(path, value.Str)
	} else {
		a.appendPart(path, root.Get("delta"))
	}
}

func (a *resultAggregate) finish(format sdktranslator.Format) ([]byte, error) {
	if a.doc == nil {
		return a.failureUsage(), invalidResult("missing response object")
	}
	switch format {
	case sdktranslator.FormatClaude:
		content, complete := a.claude.Content()
		if !complete {
			return a.failureUsage(), invalidResult("incomplete message content")
		}
		if len(content) > 2 || !a.doc.Get("content.0").Exists() {
			_ = a.doc.SetRawBytes("content", content)
		}
	case sdktranslator.FormatOpenAIResponse:
		if !a.doc.Get("output.0").Exists() && a.output != nil {
			for path, value := range a.parts {
				_ = a.output.Set(path, value.String())
			}
			_ = a.doc.SetRaw("output", a.output.String())
		}
	case sdktranslator.FormatOpenAI:
		for path, value := range a.parts {
			_ = a.doc.Set(path, value.String())
		}
	}
	if a.usage != nil {
		_ = a.doc.SetRaw("usage", a.usage.Get("usage").Raw)
	}
	if a.doc.Len() > maxResultBytes {
		return a.failureUsage(), invalidResult("oversized aggregate response")
	}
	body := a.doc.Bytes()
	if !validResultObject(format, util.ParseGJSONBytesNoCopy(body)) {
		return a.failureUsage(), invalidResult("invalid aggregate response")
	}
	return body, nil
}
