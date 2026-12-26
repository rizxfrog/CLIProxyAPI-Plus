package xiaohuanxiong

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	QRLoginTTL     = 5 * time.Minute
	QRPollInterval = 2 * time.Second
	QRPending      = "pending"
	QRScanned      = "logging"
	QRCanceled     = "canceled"
	QRSuccess      = "success"
)

// QRLogin binds a single scan URL to its poll request. The management state
// is independent of the one-time code presented to WeChat.
type QRLogin struct {
	code string
}

func NewQRLogin() QRLogin {
	var nonce [16]byte
	rand.Read(nonce[:])
	return QRLogin{code: hex.EncodeToString(nonce[:])}
}

func (qr QRLogin) URL() string {
	return BaseURL + "/login/mp?code=" + qr.code + "&appname=" + url.QueryEscape("商汤小浣熊官网")
}

// PollQRLogin performs one poll. An incomplete response never authorizes a login.
func (c *Client) PollQRLogin(ctx context.Context, qr QRLogin) (string, *TokenData, error) {
	if qr.code == "" {
		return "", nil, errors.New("xiaohuanxiong: missing QR login code")
	}
	doc := ojson.NewDocString(`{}`)
	if err := doc.Set("qrcode_code", qr.code); err != nil {
		return "", nil, err
	}
	env, err := c.postJSON(ctx, c.AuthAPIURL()+"/login_with_qrcode_code", doc.Bytes())
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	if err != nil {
		// A transient network or decoding error is safe to poll again.
		// Never expose an upstream response body in management status.
		var rejection *Error
		if errors.As(err, &rejection) {
			if rejection.StatusCode >= 400 && rejection.StatusCode < 500 && rejection.StatusCode != http.StatusRequestTimeout {
				return "", nil, fmt.Errorf("xiaohuanxiong: QR login rejected (HTTP %d)", rejection.StatusCode)
			}
			if rejection.Code == 200109 {
				return "", nil, errors.New("xiaohuanxiong: account restricted (200109)")
			}
		}
		return QRPending, nil, nil
	}
	if env.Code != 0 {
		return QRPending, nil, nil
	}
	switch ojson.GetBytes(env.Data, "status").String() {
	case QRCanceled:
		return QRCanceled, nil, nil
	case QRScanned:
		return QRScanned, nil, nil
	case QRSuccess:
		if token, errToken := decodeTokenPayload(env); errToken == nil {
			return QRSuccess, token, nil
		}
	}
	return QRPending, nil, nil
}
