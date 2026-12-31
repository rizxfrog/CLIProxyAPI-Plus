package codearts

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestFetchTokenBalancePeriodAndFreePool(t *testing.T) {
	client, server := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case PluginStatisticsPath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"package":{"is_token_package":true},"start_date":"2026-11-01","end_date":"2026-12-01 00:00:00","metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":0},{"name":"usageTokenChatMessages","package_token_amount":5000000,"usage_token_num":4000000},{"name":"other","package_token_amount":12,"usage_token_num":4}]}}`)
		case BalancePath:
			_, _ = io.WriteString(w, `{"data":{"daily_token_limit":8000,"daily_tokens_used":46037827}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
	}))
	defer server.Close()
	b, err := client.FetchTokenBalance(context.Background(), "AK", "SK", "ST")
	if err != nil {
		t.Fatal(err)
	}
	if b.CreditsKnown || len(b.Packages) != 2 || b.Packages[0].Kind != "tokens" || b.Packages[0].Used != 4000000 || b.Packages[1].Total != 12 {
		t.Fatalf("token plan: %+v", b)
	}
	if b.PeriodEnd != time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC).UnixMilli() || b.PeriodEnd-b.PeriodStart != 30*86400000 {
		t.Fatalf("plan dates: %+v", b)
	}
	if b.DailyTokensUsed != 8000 || b.DailyTokenLimit != 8000 {
		t.Fatalf("independent daily balance: %+v", b)
	}
}

func TestFetchTokenBalanceCreditBatches(t *testing.T) {
	client, server := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !signedHeaderPresent(r) {
			t.Errorf("unsigned request: %s", r.URL)
		}
		switch r.URL.Path {
		case PluginStatisticsPath:
			_, _ = io.WriteString(w, `{"metrics":[{"name":"usageBasicPackageCredit","package_credit_amount":50,"package_credit_remain":"18.25"},{"name":"usageBonusPackageCredit","package_credit_amount":200,"package_credit_remain":40,"package_credit_expiring_amount":35},{"name":"usageOnDemandPackageCredit","package_credit_amount":10,"package_credit_remain":7}],"end_date":"2099-02-01"}`)
		case BalancePath:
			_, _ = io.WriteString(w, `{"result":{"daily_token_limit":0,"daily_tokens_used":500}}`)
		case "/snap-manager/v1/package/credit/page":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "bonus") {
				_, _ = io.WriteString(w, `{"data":{"list":[{"packageType":"bonus","creditAmount":50,"creditUsed":20,"expiredTime":"2099-01-04"}]}}`)
			} else {
				_, _ = io.WriteString(w, `{"list":[{"packageType":"basic","expiredTime":"2099-01-20"},{"packageType":"ondemand","expiredTime":"2099-01-25","creditAmount":10,"creditUsed":3}]}`)
			}
		case "/v1/ops/credit/overview":
			_, _ = io.WriteString(w, `{"data":{"items":[{"campaignId":4,"totalClaimed":100},{"campaignId":5,"totalClaimed":1,"totalConsumed":1}]}}`)
		case "/v1/ops/credit/campaign/4":
			_, _ = io.WriteString(w, `{"data":{"benefits":[{"claimedAmount":25,"expireAt":"2099-01-02T17:00:00Z"},{"claimedAmount":30,"expireAt":"2099-01-03 23:00:00"}]}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
	}))
	defer server.Close()
	b, err := client.FetchTokenBalance(context.Background(), "AK", "SK", "ST")
	if err != nil {
		t.Fatal(err)
	}
	if b.DailyTokenLimit != 0 || b.DailyResetAt != 0 || b.CreditsKnown || len(b.Packages) != 3 {
		t.Fatalf("unexpected quota: %+v", b)
	}
	if b.Packages[0].Used != 31.75 || b.CreditResetAt != quotaDate("2099-01-20") || b.Packages[2].ExpiresAmount != 7 {
		t.Fatalf("package details: %+v", b)
	}
	bonus := b.Packages[1]
	if bonus.ExpiresAt != quotaDate("2099-01-03 01:00:00") || bonus.ExpiresAmount != 40 || bonus.ExpiringAmount != 35 {
		t.Fatalf("bonus lapse: %+v", bonus)
	}
}
