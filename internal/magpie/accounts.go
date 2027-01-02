package magpie

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const loginLifetime = 10 * time.Minute

// Accounts is a scoped view of the live host and Manager. Sessions belong to
// the published lease, not to an HTTP handler, SDK wrapper or global map.
type Accounts struct {
	host    *pluginhost.Host
	manager *coreauth.Manager
}

func NewAccounts(host *pluginhost.Host, manager *coreauth.Manager) *Accounts {
	return &Accounts{host, manager}
}

type MethodList struct {
	Provider string        `json:"provider"`
	Methods  []LoginMethod `json:"methods"`
	Import   bool          `json:"import"`
	Single   bool          `json:"single"`
}
type LoginInput struct {
	Method int               `json:"method"`
	Inputs map[string]string `json:"inputs,omitempty"`
	Key    string            `json:"key,omitempty"`
	Target string            `json:"target,omitempty"`
}
type LoginAnswer struct {
	Sequence uint64            `json:"sequence"`
	Inputs   map[string]string `json:"inputs,omitempty"`
	Key      string            `json:"key,omitempty"`
	Code     string            `json:"code,omitempty"`
}
type LoginStatus struct {
	State        string        `json:"state"`
	Sequence     uint64        `json:"sequence"`
	ExpiresAt    time.Time     `json:"expires_at"`
	Step         string        `json:"step"`
	URL          string        `json:"url,omitempty"`
	Instructions string        `json:"instructions,omitempty"`
	Prompts      []LoginPrompt `json:"prompts,omitempty"`
	AuthID       string        `json:"auth_id,omitempty"`
	Error        string        `json:"error,omitempty"`
}
type ImportResult struct {
	AuthID string `json:"auth_id,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ErrorCode is the complete public error vocabulary. Never return raw plugin,
// proxy, store or decoder errors to the management plane.
func ErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, pluginhost.ErrPluginNotFound):
		return "not_found"
	case errors.Is(err, errAccountSession):
		return "invalid_session"
	case errors.Is(err, errAccountUnsupported):
		return "unsupported"
	case errors.Is(err, coreauth.ErrPluginAuthConflict):
		return "conflict"
	case errors.Is(err, errAccountExpired):
		return "expired"
	case errors.Is(err, errCredential), errors.Is(err, errAccountInvalidInput):
		return "invalid_input"
	case errors.Is(err, errProcessUnavailable):
		return "runtime_unavailable"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	case errors.Is(err, errAccountOversized):
		return "too_large"
	case errors.Is(err, errAccountNetwork):
		return "network"
	default:
		return "account_failed"
	}
}

type accountState struct {
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	sessions map[string]*loginSession
	enroll   chan struct{}
}

func newAccountState(parent context.Context) *accountState {
	ctx, cancel := context.WithCancel(parent)
	return &accountState{ctx: ctx, cancel: cancel, sessions: make(map[string]*loginSession), enroll: make(chan struct{}, 1)}
}

type loginTarget struct {
	destination    sdkauth.OAuthReauthorizationTarget
	epoch, version uint64
	revision       string
}

type loginSession struct {
	owner, handle string
	manager       *coreauth.Manager
	proc          *process
	ctx           context.Context
	cancel        context.CancelFunc
	target        *loginTarget
	client        pluginapi.HostHTTPClient
	method        int
	// Guarded by accountState.mu. An outstanding turn consumes its sequence
	// before any plugin effect, so repeated answers cannot send a second OTP.
	busy   bool
	status LoginStatus
}

func (a *Accounts) resolve(id string) (*lease, error) {
	if a == nil || a.host == nil || a.manager == nil {
		return nil, pluginhost.ErrPluginNotFound
	}
	prov, _ := a.host.AccountProvider(id)
	l, ok := prov.(*lease)
	if !ok || l.accounts == nil {
		return nil, pluginhost.ErrPluginNotFound
	}
	return l, nil
}
func (a *Accounts) Methods(ctx context.Context, id string) (MethodList, error) {
	l, err := a.resolve(id)
	if err != nil {
		return MethodList{}, err
	}
	info, err := l.invoke(ctx, l.currentProcess(), accountRequest{Op: "methods"}, nil)
	if err != nil {
		return MethodList{}, err
	}
	return MethodList{Provider: l.provider, Methods: info.Methods, Import: l.caps.Import, Single: l.caps.Single}, nil
}

func (a *Accounts) target(l *lease, id string) (*loginTarget, *coreauth.Auth, error) {
	if id == "" {
		return nil, nil, nil
	}
	entry, ok := a.manager.GetByID(id)
	if !ok || entry.Provider != l.provider || entry.Metadata["magpie_instance"] != l.id || entry.Disabled || entry.Status == coreauth.StatusDisabled {
		return nil, nil, errCredential
	}
	destination, err := sdkauth.PrepareOAuthReauthorization(entry, sdkauth.OAuthFileCompatibility)
	if err != nil {
		return nil, nil, errCredential
	}
	rev, _ := entry.Metadata["magpie_revision"].(string)
	if rev == "" {
		return nil, nil, errCredential
	}
	return &loginTarget{destination, entry.RegistrationEpoch, entry.CredentialVersion, rev}, entry, nil
}

// Start binds owner to an authenticated caller identity, not user-supplied
// login form content. A session is valid only on its original process.
func (a *Accounts) Start(ctx context.Context, owner, id string, in LoginInput) (LoginStatus, error) {
	if owner == "" || in.Method < 0 {
		return LoginStatus{}, errAccountInvalidInput
	}
	l, err := a.resolve(id)
	if err != nil {
		return LoginStatus{}, err
	}
	target, entry, err := a.target(l, in.Target)
	if err != nil {
		return LoginStatus{}, err
	}
	state := l.accounts
	p := l.currentProcess()
	if p == nil {
		return LoginStatus{}, errProcessUnavailable
	}
	req := accountRequest{Op: "start", Method: in.Method, Key: in.Key, Inputs: in.Inputs, Account: in.Target}
	if entry != nil {
		storage, ok := entry.Storage.(interface{ RawJSON() []byte })
		if !ok {
			return LoginStatus{}, errCredential
		}
		previous, revision, errUnpack := l.unpack(entry.Provider, storage.RawJSON())
		if errUnpack != nil || revision != target.revision {
			return LoginStatus{}, errCredential
		}
		req.Auth, req.Revision = previous.Auth, revision
	}
	sessionCtx, cancel := context.WithTimeout(state.ctx, loginLifetime)
	deadline, _ := sessionCtx.Deadline()
	// Only the proxy setting is needed for reauthorization transport.
	var proxy *coreauth.Auth
	if entry != nil {
		proxy = &coreauth.Auth{ProxyURL: entry.ProxyURL}
	}
	s := &loginSession{owner: owner, handle: rand.Text(), method: in.Method, manager: a.manager, proc: p, ctx: sessionCtx, cancel: cancel, target: target, client: a.host.AccountHTTPClient(proxy), busy: true, status: LoginStatus{State: rand.Text(), ExpiresAt: deadline}}
	key := s.status.State
	state.mu.Lock()
	if len(state.sessions) >= 128 {
		state.mu.Unlock()
		cancel()
		return LoginStatus{}, errAccountOversized
	}
	state.sessions[key] = s
	state.mu.Unlock()
	context.AfterFunc(sessionCtx, func() {
		state.mu.Lock()
		delete(state.sessions, key)
		done := s.status.Step == "complete" || s.status.Step == "failed"
		state.mu.Unlock()
		if !done && l.currentProcess() == p && state.ctx.Err() == nil {
			_, _ = l.invoke(state.ctx, p, accountRequest{Op: "cancel", Session: s.handle}, nil)
		}
	})
	req.Session = s.handle
	return a.turn(ctx, l, s, req)
}

func (a *Accounts) session(owner, id, key string) (*lease, *loginSession, error) {
	l, err := a.resolve(id)
	if err != nil {
		return nil, nil, err
	}
	state := l.accounts
	state.mu.Lock()
	s := state.sessions[key]
	state.mu.Unlock()
	if s == nil || owner == "" || s.owner != owner || s.manager != a.manager || s.ctx.Err() != nil || l.currentProcess() != s.proc {
		return nil, nil, errAccountSession
	}
	return l, s, nil
}

func (a *Accounts) Poll(owner, id, key string) (LoginStatus, error) {
	l, s, err := a.session(owner, id, key)
	if err != nil {
		return LoginStatus{}, err
	}
	l.accounts.mu.Lock()
	defer l.accounts.mu.Unlock()
	return s.status, nil
}
func (a *Accounts) Cancel(owner, id, key string) error {
	l, s, err := a.session(owner, id, key)
	if err != nil {
		return err
	}
	l.accounts.mu.Lock()
	defer l.accounts.mu.Unlock()
	if s.status.Step == "complete" || s.status.Step == "failed" {
		return errAccountSession
	}
	s.cancel()
	return nil
}
func (a *Accounts) Continue(ctx context.Context, owner, id, key string, in LoginAnswer) (LoginStatus, error) {
	l, s, err := a.session(owner, id, key)
	if err != nil {
		return LoginStatus{}, err
	}
	state := l.accounts
	state.mu.Lock()
	if s.busy || in.Sequence != s.status.Sequence || (s.status.Step != "code" && s.status.Step != "prompt") || s.ctx.Err() != nil {
		state.mu.Unlock()
		return LoginStatus{}, errAccountSession
	}
	s.busy = true
	state.mu.Unlock()
	return a.turn(ctx, l, s, accountRequest{Op: "continue", Session: s.handle, Method: s.method, Code: in.Code, Key: in.Key, Inputs: in.Inputs})
}

func (a *Accounts) turn(ctx context.Context, l *lease, s *loginSession, req accountRequest) (LoginStatus, error) {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	result, err := l.invoke(call, s.proc, req, s.client)
	state := l.accounts
	state.mu.Lock()
	prev := s.status
	state.mu.Unlock()
	next := LoginStatus{State: prev.State, Sequence: prev.Sequence + 1, ExpiresAt: prev.ExpiresAt, Step: result.Step}
	if err == nil {
		switch result.Step {
		case "complete":
			next.AuthID, err = a.enroll(call, l, s.proc, result.Auth, s.target)
		case "code", "prompt", "auto":
			if result.URL != "" {
				u, errURL := url.Parse(result.URL)
				if errURL != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
					err = errAccountInvalidInput
				} else {
					next.URL = result.URL
				}
			}
			next.Instructions, next.Prompts = result.Instructions, result.Prompts
			if result.Step == "auto" {
				if prev.Step == "wait" {
					err = errAccountSession
				}
				next.Step = "wait"
			}
		default:
			err = errAccountFailed
		}
	}
	if err != nil {
		next = LoginStatus{State: prev.State, ExpiresAt: prev.ExpiresAt, Sequence: prev.Sequence + 1, Step: "failed", Error: ErrorCode(err)}
	}
	state.mu.Lock()
	s.status = next
	s.busy = next.Step == "wait"
	state.mu.Unlock()
	if err != nil && prev.Step != "wait" {
		s.cancel()
	}
	if next.Step == "wait" {
		go func() {
			_, _ = a.turn(s.ctx, l, s, accountRequest{Op: "continue", Method: s.method, Session: s.handle})
		}()
	}
	return next, err
}

func (a *Accounts) Import(ctx context.Context, id string, texts []string) ([]ImportResult, error) {
	if len(texts) == 0 || len(texts) > 64 {
		return nil, errAccountInvalidInput
	}
	l, err := a.resolve(id)
	if err != nil {
		return nil, err
	}
	if !l.caps.Import {
		return nil, errAccountUnsupported
	}
	p := l.currentProcess()
	reply, err := l.invoke(ctx, p, accountRequest{Op: "import", Texts: texts}, a.host.AccountHTTPClient(nil))
	if err != nil {
		return nil, err
	}
	if len(reply.Items) == 0 || len(reply.Items) > 128 {
		return nil, errAccountInvalidInput
	}
	out := make([]ImportResult, len(reply.Items))
	for i, item := range reply.Items {
		authID, errEnroll := a.enroll(ctx, l, p, item, nil)
		out[i] = ImportResult{AuthID: authID, Error: ErrorCode(errEnroll)}
	}
	return out, nil
}

func (a *Accounts) enroll(ctx context.Context, l *lease, p *process, raw json.RawMessage, target *loginTarget) (string, error) {
	data, err := l.project(raw, rand.Text(), nil)
	if err != nil {
		return "", err
	}
	select {
	case l.accounts.enroll <- struct{}{}:
		defer func() { <-l.accounts.enroll }()
	case <-ctx.Done():
		return "", ctx.Err()
	case <-l.accounts.ctx.Done():
		return "", errProcessUnavailable
	}
	data.ID = l.credentialID(raw)
	data.FileName = data.ID
	// Expose only a host-scoped identity, never an upstream user name,
	// tenant secret or grant. Reauthorization still checks the raw pair below.
	data.Metadata["account_id"] = data.ID
	candidate := a.host.AuthDataToCoreAuth(data, "", data.ID)
	if candidate == nil {
		return "", errCredential
	}
	var expected *coreauth.Auth
	if target != nil {
		current, ok := a.manager.GetByID(target.destination.AuthID)
		if !ok || current.RegistrationEpoch != target.epoch || current.CredentialVersion != target.version || current.Metadata["magpie_revision"] != target.revision || current.Metadata["magpie_instance"] != l.id || current.Provider != l.provider || current.Disabled {
			return "", coreauth.ErrPluginAuthConflict
		}
		expected = current
	}
	// Only the owning provider's own records may enter auth.same. The lease
	// gate serializes deduplication with enrollment, never with the JS RPC loop.
	next, _ := decodeGrant(raw)
	for _, entry := range a.manager.List() {
		if entry.Provider != l.provider || entry.Metadata["magpie_instance"] != l.id {
			continue
		}
		storage, ok := entry.Storage.(interface{ RawJSON() []byte })
		if !ok {
			return "", errCredential
		}
		old, _, errUnpack := l.unpack(l.provider, storage.RawJSON())
		if errUnpack != nil {
			return "", errCredential
		}
		previous, _ := decodeGrant(old.Auth)
		match := entry.ID == candidate.ID || l.caps.Single
		switch {
		case next.Key != "":
			match = match || next.Key == previous.Key
		case next.Refresh != "":
			match = match || next.Refresh == previous.Refresh
		case previous.Refresh == "":
			match = match || next.Access == previous.Access
		}
		if l.caps.Same {
			check, errSame := l.invoke(ctx, p, accountRequest{Op: "same", Auth: old.Auth, Other: raw}, nil)
			if errSame != nil {
				return "", errSame
			}
			if check.Same != nil {
				if expected != nil && entry.ID == expected.ID && !*check.Same {
					return "", coreauth.ErrPluginAuthConflict
				}
				match = match || *check.Same
			}
		}
		if expected != nil && entry.ID == expected.ID {
			if !match {
				return "", coreauth.ErrPluginAuthConflict
			}
		} else if match {
			return "", coreauth.ErrPluginAuthConflict
		}
	}
	if target != nil {
		candidate.ID, candidate.FileName = expected.ID, expected.FileName
		candidate.Metadata["account_id"] = expected.ID
		if errApply := target.destination.ApplyPlugin(l.provider, []*coreauth.Auth{candidate}); errApply != nil {
			return "", coreauth.ErrPluginAuthConflict
		}
	}
	active := func() bool {
		provider, _ := a.host.AccountProvider(l.id)
		return provider == l && l.currentProcess() == p && ctx.Err() == nil
	}
	saved, err := a.manager.EnrollPluginAuth(ctx, candidate, expected, active)
	if err != nil {
		return "", err
	}
	if saved == nil || strings.TrimSpace(saved.ID) == "" {
		return "", errCredential
	}
	return saved.ID, nil
}
