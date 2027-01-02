package magpie

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
)

// Never retain a response, URL, header or vendor message in an execution error.
// The manager consumes these methods for renewal, cooldown and retry decisions.
type resultError struct {
	status                               int
	reason                               string
	retry                                *time.Duration
	credential, request, stop, truncated bool
}

func (e *resultError) Error() string {
	return "magpie: " + e.reason + " (" + strconv.Itoa(e.status) + ")"
}
func (e *resultError) StatusCode() int            { return e.status }
func (e *resultError) RetryAfter() *time.Duration { return e.retry }
func (e *resultError) IsCredentialScoped() bool   { return e.credential }
func (e *resultError) IsRequestScoped() bool      { return e.request }
func (e *resultError) IsRequestStop() bool        { return e.stop }
func (e *resultError) IsStreamTruncated() bool    { return e.truncated }

// Once dispatched, a malformed result or a lost transport has an unknown
// outcome. Do not invalidate the account or replay a potentially billed turn.
func invalidResult(reason string) *resultError {
	return &resultError{status: http.StatusBadGateway, reason: reason, request: true, stop: true}
}

func resultRefusal(status int, headers http.Header, root ojson.Result, event string) *resultError {
	failure := root.Get("error")
	if failure.Type == ojson.Null {
		failure = root.Get("response.error")
	}
	if failure.Type == ojson.Null && root.Get("choices.0.finish_reason").Str == "error" {
		failure = root.Get("choices.0.error")
		event = "error"
	}
	if status < 400 && failure.Type == ojson.Null && event != "error" && event != "response.failed" && event != "response.cancelled" {
		switch root.Get("type").Str {
		case "error", "response.failed", "response.cancelled", "UserSessionLimitExceeded":
		default:
			if !failedStatus(root.Get("status")) && !failedStatus(root.Get("response.status")) && !failedStatus(root.Get("status_code")) && !failedStatus(root.Get("code")) {
				return nil
			}
		}
	}
	if !failure.IsObject() {
		failure = root
	}
	now := time.Now()
	retry := antigravity.ParseRetryAfterHeaders(headers, now)
	if retry == nil {
		for _, node := range []ojson.Result{failure, root} {
			if hint, ms := node.Get("retry_after"), node.Get("retry_after_ms"); hint.Exists() || ms.Exists() {
				retry = antigravity.ParseRetryAfterHeaders(http.Header{"Retry-After": {hint.String()}, "Retry-After-Ms": {ms.String()}}, now)
				if retry != nil {
					break
				}
			}
		}
	}
	if status < 400 || status > 599 {
		status = 0
		for _, field := range []ojson.Result{failure.Get("status"), failure.Get("status_code"), failure.Get("code"), root.Get("status"), root.Get("status_code")} {
			if n, err := strconv.Atoi(field.String()); err == nil && n >= 400 && n <= 599 {
				status = n
				break
			}
		}
	}
	e := &resultError{reason: "upstream refusal", status: status, retry: retry}
	// A specific code takes precedence over the broad envelope type (e.g.
	// model_not_found inside invalid_request_error). Never inspect completions.
	for _, tag := range []string{failure.Get("code").Str, failure.Get("type").Str} {
		switch strings.ToLower(tag) {
		case "account_suspended":
			e.status, e.credential, e.reason = 403, true, "account suspended"
			// DevEco's held response carries the deadline in the refusal only.
			if e.retry == nil {
				if until, ok := deveco.Suspension(failure.Get("message").Str, now); ok {
					e.retry = new(until.Sub(now))
				}
			}
		case "account_deactivated", "account_disabled":
			e.status, e.credential = 403, true
		case "insufficient_quota", "account_quota_exceeded", "billing_hard_limit_reached", "credits_exhausted", "freeusagelimiterror":
			e.status, e.credential = 429, true
		case "usersessionlimitexceeded", "rate_limit_error", "rate_limit_exceeded", "rate_limit", "model_rate_limit_exceeded":
			e.status = 429
		case "model_not_found", "not_found_error", "model_not_supported":
			e.status = 404
		case "model_access_denied", "model_permission_denied":
			e.status = 403
		case "authentication_error", "invalid_api_key", "invalid_token", "token_expired":
			e.status = 401
		case "permission_error", "access_denied":
			if e.status == 0 {
				e.status = 403
			}
		case "invalid_request_error", "context_length_exceeded", "content_policy_violation":
			if e.status == 0 {
				e.status = 400
			}
		case "overloaded_error":
			if e.status == 0 {
				e.status = 529
			}
		default:
			continue
		}
		break
	}
	if e.status == 429 && (failure.Get("scope").Str == "account" || failure.Get("scope").Str == "credential") {
		e.credential = true
	}
	switch e.status {
	case 401:
		if headers.Get("X-Magpie-Sign-In") == "kept" {
			e.status = 502
		} else {
			e.credential = true
		}
	case 400, 405, 413, 415, 422:
		e.request, e.stop = true, true
	case 0:
		e.status, e.request, e.stop = 502, true, true
	}
	return e
}

func failedStatus(v ojson.Result) bool {
	if v.Type == ojson.Null {
		return false
	}
	if v.Str == "failed" || v.Str == "cancelled" {
		return true
	}
	n, err := strconv.Atoi(v.String())
	return err == nil && n >= 400 && n <= 599
}
