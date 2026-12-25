package trae

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

const (
	ExchangeV3Path  = "/trae/api/v3/oauth/ExchangeToken"
	ideClientID     = "ono9krqynydwx5"
	ideLoginVersion = "3.3.100"
	deviceKeyField  = "trae_device_private_key"
)

// LoginSession stays on the server until the pasted callback is consumed.
type LoginSession struct {
	*LoginURL
	verifier string
	key      *ecdsa.PrivateKey
}

func (c *Client) StartLogin(machine, device string) (*LoginSession, error) {
	login, err := c.BuildLoginURLWithIdentity(machine, device)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	verifier, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(verifier))
	u, err := url.Parse(login.URL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("client_id", ideClientID)
	q.Set("auth_from", "trae")
	q.Set("plugin_version", "2.3.83560")
	q.Set("hide_saas_login", "true")
	q.Set("channel_name", "common")
	q.Set("x_device_type", "Windows")
	q.Set("x_os_version", "Windows")
	q.Set("x_app_version", ideLoginVersion)
	q.Set("code_challenge_method", "S256")
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(digest[:]))
	u.RawQuery = q.Encode()
	login.URL = u.String()
	return &LoginSession{login, verifier, key}, nil
}

func deviceInfo(key *ecdsa.PrivateKey, machine, device, version, platform string) (map[string]string, error) {
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	public := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return map[string]string{
		"DeviceID": device, "MachineID": machine, "DevicePublicKey": string(public),
		"PlatformCode": platform, "ClientVersion": version, "DeviceType": "PC", "DeviceBrand": "PC",
		"DeviceName": "", "DeviceModel": "", "DeviceCPU": "", "OSInfo": "Windows", "OSVersion": "Windows",
		"AppType": "stable", "ChannelName": "common",
	}, nil
}

// callbackAuthCode accepts either a raw code or a JSON envelope. Never guess
// which code to exchange if the callback supplies conflicting values.
func callbackAuthCode(q url.Values) (string, error) {
	info := strings.TrimSpace(q.Get("authCodeInfo"))
	candidates := []string{q.Get("code"), q.Get("authCode")}
	if strings.HasPrefix(info, "{") {
		fields, err := parseJSONObject(info)
		if err != nil {
			return "", fmt.Errorf("trae: invalid authorization code")
		}
		for _, name := range []string{"AuthCode", "authCode", "code"} {
			if value, ok := fields[name].(string); ok {
				candidates = append(candidates, value)
			}
		}
	} else {
		candidates = append(candidates, info)
	}
	var code string
	for _, candidate := range candidates {
		value := strings.TrimSpace(candidate)
		if value == "" {
			continue
		}
		if len(value) > 4096 || (code != "" && code != value) {
			return "", fmt.Errorf("trae: invalid authorization code")
		}
		code = value
	}
	if code == "" {
		return "", fmt.Errorf("trae: invalid authorization code")
	}
	return code, nil
}

func (c *Client) CompleteLogin(ctx context.Context, login *LoginSession, callback string) (*TokenData, error) {
	if login == nil || login.LoginURL == nil || login.State == "" {
		return nil, fmt.Errorf("trae: missing login session")
	}
	u, err := url.Parse(strings.TrimSpace(callback))
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:"+CallbackPort || u.User != nil || u.EscapedPath() != CallbackPath {
		return nil, fmt.Errorf("trae: invalid callback")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("trae: invalid callback query")
	}
	for _, field := range []string{"state", "login_trace_id"} {
		if state := q.Get(field); len(q[field]) > 1 || state != "" && state != login.State {
			return nil, fmt.Errorf("trae: callback state mismatch")
		}
	}
	for _, field := range []string{"authCodeInfo", "code", "authCode", "host", "error_code"} {
		if len(q[field]) > 1 {
			return nil, fmt.Errorf("trae: duplicate callback parameter %s", field)
		}
	}
	if q.Has("error") || q.Get("error_code") != "" && q.Get("error_code") != "0" {
		return nil, fmt.Errorf("trae: authorization declined")
	}
	if !q.Has("authCodeInfo") && !q.Has("code") && !q.Has("authCode") {
		return c.completeTokenLogin(ctx, q)
	}
	// TRAE may omit both state echoes. Exchange the code only with the
	// verifier and device key retained by the original login session.
	if login.verifier == "" || login.key == nil {
		return nil, fmt.Errorf("trae: missing PKCE login session")
	}
	code, err := callbackAuthCode(q)
	if err != nil {
		return nil, err
	}
	host := "https://api.trae.cn"
	switch strings.TrimSuffix(q.Get("host"), "/") {
	case "", "api.trae.cn", "https://api.trae.cn":
	case "api.trae.com.cn", OAuthHost:
		host = OAuthHost
	default:
		return nil, fmt.Errorf("trae: invalid CN authorization host")
	}
	device, err := deviceInfo(login.key, login.MachineID, login.DeviceID, ideLoginVersion, "IDE_PC")
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"ClientID": ideClientID, "AuthCode": code, "CodeVerifier": login.verifier, "DeviceInfo": device, "IDEVersion": ideLoginVersion})
	if err != nil {
		return nil, err
	}
	raw, err := c.postJSON(ctx, host+ExchangeV3Path, body)
	if err != nil {
		return nil, err
	}
	token, err := ParseExchange(raw)
	if err != nil || token.RefreshToken == "" {
		return nil, fmt.Errorf("trae: authorization code exchange failed")
	}
	if token.UID == "" {
		token.UID, token.Nickname, token.EnterpriseID, err = c.GetUserInfo(ctx, token.AccessToken)
		if err != nil || token.UID == "" {
			return nil, fmt.Errorf("trae: could not verify account identity")
		}
	}
	if strings.ContainsAny(token.UID, "/\\") || token.EnterpriseID != "" && token.EnterpriseID != "0" {
		return nil, fmt.Errorf("trae: expected a personal CN account")
	}
	token.APIHost = host
	token.deviceKey, err = encodeDeviceKey(login.key)
	return token, err
}

func (c *Client) completeTokenLogin(ctx context.Context, q url.Values) (*TokenData, error) {
	var expires int64
	access := q.Get("accessToken")
	if access == "" {
		access = q.Get("access_token")
	}
	refresh := q.Get("refreshToken")
	if refresh == "" {
		refresh = q.Get("refresh_token")
	}
	if access == "" {
		access = q.Get("userJwt")
		if access == "" {
			access = q.Get("user_jwt")
		}
		if strings.HasPrefix(strings.TrimSpace(access), "{") {
			doc := ojson.NewDocString(access)
			access = doc.Get("Token").String()
			expires = doc.Get("TokenExpireAt").Int()
			if expires > 1e12 {
				expires /= 1000
			}
			if refresh == "" {
				refresh = doc.Get("RefreshToken").String()
			}
		}
	}
	if access == "" {
		if refresh == "" {
			return nil, fmt.Errorf("trae: missing callback credentials")
		}
		token, err := c.ExchangeToken(ctx, refresh)
		if err != nil {
			return nil, err
		}
		access, refresh, expires = token.AccessToken, token.RefreshToken, token.ExpiresAt
	}
	uid, name, enterprise, err := c.GetUserInfo(ctx, access)
	if err != nil || uid == "" || strings.ContainsAny(uid, "/\\") || enterprise != "" && enterprise != "0" {
		return nil, fmt.Errorf("trae: could not verify personal account identity")
	}
	return &TokenData{AccessToken: access, RefreshToken: refresh, ExpiresAt: expires, UID: uid, Nickname: name, APIHost: c.apiHost}, nil
}

func encodeDeviceKey(key *ecdsa.PrivateKey) (string, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

// StoreBinding persists only the device binding in the credential record.
// The PKCE verifier is single-use and must never enter persistent storage.
func (t *TokenData) StoreBinding(metadata map[string]any) {
	if t.deviceKey != "" {
		metadata[deviceKeyField] = t.deviceKey
	}
	if t.ExpiresAt > 0 {
		metadata["expired"] = time.Unix(t.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
}

func ParseExchange(raw []byte) (*TokenData, error) {
	root := ojson.NewDoc(raw)
	value := root.Get("Result")
	if !value.IsObject() {
		value = ojson.ParseBytes(raw)
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(value.Get(k).String()); v != "" {
				return v
			}
		}
		return ""
	}
	token := first("Token", "token", "AccessToken", "access_token", "accessToken")
	if token == "" {
		return nil, fmt.Errorf("trae: exchange returned no token")
	}
	expires, _ := strconv.ParseInt(first("TokenExpireAt", "ExpiredAt", "expiredAt", "tokenExpireAt", "expired_at"), 10, 64)
	if expires > 1e12 {
		expires /= 1000
	}
	if expires <= 0 {
		if duration, _ := strconv.ParseInt(first("TokenExpireDuration", "ExpireDuration"), 10, 64); duration > 0 {
			expires = time.Now().Unix() + duration
		}
	}
	return &TokenData{AccessToken: token, RefreshToken: first("RefreshToken", "refreshToken", "refresh_token"), ExpiresAt: expires, UID: first("UserID", "userId", "user_id", "uid"), EnterpriseID: first("TenantID", "EnterpriseID")}, nil
}

// BoundRefresh signs the refresh request with the account's own device key.
func BoundRefresh(metadata map[string]any, id AgentHeaders, refresh string) ([]byte, error) {
	encoded, _ := metadata[deviceKeyField].(string)
	if encoded == "" {
		return nil, nil
	}
	der, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("trae: invalid device binding")
	}
	key, err := x509.ParseECPrivateKey(der)
	if err != nil || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("trae: invalid device key")
	}
	device, err := deviceInfo(key, id.MachineID, id.DeviceID, ideLoginVersion, "IDE_PC")
	if err != nil {
		return nil, err
	}
	nonce, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	stamp := time.Now().Unix()
	message := strings.Join([]string{"POST", ExchangeV3Path, ideClientID, refresh, strconv.FormatInt(stamp, 10), nonce}, "\n")
	digest := sha256.Sum256([]byte(message))
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	proof := map[string]any{"Timestamp": stamp, "Nonce": nonce, "Signature": base64.StdEncoding.EncodeToString(signature)}
	return json.Marshal(map[string]any{"ClientID": ideClientID, "ClientSecret": "", "DeviceInfo": device, "RefreshToken": refresh, "IDEVersion": ideLoginVersion, "DeviceProof": proof})
}
