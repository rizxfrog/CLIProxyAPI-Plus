package trae

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

const (
	checkinHost       = "https://api.trae.cn"
	checkinStatusPath = "/trae/api/v2/ug/checkin_credits/status"
	checkinBody       = `{"req_source":1}`
	checkinClaimPath  = "/trae/api/v2/ug/checkin_credits/claim"
	checkinVersion    = "0.1.69"
)

// ErrCheckinDeviceID means the account has no registered numeric device ID.
var ErrCheckinDeviceID = errors.New("trae: registered numeric device ID required")

// CheckinCredentials reuses existing lawful device and account metadata.
type CheckinCredentials struct {
	AccessToken     string
	UID             string
	EnterpriseID    string
	DeviceID        string
	CheckinDeviceID string
	DeviceBrand     string
	DeviceType      string
	OSVersion       string
	AppVersion      string
}

// CheckinCredentialsFromMetadata accepts CLI, flat desktop, and nested records.
func CheckinCredentialsFromMetadata(metadata map[string]any, attributes map[string]string) CheckinCredentials {
	nested, _ := metadata["auth"].(map[string]any)
	account, _ := metadata["account"].(map[string]any)
	creds := CheckinCredentials{
		AccessToken:     checkinFirst(checkinText(metadata, "access_token", "accessToken", "token"), checkinText(nested, "accessToken", "access_token", "token"), attributes["api_key"]),
		UID:             checkinFirst(checkinText(metadata, "uid"), checkinText(account, "uid"), checkinText(nested, "uid"), attributes["uid"]),
		EnterpriseID:    checkinFirst(checkinText(metadata, "enterprise_id", "enterpriseId"), checkinText(account, "enterpriseId"), checkinText(nested, "enterprise_id", "enterpriseId"), attributes["enterprise_id"]),
		DeviceID:        checkinFirst(checkinText(metadata, "device_id", "deviceId"), checkinText(nested, "device_id", "deviceId"), attributes["device_id"]),
		CheckinDeviceID: checkinFirst(checkinText(metadata, "checkin_device_id", "checkinDeviceId"), checkinText(nested, "checkin_device_id", "checkinDeviceId"), attributes["checkin_device_id"]),
		DeviceBrand:     checkinFirst(checkinText(metadata, "device_brand", "deviceBrand"), checkinText(nested, "device_brand", "deviceBrand")),
		DeviceType:      checkinFirst(checkinText(metadata, "device_type", "deviceType"), checkinText(nested, "device_type", "deviceType")),
		OSVersion:       checkinFirst(checkinText(metadata, "os_version", "osVersion"), checkinText(nested, "os_version", "osVersion")),
		AppVersion:      checkinFirst(checkinText(metadata, "app_version", "appVersion"), checkinText(nested, "app_version", "appVersion"), checkinVersion),
	}
	if creds.UID == "" {
		parts := strings.Split(creds.AccessToken, ".")
		if len(parts) == 3 {
			if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil {
				var claims map[string]any
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				if decoder.Decode(&claims) == nil {
					creds.UID = checkinText(claims, "uid", "user_id", "sub")
				}
			}
		}
	}
	return creds
}

func checkinFirst(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func checkinText(values map[string]any, keys ...string) string {
	for _, key := range keys {
		switch value := values[key].(type) {
		case string:
			if strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		case json.Number:
			return value.String()
		case float64:
			if value >= 0 && value <= 9007199254740991 && value == float64(int64(value)) {
				return strconv.FormatInt(int64(value), 10)
			}
		}
	}
	return ""
}

// CheckinHeaders applies ordinary business overrides before checking device identity.
func CheckinHeaders(creds CheckinCredentials, custom http.Header) (http.Header, error) {
	if strings.TrimSpace(creds.AccessToken) == "" {
		return nil, errors.New("trae: missing access token")
	}
	h := http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}}
	version := checkinFirst(creds.AppVersion, checkinVersion)
	h.Set("X-App-Version", version)
	h.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) TRAE-SOLO-CN/"+version+" Chrome/120.0.6099.291 Electron/28.2.10 Safari/537.36")
	var localDevice string
	if creds.CheckinDeviceID == "" && custom.Get("X-Device-Id") == "" {
		localDevice = desktopCheckinDevice(creds.UID)
	}
	if localDevice != "" {
		platform, osVersion := checkinPlatform()
		h.Set("X-Device-Type", platform)
		h.Set("X-OS-Version", osVersion)
	} else {
		h.Set("X-Device-Type", checkinFirst(creds.DeviceType, "Windows"))
		h.Set("X-OS-Version", checkinFirst(creds.OSVersion, "10.0.22631"))
		h.Set("X-Device-Brand", checkinFirst(creds.DeviceBrand, "ASUS TUF Gaming A15 FA507RM_FA507RM"))
	}
	h.Set("X-Device-Id", checkinFirst(creds.CheckinDeviceID, localDevice, creds.DeviceID))
	for key, values := range custom {
		h[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	h.Set("Authorization", "Cloud-IDE-JWT "+strings.TrimSpace(creds.AccessToken))
	did := strings.TrimSpace(h.Get("X-Device-Id"))
	if !validCheckinDevice(did) || len(h.Values("X-Device-Id")) != 1 {
		return nil, ErrCheckinDeviceID
	}
	h.Set("X-Device-Id", did)
	return h, nil
}

// CheckinResult reports a grant only when the status endpoint confirms it.
type CheckinResult struct {
	AlreadyDone bool
	Unavailable bool
	Reason      string
	Credit      int
}

type CheckinClient struct{ httpClient *http.Client }

func NewCheckinClient(client *http.Client) *CheckinClient {
	copyClient := *client
	copyClient.Timeout = 0
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CheckinClient{httpClient: &copyClient}
}

// CheckIn makes one claim at most. Device denial and throttling never rotate a DID.
func (c *CheckinClient) CheckIn(ctx context.Context, creds CheckinCredentials, custom http.Header) (CheckinResult, error) {
	headers, err := CheckinHeaders(creds, custom)
	if err != nil {
		return CheckinResult{}, err
	}
	status, err := c.post(ctx, checkinStatusPath, headers)
	if err != nil {
		return CheckinResult{}, err
	}
	if status.Get("checked_in").Type == ojson.True {
		return CheckinResult{AlreadyDone: true, Credit: positiveInt(status.Get("credits"))}, nil
	}
	if status.Get("enable").Type == ojson.False {
		return CheckinResult{Unavailable: true, Reason: "trae_checkin_inactive"}, nil
	}
	if status.Get("enable").Type != ojson.True || status.Get("checked_in").Type != ojson.False {
		return CheckinResult{}, errors.New("trae_checkin_invalid_status")
	}
	claim, err := c.post(ctx, checkinClaimPath, headers)
	if err != nil {
		var code checkinCode
		if errors.As(err, &code) && (code == 9074 || code == 9095) {
			return CheckinResult{Unavailable: true, Reason: code.Error()}, nil
		}
		return CheckinResult{}, err
	}
	verified, err := c.post(ctx, checkinStatusPath, headers)
	if err != nil || verified.Get("checked_in").Type != ojson.True {
		reason := "trae_checkin_unconfirmed"
		if err != nil {
			reason = err.Error()
		}
		return CheckinResult{Unavailable: true, Reason: reason}, nil
	}
	// The same award can appear twice. Do not add the two fields.
	credit := positiveInt(claim.Get("credits"))
	if credit == 0 {
		credit = positiveInt(claim.Get("extra_credits"))
	}
	if credit == 0 {
		credit = positiveInt(verified.Get("credits"))
	}
	return CheckinResult{Credit: credit}, nil
}

type checkinCode int

func (code checkinCode) Error() string {
	if code == 1001 {
		return "trae_checkin_login_expired"
	}
	if code < 0 {
		return "trae_checkin_rejected"
	}
	return fmt.Sprintf("trae_checkin_code_%d", code)
}

// checkinError accepts omitted success codes, but never ignores explicit
// denials in an otherwise successful envelope. Do not expose upstream messages.
func checkinError(row ojson.Result) error {
	for _, key := range []string{"ResponseMetadata.Error.Code", "ResponseMetadata.Error.code", "error.code", "error.Code", "code", "Code"} {
		value := row.Get(key)
		if !value.Exists() {
			continue
		}
		code, err := strconv.Atoi(strings.TrimSpace(value.String()))
		if err != nil {
			return errors.New("trae_checkin_invalid_code")
		}
		if code != 0 {
			return checkinCode(code)
		}
	}
	for _, key := range []string{"message", "msg", "Message"} {
		if strings.Contains(strings.ToLower(row.Get(key).String()), "not able to authenticate you") {
			return errors.New("trae_checkin_login_expired")
		}
	}
	if gatewayRejected(row) {
		return errors.New("trae_checkin_rejected")
	}
	return nil
}

func (c *CheckinClient) post(ctx context.Context, path string, headers http.Header) (ojson.Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, checkinHost+path, strings.NewReader(checkinBody))
	if err != nil {
		return ojson.Result{}, errors.New("trae_checkin_invalid_request")
	}
	req.Header = headers.Clone()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ojson.Result{}, errors.New("trae_checkin_transport_failed")
	}
	if resp.StatusCode == http.StatusUnauthorized {
		closeDesktopBody(resp.Body)
		return ojson.Result{}, errors.New("trae_checkin_login_expired")
	}
	raw, err := readDesktopBody(resp, 1<<20)
	if err == nil && ojson.ValidBytes(raw) {
		row := ojson.ParseBytes(raw)
		if row.IsObject() {
			if err = checkinError(row); err != nil {
				return ojson.Result{}, err
			}
			if data := row.Get("data"); data.IsObject() {
				if err = checkinError(data); err != nil {
					return ojson.Result{}, err
				}
				row = data
			}
			if resp.StatusCode == http.StatusOK {
				return row, nil
			}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return ojson.Result{}, fmt.Errorf("trae_checkin_http_%d", resp.StatusCode)
	}
	return ojson.Result{}, errors.New("trae_checkin_invalid_response")
}
