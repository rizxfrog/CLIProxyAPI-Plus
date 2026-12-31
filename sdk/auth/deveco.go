package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// DevEcoAuthenticator accepts a JWT or JWT.json in LoginOptions.Metadata["jwt"]
// on headless hosts. Otherwise the browser must reach this host's loopback.
type DevEcoAuthenticator struct {
	Client *http.Client
}

var _ Authenticator = DevEcoAuthenticator{}

func NewDevEcoAuthenticator() Authenticator  { return DevEcoAuthenticator{} }
func (DevEcoAuthenticator) Provider() string { return constant.DevEco }
func (DevEcoAuthenticator) RefreshLead() *time.Duration {
	lead := 5 * time.Minute
	return &lead
}

func (a DevEcoAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}
	client := a.Client
	if client == nil {
		proxy := opts.ProxyURL
		if proxy == "" && cfg != nil {
			proxy = cfg.ProxyURL
		}
		var err error
		client, err = deveco.NewClient(proxy)
		if err != nil {
			return nil, err
		}
	}
	if raw, ok := opts.Metadata["jwt"]; ok {
		return CompleteDevEcoLogin(ctx, client, raw)
	}
	login, err := deveco.StartBrowser(opts.CallbackPort)
	if err != nil {
		return nil, err
	}
	if opts.NoBrowser || browser.OpenURL(login.URL) != nil {
		fmt.Printf("Open this URL on the proxy host to sign in with your HUAWEI ID:\n%s\n", login.URL)
	}
	temp, err := login.Wait(ctx)
	if err != nil {
		return nil, err
	}
	jwt, err := deveco.Exchange(ctx, client, temp)
	if err != nil {
		return nil, err
	}
	return CompleteDevEcoLogin(ctx, client, jwt)
}

// CompleteDevEcoLogin validates the JWT with Huawei before using its claims or
// fetching the models this particular account is entitled to use.
func CompleteDevEcoLogin(ctx context.Context, client *http.Client, raw string) (*coreauth.Auth, error) {
	jwt, err := deveco.JWT(raw)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	access, err := deveco.AccessToken(ctx, client, jwt, false)
	if err != nil {
		return nil, err
	}
	account, username := deveco.Account(jwt)
	// Tokens lacking both optional claims must not collide or expose the JWT.
	key := account
	if key == "" {
		key = jwt
	}
	digest := sha256.Sum256([]byte(key))
	id := fmt.Sprintf("deveco-%x.json", digest[:16])
	record := &coreauth.Auth{
		ID: id, FileName: id, Provider: constant.DevEco, Status: coreauth.StatusActive,
		Label:      username,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth},
		Metadata: map[string]any{
			"type": constant.DevEco, coreauth.AttributeAuthKind: coreauth.AuthKindOAuth,
			"refresh_token": jwt, "account_id": account,
		},
	}
	if username != "" {
		record.Metadata["label"] = username
	}
	setDevEcoAccess(record, access)
	record.CreatedAt = record.UpdatedAt
	if errCatalog := deveco.UpdateCatalog(ctx, client, record.Metadata); errCatalog != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not load the DevEco account model catalog")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return record, nil
}

func setDevEcoAccess(record *coreauth.Auth, access string) {
	now := time.Now().UTC()
	record.Metadata["access_token"] = access
	record.Metadata["expired"] = now.Add(30 * time.Minute).Format(time.RFC3339)
	record.Metadata["last_refresh"] = now.Format(time.RFC3339Nano)
	record.LastRefreshedAt, record.UpdatedAt = now, now
}

// DevEcoNeedsRefresh applies the request-time safety window, independently of
// the five-minute background renewal lead.
func DevEcoNeedsRefresh(auth *coreauth.Auth) bool {
	if auth == nil || grantString(auth.Metadata, "access_token") == "" {
		return true
	}
	expiry, ok := auth.ExpirationTime()
	return !ok || !expiry.After(time.Now().Add(30*time.Second))
}

// RefreshDevEco renews the access token without rotating the durable JWT.
func RefreshDevEco(ctx context.Context, client *http.Client, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if auth == nil {
		return nil, errors.New("missing DevEco credential")
	}
	jwt, err := deveco.JWT(grantString(auth.Metadata, "refresh_token"))
	if err != nil {
		return nil, err
	}
	if client == nil {
		client, err = deveco.NewClient(auth.ProxyURL)
		if err != nil {
			return nil, err
		}
	}
	access, err := deveco.AccessToken(ctx, client, jwt, true)
	if err != nil {
		return nil, err
	}
	updated := auth.Clone()
	setDevEcoAccess(updated, access)
	if errCatalog := deveco.UpdateCatalog(ctx, client, updated.Metadata); errCatalog != nil && ctx.Err() == nil {
		log.Warn("DevEco token renewed but model discovery failed; keeping the previous catalog")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return updated, nil
}
