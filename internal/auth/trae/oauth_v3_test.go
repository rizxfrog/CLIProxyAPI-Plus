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
	for _, bad := range []string{callback, callback + "&state=wrong", callback + "&state=" + login.State + "&host=other.invalid"} {
		if _, err = client.CompleteLogin(t.Context(), login, bad); err == nil {
			t.Fatal("accepted invalid callback")
		}
	}
	token, err := client.CompleteLogin(t.Context(), login, callback+"&login_trace_id="+login.State)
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
