package loomy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

const checkInURL = "https://loomy.xunfei.cn/api/workspace/points/daily-check-in"

var beijing = time.FixedZone("Beijing", 8*60*60)

// NextDailyReset returns the next business-day boundary in Beijing.
func NextDailyReset(now time.Time) time.Time {
	y, m, d := now.In(beijing).Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, beijing)
}

// NormalizeWebSession extracts only the website credential, never adjacent cookies.
func NormalizeWebSession(raw string) string {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(value, "Cookie:") {
		value = strings.TrimSpace(strings.TrimPrefix(value, "Cookie:"))
	}
	for part := range strings.SplitSeq(value, ";") {
		if cookie, ok := strings.CutPrefix(strings.TrimSpace(part), "loomy_web_session="); ok {
			value = strings.TrimSpace(cookie)
			break
		}
	}
	// Reject another named cookie mistaken for a raw value. Base64 padding is valid.
	if strings.Contains(strings.TrimRight(value, "="), "=") || strings.ContainsAny(value, ` ;,"\`) {
		return ""
	}
	for i := range len(value) {
		if value[i] < 0x21 || value[i] > 0x7e {
			return ""
		}
	}
	return value
}

// CheckIn confirms today's grant, which may have already been claimed. It must
// never send the website cookie to a credential's configurable gateway origin.
func (c *Client) CheckIn(ctx context.Context, webSession string, now time.Time) (string, error) {
	cookie := NormalizeWebSession(webSession)
	if cookie == "" {
		return "", &Error{StatusCode: http.StatusBadRequest, Message: "Loomy web session is required"}
	}
	date := now.In(beijing).Format(time.DateOnly)
	body, err := json.Marshal(map[string]string{"businessDate": date})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, checkInURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "loomy_web_session", Value: cookie})
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", &Error{Message: "website check-in request failed"}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &Error{StatusCode: resp.StatusCode, Message: "website check-in rejected; verify your Loomy web session"}
	}
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			DailyCheckIn struct {
				Status       string `json:"status"`
				BusinessDate string `json:"businessDate"`
			} `json:"dailyCheckIn"`
		} `json:"data"`
	}
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil || json.Unmarshal(raw, &reply) != nil || !reply.Success || reply.Data.DailyCheckIn.Status != "claimed" || reply.Data.DailyCheckIn.BusinessDate != date {
		return "", &Error{Message: "website did not confirm today's check-in"}
	}
	return date, nil
}
