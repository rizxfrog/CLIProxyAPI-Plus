package magpie

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Deployment grants are exact origins, never URL prefixes. Plain HTTP is
// limited to an explicitly authorized numeric loopback endpoint.
func validOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || origin != u.Scheme+"://"+u.Host || strings.ContainsAny(u.Host, "*%\\") {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
}

type managedReadKey struct{}
type managedRead struct{ profile, op string }

// Account reads must not renew a token or silently retry discovery as a
// different principal. Regional origins are selected by the individual lease.
func (r managedRead) allows(u *url.URL, req pluginapi.HTTPRequest) bool {
	switch r.profile {
	case "minimax":
		if r.op == "models" {
			return req.Method == http.MethodGet && u.Path == "/mavis/api/v1/models" && strings.HasPrefix(req.Headers.Get("Authorization"), "Bearer ")
		}
		switch u.Path {
		case "/v1/api/user/info", "/minimax-cloud/api/v1/credit/details", "/backend/account/token_plan/remains_percent", "/v1/api/openplatform/coding_plan/remains", "/v1/api/openplatform/charge/combo/cycle_audio_resource_package", "/backend/account/reset_card/list":
			return req.Method == http.MethodGet
		case "/matrix/api/v1/user/get_user_extra_info", "/matrix/api/v1/commerce/get_membership_info":
			return req.Method == http.MethodPost
		}
		return false
	case "deveco":
		if r.op == "models" {
			return req.Method == http.MethodGet && u.Path == "/codeGenie/modelConfig"
		}
		return req.Method == http.MethodPost && (u.Path == "/codeGenie/credit/query" || u.Path == "/sse/codeGenie/queryUsageQuota")
	case "loomy":
		return req.Method == http.MethodGet && (r.op == "models" && u.Path == "/api/v1/models" || r.op == "usage" && u.Path == "/api/v2/points/records")
	case "zen-free":
		return req.Method == http.MethodGet
	}
	return true
}

func fetchAccount(ctx context.Context, client pluginapi.HostHTTPClient, origins []string, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	var denied pluginapi.HTTPResponse
	u, err := url.Parse(req.URL)
	if err != nil || u.User != nil || u.Fragment != "" || u.Opaque != "" || !slices.Contains(origins, u.Scheme+"://"+u.Host) || !validOrigin(u.Scheme+"://"+u.Host) {
		return denied, errAccountNetwork
	}
	switch req.Method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
	default:
		return denied, errAccountNetwork
	}
	for key := range req.Headers {
		switch strings.ToLower(key) {
		case "host", "proxy-authorization", "proxy-connection", "connection", "upgrade", "transfer-encoding", "content-length", "trailer", "x-management-key":
			return denied, errAccountNetwork
		}
	}
	reserved, _ := ctx.Value(reservedTargetsKey{}).([]string)
	read, _ := ctx.Value(managedReadKey{}).(managedRead)
	for hop := 0; hop < 6; hop++ {
		if reservedTarget(u, reserved) || !read.allows(u, req) {
			return denied, errAccountNetwork
		}
		resp, errDo := pluginhost.DoAccountHTTP(ctx, client, req)
		if errors.Is(errDo, pluginhost.ErrAccountResponseSize) {
			return denied, errAccountOversized
		}
		if errDo != nil {
			return denied, errAccountNetwork
		}
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
		default:
			return resp, nil
		}
		next, errParse := u.Parse(resp.Headers.Get("Location"))
		// A cross-origin redirect must never receive headers, cookies or a body,
		// even if that second origin has a separate deployment grant.
		if errParse != nil || next.User != nil || next.Scheme != u.Scheme || next.Host != u.Host || next.Opaque != "" || resp.Headers.Get("Location") == "" {
			return denied, errAccountNetwork
		}
		if resp.StatusCode == http.StatusSeeOther && req.Method != "HEAD" || (resp.StatusCode == 301 || resp.StatusCode == 302) && req.Method == "POST" {
			req.Method, req.Body = "GET", nil
			req.Headers.Del("Content-Type")
		}
		u = next
		req.URL = next.String()
	}
	return denied, errAccountNetwork
}
