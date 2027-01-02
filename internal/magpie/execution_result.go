package magpie

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	maxResultBytes   = 16 << 20
	maxResultEvent   = 8 << 20
	maxResultRefusal = 64 << 10
)

// Body.Close releases the IPC call and its lease. Cancellation must interrupt a
// blocked Read, not just the next send to the plugin adapter.
func watchResult(ctx context.Context, body io.ReadCloser) func() {
	closeBody := sync.OnceFunc(func() {
		if err := body.Close(); err != nil {
			log.Debug("magpie: result body close failed")
		}
	})
	stop := context.AfterFunc(ctx, closeBody)
	return func() { stop(); closeBody() }
}

func executionResponse(ctx context.Context, format string, resp *http.Response) (pluginapi.ExecutorResponse, error) {
	defer watchResult(ctx, resp.Body)()
	r := resultReader{format: sdktranslator.Format(format), headers: resp.Header}
	body, err := r.consume(ctx, resp)
	// Headers belong to the plugin transport. In particular, neither identity
	// headers nor Set-Cookie nor pre-translation entity headers can be relayed.
	return pluginapi.ExecutorResponse{Payload: body}, err
}

func executionStream(ctx context.Context, format string, resp *http.Response) (pluginapi.ExecutorStreamResponse, error) {
	finish := watchResult(ctx, resp.Body)
	if err := ctx.Err(); err != nil {
		finish()
		return pluginapi.ExecutorStreamResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer finish()
		body, err := readRefusal(ctx, resp)
		if len(body) == 0 {
			return pluginapi.ExecutorStreamResponse{}, err
		}
		out := make(chan pluginapi.ExecutorStreamChunk, 1)
		out <- pluginapi.ExecutorStreamChunk{Payload: resultFrame(body), Err: err}
		close(out)
		return pluginapi.ExecutorStreamResponse{Chunks: out}, nil
	}
	out := make(chan pluginapi.ExecutorStreamChunk)
	go func() {
		defer close(out)
		r := resultReader{format: sdktranslator.Format(format), headers: resp.Header, out: out}
		body, err := r.consume(ctx, resp)
		finish()
		if err != nil && ctx.Err() == nil {
			select {
			case out <- pluginapi.ExecutorStreamChunk{Payload: resultFrame(body), Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return pluginapi.ExecutorStreamResponse{Chunks: out}, nil
}

func readRefusal(ctx context.Context, resp *http.Response) ([]byte, error) {
	if resp.StatusCode < 400 || resp.StatusCode > 599 {
		return nil, invalidResult("unexpected upstream status")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResultRefusal+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var root ojson.Result
	if err == nil && len(body) <= maxResultRefusal && ojson.ValidBytes(body) {
		root = util.ParseGJSONBytesNoCopy(body)
	}
	return resultUsageOnly(root), resultRefusal(resp.StatusCode, resp.Header, root, "")
}

// A payload accompanying an error is for the existing usage observer only.
// Do not attach the upstream message, request echo or other envelope fields.
func resultUsageOnly(root ojson.Result) []byte {
	for _, path := range []string{"usage", "message.usage", "response.usage"} {
		if usage := root.Get(path); usage.IsObject() {
			doc := ojson.NewDocString(`{}`)
			_ = doc.SetRaw(path, usage.Raw)
			return doc.Bytes()
		}
	}
	return nil
}

type resultReader struct {
	format    sdktranslator.Format
	headers   http.Header
	out       chan<- pluginapi.ExecutorStreamChunk
	started   bool
	delivered bool
	blocks    map[int]bool
}

func (r *resultReader) consume(ctx context.Context, resp *http.Response) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return readRefusal(ctx, resp)
	}
	// A plugin may always stream, or may answer an SSE request with a JSON
	// refusal under the wrong content type. Inspect framing, not just headers.
	in := bufio.NewReader(resp.Body)
	for i := 1; ; i++ {
		prefix, err := in.Peek(i)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, invalidResult("empty or unreadable response")
		}
		switch prefix[i-1] {
		case ' ', '\r', '\n', '\t':
			continue
		case '{':
			body, errRead := io.ReadAll(io.LimitReader(in, maxResultBytes+1))
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errRead != nil || len(body) > maxResultBytes || !utf8.Valid(body) || !ojson.ValidBytes(body) {
				return nil, invalidResult("invalid JSON response")
			}
			root := util.ParseGJSONBytesNoCopy(body)
			if refusal := resultRefusal(200, r.headers, root, ""); refusal != nil {
				return resultUsageOnly(root), refusal
			}
			if r.out != nil || !validResultObject(r.format, root) {
				return resultUsageOnly(root), invalidResult("unexpected response format")
			}
			return body, nil
		default:
			return r.events(ctx, in)
		}
	}
}

func validResultObject(format sdktranslator.Format, root ojson.Result) bool {
	switch format {
	case sdktranslator.FormatOpenAI:
		choices := root.Get("choices")
		if !choices.IsArray() || !choices.Get("0").IsObject() {
			return false
		}
		for choice := range choices.Values() {
			if !choice.Get("message").IsObject() || choice.Get("finish_reason").Str == "error" {
				return false
			}
		}
		return true
	case sdktranslator.FormatOpenAIResponse:
		if status := root.Get("status").Str; status != "" && status != "completed" && status != "incomplete" {
			return false
		}
		return resultObjects(root.Get("output"))
	case sdktranslator.FormatClaude:
		return root.Get("type").Str == "message" && resultObjects(root.Get("content"))
	}
	return false
}

func resultObjects(values ojson.Result) bool {
	if !values.IsArray() {
		return false
	}
	for value := range values.Values() {
		if !value.IsObject() {
			return false
		}
	}
	return true
}

func resultFrame(body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	frame := make([]byte, 0, len(body)+8)
	frame = append(frame, "data: "...)
	frame = append(frame, body...)
	return append(frame, '\n', '\n')
}

// IPC chunk boundaries have no semantic meaning. Bound the whole event as
// well as each line. A single space in place of an SSE data-line newline
// preserves JSON whitespace and keeps downstream line-oriented parsers intact.
func readResultEvent(lines *bufio.Scanner) (string, []byte, error) {
	var event string
	var data []byte
	size := 0
	for lines.Scan() {
		line := bytes.TrimPrefix(lines.Bytes(), []byte("\xef\xbb\xbf"))
		size += len(line) + 1
		if size > maxResultEvent || !utf8.Valid(line) {
			return "", nil, invalidResult("invalid or oversized SSE event")
		}
		if len(line) == 0 {
			if len(data) != 0 || event == "error" {
				break
			}
			event, size = "", 0
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			if data == nil {
				data = make([]byte, 0, len(value)+8)
				data = append(data, "data: "...)
			} else {
				data = append(data, ' ')
			}
			data = append(data, value...)
		case "", "id", "retry":
		default:
			return "", nil, invalidResult("invalid SSE field")
		}
	}
	if lines.Err() != nil || (len(data) == 0 && event != "error") {
		err := invalidResult("truncated SSE response")
		err.truncated = true
		return "", nil, err
	}
	if len(data) == 0 {
		return event, nil, nil
	}
	return event, append(data, '\n', '\n'), nil
}

// SSE accepts LF, CRLF and CR. Remember the scanned prefix so a long line
// arriving in small IPC fragments does not require repeated rescanning.
func resultLines() bufio.SplitFunc {
	scanned := 0
	afterCR := false
	return func(data []byte, atEOF bool) (int, []byte, error) {
		start := 0
		if afterCR && len(data) != 0 && data[0] == '\n' {
			start = 1
		}
		if i := bytes.IndexAny(data[max(start, scanned):], "\r\n"); i >= 0 {
			i += max(start, scanned)
			afterCR = data[i] == '\r'
			scanned = 0
			return i + 1, data[start:i], nil
		}
		if atEOF && len(data) > start {
			scanned = 0
			return len(data), data[start:], nil
		}
		scanned = len(data)
		return 0, nil, nil
	}
}

func (r *resultReader) events(ctx context.Context, in io.Reader) ([]byte, error) {
	lines := bufio.NewScanner(in)
	lines.Split(resultLines())
	lines.Buffer(make([]byte, 16<<10), maxResultEvent)
	var aggregate resultAggregate
	for {
		event, frame, err := readResultEvent(lines)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return aggregate.failureUsage(), err
		}
		var body []byte
		if len(frame) != 0 {
			body = bytes.TrimSpace(frame[6 : len(frame)-2])
		}
		if len(body) == 0 && event != "error" {
			continue
		}
		if bytes.Equal(body, []byte("[DONE]")) && event != "error" {
			if r.format != sdktranslator.FormatOpenAI || !r.started {
				return aggregate.failureUsage(), invalidResult("unexpected SSE terminal")
			}
			// The adapter supplies exactly one Chat terminator during translation.
			if r.out != nil {
				return nil, nil
			}
			return aggregate.finish(r.format)
		}
		if !ojson.ValidBytes(body) {
			return aggregate.failureUsage(), invalidResult("invalid SSE payload")
		}
		root := util.ParseGJSONBytesNoCopy(body)
		if !root.IsObject() {
			return aggregate.failureUsage(), invalidResult("invalid SSE object")
		}
		if refusal := resultRefusal(200, r.headers, root, event); refusal != nil {
			refusal.stop = refusal.stop || r.delivered || r.started
			if r.out != nil {
				return resultUsageOnly(root), refusal
			}
			aggregate.observeUsage(root)
			return aggregate.failureUsage(), refusal
		}
		kind := root.Get("type").Str
		if kind == "ping" || event == "ping" {
			continue
		}
		if strings.ContainsAny(kind, "\r\n\x00") || event != "" && event != "message" && kind != "" && event != kind {
			return aggregate.failureUsage(), invalidResult("invalid SSE event type")
		}
		if kind == "" && event != "" && event != "message" && r.format != sdktranslator.FormatOpenAI {
			kind = event
			doc := ojson.NewDoc(body)
			_ = doc.Set("type", kind)
			body = doc.Bytes()
			root = util.ParseGJSONBytesNoCopy(body)
			frame = resultFrame(body)
		}
		terminal, valid := r.accept(kind, root)
		if !valid {
			return aggregate.failureUsage(), invalidResult("unexpected SSE event")
		}
		if r.out == nil {
			if err := aggregate.add(r.format, kind, root); err != nil {
				return aggregate.failureUsage(), err
			}
			if terminal {
				return aggregate.finish(r.format)
			}
			continue
		}
		select {
		case r.out <- pluginapi.ExecutorStreamChunk{Payload: frame}:
			r.delivered = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if terminal {
			return nil, nil
		}
	}
}

// Only a protocol terminal counts. A transport EOF, even following text or a
// tool call, is not a successful turn.
func (r *resultReader) accept(kind string, root ojson.Result) (terminal, valid bool) {
	switch r.format {
	case sdktranslator.FormatOpenAI:
		choices := root.Get("choices")
		if !choices.IsArray() {
			return false, false
		}
		if !choices.Get("0").Exists() {
			return false, root.Get("usage").IsObject()
		}
		for choice := range choices.Values() {
			if !choice.Get("delta").IsObject() && choice.Get("finish_reason").Str == "" || choice.Get("finish_reason").Str == "error" {
				return false, false
			}
		}
		r.started = true
		return false, true
	case sdktranslator.FormatOpenAIResponse:
		switch kind {
		case "response.completed", "response.incomplete":
			response := root.Get("response")
			if !response.IsObject() || response.Get("status").Str != "" && kind != "response."+response.Get("status").Str {
				return false, false
			}
			if output := response.Get("output"); output.Exists() {
				return true, resultObjects(output)
			}
			return true, r.started
		case "response.created", "response.in_progress", "response.queued":
			return false, root.Get("response").IsObject()
		default:
			r.started = true
			return false, strings.HasPrefix(kind, "response.")
		}
	case sdktranslator.FormatClaude:
		if kind == "message_start" && !r.started && root.Get("message").IsObject() {
			r.started = true
			r.blocks = make(map[int]bool)
			return false, true
		}
		if !r.started {
			return false, false
		}
		switch kind {
		case "message_stop":
			return true, len(r.blocks) == 0
		case "message_delta":
			return false, root.Get("delta").IsObject()
		}
		index, ok := resultIndex(root.Get("index"))
		if !ok {
			return false, false
		}
		switch kind {
		case "content_block_start":
			if r.blocks[index] || !root.Get("content_block").IsObject() {
				return false, false
			}
			r.blocks[index] = true
			return false, true
		case "content_block_delta":
			return false, r.blocks[index] && root.Get("delta").IsObject()
		case "content_block_stop":
			if !r.blocks[index] {
				return false, false
			}
			delete(r.blocks, index)
			return false, true
		}
	}
	return false, false
}
