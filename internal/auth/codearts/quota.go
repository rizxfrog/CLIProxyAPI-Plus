package codearts

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

var beijing = time.FixedZone("CST", 8*60*60)

// QuotaPackage represents a credit breakdown or a token plan, never a daily pool.
// A batch lapse removes credits; it is not a quota reset.
type QuotaPackage struct {
	Kind           string  `json:"kind"`
	Total          float64 `json:"total"`
	Used           float64 `json:"used"`
	ExpiringAmount float64 `json:"expiring_amount,omitempty"`
	ExpiresAt      int64   `json:"expires_at,omitempty"`
	ExpiresAmount  float64 `json:"expires_amount,omitempty"`
}

// CodeArts uses both Unix timestamps and zone-less Beijing dates.
func quotaDate(value any) int64 {
	if n, ok := value.(float64); ok {
		return quotaEpoch(int64(n))
	}
	text, _ := value.(string)
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return quotaEpoch(n)
	}
	if instant, err := time.Parse(time.RFC3339, text); err == nil {
		return instant.UnixMilli()
	}
	text = strings.Replace(text, "T", " ", 1)
	for _, layout := range []string{time.DateOnly, time.DateTime, "2006-01-02 15:04"} {
		if instant, err := time.ParseInLocation(layout, text, beijing); err == nil {
			return instant.UnixMilli()
		}
	}
	return 0
}

func quotaEpoch(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if n < 1e11 {
		return n * 1000
	}
	return n
}

func (s *pluginStatisticsResponse) balance() *TokenBalance {
	b := &TokenBalance{Package: s.Package.PackageNameEn, SpecCode: s.Package.SpecCode, PeriodStart: quotaDate(s.StartDate), PeriodEnd: quotaDate(s.EndDate)}
	if b.Package == "" {
		b.Package = s.Package.PackageNameCn
	}
	for _, m := range s.Metrics {
		var kind string
		switch m.Name {
		case StatisticsMetricTotalCredit:
			kind = "total"
		case "usageBasicPackageCredit":
			kind = "basic"
		case "usageBonusPackageCredit":
			kind = "bonus"
		case "usageOnDemandPackageCredit":
			kind = "ondemand"
		default:
			continue
		}
		total := float64(m.PackageCreditAmount)
		remaining := max(0, total-float64(m.PackageCreditUsed))
		if m.PackageCreditRemain != nil {
			remaining = float64(*m.PackageCreditRemain)
		}
		used := max(0, total-remaining)
		if kind == "total" {
			// Preserve a real, empty Trial ledger but not a token plan's dummy zeros.
			if total > 0 || remaining > 0 || !s.Package.IsTokenPackage {
				b.CreditsKnown = true
				b.TotalQuota, b.TotalBalance, b.UsedAmount = total, remaining, used
				b.ExpiringAmount = float64(m.PackageCreditExpiring)
			}
		} else if total > 0 || remaining > 0 {
			b.Packages = append(b.Packages, QuotaPackage{Kind: kind, Total: total, Used: used, ExpiringAmount: float64(m.PackageCreditExpiring)})
		}
	}
	if s.Package.IsTokenPackage {
		for _, m := range s.Metrics {
			if m.PackageTokenAmount > 0 {
				b.Packages = append(b.Packages, QuotaPackage{Kind: "tokens", Total: float64(m.PackageTokenAmount), Used: max(0, float64(m.UsageTokenNum))})
			}
		}
	}
	return b
}

// Group grants expiring on the same Beijing day and cap them at the live balance.
func (p *QuotaPackage) addExpiry(at int64, left float64, now int64) {
	if at <= now || left <= 0 {
		return
	}
	const day = 86_400_000
	dayOf := func(ms int64) int64 { return (ms + 8*3_600_000) / day }
	if p.ExpiresAt != 0 && dayOf(at) > dayOf(p.ExpiresAt) {
		return
	}
	if dayOf(at) < dayOf(p.ExpiresAt) {
		p.ExpiresAmount = 0
	}
	if p.ExpiresAt == 0 || at < p.ExpiresAt {
		p.ExpiresAt = at
	}
	p.ExpiresAmount = min(p.Total-p.Used, p.ExpiresAmount+left)
}

// Details are optional. Only request the pages relevant to funded credit buckets.
func (c *Client) addCreditExpiries(ctx context.Context, creds Credentials, b *TokenBalance) {
	var basic, bought, bonus *QuotaPackage
	for i := range b.Packages {
		p := &b.Packages[i]
		switch p.Kind {
		case "basic":
			basic = p
		case "ondemand":
			if p.Total > p.Used {
				bought = p
			}
		case "bonus":
			if p.Total > p.Used {
				bonus = p
			}
		}
	}
	if basic == nil && bought == nil && bonus == nil {
		return
	}
	host := strings.TrimRight(c.snapHost, "/")
	headers := map[string]string{"Agent-Type": AgentTypePromptCenter, "X-Language": "zh-cn"}
	now := time.Now().UnixMilli()
	var reset int64
	readPage := func(query string) {
		raw, err := c.signedPostJSON(ctx, host+"/snap-manager/v1/package/credit/page", creds, []byte(query), headers)
		if err != nil {
			return
		}
		for _, item := range quotaDetails(raw, "list") {
			at := quotaDate(item.Get("expiredTime").String())
			left := item.Get("creditAmount").Float() - item.Get("creditUsed").Float()
			switch item.Get("packageType").String() {
			case "basic":
				if at > now && (reset == 0 || at < reset) {
					reset = at
				}
			case "ondemand":
				if bought != nil {
					bought.addExpiry(at, left, now)
				}
			case "bonus":
				if bonus != nil {
					bonus.addExpiry(at, left, now)
				}
			}
		}
	}
	if basic != nil || bought != nil {
		readPage(`{"pageNum":1,"pageSize":100,"sortField":"created_time","sortOrder":"desc","packageTypes":["basic","ondemand"]}`)
		if reset > 0 {
			b.CreditResetAt = reset
		}
	}
	if bonus == nil {
		return
	}
	readPage(`{"pageNum":1,"pageSize":100,"packageTypes":["bonus"]}`)
	raw, err := c.signedGetJSON(ctx, host+"/v1/ops/credit/overview", creds, headers)
	if err != nil {
		return
	}
	for _, campaign := range quotaDetails(raw, "items") {
		id := campaign.Get("campaignId").String()
		if id == "" || id == "." || id == ".." || campaign.Get("totalClaimed").Float() <= campaign.Get("totalConsumed").Float()+campaign.Get("totalExpired").Float() {
			continue
		}
		page, errPage := c.signedGetJSON(ctx, host+"/v1/ops/credit/campaign/"+url.PathEscape(id)+"?pageNum=1&pageSize=100", creds, headers)
		if errPage != nil {
			continue
		}
		for _, grant := range quotaDetails(page, "benefits") {
			left := grant.Get("claimedAmount").Float() - grant.Get("consumedAmount").Float() - grant.Get("expiredAmount").Float()
			bonus.addExpiry(quotaDate(grant.Get("expireAt").String()), left, now)
		}
	}
}

func quotaDetails(raw []byte, field string) []ojson.Result {
	root := ojson.ParseBytes(raw)
	if root.Get("code").Int() != 0 {
		return nil
	}
	if data := root.Get("data"); data.IsObject() {
		root = data
	}
	return root.Get(field).Array()
}
