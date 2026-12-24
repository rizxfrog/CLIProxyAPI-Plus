package executor

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"

	lobsteraiserverauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/lobsteraiserver"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// lobsteraiServerProxyBaseURL resolves the gateway base URL for the credential
// (base+"/api/proxy/v1"), falling back to the production default.
func lobsteraiServerProxyBaseURL(auth *cliproxyauth.Auth) string {
	if raw := lobsteraiServerAttributeString(auth, "base_url"); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return lobsteraiserverauth.DefaultProxyBaseURL
}

// lobsteraiServerBackendURL resolves the account backend origin (without the
// proxy path) for login/refresh calls.
func lobsteraiServerBackendURL(auth *cliproxyauth.Auth) string {
	if raw := lobsteraiServerAttributeString(auth, "backend_url"); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	// Derive the backend origin from the proxy base URL when it carries the
	// documented proxy path.
	if base := lobsteraiServerProxyBaseURL(auth); strings.HasSuffix(base, lobsteraiserverauth.DefaultProxyBasePath) {
		return strings.TrimRight(strings.TrimSuffix(base, lobsteraiserverauth.DefaultProxyBasePath), "/")
	}
	return lobsteraiserverauth.DefaultBackendURL
}

// lobsteraiServerChatURL is the default OpenAI inference surface.
func lobsteraiServerChatURL(auth *cliproxyauth.Auth) string {
	return lobsteraiServerProxyBaseURL(auth) + "/chat/completions"
}

// lobsteraiServerCredential returns the access token that authorizes the gateway.
func lobsteraiServerCredential(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if token := strings.TrimSpace(auth.Attributes["access_token"]); token != "" {
			return token
		}
		if token := strings.TrimSpace(auth.Attributes["api_key"]); token != "" && !strings.HasPrefix(token, "sk-xxx") {
			return token
		}
	}
	return lobsteraiServerAttributeString(auth, "access_token")
}

// lobsteraiServerClientVersion resolves the X-LobsterAI-Client-Version value.
// The upstream treats an empty version as a legacy client, so the pinned client
// version is always sent.
func lobsteraiServerClientVersion(auth *cliproxyauth.Auth) string {
	return lobsteraiserverauth.InferenceVersion(lobsteraiServerAttributeString(auth, "client_version"))
}

// lobsteraiServerAttributeString reads a trimmed string value from attributes,
// then metadata.
func lobsteraiServerAttributeString(auth *cliproxyauth.Auth, key string) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes[key]); value != "" {
			return value
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// lobsteraiServerApplyEnterpriseHeaders adds the account's enterprise identity.
//
// The backend scopes an enterprise account to its pool using this pair, and the
// desktop client sends it on every authenticated request. A personal account has
// no context, so neither header is sent: a fabricated id would scope the request
// to a pool the account is not a member of.
func lobsteraiServerApplyEnterpriseHeaders(req *http.Request, auth *cliproxyauth.Auth) {
	if req == nil {
		return
	}
	if !strings.EqualFold(lobsteraiServerAttributeString(auth, "account_mode"), lobsteraiserverauth.AccountModeEnterprise) {
		return
	}
	enterpriseID := lobsteraiServerAttributeString(auth, "enterprise_id")
	if enterpriseID == "" {
		return
	}
	req.Header.Set(lobsteraiserverauth.HeaderAccountMode, lobsteraiserverauth.AccountModeEnterprise)
	req.Header.Set(lobsteraiserverauth.HeaderEnterpriseID, enterpriseID)
}

// lobsteraiServerUpstreamError classifies a non-2xx upstream response with the
// OpenAI-compatible status/retry semantics so the manager's cooldown policy sees
// the real status and Retry-After.
func lobsteraiServerUpstreamError(statusCode int, headers http.Header, body []byte) error {
	return newOpenAICompatStatusError(statusCode, headers, body)
}

// Keep the business code and trace in the diagnostic while exposing an HTTP
// status and Retry-After to the shared scheduler.
func lobsteraiServerFailure(line []byte, headers http.Header) error {
	status, message, ok := lobsteraiServerStreamErrorPayload(line)
	if !ok {
		return nil
	}
	if trace := headers.Get("X-Lobster-Trace-Id"); trace != "" {
		message += fmt.Sprintf(" (trace %q)", trace)
	}
	return newOpenAICompatStatusError(status, headers, []byte(message))
}

func lobsteraiServerStreamErrorPayload(body []byte) (int, string, bool) {
	for line := range bytes.SplitSeq(bytes.TrimSpace(body), []byte("\n")) {
		data := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("data:")))
		if !bytes.HasPrefix(data, []byte("{")) || (!bytes.Contains(data, []byte(`"error"`)) && !bytes.Contains(data, []byte(`"code"`))) {
			continue
		}
		root := ojson.ParseBytes(data)
		code := root.Get("error.code")
		if !code.Exists() {
			code = root.Get("code")
		}
		if root.Get("type").String() != "error" && !root.Get("error").IsObject() && (code.String() == "" || code.String() == "0") {
			continue
		}
		msg := strings.TrimSpace(root.Get("error.message").String())
		if msg == "" {
			msg = root.Get("message").String()
		}
		if msg == "" {
			msg = "upstream error"
		}
		status := http.StatusBadGateway
		switch n := code.Int(); {
		case n >= 400 && n < 600:
			status = int(n)
		case n >= 40000 && n < 60000:
			status = int(n / 100)
		}
		if code.Exists() {
			msg = fmt.Sprintf("lobsterai-server [%s]: %s", code.String(), msg)
		}
		return status, msg, true
	}
	return 0, "", false
}

// lobsteraiServerSSEToCompletion extracts the JSON objects from an SSE body and
// folds them into a single OpenAI chat.completion. It lets a non-stream client be
// served from the gateway's stream-only response.
func lobsteraiServerSSEToCompletion(sse []byte) []byte {
	var lines bytes.Buffer
	for _, line := range bytes.Split(sse, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		candidate := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
		if len(candidate) == 0 || bytes.Equal(candidate, []byte("[DONE]")) {
			continue
		}
		if !ojson.ValidBytes(candidate) {
			continue
		}
		lines.Write(candidate)
		lines.WriteByte('\n')
	}
	if lines.Len() == 0 {
		return nil
	}
	return lobsteraiServerAggregateStream(lines.Bytes())
}

// lobsteraiServerAggregateStream folds OpenAI chat.completion.chunk objects (one
// per line) into a single chat.completion. The gateway streams every response
// regardless of the requested stream flag, so a stream:false client needs the
// chunks reassembled.
func lobsteraiServerAggregateStream(raw []byte) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw
	}
	// A raw non-stream body (a gateway change, or an ad-hoc call) is already a
	// chat.completion and passes through untouched.
	if trimmed := bytes.TrimSpace(raw); bytes.HasPrefix(trimmed, []byte("{")) && ojson.ValidBytes(trimmed) {
		if ojson.GetBytes(trimmed, "object").String() == "chat.completion" {
			return trimmed
		}
	}
	// aggregateCodeBuddyCNChunks already implements the chunk-folding contract
	// for OpenAI chat.completion.chunk objects, including streamed tool-call
	// argument fragments and reasoning_content.
	aggregated := aggregateCodeBuddyCNChunks(raw)
	if !ojson.ValidBytes(aggregated) || len(ojson.GetBytes(aggregated, "choices").Array()) == 0 {
		return raw
	}
	return aggregated
}
