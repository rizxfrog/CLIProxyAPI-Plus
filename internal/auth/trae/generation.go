package trae

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"github.com/MoeForge/moego/base64"
)

// SealGeneration frames an already finalized Agent V3/V5 document. The shared
// protocol constant from Magpie's sealV5 is not an account credential; TLS and
// the account's Cloud-IDE-JWT are still required.
func SealGeneration(h http.Header, body []byte) ([]byte, error) {
	key := [32]byte{0x61, 0x95, 0xf2, 0x4c, 0xa4, 0xd4, 0x30, 0xf8, 0xa4, 0x83, 0x3d, 0xe7, 0xdb, 0x8d, 0xac, 0x37, 0xd1, 0x48, 0xa0, 0x84, 0xe7, 0x46, 0x4a, 0x35, 0x1f, 0xfa, 0x68, 0x58, 0x5c, 0x16, 0xb9, 0x55}
	var pin [8]byte
	rand.Read(pin[:])
	for i, b := range pin {
		key[i] ^= b
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	at := strconv.FormatInt(now.Unix(), 10)
	h.Set("X-Request-Pin", hex.EncodeToString(pin[:]))
	h.Set("X-Requested-At", at)
	h.Set("X-Requested-At-Ms", strconv.FormatInt(now.UnixMilli(), 10))
	sealed := gcm.Seal(nil, nil, body, []byte(at))
	return base64.StdEncoding.AppendEncode(nil, sealed), nil
}
