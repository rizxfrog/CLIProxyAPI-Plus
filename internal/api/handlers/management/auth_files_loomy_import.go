package management

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"

	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

func loomyLoginClient(ctx context.Context, cfg *config.Config) *loomyauth.Client {
	return loomyauth.NewClient(cfg).WithHTTPClient(helps.NewProxyAwareHTTPClient(ctx, cfg, nil, loomyauth.DefaultHTTPTimeout))
}

type loomyCredential struct {
	token             loomyauth.TokenData
	webSession        string
	signedIn, expires time.Time
}

func (h *Handler) saveLoomyCredential(ctx context.Context, cfg *config.Config, entry loomyCredential) error {
	record := sdkauth.LoomySessionRecord(cfg, &entry.token, loomyauth.APIBase)
	record.FileName = loomyAuthFileName(&entry.token)
	// Only the signed account exchange supplies an authoritative user ID.
	// Keep session fingerprints in a separate namespace from verified users.
	if entry.token.UserID == "" {
		record.FileName = "loomy-import-" + strings.TrimPrefix(record.FileName, "loomy-")
	}
	record.ID = record.FileName
	if entry.webSession != "" {
		record.Metadata["web_session"] = entry.webSession
	}
	if !entry.signedIn.IsZero() {
		record.Metadata["timestamp"] = entry.signedIn.UnixMilli()
	}
	if !entry.expires.IsZero() {
		record.Metadata["expired"] = entry.expires.UTC().Format(time.RFC3339)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.persistLoomyLogin(ctx, record)
}

// PostLoomyImport validates each gateway session without claiming points. Never
// forward upstream descriptions, which can contain the submitted credentials.
func (h *Handler) PostLoomyImport(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var req struct {
		Input string `json:"input"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid Loomy import body"})
		return
	}
	rows := loomyImportRows(req.Input)
	if len(rows) == 0 || len(rows) > 100 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected a session or JSON containing 1 to 100 Loomy accounts"})
		return
	}
	type result struct {
		Index  int    `json:"index"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}
	ctx := c.Request.Context()
	cfg := h.configSnapshot()
	client := loomyLoginClient(ctx, cfg)
	results := make([]result, len(rows))
	imported := 0
	seen := make(map[string]bool, len(rows))
	for i, row := range rows {
		if ctx.Err() != nil {
			return
		}
		entry, problem := parseLoomyCredential(row)
		session := entry.token.Session
		if problem == "" && seen[session] {
			problem = "duplicate session"
		}
		if problem == "" {
			seen[session] = true
			if _, err := client.FetchModels(ctx, session); err != nil {
				problem = "Loomy session validation failed"
			} else if h.saveLoomyCredential(ctx, cfg, entry) != nil {
				problem = "could not save Loomy authentication"
			}
		}
		if problem != "" {
			results[i] = result{Index: i, Status: "error", Error: problem}
		} else {
			imported++
			results[i] = result{Index: i, Status: "ok"}
		}
	}
	c.JSON(http.StatusOK, gin.H{"imported": imported, "failed": len(rows) - imported, "results": results})
}

// Match Magpie's Loomy desktop, dsh-connect bundle and plugin-auth exports.
// In a multi-provider export, never submit another provider's credentials.
func loomyImportRows(input string) []any {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil
	}
	if !strings.ContainsRune(`[{"`, rune(input[0])) {
		return []any{map[string]any{"session": input}}
	}
	var doc any
	if err := json.Unmarshal([]byte(input), &doc); err != nil {
		return nil
	}
	for {
		switch node := doc.(type) {
		case []any:
			return node
		case map[string]any:
			if bundle, ok := node["bundle"]; ok && bundle != nil {
				doc = bundle
				continue
			}
			if rows, ok := node["accounts"].([]any); ok {
				return rows
			}
			if loomySessionField(node) != "" {
				return []any{node}
			}
			var keys []string
			for k := range node {
				if k == "loomy" || strings.HasPrefix(k, "loomy#") {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			rows := make([]any, len(keys))
			for i, k := range keys {
				rows[i] = node[k]
			}
			return rows
		default:
			return nil
		}
	}
}

func loomyString(row map[string]any, names ...string) string {
	for _, name := range names {
		if s, ok := row[name].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func loomySessionField(row map[string]any) string {
	return loomyString(row, "session", "access", "material", "token", "access_token", "accessToken")
}

func loomyImportTime(value any) time.Time {
	n, _ := value.(float64)
	if s, ok := value.(string); ok {
		s = strings.TrimSpace(s)
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
		n, _ = strconv.ParseFloat(s, 64)
	}
	if n < 1e11 {
		n *= 1000
	}
	if n > 0 && n < 253402300800000 {
		return time.UnixMilli(int64(math.Round(n)))
	}
	return time.Time{}
}

func loomyPhoneNumber(raw string) string {
	phone := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""), " ", "")
	phone = strings.TrimPrefix(phone, "+86")
	if len(phone) == 13 {
		phone = strings.TrimPrefix(phone, "86")
	}
	if len(phone) != 11 || phone[0] != '1' || phone[1] < '3' || strings.Trim(phone, "0123456789") != "" {
		return ""
	}
	return phone
}

func parseLoomyCredential(raw any) (loomyCredential, string) {
	row, _ := raw.(map[string]any)
	var entry loomyCredential
	session := loomySessionField(row)
	if session == "" || len(session) > 16384 || strings.IndexFunc(session, func(r rune) bool { return r < 33 || r > 126 || r == ';' }) >= 0 {
		return entry, "invalid or missing session"
	}
	entry.token.Session = session
	if web := loomyString(row, "webSession", "loomy_web_session", "web_session"); web != "" {
		entry.webSession = loomyauth.NormalizeWebSession(web)
		if entry.webSession == "" {
			return entry, "invalid web session"
		}
	}
	for _, name := range []string{"signedInAt", "loginAt", "updatedAt", "addedAt", "timestamp"} {
		if entry.signedIn = loomyImportTime(row[name]); !entry.signedIn.IsZero() {
			break
		}
	}
	entry.expires = loomyImportTime(row["expires"])
	if entry.expires.IsZero() {
		entry.expires = loomyImportTime(row["expired"])
	}
	if entry.expires.IsZero() && !entry.signedIn.IsZero() {
		entry.expires = loomyauth.SessionExpiry(entry.signedIn)
	}
	return entry, ""
}
