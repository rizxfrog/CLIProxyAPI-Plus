package magpie

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func quotaMetric(t *testing.T, q pluginapi.QuotaFetchResponse, key string) pluginapi.QuotaMetric {
	t.Helper()
	for _, metric := range q.Summary {
		if metric.Key == key {
			return metric
		}
	}
	t.Fatalf("missing quota metric %s", key)
	return pluginapi.QuotaMetric{}
}

func TestMagpieQuotaWindows(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 40, 0, 0, time.UTC)
	// MiniMax's boosted percent allowance, DevEco's token window, and
	// AtomCode's relative reset all express different units and clocks.
	q, err := parseQuota(json.RawMessage(`{
		"plan":"Token Plan Plus","until":1800000000000,"balance":"0 credits",
		"windows":[
			{"name":"7 days","used":16,"amount":24,"limit":150,"unit":"%","resetsAt":1800000000},
			{"name":"Hourly","used":25,"amount":50,"limit":200,"resetsAt":"2026-12-04T18:00:00+08:00"},
			{"name":"Tokens","amount":25,"limit":100,"unit":"tokens","resetSecs":1200},
			{"name":"Spent","used":125,"resetsAt":1800000000123},
			{"name":"Unused","used":0,"resetsAt":"bad"},
			{"name":"Unknown","used":null,"display":"Unlimited"}
		]}`), "magpie-test", grant{}, now)
	if err != nil || q.Subscription == nil || q.Subscription.Plan != "Token Plan Plus" || len(q.Groups) != 1 || len(q.Groups[0].Buckets) != 5 {
		t.Fatalf("reading: %+v %v", q, err)
	}
	b := q.Groups[0].Buckets
	if b[0].RemainingFraction != .84 || b[0].ResetTime != time.Unix(1800000000, 0).UTC().Format(time.RFC3339) ||
		b[1].RemainingFraction != .75 || b[1].ResetTime != "2026-12-04T10:00:00Z" || b[2].ResetTime != b[1].ResetTime || b[2].RemainingFraction != .75 ||
		b[3].RemainingFraction != 0 || b[3].ResetTime != time.UnixMilli(1800000000123).UTC().Format(time.RFC3339Nano) ||
		b[4].RemainingFraction != 1 || b[4].ResetTime != "" {
		t.Fatalf("incorrect remaining fractions or deadlines: %+v", b)
	}
	if m := quotaMetric(t, q, "window_1_limit"); m.Unit != "%" || m.Value != 150 {
		t.Fatalf("boosted allowance: %+v", m)
	}
	if m := quotaMetric(t, q, "window_3_used"); m.Unit != "tokens" || m.Value != 25 {
		t.Fatalf("token count: %+v", m)
	}
	if quotaMetric(t, q, "balance").Value != 0 || quotaMetric(t, q, "observed_at").Value != float64(now.UnixMilli()) || quotaMetric(t, q, "plan_until").Value != 1800000000000 {
		t.Fatal("lost zero balance, observation or subscription expiry")
	}
}

func TestMagpieQuotaWalletsAndUnknown(t *testing.T) {
	now := time.Unix(1800000000, 0)
	q, err := parseQuota(json.RawMessage(`{"windows":[{"name":"Credits","balance":0,"unit":"credits"},{"name":"Permanent","display":"12.5 credits","used":0}]}`), "magpie-test", grant{}, now)
	if err != nil || len(q.Groups) != 0 || quotaMetric(t, q, "window_1_balance").Value != 0 || quotaMetric(t, q, "window_2_balance").Value != 12.5 {
		t.Fatalf("wallet without a denominator: %+v %v", q, err)
	}
	q, err = parseQuota(json.RawMessage(`{"plan":"OpenCode Zen Free","windows":[]}`), "magpie-test", grant{}, now)
	if err != nil || q.Subscription == nil || q.Subscription.Plan != "OpenCode Zen Free" || len(q.Groups) != 0 {
		t.Fatalf("plan-only usage: %+v %v", q, err)
	}
	for _, raw := range []string{`null`, `{}`, `{"windows":[{"used":null}]}`, `{"balance":"unlimited"}`, `{"windows":[{"balance":-1}]}`, `{"windows":[{"used":"25"}]}`, `{"notRead":true,"plan":"Pro"}`, `{"error":"sensitive","windows":[{"used":0}]}`} {
		if _, err = parseQuota(json.RawMessage(raw), "magpie-test", grant{}, now); !errors.Is(err, errQuotaUnavailable) {
			t.Fatalf("expected unavailable reading: %v", err)
		}
	}
}

// If explicit plugin selection bypasses credential ownership, this native
// provider would receive the entire grant on both read and reset.
type nativeQuotaProbe struct{ calls int }

func (*nativeQuotaProbe) Identifier() string { return "native" }
func (*nativeQuotaProbe) DescribeQuota(context.Context, pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
	return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{"native"}, SupportsReset: true}, nil
}
func (p *nativeQuotaProbe) FetchQuota(context.Context, pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
	p.calls++
	return pluginapi.QuotaFetchResponse{Subscription: &pluginapi.QuotaSubscription{Plan: "Native"}}, nil
}
func (p *nativeQuotaProbe) ResetQuota(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
	p.calls++
	return pluginapi.QuotaResetResponse{Success: true}, nil
}

func TestMagpieQuotaNativeEnvelopeIsolation(t *testing.T) {
	host := pluginhost.New()
	t.Cleanup(host.ShutdownAll)
	native := &nativeQuotaProbe{}
	host.RegisterPluginForTest("native", pluginapi.Plugin{Capabilities: pluginapi.Capabilities{QuotaProvider: native}})
	for _, req := range []pluginapi.QuotaFetchRequest{
		{Provider: "native", Metadata: map[string]any{"type": "magpie-test", "magpie": map[string]any{"auth": "secret"}}},
		{Provider: "native", StorageJSON: []byte(`{"type":"magpie-test","magpie_revision":"rev","magpie":{"auth":"secret"}}`)},
	} {
		if _, _, err := host.FetchQuota(t.Context(), req); err == nil {
			t.Fatal("provider override exposed private source storage")
		}
		if _, _, err := host.ResetQuota(t.Context(), pluginapi.QuotaResetRequest(req)); err == nil || native.calls != 0 {
			t.Fatal("native provider received private storage during quota reset")
		}
	}
}

func TestMagpieQuotaAccountIsolation(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/usage" || r.Method != http.MethodGet {
			t.Error("quota read issued an unrelated request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer private-A":
			_, _ = io.WriteString(w, `{"plan":"Pro","user":"sensitive","windows":[{"name":"Credits","unit":"credits","balance":70,"display":"sensitive"}]}`)
		case "Bearer private-B":
			_, _ = io.WriteString(w, `{"plan":"private-B","windows":[{"name":"private-B","unit":"credits","used":100}]}`)
		case "Bearer private-C":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"sensitive","signIn":"expired"}`)
		default:
			t.Error("unexpected probe credential")
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	root := t.TempDir()
	p := localPackage(t, root, "meter", "trusted")
	dir := filepath.Join(root, "meter")
	source := `export default () => ({
		config(c){ c.provider.meter={models:{base:{}}} },
		auth:{provider:'meter',methods:[{type:'api', label:'Key'}],
			import(texts){return texts.map(accountId=>({type:'success',accountId,access:'private-'+accountId}))},
			async usage(getAuth,provider,{signal}){
				const a=await getAuth()
				const res=await fetch('` + srv.URL + `/usage',{signal,headers:{Authorization:'Bearer '+a.access}})
				return res.json()
			}
		}
	})`
	if err := os.WriteFile(filepath.Join(dir, "index.mjs"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	p.SHA256, p.Accounts, p.Origins = packageDigest(t, dir), true, []string{srv.URL}
	a, _, _ := accountFixture(t, &policy{PackageRoot: root, Executable: processBun(t), Instances: map[string]approval{"meter": p}})
	a.host.SetAuthManager(a.manager)
	nativeIDs, owners := a.host.CredentialQuotaPlugins(ctx)
	if nativeIDs["meter"] != "" || nativeIDs["magpie-meter"] != "" || owners["meter"] != "magpie-meter" {
		t.Fatalf("quota aliases escaped owner: %v %v", nativeIDs, owners)
	}
	desc, handled, err := a.host.DescribeQuota(ctx, "meter")
	if !handled || err != nil || desc.SupportsReset || len(desc.SupportedProviders) != 1 || desc.SupportedProviders[0] != "magpie-meter" {
		t.Fatalf("description: %+v %v", desc, err)
	}
	items, err := a.Import(ctx, "meter", []string{"A", "B", "C"})
	if err != nil || len(items) != 3 {
		t.Fatalf("import: %v", err)
	}
	var reqs [3]pluginapi.QuotaFetchRequest
	for i, item := range items {
		entry, ok := a.manager.GetByID(item.AuthID)
		if !ok {
			t.Fatalf("account %d: %s", i, item.Error)
		}
		reqs[i] = pluginapi.QuotaFetchRequest{AuthIndex: entry.EnsureIndex(), AuthID: entry.ID, Provider: entry.Provider, Metadata: entry.Metadata}
	}
	for i, req := range reqs {
		q, ok, errFetch := a.host.FetchQuotaByPlugin(ctx, "meter", req)
		if !ok {
			t.Fatal("quota provider not found")
		}
		if i == 2 {
			if !errors.Is(errFetch, errAccountExpired) {
				t.Fatalf("upstream rejection: %v", errFetch)
			}
			continue
		}
		if errFetch != nil {
			t.Fatal(errFetch)
		}
		body, errMarshal := json.Marshal(q)
		if errMarshal != nil || strings.Contains(string(body), "private-") || strings.Contains(string(body), "sensitive") {
			t.Fatal("quota exposed private fields")
		}
		if i == 0 && quotaMetric(t, q, "window_1_balance").Value != 70 || i == 1 && (len(q.Groups) != 1 || len(q.Groups[0].Buckets) != 1 || q.Groups[0].Buckets[0].RemainingFraction != 0) {
			t.Fatal("accounts crossed")
		}
	}
	if reset, ok, errReset := a.host.ResetQuota(ctx, pluginapi.QuotaResetRequest(reqs[0])); !ok || reset.Success || !errors.Is(errReset, errAccountUnsupported) {
		t.Fatalf("reset: %+v %v", reset, errReset)
	}
	wrongID, wrongProvider, stale := reqs[0], reqs[0], reqs[0]
	wrongID.AuthID = reqs[1].AuthID
	wrongProvider.Provider = "native"
	stale.Metadata = reqs[1].Metadata
	for _, req := range []pluginapi.QuotaFetchRequest{wrongID, wrongProvider, stale} {
		if _, _, errFetch := a.host.FetchQuotaByPlugin(ctx, "meter", req); errFetch == nil {
			t.Fatal("accepted a mismatched credential")
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("expected one probe per account, got %d", calls.Load())
	}
	native := &nativeQuotaProbe{}
	a.host.RegisterPluginForTest("native", pluginapi.Plugin{Capabilities: pluginapi.Capabilities{QuotaProvider: native}})
	if _, _, errNative := a.host.FetchQuotaByPlugin(ctx, "native", wrongProvider); errNative == nil {
		t.Fatal("native plugin accepted source grant")
	}
	if _, _, errNative := a.host.ResetQuotaByPlugin(ctx, "native", pluginapi.QuotaResetRequest(wrongProvider)); errNative == nil || native.calls != 0 {
		t.Fatal("native plugin received a source grant")
	}
	if _, ok, errNative := a.host.FetchQuota(ctx, pluginapi.QuotaFetchRequest{Provider: "native"}); !ok || errNative != nil || native.calls != 1 {
		t.Fatal("native quota blocked")
	}
}
