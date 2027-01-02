package magpie

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var errCredential = errors.New("magpie: invalid or mismatched credential")

// The full JS grant lives only inside plugin token storage. The host-facing
// metadata is derived separately, never by serializing the JS object into it.
type envelope struct {
	Version  int             `json:"version"`
	Instance string          `json:"instance"`
	Package  string          `json:"package"`
	Provider string          `json:"provider"`
	Auth     json.RawMessage `json:"auth"`
}

type grant struct {
	Type    string `json:"type"`
	Key     string `json:"key"`
	Access  string `json:"access"`
	Refresh string `json:"refresh"`
	Expires int64  `json:"expires"`
}

func decodeGrant(raw json.RawMessage) (grant, error) {
	var g grant
	if json.Unmarshal(raw, &g) != nil || g.Expires < 0 || g.Expires > 253402300799999 {
		return g, errCredential
	}
	switch g.Type {
	case "api":
		if strings.TrimSpace(g.Key) == "" {
			return g, errCredential
		}
	case "oauth":
		if strings.TrimSpace(g.Access) == "" && strings.TrimSpace(g.Refresh) == "" {
			return g, errCredential
		}
	default:
		return g, errCredential
	}
	return g, nil
}

func (l *lease) Identifier() string { return l.provider }

func (l *lease) currentProcess() *process {
	g := l.group
	g.bridge.mu.Lock()
	defer g.bridge.mu.Unlock()
	if g.leases[l.id] != l || g.proc == nil {
		return nil
	}
	select {
	case <-g.proc.done:
		return nil
	default:
		return g.proc
	}
}

func (l *lease) invoke(ctx context.Context, p *process, r accountRequest, client pluginapi.HostHTTPClient) (accountReply, error) {
	g := l.group
	g.bridge.mu.Lock()
	if l.accounts == nil || g.leases[l.id] != l || p == nil || p != g.proc {
		g.bridge.mu.Unlock()
		return accountReply{}, errProcessUnavailable
	}
	g.inflight++
	g.bridge.mu.Unlock()
	defer g.finishCall()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(l.accounts.ctx, cancel)
	defer stop()
	r.Provider = l.js
	if l.profile != "" {
		ctx = context.WithValue(ctx, reservedTargetsKey{}, l.reserved)
		if r.Op == "models" || r.Op == "usage" {
			ctx = context.WithValue(ctx, managedReadKey{}, managedRead{profile: l.profile, op: r.Op})
		}
	} else if l.execution != nil {
		ctx = context.WithValue(ctx, reservedTargetsKey{}, l.execution.Targets)
	}
	reply, err := p.account(ctx, l.instance, r, client, l.origins)
	if err == nil && l.currentProcess() != p {
		return accountReply{}, errProcessUnavailable
	}
	return reply, err
}

func (l *lease) unpack(provider string, raw []byte) (envelope, string, error) {
	var doc struct {
		Type     string   `json:"type"`
		Revision string   `json:"magpie_revision"`
		Magpie   envelope `json:"magpie"`
	}
	if provider != l.provider || json.Unmarshal(raw, &doc) != nil || doc.Type != l.provider || doc.Revision == "" || doc.Magpie.Version != 1 || doc.Magpie.Instance != l.id || doc.Magpie.Package != l.packageName || doc.Magpie.Provider != l.js {
		return envelope{}, "", errCredential
	}
	if _, err := decodeGrant(doc.Magpie.Auth); err != nil {
		return envelope{}, "", err
	}
	return doc.Magpie, doc.Revision, nil
}

func (l *lease) project(raw json.RawMessage, revision string, previous map[string]any) (pluginapi.AuthData, error) {
	g, err := decodeGrant(raw)
	if err != nil {
		return pluginapi.AuthData{}, err
	}
	meta := maps.Clone(previous)
	if meta == nil {
		meta = make(map[string]any)
	}
	delete(meta, "magpie")
	delete(meta, "expired")
	if meta["magpie_refresh_pending"] != revision {
		delete(meta, "magpie_refresh_pending")
	}
	meta["type"], meta["magpie_instance"], meta["magpie_revision"] = l.provider, l.id, revision
	meta["magpie_refresh"], meta["magpie_keep_alive"], meta["magpie_rotating"] = l.caps.Refresh && g.Type == "oauth", l.caps.KeepAlive, l.caps.Rotating
	meta["magpie_refresh_lead_ms"] = l.caps.RefreshLead
	meta[coreauth.AttributeAuthKind] = coreauth.AuthKindOAuth
	if g.Type == "api" {
		meta[coreauth.AttributeAuthKind] = coreauth.AuthKindAPIKey
	}
	if g.Expires > 0 {
		meta["expired"] = time.UnixMilli(g.Expires).UTC().Format(time.RFC3339Nano)
	}
	meta["magpie_package"] = l.packageName
	if l.execution != nil {
		meta["magpie_execution"] = true
	} else {
		delete(meta, "magpie_execution")
	}
	payload, err := json.Marshal(map[string]any{"type": l.provider, "magpie_revision": revision, "magpie": envelope{Version: 1, Instance: l.id, Package: l.packageName, Provider: l.js, Auth: raw}})
	if err != nil {
		return pluginapi.AuthData{}, errCredential
	}
	disabled, _ := meta["disabled"].(bool)
	proxy, _ := meta["proxy_url"].(string)
	prefix, _ := meta["prefix"].(string)
	return pluginapi.AuthData{Provider: l.provider, Metadata: meta, StorageJSON: payload, Disabled: disabled, ProxyURL: proxy, Prefix: prefix}, nil
}

func (l *lease) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	if req.Provider != l.provider || ojson.GetBytes(req.RawJSON, "type").String() != l.provider {
		return pluginapi.AuthParseResponse{}, nil
	}
	e, revision, err := l.unpack(req.Provider, req.RawJSON)
	if err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(req.RawJSON, &fields) != nil {
		return pluginapi.AuthParseResponse{}, errCredential
	}
	meta := make(map[string]any)
	for _, key := range []string{"disabled", "priority", "weight", "proxy_url", "proxy_connection_pool", "prefix", "note", "excluded_models", "model_aliases", "last_refresh", "magpie_refresh_pending"} {
		if value, ok := fields[key]; ok {
			var v any
			if json.Unmarshal(value, &v) != nil {
				return pluginapi.AuthParseResponse{}, errCredential
			}
			meta[key] = v
		}
	}
	data, err := l.project(e.Auth, revision, meta)
	if err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	data.ID, data.FileName = req.FileName, req.FileName
	data.Metadata["account_id"] = req.FileName
	return pluginapi.AuthParseResponse{Handled: true, Auth: data}, nil
}

// Generic native OAuth endpoints cannot supply a bound management identity,
// prompt sequence or commit gate. Expose only the scoped session methods.
func (l *lease) StartLogin(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	return pluginapi.AuthLoginStartResponse{}, errors.New("magpie: use plugin login-sessions")
}
func (l *lease) PollLogin(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pluginapi.AuthLoginPollResponse{}, errAccountSession
}

func (l *lease) CanRefreshCredential(meta map[string]any) bool {
	return l.caps.Refresh && meta["magpie_instance"] == l.id && meta["magpie_package"] == l.packageName && meta["magpie_refresh"] == true && l.currentProcess() != nil
}

func (l *lease) RefreshAuth(ctx context.Context, req pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	var result pluginapi.AuthRefreshResponse
	if !l.CanRefreshCredential(req.Metadata) {
		return result, errAccountUnsupported
	}
	e, rev, err := l.unpack(req.AuthProvider, req.StorageJSON)
	if err != nil || req.Metadata["magpie_revision"] != rev || req.AuthID == "" {
		return result, errCredential
	}
	res, err := l.invoke(ctx, l.currentProcess(), accountRequest{Op: "refresh", Auth: e.Auth, Account: req.AuthID, Revision: rev}, req.HTTPClient)
	if err != nil {
		return result, err
	}
	prev, _ := decodeGrant(e.Auth)
	next, err := decodeGrant(res.Auth)
	if err != nil || prev.Type != next.Type {
		return result, errCredential
	}
	if prev.Refresh != "" && next.Refresh == "" {
		doc := ojson.NewDoc(res.Auth)
		if errSet := doc.Set("refresh", prev.Refresh); errSet != nil {
			return result, errCredential
		}
		res.Auth = doc.Bytes()
	}
	data, err := l.project(res.Auth, rand.Text(), req.Metadata)
	if err != nil {
		return result, err
	}
	data.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339Nano)
	result.Auth = data
	return result, nil
}

func (l *lease) StaticModels(ctx context.Context, _ pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	r, err := l.RegisterModels(ctx, pluginapi.ModelRegistrationRequest{})
	return pluginapi.ModelResponse{Provider: r.Provider, Models: r.Models}, err
}

func (l *lease) ModelsForAuth(ctx context.Context, req pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	var result pluginapi.ModelResponse
	if !l.caps.Models {
		return result, errAccountUnsupported
	}
	e, revision, err := l.unpack(req.AuthProvider, req.StorageJSON)
	if err != nil || req.Metadata["magpie_revision"] != revision || req.Metadata["magpie_instance"] != l.id || req.AuthID == "" || req.Metadata["magpie_refresh_pending"] == revision {
		return result, errCredential
	}
	r, err := l.invoke(ctx, l.currentProcess(), accountRequest{Op: "models", Auth: e.Auth, Revision: revision, Account: req.AuthID, Details: l.execution != nil}, req.HTTPClient)
	if err != nil {
		return result, err
	}
	if r.Fallback || r.Models == nil || len(r.Auth) > 0 {
		return result, errors.New("magpie: catalog is not authoritative")
	}
	result.Provider = l.provider
	result.Models = make([]pluginapi.ModelInfo, 0, len(r.Models))
	for _, id := range r.Models {
		if strings.TrimSpace(id) != id || id == "" || len(id) > 512 || strings.ContainsAny(id, "\r\n\x00") {
			return pluginapi.ModelResponse{}, errors.New("magpie: invalid model identifier")
		}
		info := pluginapi.ModelInfo{ID: id}
		if l.execution != nil {
			detail := r.Details[id]
			if format := l.execution.Models[id]; format != "" && !detail.supports(format) {
				continue
			}
			info = detail.project(id)
		}
		result.Models = append(result.Models, info)
	}
	return result, nil
}

// Access and refresh tokens are never permanent account identifiers. If a
// grant is opaque, allocate an ID once and compare grants only during login.
func (l *lease) credentialID(raw json.RawMessage) string {
	identity := "single"
	if !l.caps.Single {
		identity = ""
		for _, field := range []string{"accountId", "account_id", "userId", "user_id", "email", "metadata.accountId", "metadata.email"} {
			v := ojson.GetBytes(raw, field)
			if (v.Type == ojson.String || v.Type == ojson.Number) && v.String() != "" {
				identity = field + ":" + v.String()
				break
			}
		}
		if identity == "" {
			identity = rand.Text()
		} else {
			for _, field := range []string{"tenant", "tenantId", "region", "metadata.tenant", "metadata.region"} {
				if v := ojson.GetBytes(raw, field); v.Type == ojson.String {
					identity += "\x00" + field + ":" + v.Str
				}
			}
		}
	}
	sum := sha256.Sum256([]byte(l.id + "\x00" + l.provider + "\x00" + identity))
	return fmt.Sprintf("%s-%x.json", l.provider, sum[:16])
}
