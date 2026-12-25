package trae

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

type traeTransport func(*http.Request) (*http.Response, error)

func (f traeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTraePKCEAndBoundRefresh(t *testing.T) {
	client := NewClient(nil)
	login, err := client.StartLogin("", "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(login.URL)
	var public string
	client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.trae.cn"+ExchangeV3Path {
			t.Fatal(r.URL)
		}
		raw, _ := io.ReadAll(r.Body)
		doc := ojson.NewDoc(raw)
		digest := sha256.Sum256([]byte(doc.Get("CodeVerifier").String()))
		if u.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) || doc.Get("AuthCode").String() != "code" || doc.Get("DeviceInfo.DeviceID").String() != login.DeviceID {
			t.Fatal("incorrect PKCE request")
		}
		public = doc.Get("DeviceInfo.DevicePublicKey").String()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Result":{"UserID":"42","Token":"access","RefreshToken":"refresh","TokenExpireAt":1900000000000}}`))}, nil
	})
	callback := "http://127.0.0.1:18080/authorize?authCodeInfo=" + url.QueryEscape(`{"AuthCode":"code"}`)
	// The browser may omit both state echoes. The exchange must still use
	// the verifier that generated this login's challenge.
	token, err := client.CompleteLogin(t.Context(), login, callback)
	if err != nil || token.UID != "42" || token.ExpiresAt != 1900000000 {
		t.Fatalf("exchange failed: %v", err)
	}
	meta := map[string]any{}
	token.StoreBinding(meta)
	body, err := BoundRefresh(meta, AgentHeaders{MachineID: login.MachineID, DeviceID: login.DeviceID}, token.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	doc := ojson.NewDoc(body)
	if doc.Get("DeviceInfo.DevicePublicKey").String() != public || strings.Contains(string(body), login.verifier) {
		t.Fatal("stale login or wrong key")
	}
	block, _ := pem.Decode([]byte(public))
	if block == nil {
		t.Fatal("missing public key")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	proof := doc.Get("DeviceProof")
	message := strings.Join([]string{"POST", ExchangeV3Path, ideClientID, "refresh", proof.Get("Timestamp").String(), proof.Get("Nonce").String()}, "\n")
	digest := sha256.Sum256([]byte(message))
	signature, err := base64.StdEncoding.DecodeString(proof.Get("Signature").String())
	if err != nil || !ecdsa.VerifyASN1(key.(*ecdsa.PublicKey), digest[:], signature) {
		t.Fatal("device signature verification failed")
	}
}

func TestTraePKCECallbackFormats(t *testing.T) {
	client := NewClient(nil)
	for _, query := range []string{
		"code=example",
		"authCode=example",
		"authCodeInfo=example",
		"authCodeInfo=" + url.QueryEscape(`{"authCode":"example"}`) + "&state=STATE",
		"authCodeInfo=" + url.QueryEscape(`{"code":"example"}`) + "&login_trace_id=STATE",
	} {
		t.Run(query, func(t *testing.T) {
			login, err := client.StartLogin("", "")
			if err != nil {
				t.Fatal(err)
			}
			client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
				raw, errRead := io.ReadAll(r.Body)
				doc := ojson.NewDoc(raw)
				if errRead != nil || r.URL.Path != ExchangeV3Path || doc.Get("AuthCode").String() != "example" || doc.Get("CodeVerifier").String() != login.verifier {
					t.Fatal("invalid authorization code exchange")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Result":{"UserID":"42","Token":"access","RefreshToken":"refresh"}}`))}, nil
			})
			callback := "http://127.0.0.1:18080/authorize?" + strings.ReplaceAll(query, "STATE", login.State)
			if _, err = client.CompleteLogin(t.Context(), login, callback); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTraeRejectsInvalidPKCECallbacksBeforeExchange(t *testing.T) {
	client := NewClient(nil)
	login, err := client.StartLogin("", "")
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient.Transport = traeTransport(func(*http.Request) (*http.Response, error) {
		t.Error("invalid callback reached the exchange")
		return nil, http.ErrNotSupported
	})
	const base = "http://127.0.0.1:18080/authorize?authCodeInfo=example"
	for name, callback := range map[string]string{
		"wrong state":         base + "&state=wrong",
		"wrong trace":         base + "&state=" + login.State + "&login_trace_id=wrong",
		"duplicate state":     base + "&state=" + login.State + "&state=" + login.State,
		"malformed state":     base + "&state=%zz",
		"wrong exchange host": base + "&host=other.invalid",
		"duplicate host":      base + "&host=api.trae.cn&host=other.invalid",
		"wrong callback":      "https://other.invalid/authorize?code=example",
		"wrong path":          "http://127.0.0.1:18080/other?code=example",
		"declined":            base + "&error=denied",
		"duplicate code":      base + "&authCodeInfo=other",
		"conflicting codes":   base + "&code=other",
		"malformed JSON":      "http://127.0.0.1:18080/authorize?authCodeInfo=%7B",
		"empty code":          "http://127.0.0.1:18080/authorize?code=%20",
	} {
		t.Run(name, func(t *testing.T) {
			if _, errLogin := client.CompleteLogin(t.Context(), login, callback); errLogin == nil {
				t.Fatal("accepted invalid callback")
			}
		})
	}
	login.verifier = ""
	if _, err = client.CompleteLogin(t.Context(), login, base); err == nil {
		t.Fatal("accepted an unbound code")
	}
}

func TestTraeLegacyTokenCallback(t *testing.T) {
	client := NewClient(nil)
	login, err := client.StartLogin("", "")
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/GetUserInfo") || r.Header.Get("X-Cloudide-Token") != "access" {
			t.Fatal("legacy callback should only verify account identity")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Result":{"UserID":"42"}}`))}, nil
	})
	callback := "http://127.0.0.1:18080/authorize?userJwt=" + url.QueryEscape(`{"Token":"access","RefreshToken":"refresh"}`)
	token, err := client.CompleteLogin(t.Context(), login, callback)
	if err != nil || token.UID != "42" || token.RefreshToken != "refresh" {
		t.Fatalf("legacy login failed: %v", err)
	}
}
