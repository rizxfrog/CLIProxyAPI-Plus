package magpie

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const accountPackage = `
let count = 0
function make(id,{client}) {
 const success = accountId => ({type:'success',accountId,extra:{region:'test'},access:'private-'+id,
   refresh:'rotating-'+accountId,expires:Date.now()+120000})
 return {auth:{provider:id, rotating:true, refreshLead:5000, methods:[
   {type:'oauth',label:'Code',async authorize(inputs,{account}){
     return {method:'code',url:'https://example.invalid/login',async callback(code){
       if (account && account.accountId!==code) throw Error('wrong target')
       await client.auth.set({path:{id},body:{serverField:'opaque'}})
       return success(code)
     }}
   }},
   {type:'api',label:'key'},
   {type:'oauth',label:'device',authorize:async()=>({method:'auto',callback:async()=>success('device')})}
  ],
  same(a,b){return a.accountId && b.accountId ? a.accountId===b.accountId : undefined},
  import(texts){return texts.map(x=>x==='bad'?{type:'failed'}:success(x))},
  async refresh(stored,provider){
    if (provider!==id || stored.extra.region!=='test' || stored.accountId==='fail') throw Error('do not publish')
    await client.auth.set({path:{id},body:{refresh:'new-private-'+ (++count)}})
    return {access:'updated-private',expires:Date.now()+3600000}
  }},
  config(c){c.provider[id]={models:{base:{}}}},
  provider:{id,models(p,{auth}){return auth.accountId==='empty'?{}:{[id+'-'+auth.accountId]:{}}}}
 }
}
export const left=x=>make('left',x)
export const right=x=>make('right',x)`

func accountFixture(t *testing.T, p *policy) (*Accounts, *sdkauth.FileTokenStore, *config.Config) {
	t.Helper()
	b, c := runtimeFixture(t, p)
	c.AuthDir = t.TempDir()
	host := pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
	t.Cleanup(host.ShutdownAll)
	host.ApplyConfig(t.Context(), c)
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(c.AuthDir)
	sdkauth.RegisterPluginAuthParser(host)
	t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })
	manager := coreauth.NewManager(store, nil, nil)
	manager.SetPluginAuthRefresher(host)
	return NewAccounts(host, manager), store, c
}

func accountPair(t *testing.T) (*Accounts, *sdkauth.FileTokenStore, *config.Config) {
	t.Helper()
	root := t.TempDir()
	pair := localPackage(t, root, "pair", "trusted")
	dir := filepath.Join(root, "pair")
	if err := os.WriteFile(filepath.Join(dir, "index.mjs"), []byte(accountPackage), 0600); err != nil {
		t.Fatal(err)
	}
	pair.SHA256 = packageDigest(t, dir)
	pair.Accounts = true
	pair.Providers = map[string]string{"left": "magpie-left", "right": "magpie-right"}
	return accountFixture(t, &policy{Executable: processBun(t), PackageRoot: root, Instances: map[string]approval{"pair": pair}})
}

func TestMagpieAccountEnrollmentRestartRotation(t *testing.T) {
	a, store, c := accountPair(t)
	ctx := t.Context()
	const id = "pair.left"
	login, err := a.Start(ctx, "owner", id, LoginInput{})
	if err != nil || login.Step != "code" {
		t.Fatalf("start: %s %v", login.Step, err)
	}
	if _, err = a.Poll("someone", id, login.State); !errors.Is(err, errAccountSession) {
		t.Fatal("other principal could read challenge")
	}
	answer := LoginAnswer{Sequence: login.Sequence, Code: "user"}
	if _, err = a.Continue(ctx, "owner", "pair.right", login.State, answer); !errors.Is(err, errAccountSession) {
		t.Fatal("cross-provider challenge accepted")
	}
	if _, err = a.Continue(ctx, "owner", id, login.State, LoginAnswer{Code: "user"}); !errors.Is(err, errAccountSession) {
		t.Fatal("wrong sequence accepted")
	}
	complete, err := a.Continue(ctx, "owner", id, login.State, answer)
	if err != nil || complete.AuthID == "" {
		t.Fatalf("commit: %v", err)
	}
	if _, err = a.Continue(ctx, "owner", id, login.State, answer); !errors.Is(err, errAccountSession) {
		t.Fatal("replayed callback")
	}
	if _, err = a.Start(ctx, "owner", "pair.right", LoginInput{Target: complete.AuthID}); err == nil {
		t.Fatal("foreign reauthorization accepted")
	}
	path := filepath.Join(c.AuthDir, complete.AuthID)
	raw, err := os.ReadFile(path)
	if err != nil || ojson.GetBytes(raw, "magpie.auth.serverField").String() != "opaque" || ojson.GetBytes(raw, "magpie.auth.refresh").String() != "rotating-user" {
		t.Fatalf("missing durable JS fields: %v", err)
	}
	entry, ok := a.manager.GetByID(complete.AuthID)
	if !ok || entry.Provider != "magpie-left" || entry.Metadata["magpie_refresh"] != true {
		t.Fatal("wrong host projection")
	}
	public, err := json.Marshal(entry)
	if err != nil || strings.Contains(string(public), "private") || strings.Contains(string(public), "rotating-user") {
		t.Fatal("grant exposed through Auth")
	}
	items, err := a.Import(ctx, id, []string{"user", "bad", "empty"})
	if err != nil || len(items) != 3 || items[0].Error != "conflict" || items[1].Error == "" || items[2].AuthID == "" {
		t.Fatalf("per-item enrollment: %v %v", items, err)
	}
	other, err := a.Import(ctx, "pair.right", []string{"user"})
	if err != nil || len(other) != 1 || other[0].AuthID == "" || other[0].AuthID == entry.ID {
		t.Fatal("providers did not retain independent accounts")
	}
	m := coreauth.NewManager(store, nil, nil)
	m.SetPluginAuthRefresher(a.host)
	if err = m.Load(ctx); err != nil {
		t.Fatal(err)
	}
	restored, ok := m.GetByID(entry.ID)
	if !ok || restored.Metadata["magpie"] != nil || !a.host.CanRefreshAuth(restored) {
		t.Fatal("restart lost opaque grant or exposed storage")
	}
	result := a.host.ModelsForAuth(ctx, restored)
	if !result.Handled || result.Err != nil || len(result.Models) != 1 || result.Models[0].ID != "left-user" {
		t.Fatalf("dynamic catalog: %v handled=%v", result.Err, result.Handled)
	}
	renewed, err := m.ForceRefreshAuth(ctx, entry.ID)
	if err != nil || renewed == nil || renewed.Metadata["magpie_revision"] == entry.Metadata["magpie_revision"] {
		t.Fatalf("refresh: %v", err)
	}
	raw, err = os.ReadFile(path)
	if err != nil || ojson.GetBytes(raw, "magpie.auth.refresh").String() != "new-private-1" || ojson.GetBytes(raw, "magpie.auth.access").String() != "updated-private" || ojson.GetBytes(raw, "magpie_refresh_pending").Exists() {
		t.Fatal("staged rotation was not committed atomically")
	}
	a.host.ShutdownAll()
	if rows, errList := store.List(ctx); errList != nil || len(rows) != 0 {
		t.Fatal("disabled provider leaked through default parser")
	}
	if snap, errSnap := store.PluginAuthSnapshot(ctx, entry.ID); errSnap != nil || snap.Storage != nil || snap.Metadata["magpie_revision"] != renewed.Metadata["magpie_revision"] {
		t.Fatalf("missing compensation identity: %v", errSnap)
	}
}

func TestMagpieAccountRevocationAndQuarantine(t *testing.T) {
	a, store, c := accountPair(t)
	ctx := t.Context()
	const id = "pair.left"
	start := func(target string) LoginStatus {
		s, err := a.Start(ctx, "user", id, LoginInput{Target: target})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	answer := func(s LoginStatus) error {
		_, err := a.Continue(ctx, "user", id, s.State, LoginAnswer{Sequence: s.Sequence, Code: "user"})
		return err
	}
	canceled := start("")
	if err := a.Cancel("user", id, canceled.State); err != nil || answer(canceled) == nil {
		t.Fatal("cancel did not fence callback")
	}
	items, err := a.Import(ctx, id, []string{"user", "fail"})
	if err != nil || len(items) != 2 {
		t.Fatal(err)
	}
	target := items[0].AuthID
	if err = answer(start(target)); err != nil {
		t.Fatalf("same-user reauthorization: %v", err)
	}
	late := start(target)
	a.manager.Remove(ctx, target)
	if answer(late) == nil {
		t.Fatal("late authorization resurrected removed account")
	}
	failID := items[1].AuthID
	if _, err = a.manager.ForceRefreshAuth(ctx, failID); err == nil {
		t.Fatal("failed rotation succeeded")
	}
	snap, err := store.PluginAuthSnapshot(ctx, failID)
	if err != nil || snap.Metadata["magpie_refresh_pending"] == nil || snap.Metadata["magpie_refresh_pending"] != snap.Metadata["magpie_revision"] {
		t.Fatalf("rotation not quarantined: %v", err)
	}
	restart := coreauth.NewManager(store, nil, nil)
	restart.SetPluginAuthRefresher(a.host)
	if err = restart.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = restart.ForceRefreshAuth(ctx, failID); err == nil {
		t.Fatal("uncertain rotation retried after restart")
	}
	revoked := start("")
	c.Plugins.Enabled = false
	a.host.ApplyConfig(ctx, c)
	if answer(revoked) == nil {
		t.Fatal("revoked lease accepted callback")
	}
}

func TestMagpieOriginalAccountMethods(t *testing.T) {
	root := packagePath(t, "")
	p := &policy{PackageRoot: root, Executable: processBun(t), Instances: map[string]approval{}}
	for name, v := range map[string]approval{
		"zen-free": {Version: "0.1.42", Providers: map[string]string{"opencode-zen-free": "magpie-zen"}},
		"minimax":  {Version: "0.2.30", Providers: map[string]string{"minimax-code": "magpie-cn", "minimax-code-global": "magpie-global"}},
		"deveco":   {Version: "0.1.11", Providers: map[string]string{"deveco": "magpie-deveco"}},
		"loomy":    {Version: "0.1.27", Providers: map[string]string{"loomy": "magpie-loomy"}},
	} {
		v.Package = name
		v.Group = "reviewed"
		v.Accounts = true
		v.SHA256 = packageDigest(t, filepath.Join(root, name))
		p.Instances[name] = v
	}
	a, _, _ := accountFixture(t, p)
	ctx := t.Context()
	for id, provider := range map[string]string{"minimax.minimax-code": "magpie-cn", "minimax.minimax-code-global": "magpie-global", "zen-free": "magpie-zen", "deveco": "magpie-deveco", "loomy": "magpie-loomy"} {
		methods, err := a.Methods(ctx, id)
		if err != nil || methods.Provider != provider || len(methods.Methods) == 0 {
			t.Fatalf("%s method projection: %v", id, err)
		}
	}
	result, err := a.Start(ctx, "owner", "zen-free", LoginInput{})
	if err != nil || result.Step != "complete" {
		t.Fatalf("keyless: %v", err)
	}
	account, ok := a.manager.GetByID(result.AuthID)
	if !ok || account.AuthKind() != coreauth.AuthKindAPIKey || a.host.CanRefreshAuth(account) {
		t.Fatal("keyless public key treated as refreshable")
	}
	if _, err = a.Start(ctx, "owner", "zen-free", LoginInput{}); !errors.Is(err, coreauth.ErrPluginAuthConflict) {
		t.Fatalf("silent overwrite: %v", err)
	}
	prompt, err := a.Start(ctx, "owner", "deveco", LoginInput{Method: 1})
	if err != nil || len(prompt.Prompts) != 1 || prompt.Prompts[0].Type != "password" {
		t.Fatalf("headless prompt: %v", err)
	}
	if _, err = a.Continue(ctx, "owner", "deveco", prompt.State, LoginAnswer{Sequence: prompt.Sequence, Inputs: map[string]string{"jwt": "invalid"}}); err == nil {
		t.Fatal("invalid JWT accepted")
	}
}
