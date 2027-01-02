package trae

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

func validCheckinDevice(id string) bool {
	return len(id) >= 8 && len(id) <= 20 && strings.Trim(id, "0123456789") == ""
}

// Only use a profile when its readable account ID and single device agree.
// Protected sign-ins are skipped; never use the desktop client's token.
func desktopCheckinDevice(uid string) string {
	if uid == "" {
		return ""
	}
	root, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	for _, profile := range []string{"Trae CN", "TRAE SOLO CN", "trae-cn"} {
		if profile == "trae-cn" && runtime.GOOS == "darwin" {
			continue
		}
		path := filepath.Join(root, profile, "User", "globalStorage", "storage.json")
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 16<<20 {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if id := profileDevice(data, uid); id != "" {
			return id
		}
	}
	return ""
}

func profileDevice(data []byte, uid string) string {
	const prefix = "iCubeAuthInfo://icube-dc:"
	if !ojson.ValidBytes(data) {
		return ""
	}
	root := ojson.ParseBytes(data)
	var device, owner string
	var devices, accounts int
	root.ForEach(func(key, value ojson.Result) bool {
		switch {
		case strings.HasPrefix(key.String(), prefix):
			devices++
			device = strings.TrimPrefix(key.String(), prefix)
		case key.String() == "iCubeAuthInfo://icube.cloudide":
			accounts++
			if value.Type == ojson.String && ojson.Valid(value.String()) {
				value = ojson.Parse(value.String())
			}
			if value.IsObject() {
				owner = value.Get("userId").String()
			}
		}
		return devices <= 1 && accounts <= 1
	})
	if uid == "" || owner != uid || accounts != 1 || devices != 1 || !validCheckinDevice(device) {
		return ""
	}
	return strings.Clone(device)
}

func checkinPlatform() (string, string) {
	switch runtime.GOOS {
	case "darwin":
		return "mac", "macOS"
	case "windows":
		return "windows", "Windows"
	default:
		return runtime.GOOS, runtime.GOOS
	}
}
