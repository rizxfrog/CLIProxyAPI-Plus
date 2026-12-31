package deveco

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	appID         = "1008"
	authUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	chinaOnly     = "DevEco Code requires a mainland China HUAWEI ID"
)

var ErrInvalidJWT = errors.New("expected a DevEco JWT or JWT.json with jwtToken, jwt or refresh")

type authError struct {
	status   int
	message  string
	terminal bool
}

func (e *authError) Error() string                { return e.message }
func (e *authError) StatusCode() int              { return e.status }
func (e *authError) IsTerminalRefreshError() bool { return e.terminal }

func NewClient(proxyURL string) (*http.Client, error) {
	transport, _, err := proxyutil.BuildHTTPTransport(proxyURL)
	if err != nil {
		return nil, errors.New("invalid DevEco proxy configuration")
	}
	client := &http.Client{CheckRedirect: noRedirect}
	if transport != nil {
		client.Transport = transport
	}
	return client, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// JWT accepts a pasted token or the contents of DevEco Code's JWT.json. Never
// trust the claims for identity until the service has accepted this token.
func JWT(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if strings.HasPrefix(token, "{") {
		if !ojson.Valid(token) {
			return "", ErrInvalidJWT
		}
		doc := ojson.Parse(token)
		token = ""
		for _, key := range []string{"jwtToken", "jwt", "refresh"} {
			if field := doc.Get(key); field.Type == ojson.String {
				token = strings.TrimSpace(field.Str)
				break
			}
		}
	}
	return bareJWT(token)
}

func bareJWT(token string) (string, error) {
	header, rest, _ := strings.Cut(token, ".")
	payload, signature, _ := strings.Cut(rest, ".")
	if header == "" || payload == "" || signature == "" || strings.Contains(signature, ".") {
		return "", ErrInvalidJWT
	}
	for _, ch := range token {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' || ch == '.' || ch == '=') {
			return "", ErrInvalidJWT
		}
	}
	return token, nil
}

func Account(jwt string) (id, name string) {
	_, rest, _ := strings.Cut(jwt, ".")
	payload, _, _ := strings.Cut(rest, ".")
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil || !ojson.ValidBytes(raw) {
		return "", ""
	}
	claims := ojson.ParseBytes(raw)
	name = strings.TrimSpace(claims.Get("userName").Str)
	uid := claims.Get("userId")
	switch uid.Type {
	case ojson.String:
		id = strings.TrimSpace(uid.Str)
	case ojson.Number:
		id = uid.Raw
	}
	if id == "" {
		id = name
	}
	return id, name
}

// The temporary token is carried in the URL. Neither transport errors nor
// response bodies may be included in errors surfaced to management or logs.
func authGet(ctx context.Context, client *http.Client, path, jwt string, refresh bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/authrouter/auth/api/"+path, nil)
	if err != nil {
		return nil, errors.New("could not create DevEco authentication request")
	}
	req.Header.Set("User-Agent", authUserAgent)
	req.Header.Set("Accept-Language", "zh-CN")
	if jwt != "" {
		req.Header.Set("jwtToken", jwt)
		req.Header.Set("refresh", strconv.FormatBool(refresh))
	}
	// Do not follow redirects carrying the custom jwtToken header, including
	// when the host supplied its own HTTP client.
	acquisition := *client
	acquisition.CheckRedirect = noRedirect
	if acquisition.Timeout == 0 {
		acquisition.Timeout = 30 * time.Second
	}
	res, err := acquisition.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("DevEco authentication request failed")
	}
	defer func() {
		if errClose := res.Body.Close(); errClose != nil {
			log.Debug("could not close DevEco authentication response")
		}
	}()
	if res.StatusCode != http.StatusOK {
		if jwt != "" && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
			return nil, &authError{res.StatusCode, "HUAWEI ID rejected the DevEco credential; sign in again", true}
		}
		return nil, &authError{res.StatusCode, fmt.Sprintf("DevEco authentication returned HTTP %d", res.StatusCode), false}
	}
	const maxResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(body) > maxResponse {
		return nil, errors.New("invalid DevEco authentication response")
	}
	return body, nil
}

func Exchange(ctx context.Context, client *http.Client, tempToken string) (string, error) {
	token, _, _ := strings.Cut(tempToken, "&")
	if token == "" {
		return "", errors.New("missing DevEco temporary token")
	}
	query := url.Values{"tempToken": {token}, "site": {"CN"}, "version": {"1.0.0"}, "appid": {appID}}
	body, err := authGet(ctx, client, "temptoken/check?"+query.Encode(), "", false)
	if err != nil {
		return "", err
	}
	jwt, err := bareJWT(strings.TrimSpace(string(body)))
	if err != nil {
		return "", errors.New("DevEco temporary token exchange did not return a JWT")
	}
	return jwt, nil
}

// AccessToken validates the durable JWT. On login Huawei can return an old
// verification flag; ask for fresh account information once before refusing.
func AccessToken(ctx context.Context, client *http.Client, jwt string, refresh bool) (string, error) {
	if err := CheckRegion(); err != nil {
		return "", err
	}
	for {
		body, err := authGet(ctx, client, "jwToken/check", jwt, refresh)
		if err != nil {
			return "", err
		}
		if !ojson.ValidBytes(body) {
			return "", errors.New("invalid DevEco JWT check response")
		}
		result := ojson.ParseBytes(body)
		info := result.Get("userInfo")
		access := strings.TrimSpace(info.Get("accessToken").Str)
		if !result.Get("status").Bool() || access == "" {
			return "", &authError{http.StatusUnauthorized, "HUAWEI ID no longer accepts this credential; sign in again", true}
		}
		if !strings.EqualFold(strings.TrimSpace(info.Get("nationalCode").Str), "CN") {
			return "", &authError{http.StatusForbidden, chinaOnly, true}
		}
		if info.Get("realName").String() == "true" {
			return access, nil
		}
		if refresh {
			return "", &authError{http.StatusForbidden, "complete HUAWEI real-name verification and sign in again", true}
		}
		refresh = true
	}
}
