package helps

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// DevEcoFailure describes an HTTP, JSON or SSE refusal before scheduler mapping.
type DevEcoFailure struct {
	Status     int
	Message    string
	Credential bool
	Until      time.Time
}

// DevEcoRefusal never searches model output for suspension keywords. The gateway
// can put a denial in a 200 response, including in the middle of a stream.
func DevEcoRefusal(status int, payload []byte, now time.Time) *DevEcoFailure {
	ok := status >= 200 && status < 300
	body := util.ParseGJSONBytesNoCopy(payload)
	denial := body.Get("error")
	if ok && body.Get("choices").IsArray() && (!denial.Exists() || denial.Raw == "null") {
		return nil
	}
	var message string
	if !body.IsObject() {
		message = strings.TrimSpace(string(payload))
	} else {
		for _, key := range []string{"error.message", "error", "message", "msg", "errorMsg"} {
			if value := body.Get(key); value.Type == ojson.String {
				if message = strings.TrimSpace(value.String()); message != "" {
					break
				}
			}
		}
	}
	if until, suspended := deveco.Suspension(message, now); suspended {
		return &DevEcoFailure{Status: http.StatusForbidden, Message: message, Credential: true, Until: until}
	}
	if denial.Get("type").String() == "UserSessionLimitExceeded" || body.Get("type").String() == "UserSessionLimitExceeded" {
		return &DevEcoFailure{Status: http.StatusTooManyRequests, Message: string(payload), Credential: true}
	}
	if ok {
		status = 0
		for _, path := range []string{"error.code", "error.status", "error.status_code", "status", "status_code", "code"} {
			if n, err := strconv.Atoi(body.Get(path).String()); err == nil && n >= 400 && n <= 599 {
				status = n
				break
			}
		}
		if status == 0 {
			if (!denial.Exists() || denial.Raw == "null") && body.Get("type").String() != "error" && (message == "" || body.IsObject()) {
				return nil
			}
			status = http.StatusBadGateway
		}
	}
	return &DevEcoFailure{Status: status, Message: string(payload)}
}

// DevEco accepts LF, CRLF and bare CR separators, including split CRLF pairs.
func devEcoScanLine(data []byte, eof bool) (int, []byte, error) {
	i := bytes.IndexAny(data, "\r\n")
	if i < 0 {
		if eof && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	}
	n := i + 1
	if data[i] == '\r' {
		if n == len(data) && !eof {
			return 0, nil, nil
		}
		if n < len(data) && data[n] == '\n' {
			n++
		}
	}
	return n, data[:i], nil
}

// ReadDevEcoStream emits one complete event at a time. A refusal can be bare
// JSON even when the HTTP headers say text/event-stream.
func ReadDevEcoStream(ctx context.Context, body io.Reader, emit func(string, []byte) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Split(devEcoScanLine)
	scanner.Buffer(nil, StreamScannerBuffer)
	var data []byte
	var event string
	flush := func() error {
		if len(data) == 0 && !strings.EqualFold(event, "error") {
			event = ""
			return nil
		}
		err := emit(event, bytes.TrimSpace(data))
		data, event = nil, ""
		return err
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		switch {
		case len(line) == 0:
			done := bytes.Equal(data, []byte("[DONE]"))
			if err := flush(); err != nil || done {
				return err
			}
			continue
		case bytes.HasPrefix(line, []byte("event:")):
			event = strings.TrimSpace(string(line[len("event:"):]))
			continue
		case line[0] == ':', bytes.HasPrefix(line, []byte("id:")), bytes.HasPrefix(line, []byte("retry:")):
			continue
		case bytes.HasPrefix(line, []byte("data:")):
			// The gateway can send adjacent complete data lines in a single
			// frame. Only join fragments when the previous JSON is unfinished.
			if len(data) > 0 && data[len(data)-1] == '}' && ojson.ValidBytes(data) {
				if err := flush(); err != nil {
					return err
				}
			}
			line = bytes.TrimSpace(line[len("data:"):])
			if len(data) == 0 && bytes.Equal(line, []byte("[DONE]")) {
				return emit(event, line)
			}
		}
		if len(data)+len(line)+1 > StreamScannerBuffer {
			return errors.New("deveco: oversized SSE event")
		}
		if len(data) > 0 {
			data = append(data, '\n')
		}
		data = append(data, line...)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	done := bytes.Equal(data, []byte("[DONE]"))
	if err := flush(); err != nil || done {
		return err
	}
	return io.ErrUnexpectedEOF
}
