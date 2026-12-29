package trae

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

const (
	checkinHost       = "https://api.trae.cn"
	checkinStatusPath = "/trae/api/v2/ug/checkin_credits/status"
	checkinBody       = `{"req_source":1}`
	marketClient      = "VSCode 1.107.1"
)

// ErrCheckinDeviceID means the account has no registered numeric device ID.
var ErrCheckinDeviceID = errors.New("trae: registered numeric device ID required")

// CheckinCredentials reuses existing lawful device and account metadata.
type CheckinCredentials struct {
	AccessToken  string
	UID          string
	EnterpriseID string
	DeviceID     string
	MachineID    string
	DeviceCPU    string
	DeviceBrand  string
	DeviceType   string
	OSVersion    string
	AppVersion   string
}

// CheckinCredentialsFromMetadata accepts CLI, flat desktop, and nested records.
func CheckinCredentialsFromMetadata(metadata map[string]any, attributes map[string]string) CheckinCredentials {
	nested, _ := metadata["auth"].(map[string]any)
	account, _ := metadata["account"].(map[string]any)
	creds := CheckinCredentials{
		AccessToken:  checkinFirst(checkinText(metadata, "access_token", "accessToken", "token"), checkinText(nested, "accessToken", "access_token", "token"), attributes["api_key"]),
		UID:          checkinFirst(checkinText(metadata, "uid"), checkinText(account, "uid"), checkinText(nested, "uid"), attributes["uid"]),
		EnterpriseID: checkinFirst(checkinText(metadata, "enterprise_id", "enterpriseId"), checkinText(account, "enterpriseId"), checkinText(nested, "enterprise_id", "enterpriseId"), attributes["enterprise_id"]),
		DeviceID:     checkinFirst(checkinText(metadata, "device_id", "deviceId"), checkinText(nested, "device_id", "deviceId"), attributes["device_id"]),
		MachineID:    checkinFirst(checkinText(metadata, "machine_id", "machineId"), checkinText(nested, "machine_id", "machineId"), attributes["machine_id"]),
		DeviceCPU:    checkinFirst(checkinText(metadata, "device_cpu", "deviceCpu"), checkinText(nested, "device_cpu", "deviceCpu")),
		DeviceBrand:  checkinFirst(checkinText(metadata, "device_brand", "deviceBrand"), checkinText(nested, "device_brand", "deviceBrand")),
		DeviceType:   checkinFirst(checkinText(metadata, "device_type", "deviceType"), checkinText(nested, "device_type", "deviceType")),
		OSVersion:    checkinFirst(checkinText(metadata, "os_version", "osVersion"), checkinText(nested, "os_version", "osVersion")),
		AppVersion:   checkinFirst(checkinText(metadata, "app_version", "appVersion"), checkinText(nested, "app_version", "appVersion"), IdeVersion),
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
	applyCNHeaders(h, checkinFirst(creds.AppVersion, IdeVersion))
	h.Set("Accept-Language", "zh-CN")
	h.Set("User-Agent", marketClient+" (Trae CN)")
	h.Set("X-Market-Client-Id", marketClient)
	// Reuse only registered device identifiers. A check-in must never rotate a
	// device or manufacture a desktop session after a denial.
	for key, value := range map[string]string{
		"X-Device-Id": creds.DeviceID, "X-Machine-Id": creds.MachineID, "X-Device-Cpu": creds.DeviceCPU,
		"X-Device-Brand": creds.DeviceBrand, "X-Device-Type": creds.DeviceType, "X-Os-Version": creds.OSVersion,
	} {
		if value != "" {
			h.Set(key, value)
		}
	}
	for key, values := range custom {
		h[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	h.Set("Authorization", "Cloud-IDE-JWT "+strings.TrimSpace(creds.AccessToken))
	did := strings.TrimSpace(h.Get("X-Device-Id"))
	if len(did) < 12 || len(did) > 20 || strings.Trim(did, "0123456789") != "" {
		return nil, ErrCheckinDeviceID
	}
	h.Set("X-Device-Id", did)
	return h, nil
}

// CheckinResult is completed only after positive status or entitlement evidence.
type CheckinResult struct {
	AlreadyDone bool
	Unavailable bool
	Date        string
}

// CheckinClient never calls OAuth, refresh, inference, or arbitrary metadata hosts.
type CheckinClient struct {
	httpClient *http.Client
	now        func() time.Time
}

func NewCheckinClient(client *http.Client) *CheckinClient {
	copyClient := *client
	copyClient.Timeout = 0
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CheckinClient{httpClient: &copyClient, now: time.Now}
}

// CheckIn makes one claim at most. Device denial and throttling never rotate a DID.
func (c *CheckinClient) CheckIn(ctx context.Context, creds CheckinCredentials, custom http.Header) (CheckinResult, error) {
	headers, err := CheckinHeaders(creds, custom)
	if err != nil {
		return CheckinResult{}, err
	}
	status, err := c.post(ctx, checkinStatusPath, checkinBody, headers)
	if err != nil {
		return CheckinResult{}, err
	}
	if status.Get("enable").Type == ojson.False {
		return CheckinResult{Unavailable: true}, nil
	}
	checked := status.Get("checked_in").Type
	if status.Get("enable").Type != ojson.True || (checked != ojson.True && checked != ojson.False) {
		return CheckinResult{}, errors.New("trae: status missing enable or checked_in")
	}
	if checked == ojson.True {
		return CheckinResult{AlreadyDone: true}, nil
	}
	if _, err = c.post(ctx, "/trae/api/v2/ug/checkin_credits/claim", checkinBody, headers); err != nil {
		return CheckinResult{}, err
	}
	verified, err := c.post(ctx, checkinStatusPath, checkinBody, headers)
	if err != nil {
		return CheckinResult{}, err
	}
	if verified.Get("enable").Type == ojson.False {
		return CheckinResult{Unavailable: true}, nil
	}
	if verified.Get("checked_in").Type == ojson.True {
		return CheckinResult{}, nil
	}
	// A successful but not yet updated status may still have a matching grant.
	// Never use a grant to override a rejected claim or verification request.
	if creds.UID == "" {
		return CheckinResult{}, errors.New("trae: missing account identity for entitlement verification")
	}
	usage, err := c.post(ctx, "/trae/api/v2/pay/ide_user_ent_usage", `{"require_usage":true,"req_source":1}`, headers)
	if err != nil {
		return CheckinResult{}, err
	}
	day := c.now().In(time.FixedZone("Asia/Shanghai", 8*60*60))
	expected := "checkin_" + day.Format("20060102") + "_" + creds.UID
	for _, pack := range usage.Get("user_entitlement_pack_list").Array() {
		if pack.Get("entitlement_base_info.entitlement_id").String() == expected {
			return CheckinResult{Date: day.Format("2006-01-02")}, nil
		}
	}
	return CheckinResult{}, errors.New("trae: claim not confirmed by today's status or entitlement")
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
			return errors.New("trae: invalid checkin code")
		}
		if code != 0 {
			return fmt.Errorf("trae: checkin rejected (code %d)", code)
		}
	}
	for _, key := range []string{"message", "msg", "Message"} {
		if strings.Contains(strings.ToLower(row.Get(key).String()), "not able to authenticate you") {
			return errors.New("trae: checkin authentication rejected")
		}
	}
	if gatewayRejected(row) {
		return errors.New("trae: checkin rejected")
	}
	return nil
}

func (c *CheckinClient) post(ctx context.Context, path, body string, headers http.Header) (ojson.Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, checkinHost+path, strings.NewReader(body))
	if err != nil {
		return ojson.Result{}, errors.New("trae: invalid checkin request")
	}
	req.Header = headers.Clone()
	applyTraceHeaders(req.Header, false)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ojson.Result{}, errors.New("trae: checkin transport failed")
	}
	if resp.StatusCode != http.StatusOK {
		closeDesktopBody(resp.Body)
		return ojson.Result{}, fmt.Errorf("trae: checkin HTTP %d", resp.StatusCode)
	}
	raw, err := readDesktopBody(resp, 1<<20)
	if err != nil || !ojson.ValidBytes(raw) {
		return ojson.Result{}, errors.New("trae: invalid checkin response")
	}
	row := ojson.ParseBytes(raw)
	if !row.IsObject() {
		return ojson.Result{}, errors.New("trae: invalid checkin response")
	}
	if err = checkinError(row); err != nil {
		return ojson.Result{}, err
	}
	if data := row.Get("data"); data.IsObject() {
		return data, checkinError(data)
	}
	return row, nil
}
