package trae

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// DesktopIdentity upgrades old credentials in memory. Never rotate a valid
// account binding when the access token changes.
func DesktopIdentity(uid, machine, device string) (string, string) {
	machine, device = strings.TrimSpace(machine), strings.TrimSpace(device)
	if _, err := hex.DecodeString(machine); len(machine) != 64 || err != nil {
		digest := sha256.Sum256([]byte("trae-cn-machine\x00" + machine + "\x00" + uid))
		machine = hex.EncodeToString(digest[:])
	}
	if len(device) != 15 || strings.Trim(device, "0123456789") != "" {
		digest := sha256.Sum256([]byte("trae-cn-device\x00" + device + "\x00" + uid))
		// Reduce the first 120 bits one byte at a time to avoid integer overflow.
		var n uint64
		for _, b := range digest[:15] {
			n = (n*256 + uint64(b)) % 900000000000000
		}
		device = fmt.Sprint(100000000000000 + n)
	}
	return strings.ToLower(machine), device
}

// ChatRoute returns the protocol for known CN models. A catalogue entry
// alone is not proof of support for an arbitrary agent protocol.
func ChatRoute(model string) string {
	switch strings.ToLower(model) {
	case "doubao-seed-code", "qwen3.8-flash", "deepseek-v4.1-flash-1214":
		return "solo_agent_remote"
	case "minimax-m4", "minimax-m4-highspeed", "minimax-m3.1-flash", "glm-5.4", "qwen4-max", "qwen-3.6-plus", "kimi-k3.1-pro", "kimi-k3.1-pro-highspeed", "doubao-seed-2.2-turbo", "minimax-m2.7":
		return "v5"
	default:
		return FunctionSoloWorkLite
	}
}
