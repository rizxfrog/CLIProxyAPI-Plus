package deveco

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
)

var ErrQuotaUnauthorized = &authError{status: http.StatusUnauthorized, message: "DevEco rejected the access token; check sign-in status"}

// Balance is authoritative. Totals are optional and must not be inferred from
// it, since different credit grants can have different lifetimes.
type QuotaWindow struct {
	Name     string     `json:"name"`
	Unit     string     `json:"unit"`
	Balance  *float64   `json:"balance,omitempty"`
	Used     *float64   `json:"used,omitempty"`
	Total    *float64   `json:"total,omitempty"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

func amount(field ojson.Result) *float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(field.String()), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

func ReadQuota(ctx context.Context, client *http.Client, token string) ([]QuotaWindow, error) {
	headers := http.Header{"Lang": {"cn"}, "Content-Type": {"application/json;charset=UTF-8"}}
	status, root, err := studioRequest(ctx, client, http.MethodPost, "/codeGenie/credit/query", token, headers)
	if err != nil {
		return nil, err
	}
	code := root.Get("code").Int()
	errorCode := root.Get("errorCode").Int()
	if code == 401 || errorCode == 4016 || errorCode == 5002 || (status == 401 && code != 124002) {
		return nil, ErrQuotaUnauthorized
	}
	// A disabled or unimplemented wallet is the only reason to switch units.
	fallback := status == 404 || status == 501 || (status == 401 && code == 124002) || (status == 200 && code == 409)
	if !fallback {
		if status != 200 || code != 200 {
			return nil, fmt.Errorf("deveco: credits unavailable (HTTP %d, code %d)", status, code)
		}
		data := root.Get("data")
		balance := amount(data.Get("availableCredit"))
		if balance == nil {
			return nil, errors.New("deveco: missing credit balance")
		}
		*balance = max(0, *balance)
		window := QuotaWindow{Name: "Credits", Unit: "credits", Balance: balance}
		used, total := amount(data.Get("totalUsedCredit")), amount(data.Get("totalGrantedCredit"))
		if used != nil && *used >= 0 && total != nil && *total > 0 {
			window.Used, window.Total = used, total
		}
		return []QuotaWindow{window}, nil
	}
	headers = http.Header{"Lang": {"cn"}, "Content-Type": {"application/json"}, "Chat-Id": {strings.ReplaceAll(uuid.NewString(), "-", "")}}
	status, root, err = studioRequest(ctx, client, http.MethodPost, "/sse/codeGenie/queryUsageQuota", token, headers)
	if err != nil {
		return nil, err
	}
	if status == 401 {
		return nil, ErrQuotaUnauthorized
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("deveco: usage unavailable (HTTP %d)", status)
	}
	var windows []QuotaWindow
	for _, name := range []string{"Hourly", "Weekly", "Monthly"} {
		entry := root.Get("data.user" + name)
		if !entry.Get("enabled").Bool() {
			continue
		}
		var usage ojson.Result
		entry.Get("usage").ForEach(func(_, v ojson.Result) bool { usage = v; return false })
		used, total := amount(usage.Get("used")), amount(usage.Get("total"))
		if used == nil || *used < 0 || total == nil || *total <= 0 {
			continue
		}
		window := QuotaWindow{Name: name, Unit: "tokens", Used: used, Total: total}
		if at, errParse := time.Parse(time.RFC3339, entry.Get("nextResetTime").String()); errParse == nil {
			window.ResetsAt = &at
		}
		windows = append(windows, window)
	}
	if len(windows) == 0 {
		return nil, errors.New("deveco: no measured usage windows")
	}
	return windows, nil
}

var (
	suspensionWords = regexp.MustCompile(`(?i)account has been (?:temporarily )?suspended|(?:账号|账户|帐号|帐户)[^。\n]{0,20}(?:封禁|封停|冻结|暂停使用)`)
	restoredAt      = regexp.MustCompile(`(\d{4})[-/](\d{1,2})[-/](\d{1,2})[ T]+(\d{1,2}):(\d{2})(?::(\d{2}))?`)
)

// Suspension reads only a refusal message, never generated model content.
// DevEco reports local Beijing time, with no numeric timezone in the message.
func Suspension(message string, now time.Time) (time.Time, bool) {
	if len(message) > 500 {
		remaining := 500
		for i := range message {
			if remaining == 0 {
				message = message[:i]
				break
			}
			remaining--
		}
	}
	if !suspensionWords.MatchString(message) {
		return time.Time{}, false
	}
	parts := restoredAt.FindStringSubmatch(message)
	if parts == nil {
		return now.Add(24 * time.Hour), true
	}
	var fields [6]int
	for i, part := range parts[1:] {
		fields[i], _ = strconv.Atoi(part)
	}
	until := time.Date(fields[0], time.Month(fields[1]), fields[2], fields[3], fields[4], fields[5], 0, time.FixedZone("CST", 8*3600))
	if !until.After(now) {
		return now.Add(10 * time.Minute), true
	}
	return now.Add(min(until.Sub(now), 60*24*time.Hour)), true
}
