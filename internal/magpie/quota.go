package magpie

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var _ pluginapi.QuotaProvider = (*lease)(nil)

var errQuotaUnavailable = errors.New("magpie: quota unavailable")

func (l *lease) DescribeQuota(context.Context, pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
	if l.accounts == nil || !l.caps.Usage {
		return pluginapi.QuotaDescribeResponse{}, errAccountUnsupported
	}
	return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{l.provider}, DisplayName: l.provider}, nil
}

func (l *lease) ResetQuota(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
	return pluginapi.QuotaResetResponse{}, errAccountUnsupported
}

func (l *lease) FetchQuota(ctx context.Context, req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
	var empty pluginapi.QuotaFetchResponse
	if l.accounts == nil || !l.caps.Usage {
		return empty, errAccountUnsupported
	}
	e, rev, err := l.unpack(req.Provider, req.StorageJSON)
	if err != nil || req.AuthID == "" || req.Metadata["account_id"] != req.AuthID || req.Metadata["disabled"] == true ||
		req.Metadata["magpie_instance"] != l.id || req.Metadata["magpie_package"] != l.packageName ||
		req.Metadata["magpie_revision"] != rev || req.Metadata["magpie_refresh_pending"] == rev {
		return empty, errCredential
	}
	r, err := l.invoke(ctx, l.currentProcess(), accountRequest{Op: "usage", Auth: e.Auth, Account: req.AuthID, Revision: rev}, req.HTTPClient)
	if err != nil {
		return empty, err
	}
	if len(r.Auth) != 0 {
		return empty, errAccountUnsupported
	}
	g, _ := decodeGrant(e.Auth)
	return parseQuota(r.Usage, l.provider, g, time.Now())
}

// auth.usage reports a percentage spent, an amount spent, or a wallet
// without a denominator. Never turn an absent measurement into an empty meter.
type quotaWindow struct {
	Name      string   `json:"name"`
	Model     string   `json:"model"`
	Used      *float64 `json:"used"`
	Amount    *float64 `json:"amount"`
	Limit     *float64 `json:"limit"`
	Balance   *float64 `json:"balance"`
	Unit      string   `json:"unit"`
	Display   string   `json:"display"`
	ResetsAt  any      `json:"resetsAt"`
	ResetSecs *float64 `json:"resetSecs"`
}

func parseQuota(raw json.RawMessage, provider string, g grant, observed time.Time) (pluginapi.QuotaFetchResponse, error) {
	var out pluginapi.QuotaFetchResponse
	var u struct {
		Plan    string        `json:"plan"`
		Until   any           `json:"until"`
		Balance string        `json:"balance"`
		SignIn  string        `json:"signIn"`
		NotRead bool          `json:"notRead"`
		Error   string        `json:"error"`
		Windows []quotaWindow `json:"windows"`
	}
	if json.Unmarshal(raw, &u) != nil || len(u.Windows) > 128 {
		return out, errQuotaUnavailable
	}
	if u.SignIn == "expired" {
		return out, errAccountExpired
	}
	if u.NotRead || u.Error != "" {
		return out, errQuotaUnavailable
	}
	// Do not forward user, error, actions or arbitrary display text to management.
	label := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) > 128 || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return ""
		}
		for _, secret := range []string{g.Key, g.Access, g.Refresh} {
			if secret != "" && strings.Contains(s, secret) {
				return ""
			}
		}
		return s
	}
	metric := func(key, name, unit string, value float64) {
		out.Summary = append(out.Summary, pluginapi.QuotaMetric{Key: key, Label: name, Value: value, Unit: unit, Format: "number"})
	}
	if plan := label(u.Plan); plan != "" {
		out.Subscription = &pluginapi.QuotaSubscription{Plan: plan}
	}
	if until := quotaTime(u.Until); !until.IsZero() {
		metric("plan_until", "Plan expires (Unix)", "ms", float64(until.UnixMilli()))
	}
	if credits, ok := textCredits(u.Balance); ok {
		metric("balance", "Balance", "credits", credits)
	}
	group := pluginapi.QuotaGroup{DisplayName: provider}
	for i, w := range u.Windows {
		name, unit := label(w.Name), label(w.Unit)
		n := strconv.Itoa(i + 1)
		if name == "" {
			name = "Window " + n
		}
		if model := label(w.Model); model != "" {
			name += " (" + model + ")"
		}
		key := "window_" + n + "_"
		// Some wallets report a display-only credit count with a placeholder
		// zero percent used. It is a balance, not a full allocation.
		if w.Balance == nil && w.Amount == nil && w.Limit == nil && (w.Used == nil || *w.Used == 0) {
			if credits, ok := textCredits(w.Display); ok {
				w.Balance, w.Used, unit = &credits, nil, "credits"
			}
		}
		if w.Balance != nil && *w.Balance >= 0 {
			metric(key+"balance", name+" remaining", unit, *w.Balance)
		}
		if w.Amount != nil && *w.Amount >= 0 {
			metric(key+"used", name+" used", unit, *w.Amount)
		}
		if w.Limit != nil && *w.Limit >= 0 {
			metric(key+"limit", name+" limit", unit, *w.Limit)
		}
		reset := quotaTime(w.ResetsAt)
		if reset.IsZero() && w.ResetSecs != nil && *w.ResetSecs >= 0 && *w.ResetSecs <= 253402300799-float64(observed.Unix()) {
			reset = time.UnixMilli(observed.UnixMilli() + int64(math.Round(*w.ResetSecs)*1000)).UTC()
		}
		var remaining float64
		switch {
		case w.Used != nil && *w.Used >= 0:
			remaining = (100 - *w.Used) / 100
		case w.Amount != nil && *w.Amount >= 0 && w.Limit != nil && *w.Limit > 0:
			remaining = 1 - *w.Amount / *w.Limit
		default:
			if !reset.IsZero() && w.Balance != nil && *w.Balance >= 0 {
				metric(key+"reset_at", name+" reset (Unix)", "ms", float64(reset.UnixMilli()))
			}
			continue
		}
		bucket := pluginapi.QuotaBucket{Window: name, RemainingFraction: max(0, remaining)}
		if !reset.IsZero() {
			bucket.ResetTime = reset.Format(time.RFC3339Nano)
		}
		group.Buckets = append(group.Buckets, bucket)
	}
	if len(group.Buckets) > 0 {
		out.Groups = []pluginapi.QuotaGroup{group}
	}
	if out.Subscription == nil && len(out.Summary) == 0 && len(out.Groups) == 0 {
		return out, errQuotaUnavailable
	}
	// QuotaFetchResponse has no observation timestamp field. ServerTimeOffsetMs
	// is a clock skew, not the timestamp of the probe.
	metric("observed_at", "Observed (Unix)", "ms", float64(observed.UnixMilli()))
	return out, nil
}

// Only the explicit numeric credit format is machine-readable. Other text
// (including "unlimited") does not establish a balance.
func textCredits(text string) (float64, bool) {
	n, ok := strings.CutSuffix(strings.TrimSpace(text), " credits")
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(n, 64)
	return v, err == nil && v >= 0 && !math.IsInf(v, 0)
}

func quotaTime(value any) time.Time {
	switch v := value.(type) {
	case string:
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return at.UTC()
		}
	case float64:
		// Match host.js: numeric epochs below 1e11 are seconds, otherwise ms.
		if v < 1e11 {
			v *= 1000
		}
		if v > 0 && v <= 253402300799999 {
			return time.UnixMilli(int64(v)).UTC()
		}
	}
	return time.Time{}
}
