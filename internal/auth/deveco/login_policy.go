package deveco

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// DevEco Code's policy also covers aliases and territories outside Europe/.
func restrictedZone(zone string) bool {
	switch zone {
	case "Atlantic/Azores", "Atlantic/Canary", "Atlantic/Faroe", "Atlantic/Faeroe", "Atlantic/Madeira", "Atlantic/Reykjavik",
		"Arctic/Longyearbyen", "Atlantic/Jan_Mayen", "Africa/Ceuta", "Asia/Nicosia", "Asia/Famagusta", "America/Cayenne",
		"America/Guadeloupe", "America/Marigot", "America/Martinique", "America/Miquelon", "America/St_Barthelemy",
		"Indian/Kerguelen", "Indian/Mayotte", "Indian/Reunion", "Pacific/Gambier", "Pacific/Marquesas", "Pacific/Noumea",
		"Pacific/Tahiti", "Pacific/Wallis", "Antarctica/DumontDUrville", "America/Danmarkshavn", "America/Nuuk",
		"America/Godthab", "America/Scoresbysund", "America/Thule", "America/Aruba", "America/Curacao", "America/Kralendijk",
		"America/Lower_Princes", "America/Anguilla", "America/Cayman", "America/Grand_Turk", "America/Montserrat",
		"America/Tortola", "Atlantic/Bermuda", "Atlantic/South_Georgia", "Atlantic/Stanley", "Atlantic/St_Helena",
		"Indian/Chagos", "Pacific/Pitcairn", "Antarctica/Rothera", "Antarctica/Troll", "Asia/Yerevan", "Asia/Baku",
		"Asia/Tbilisi", "Asia/Almaty", "Asia/Aqtau", "Asia/Aqtobe", "Asia/Atyrau", "Asia/Oral", "Asia/Qostanay",
		"Asia/Qyzylorda", "Asia/Anadyr", "Asia/Barnaul", "Asia/Chita", "Asia/Irkutsk", "Asia/Kamchatka", "Asia/Khandyga",
		"Asia/Krasnoyarsk", "Asia/Magadan", "Asia/Novokuznetsk", "Asia/Novosibirsk", "Asia/Omsk", "Asia/Sakhalin",
		"Asia/Srednekolymsk", "Asia/Tomsk", "Asia/Ust-Nera", "Asia/Vladivostok", "Asia/Yakutsk", "Asia/Yekaterinburg",
		"CET", "EET", "WET", "MET", "GB", "GB-Eire", "Eire", "Iceland", "Poland", "Portugal", "Turkey", "Asia/Istanbul", "W-SU":
		return true
	}
	return strings.HasPrefix(zone, "Europe/")
}

// Go often names the system location simply "Local". Recover its IANA name
// rather than guessing a country from an offset shared by multiple regions.
var systemZone = sync.OnceValue(func() string {
	if target, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if _, name, found := strings.Cut(target, "/zoneinfo/"); found {
			return name
		}
	}
	data, _ := os.ReadFile("/etc/timezone")
	return strings.TrimSpace(string(data))
})

func CheckRegion() error {
	zone := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if zone == "" {
		zone = time.Local.String()
		if zone == "Local" {
			zone = systemZone()
		}
	}
	if _, name, found := strings.Cut(zone, "/zoneinfo/"); found {
		zone = name
	}
	if restrictedZone(zone) {
		return &authError{http.StatusUnavailableForLegalReasons, "DevEco Code is unavailable from a European time zone", false}
	}
	return nil
}

// Only the vendor client records consent. Studio accepts the agreement itself
// and keeps DevEco Code data under its versioned system cache instead.
func agreementsAccepted() bool {
	home, _ := os.UserHomeDir()
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" && home != "" {
		state = filepath.Join(home, ".local", "state")
	}
	if state != "" {
		data, err := os.ReadFile(filepath.Join(state, "deveco", "product-agreement.json"))
		if err == nil && ojson.ValidBytes(data) && ojson.GetBytes(data, "version").Str == "1" {
			return true
		}
	}
	cache, err := os.UserCacheDir()
	if runtime.GOOS == "windows" && os.Getenv("LOCALAPPDATA") == "" && home != "" {
		cache = filepath.Join(home, "AppData", "Local")
	} else if err != nil {
		return false
	}
	root := filepath.Join(cache, "Huawei")
	studios, _ := os.ReadDir(root)
	for _, studio := range studios {
		if strings.HasPrefix(strings.ToLower(studio.Name()), "devecostudio") {
			entries, err := os.ReadDir(filepath.Join(root, studio.Name(), "deveco-code", "v1"))
			if err == nil && len(entries) > 0 {
				return true
			}
		}
	}
	return false
}
