package loomy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type walletTransport func(*http.Request) *http.Response

func (f walletTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req), nil }

func walletResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestLoomyPointsVersions(t *testing.T) {
	for _, tc := range []struct {
		name                string
		status              int
		body                string
		fallback, wantError bool
	}{
		{"v2", 200, `{"code":"000000","data":{"data":{"dailyBalance":50,"dailyLimitPoints":"100","dailyRemainingPoints":0,"balance":42}}}`, false, false},
		{"unsupported", 404, `not found`, true, false},
		{"unauthorized", 401, `bad session`, false, true},
		{"expired", 200, `{"code":"100002","desc":"reflected-secret"}`, false, true},
		{"rate limited", 429, `{}`, false, true},
		{"gateway failure", 503, `{}`, false, true},
		{"malformed", 200, `bad`, false, true},
		{"missing wallet", 200, `{"code":"000000","data":{"dailyLimitPoints":100}}`, false, true},
		{"redirect", 307, `{}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := NewClient(nil).WithHTTPClient(&http.Client{Transport: walletTransport(func(req *http.Request) *http.Response {
				calls++
				if req.Method != "GET" || req.Header.Get("token") != "reflected-secret" || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
					t.Fatal("invalid wallet authentication")
				}
				if calls == 1 && req.URL.RequestURI() == "/api/v2/points/records?pageNo=1&pageSize=1&direction=debit&granularity=chat" {
					response := walletResponse(tc.status, tc.body)
					response.Header.Set("Location", "https://other.example/")
					return response
				}
				if !tc.fallback || calls != 2 || req.URL.RequestURI() != "/api/v1/points/records?pageNo=1&pageSize=1&recordType=all" {
					t.Fatalf("unexpected request: %s", req.URL)
				}
				return walletResponse(200, `{"code":"000000","data":{"balance":42}}`)
			})})
			got, err := client.FetchCreditDetail(t.Context(), "reflected-secret")
			if (err != nil) != tc.wantError || (err != nil && strings.Contains(err.Error(), "reflected-secret")) {
				t.Fatalf("unexpected or unsafe error: %v", err)
			}
			if err != nil {
				return
			}
			if got.Total != 42 || !got.PermanentKnown || got.DailyKnown == tc.fallback || got.Daily != 0 {
				t.Fatalf("wallets: %+v", got)
			}
			if !tc.fallback && (!got.DailyConsumedKnown || !got.DailyQuotaKnown || got.DailyConsumed != 100 || got.DailyQuota != 100) {
				t.Fatalf("daily pair: %+v", got)
			}
		})
	}
}

func TestLoomyCheckInRequiresBeijingConfirmation(t *testing.T) {
	now := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
	if !NextDailyReset(now.Add(-time.Second)).Equal(now) || !NextDailyReset(now).Equal(now.Add(24*time.Hour)) {
		t.Fatal("wrong Beijing midnight")
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"claimed", 200, `{"success":true,"data":{"dailyCheckIn":{"status":"claimed","businessDate":"2027-01-01"}}}`, true},
		{"wrong day", 200, `{"success":true,"data":{"dailyCheckIn":{"status":"claimed","businessDate":"2026-12-31"}}}`, false},
		{"unclaimed", 200, `{"success":true,"data":{"dailyCheckIn":{"status":"pending","businessDate":"2027-01-01"}}}`, false},
		{"expired", 401, `cookie-secret`, false},
		{"redirect", 307, `cookie-secret`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClientWithBaseURLs(nil, "", "https://custom.example/api/v1", "").WithHTTPClient(&http.Client{Transport: walletTransport(func(req *http.Request) *http.Response {
				if req.Method != "POST" || req.URL.String() != "https://loomy.xunfei.cn/api/workspace/points/daily-check-in" || req.Header.Get("Cookie") != "loomy_web_session=cookie-secret" || req.Header.Get("Authorization") != "" || req.Header.Get("token") != "" {
					t.Fatal("check-in sent unexpected credentials or used the wrong origin")
				}
				body, _ := io.ReadAll(req.Body)
				if string(body) != `{"businessDate":"2027-01-01"}` {
					t.Fatal("wrong business date")
				}
				resp := walletResponse(tc.status, tc.body)
				resp.Header.Set("Location", "https://other.example/cookie-secret")
				return resp
			})})
			day, err := client.CheckIn(t.Context(), "Cookie: other=private; loomy_web_session=cookie-secret; unrelated=discard", now)
			if tc.ok != (err == nil) || (tc.ok && day != "2027-01-01") || (err != nil && strings.Contains(err.Error(), "cookie-secret")) {
				t.Fatalf("unexpected confirmation: day=%q err=%v", day, err)
			}
		})
	}
}
