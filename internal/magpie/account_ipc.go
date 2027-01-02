package magpie

import (
	"context"
	"errors"
	"net/http"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	accountCallLimit  = 32
	accountFetchLimit = 32
)

var (
	errAccountInvalidInput = errors.New("magpie: invalid_input")
	errAccountExpired      = errors.New("magpie: expired")
	errAccountUnsupported  = errors.New("magpie: unsupported")
	errAccountSession      = errors.New("magpie: session")
	errAccountNetwork      = errors.New("magpie: network")
	errAccountOversized    = errors.New("magpie: oversized")
	errAccountFailed       = errors.New("magpie: account failed")
)

// The peer provides only a category. Never include exception text, URLs or
// upstream response bytes in caller-visible errors.
func accountRPCError(code string) error {
	switch code {
	case "invalid_input":
		return errAccountInvalidInput
	case "expired":
		return errAccountExpired
	case "unsupported":
		return errAccountUnsupported
	case "session":
		return errAccountSession
	case "network":
		return errAccountNetwork
	case "oversized":
		return errAccountOversized
	case "account":
		return errAccountFailed
	}
	return nil
}

func (p *process) account(ctx context.Context, instance string, req accountRequest, client pluginapi.HostHTTPClient, origins []string) (accountReply, error) {
	switch req.Op {
	case "start", "continue", "import", "refresh", "models", "usage":
	default:
		client, origins = nil, nil
	}
	res, err := p.invoke(ctx, controlRequest{Method: "account", Instance: instance, Account: &req}, client, origins)
	if err != nil {
		return accountReply{}, err
	}
	return *res.Account, nil
}

// Only the HTTP data crosses the callback boundary. The parent call supplies
// the client, permitted destinations, and cancellation scope.
type accountFetch struct {
	Method  string      `json:"method"`
	URL     string      `json:"url"`
	Headers http.Header `json:"headers"`
	Body    []byte      `json:"body"`
}

type accountFetchResponse struct {
	Status  int         `json:"status"`
	Headers http.Header `json:"headers"`
	Body    []byte      `json:"body"`
}

type accountFetchReply struct {
	Protocol string                `json:"protocol"`
	ID       string                `json:"id"`
	Method   string                `json:"method"`
	Instance string                `json:"instance"`
	Seq      uint64                `json:"seq"`
	Fetch    *accountFetchResponse `json:"fetch,omitempty"`
	Error    string                `json:"error,omitempty"`
}

type accountFetchResult struct {
	id   string
	seq  uint64
	line []byte
}

func (r controlReply) validCallback() bool {
	return r.Seq != 0 && r.Error == "" && r.Account == nil && r.Hello == nil && r.Result == nil &&
		(r.Fetch != nil) == (r.Method == "fetch")
}

// JS Headers yields lowercase names. Use Go's canonical keys for Header.Get
// and Header.Del, including when redirect policy drops entity headers.
func canonicalHeaders(headers http.Header) bool {
	for name, values := range headers {
		key := http.CanonicalHeaderKey(name)
		if key != name {
			if _, duplicate := headers[key]; duplicate {
				return false
			}
			delete(headers, name)
			headers[key] = values
		}
	}
	return true
}

func (c *controlCall) beginFetch(r controlReply, results chan<- accountFetchResult, done <-chan struct{}) {
	ctx, cancel := context.WithCancel(c.ctx)
	if c.fetches == nil {
		c.fetches = make(map[uint64]context.CancelFunc)
	}
	c.fetches[r.Seq] = cancel
	go func() {
		result := accountFetchResult{id: r.ID, seq: r.Seq}
		if ctx.Err() == nil {
			f := r.Fetch
			if !canonicalHeaders(f.Headers) {
				result.line = fetchError(r, "network")
			} else {
				resp, err := fetchAccount(ctx, c.client, c.origins, pluginapi.HTTPRequest{
					Method: f.Method, URL: f.URL, Headers: f.Headers, Body: f.Body,
				})
				if ctx.Err() == nil {
					result.line = fetchReply(r, resp, err)
				}
			}
		}
		select {
		case results <- result:
		case <-done:
		}
	}()
}

func (c *controlCall) endFetch(seq uint64) bool {
	cancel := c.fetches[seq]
	if cancel == nil {
		return false
	}
	delete(c.fetches, seq)
	cancel()
	return true
}

func fetchError(r controlReply, code string) []byte {
	line, _ := json.Marshal(accountFetchReply{
		Protocol: controlProtocol, ID: r.ID, Method: "fetch", Instance: r.Instance, Seq: r.Seq, Error: code,
	})
	return append(line, '\n')
}

func fetchReply(r controlReply, resp pluginapi.HTTPResponse, err error) []byte {
	if err != nil {
		if errors.Is(err, errAccountOversized) {
			return fetchError(r, "oversized")
		}
		return fetchError(r, "network")
	}
	// JSON encodes []byte as Base64. Reject impossible sizes before encoding,
	// then check again with the actual headers, envelope and terminating LF.
	remaining := controlLimit - base64.StdEncoding.EncodedLen(len(resp.Body))
	for name, values := range resp.Headers {
		remaining -= len(name)
		for _, value := range values {
			remaining -= len(value)
		}
	}
	if remaining <= 0 {
		return fetchError(r, "oversized")
	}
	if resp.Body == nil {
		resp.Body = []byte{}
	}
	if resp.Headers == nil {
		resp.Headers = http.Header{}
	}
	line, err := json.Marshal(accountFetchReply{
		Protocol: controlProtocol, ID: r.ID, Method: "fetch", Instance: r.Instance, Seq: r.Seq,
		Fetch: &accountFetchResponse{Status: resp.StatusCode, Headers: resp.Headers, Body: resp.Body},
	})
	if err != nil || len(line) >= controlLimit {
		return fetchError(r, "oversized")
	}
	return append(line, '\n')
}
