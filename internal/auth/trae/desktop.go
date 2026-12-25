package trae

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
)

// DesktopIdentity derives the desktop identifiers the CN agent gateway expects.
// Values already in canonical shape are kept; anything else is derived from the
// account identity so every account stays on one stable device identity.
func DesktopIdentity(uid, machine, device string) (string, string) {
	uid = strings.TrimSpace(uid)
	machine = strings.TrimSpace(machine)
	device = strings.TrimSpace(device)
	seed := uid
	if seed == "" {
		seed = fmt.Sprintf(`["%s","%s"]`, machine, device)
	}
	machine = strings.ToLower(machine)
	if len(machine) != 64 || !isLowerHex(machine) {
		digest := sha256.Sum256([]byte("trae-chat-machine:" + seed))
		machine = hex.EncodeToString(digest[:])
	}
	if len(device) != 15 || strings.Trim(device, "0123456789") != "" {
		device = seededDigits(15, seed, "devid")
	}
	return machine, device
}

func isLowerHex(value string) bool {
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// seededDigits derives an n-digit numeric identity from a seed and salt. It
// mirrors OFM's SHA-256 based deterministic stream so device identities match.
func seededDigits(n int, seed, salt string) string {
	prefix := []byte(salt + ":" + seed)
	var out strings.Builder
	for counter := uint32(0); out.Len() < n; counter++ {
		h := sha256.New()
		h.Write(prefix)
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], counter)
		h.Write(buf[:])
		for _, b := range h.Sum(nil) {
			out.WriteByte('0' + b%10)
			if out.Len() >= n {
				break
			}
		}
	}
	return out.String()
}

// ChatRoute returns the fallback chat function for known CN models when the
// account catalogue is unavailable. A catalogue entry alone is not proof of
// support for an arbitrary agent protocol.
func ChatRoute(model string) string {
	switch strings.ToLower(model) {
	case "doubao-seed-code", "qwen3.8-flash", "deepseek-v4.1-flash-1214":
		return "solo_agent_remote"
	default:
		return FunctionSoloWorkLite
	}
}
