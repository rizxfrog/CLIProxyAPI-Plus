package magpie

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

// Exercise the embedded supervisor through the same pipe as the Go lease.
func accountHooks(t *testing.T, source string) (func(accountRequest) accountReply, func(accountRequest)) {
	t.Helper()
	spec := processFixture(t, `{"version":"1"}`, source)
	spec.Providers["b"] = "cpa-b"
	p, _, err := launch(t.Context(), processBun(t), t.TempDir(), []packageSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.stop)
	invoke := func(req accountRequest) (accountReply, error) {
		if req.Provider == "" {
			req.Provider = "a"
		}
		return p.account(t.Context(), spec.ID, req, nil, nil)
	}
	return func(req accountRequest) accountReply {
			t.Helper()
			got, err := invoke(req)
			if err != nil {
				t.Fatalf("%s failed: %v", req.Op, err)
			}
			return got
		}, func(req accountRequest) {
			t.Helper()
			got, err := invoke(req)
			if err == nil || strings.Contains(err.Error(), "sensitive") || len(got.Auth) != 0 {
				t.Fatalf("%s: expected redacted rejection with no credentials", req.Op)
			}
		}
}

func hookCredential(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		t.Fatal("expected a credential object")
	}
	return fields
}

func TestAccountHooksPrompts(t *testing.T) {
	call, reject := accountHooks(t, `
export default () => {
  let asked = 0
  return {auth:{provider:'a', methods:[
    {type:'api', label:'Direct', placeholder:'prefix'},
    {type:'api', label:'Exchange', prompts:[
      {key:'site', type:'select', message:'Site', options:[{label:'West', value:'w', hint:'Local'}]},
      {key:'hidden', type:'password', condition:inputs => inputs.site !== 'w'},
      {key:'pin', type:'password', when:{key:'site',op:'eq',value:'w'},
       validate:async v => v === 'sensitive' ? undefined : 'sensitive'}],
      authorize:async inputs => {
        if (inputs.hidden || inputs.pin !== 'sensitive') throw Error('sensitive')
        return {type:'success',key:'exchanged',metadata:{tier:'test'}}
      }},
    {type:'api', label:'Dynamic', keyless:true,
      async ask(inputs) {
        if (++asked > 2) throw Error('repeated question')
        if (!inputs.answer) return {type:'text',key:'answer',message:'Answer'}
      },
      authorize:async inputs => ({type:'success',key:inputs.answer})},
  ]}}
}`)
	methods := call(accountRequest{Op: "methods"}).Methods
	if len(methods) != 3 || methods[0].Placeholder != "prefix" || !methods[1].KeyAsked || !methods[2].Keyless {
		t.Fatal("missing direct, password or keyless login metadata")
	}
	direct := call(accountRequest{Op: "start", Session: "direct", Key: "fixture"})
	if direct.Step != "complete" || hookCredential(t, direct.Auth)["key"] != "fixture" {
		t.Fatal("direct key not retained")
	}
	reject(accountRequest{Op: "start", Method: 1, Session: "wrong-site", Inputs: map[string]string{"site": "unknown"}})
	reject(accountRequest{Op: "start", Method: 1, Session: "wrong-pin", Inputs: map[string]string{"site": "w", "pin": "bad"}})
	first := call(accountRequest{Op: "start", Method: 1, Session: "exchange"})
	if first.Step != "prompt" || len(first.Prompts) != 1 || len(first.Prompts[0].Options) != 1 || first.Prompts[0].Options[0].Hint != "Local" {
		t.Fatal("expected the initial site choice")
	}
	second := call(accountRequest{Op: "continue", Session: "exchange", Inputs: map[string]string{"site": "w", "hidden": "ignore"}})
	if second.Step != "prompt" || len(second.Prompts) != 1 || second.Prompts[0].Key != "pin" {
		t.Fatal("condition or when ignored")
	}
	result := call(accountRequest{Op: "continue", Session: "exchange", Inputs: map[string]string{"pin": "sensitive"}})
	auth := hookCredential(t, result.Auth)
	md, _ := auth["metadata"].(map[string]any)
	if auth["type"] != "api" || auth["key"] != "exchanged" || len(md) != 2 || md["site"] != "w" || md["tier"] != "test" {
		t.Fatal("exchange should retain only selected options and returned metadata")
	}
	if call(accountRequest{Op: "start", Method: 2, Session: "ask"}).Step != "prompt" {
		t.Fatal("dynamic prompt skipped")
	}
	dynamic := call(accountRequest{Op: "continue", Session: "ask", Inputs: map[string]string{"answer": "choice"}})
	if hookCredential(t, dynamic.Auth)["key"] != "choice" {
		t.Fatal("dynamic answer lost")
	}
}

func TestAccountHooksLoginOwnership(t *testing.T) {
	call, reject := accountHooks(t, `
let canceled = 0
export const a = ({client}) => {
  let local
  return {auth:{provider:'a', methods:[
    {type:'oauth',label:'Code',async authorize(inputs,{signal,account}) {
      if (inputs !== undefined) throw Error('unexpected terminal mode')
      local = account.tag
      const body = {type:'oauth',refresh:'rotated-'+local,extra:account.extra}
      await client.auth.set({path:{id:'a'},body})
      body.extra.n = -1
      return {method:'code',url:'https://example.invalid/auth',instructions:'enter code',
        cancel() { if (signal.aborted) canceled++ },
        async callback(code, ctx) {
          if (ctx.signal.aborted || signal.aborted || code !== local) throw Error('sensitive')
          await client.auth.set({id:'a',auth:{tag:local}})
          return {type:'success',access:'new-'+local}
        }}
    }},
    {type:'oauth',label:'Auto',authorize:async () => ({method:'auto',
      callback:async code => ({type:'success',access:code === undefined && canceled === 1 ? 'done' : ''})})},
    {type:'api',label:'Bad',async authorize() {
      await client.auth.set({path:{id:'b'},body:{key:'sensitive'}})
      return {type:'success',key:'sensitive'}
    }},
  ]}}
}
export const b = () => ({auth:{provider:'b'}})`)
	for _, id := range []string{"one", "two", "canceled"} {
		auth := json.RawMessage(`{"type":"oauth","tag":"` + id + `","extra":{"n":1}}`)
		step := call(accountRequest{Op: "start", Account: id, Revision: "1", Session: id, Auth: auth})
		if step.Step != "code" || step.Instructions != "enter code" || step.URL != "https://example.invalid/auth" || len(step.Auth) != 0 {
			t.Fatal("staged credentials must not escape before the callback")
		}
	}
	reject(accountRequest{Op: "continue", Provider: "b", Session: "one", Code: "one"})
	reject(accountRequest{Op: "continue", Account: "two", Session: "one", Code: "one"})
	reject(accountRequest{Op: "continue", Revision: "2", Session: "one", Code: "one"})
	for _, id := range []string{"two", "one"} {
		req := accountRequest{Op: "continue", Session: id, Code: id}
		result := call(req)
		fields := hookCredential(t, result.Auth)
		extra, _ := fields["extra"].(map[string]any)
		if fields["access"] != "new-"+id || fields["refresh"] != "rotated-"+id || fields["tag"] != id || extra["n"] != float64(1) {
			t.Fatal("interleaved authorizations shared a closure or lost a staged write")
		}
		reject(req)
	}
	call(accountRequest{Op: "cancel", Session: "canceled"})
	reject(accountRequest{Op: "continue", Session: "canceled", Code: "canceled"})
	if call(accountRequest{Op: "start", Session: "auto", Method: 1}).Step != "auto" {
		t.Fatal("automatic grant was not deferred")
	}
	auto := accountRequest{Op: "continue", Session: "auto"}
	result := hookCredential(t, call(auto).Auth)
	if result["access"] != "done" || result["refresh"] != "" {
		t.Fatal("automatic callback or access-only sign-in failed")
	}
	reject(auto)
	reject(accountRequest{Op: "start", Session: "foreign", Method: 2})
}

func TestAccountHooksHTTPAndCancellation(t *testing.T) {
	waiting, aborted := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wait":
			close(waiting)
			select {
			case <-ctx.Done():
			case <-r.Context().Done():
				close(aborted)
			}
		case "/list":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPost || string(body) != "model-β" || r.Header.Get("X-Fixture") != "control" {
				t.Error("request did not reach the upstream intact")
			}
			w.Header().Set("X-Catalog", "verified")
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	defer cancel()
	spec := processFixture(t, `{"version":"1"}`, `
const captured = fetch
export default (_, {origin}) => ({
  auth:{provider:'a',methods:[{type:'oauth',label:'Auto',authorize:async () => ({
    method:'auto',async callback() {
      await captured(origin+'/wait')
      return {type:'success',access:'late'}
    },
  })}]},
  provider:{id:'a', async models(p,{auth}) {
    if (auth.fallback) {
      await captured(origin+'/failed')
      return p.models
    }
    const res = await captured(origin+'/list', {
      method:'POST',headers:{'X-Fixture':'control'},body:auth.key,
    })
    if (res.headers.get('X-Catalog') !== 'verified') throw Error('missing response header')
    return {[await res.text()]:{}}
  }},
})`)
	spec.Options = map[string]any{"origin": server.URL}
	p, _, err := launch(ctx, processBun(t), t.TempDir(), []packageSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.stop)
	client := pluginhost.New().AccountHTTPClient(nil)
	invoke := func(req accountRequest) (accountReply, error) {
		req.Provider = "a"
		return p.account(ctx, spec.ID, req, client, []string{server.URL})
	}
	if step, errStart := invoke(accountRequest{Op: "start", Session: "waiting"}); errStart != nil || step.Step != "auto" {
		t.Fatalf("starting auto login: %v", errStart)
	}
	done := make(chan error, 1)
	go func() {
		_, errContinue := invoke(accountRequest{Op: "continue", Session: "waiting"})
		done <- errContinue
	}()
	select {
	case <-waiting:
	case errContinue := <-done:
		t.Fatalf("callback exited before the upstream request: %v", errContinue)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	list, err := invoke(accountRequest{Op: "models", Auth: json.RawMessage(`{"key":"model-β"}`)})
	if err != nil || !slices.Equal(list.Models, []string{"model-β"}) || list.Fallback {
		t.Fatalf("concurrent catalog request failed: %v", err)
	}
	fallback, err := invoke(accountRequest{Op: "models", Auth: json.RawMessage(`{"fallback":true}`)})
	if err != nil || !fallback.Fallback {
		t.Fatalf("lost swallowed upstream failure: %v", err)
	}
	if _, errCancel := invoke(accountRequest{Op: "cancel", Session: "waiting"}); errCancel != nil {
		t.Fatal(errCancel)
	}
	if errContinue := <-done; !errors.Is(errContinue, errAccountSession) {
		t.Fatalf("canceled automatic callback returned %v", errContinue)
	}
	select {
	case <-aborted:
	case <-ctx.Done():
		t.Fatal("callback cancellation did not close the host request")
	}
}

func TestAccountHooksImportRefreshAndCatalog(t *testing.T) {
	call, reject := accountHooks(t, `
export default ({client}) => {
  let used = false
  return {
    config(c) { c.provider.a = {models:{default:{id:'real'},blocked:{disabled:true}}} },
    auth:{provider:'a',
      import:async texts => texts.map(t => JSON.parse(t)),
      same:(x,y) => x.uid && y.uid ? x.uid === y.uid : undefined,
      async refresh(old,provider) {
        if (provider !== 'a') throw Error('wrong provider')
        if (old.fail) throw Object.assign(Error('sensitive'),{signIn:'expired'})
        old.extra.n = -1
        await client.auth.lock({id:provider}, async current => {
          if (current.extra.n !== 1) throw Error('snapshot mutated')
          await client.auth.set({providerID:provider,body:{refresh:'rotated',expires:4}})
        })
        return {access:'replaced',refresh:'',expires:5}
      }},
    provider:{id:'a', async models(p,{auth}) {
      if (p.models.default.api.id !== 'real' || used) throw Error('reused model state')
      used = true
      delete p.models.default
      if (auth.write) await client.auth.set({id:'a',body:{key:'sensitive'}})
      if (auth.empty) return {}
      if (auth.fallback) p.models[Symbol.for('magpie.fellBack')] = true
      p.models[auth.uid] = {}
      p.models.old = {status:'deprecated'}
      return p.models
    }},
  }
}`)
	items := call(accountRequest{Op: "import", Texts: []string{
		`{"type":"failed","error":"sensitive"}`,
		`{"type":"success","access":"fixture","uid":"A"}`,
		`{"type":"success","provider":"b","key":"sensitive"}`,
		`{"type":"success","key":"key","uid":"B"}`,
		`{"type":"success"}`,
	}}).Items
	if len(items) != 5 || string(items[0]) != "null" || string(items[2]) != "null" || string(items[4]) != "null" {
		t.Fatal("invalid or foreign import was not isolated")
	}
	if hookCredential(t, items[1])["type"] != "oauth" || hookCredential(t, items[3])["type"] != "api" {
		t.Fatal("import did not preserve both successful grants")
	}
	same := func(other json.RawMessage) *bool {
		return call(accountRequest{Op: "same", Auth: items[1], Other: other}).Same
	}
	if a, b := same(items[1]), same(items[3]); a == nil || !*a || b == nil || *b || same(json.RawMessage(`{}`)) != nil {
		t.Fatal("lost tri-state account identity decision")
	}
	stored := json.RawMessage(`{"type":"oauth","access":"old","refresh":"old","extra":{"n":1}}`)
	updated := hookCredential(t, call(accountRequest{Op: "refresh", Auth: stored}).Auth)
	extra, _ := updated["extra"].(map[string]any)
	if updated["access"] != "replaced" || updated["refresh"] != "rotated" || updated["expires"] != float64(5) || extra["n"] != float64(1) {
		t.Fatal("renewal lost the rotated token, hook result or untouched fields")
	}
	reject(accountRequest{Op: "refresh", Auth: json.RawMessage(`{"type":"oauth","fail":true}`)})
	for _, id := range []string{"A", "B"} {
		list := call(accountRequest{Op: "models", Auth: json.RawMessage(`{"uid":"` + id + `"}`)})
		if list.Fallback || !slices.Equal(list.Models, []string{id}) {
			t.Fatal("model list not scoped to the account")
		}
	}
	if empty := call(accountRequest{Op: "models", Auth: json.RawMessage(`{"empty":true}`)}); empty.Models == nil || len(empty.Models) != 0 || empty.Fallback {
		t.Fatal("empty authoritative list was not preserved")
	}
	if !call(accountRequest{Op: "models", Auth: json.RawMessage(`{"uid":"unknown","fallback":true}`)}).Fallback {
		t.Fatal("static fallback reported as authoritative")
	}
	reject(accountRequest{Op: "models", Auth: json.RawMessage(`{"write":true}`)})
}
