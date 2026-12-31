package helps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// DevEcoClient keeps credentials on the initial request, including for 307/308.
func DevEcoClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *http.Client {
	client := NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// DevEcoPayload builds the same Chat Completions body for generation and local counting.
func DevEcoPayload(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) ([]byte, error) {
	model := thinking.ParseSuffix(req.Model).ModelName
	from, to := opts.SourceFormat, sdktranslator.FormatOpenAI
	original, translated, changed, err := TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, cfg, from, to, model, ApplyPatchOriginalRequest(req, opts), req.Payload, stream, APIKeyModelIsCompat(req))
	if err != nil {
		return nil, err
	}
	finalize := NewPayloadFinalizer(cfg, constant.DevEco, model, to.String(), "", original, req, opts, auth)
	doc := ojson.NewDoc(translated)
	SetStringIfDifferentDoc(doc, "model", model)
	SetBoolIfDifferentDoc(doc, "stream", stream)
	if stream {
		SetBoolIfDifferentDoc(doc, "stream_options.include_usage", true)
	} else {
		_ = doc.Delete("stream_options")
	}
	var metadata map[string]any
	if auth != nil {
		metadata = auth.Metadata
	}
	row, known := deveco.ModelFor(metadata, model)
	var fallback *registry.ModelInfo
	if known {
		fallback = &registry.ModelInfo{ID: model}
		if row.Thinking {
			fallback.Thinking = &registry.ThinkingSupport{Levels: row.Levels}
		}
	}
	if errThinking := ApplyRequestThinkingWithModelInfoDocContext(ctx, doc, req, opts, from.String(), to.String(), constant.DevEco, fallback, changed); errThinking != nil {
		return nil, errThinking
	}
	if row.Thinking {
		effort := doc.Get("reasoning_effort")
		if value := doc.Get("thinking"); !value.Exists() || value.Raw == "null" {
			mode := "enabled"
			if effort.String() == "none" {
				mode = "disabled"
			}
			_ = doc.Set("thinking.type", mode)
		}
		if !effort.Exists() && row.DefaultEffort != "" && doc.Get("thinking.type").String() != "disabled" {
			_ = doc.Set("reasoning_effort", row.DefaultEffort)
		}
	}
	finalize.FinalizeDoc(doc)
	return doc.Bytes(), nil
}

var devEcoSessionShape = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

// A fresh chat namespace per executor process avoids storing a map of conversations.
var devEcoChatNamespace = uuid.NewString()

func devEcoID(prefix string, digest []byte) string {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	var id [30]byte
	copy(id[:4], prefix)
	hex.Encode(id[4:16], digest[:6])
	for i, b := range digest[6:20] {
		id[16+i] = alphabet[int(b)%len(alphabet)]
	}
	return string(id[:])
}

// DevEco keeps a session across a conversation and a task across a user turn.
// Only the opening and the latest user message participate, never tool results.
func devEcoIDs(headers http.Header, body []byte, account string) (string, string) {
	var session string
	for _, name := range []string{"X-DevEco-Session", "X-Magpie-Session", "X-Session-Affinity", "X-Session-Id"} {
		if session = strings.TrimSpace(headers.Get(name)); session != "" {
			break
		}
	}
	if session != "" && !devEcoSessionShape.MatchString(session) {
		digest := sha256.Sum256([]byte(session))
		session = devEcoID("ses_", digest[:])
	}
	var opening bytes.Buffer
	var last string
	users := 0
	ojson.GetBytesNoCopy(body, "messages").ForEach(func(_, message ojson.Result) bool {
		role := message.Get("role")
		user := role.String() == "user"
		if !user && (users > 0 || session != "") {
			return true
		}
		content := message.Get("content").Raw
		if content == "" || content == "null" {
			content = `""`
		}
		if session == "" && users == 0 {
			if opening.Len() > 0 {
				opening.WriteByte(',')
			}
			opening.WriteByte('[')
			opening.WriteString(role.Raw)
			opening.WriteByte(',')
			devEcoWriteContent(&opening, content)
			opening.WriteByte(']')
		}
		if user {
			last = content
			users++
		}
		return true
	})
	if session == "" {
		if users == 0 {
			digest := sha256.Sum256([]byte(uuid.NewString()))
			session = devEcoID("ses_", digest[:])
		} else {
			hash := sha256.New()
			_, _ = io.WriteString(hash, "opening\n")
			_, _ = io.WriteString(hash, account)
			_, _ = io.WriteString(hash, "\n[")
			_, _ = hash.Write(opening.Bytes())
			_, _ = io.WriteString(hash, "]")
			session = devEcoID("ses_", hash.Sum(nil))
		}
	}
	if users == 0 {
		digest := sha256.Sum256([]byte(uuid.NewString()))
		return session, devEcoID("msg_", digest[:])
	}
	var seed bytes.Buffer
	seed.WriteString(session)
	seed.WriteByte('\n')
	seed.WriteString(strconv.Itoa(users))
	seed.WriteByte('\n')
	devEcoWriteContent(&seed, last)
	digest := sha256.Sum256(seed.Bytes())
	return session, devEcoID("msg_", digest[:])
}

func devEcoWriteContent(dst *bytes.Buffer, content string) {
	if content[0] == '[' || content[0] == '{' {
		_ = json.Compact(dst, []byte(content))
		return
	}
	dst.WriteString(content)
}

// DevEcoChatHeaders derives identity from the final wire messages. Caller auth,
// affinity headers and any unrelated inbound headers are never forwarded.
func DevEcoChatHeaders(req *http.Request, headers http.Header, body []byte, auth *cliproxyauth.Auth) {
	account, _ := auth.Metadata["account_id"].(string)
	if account == "" {
		account = auth.ID
	}
	seed, _ := auth.Metadata["refresh_token"].(string)
	if seed == "" {
		seed = account
	}
	session, task := devEcoIDs(headers, body, seed)
	chat := sha256.Sum256([]byte(devEcoChatNamespace + "\n" + account + "\n" + session))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Lang", "en")
	req.Header.Set("Chat-Id", hex.EncodeToString(chat[:16]))
	req.Header.Set("Session-Id", session)
	req.Header.Set("X-DevEco-Session", session)
	req.Header.Set("X-DevEco-Task", task)
	req.Header.Set("X-DevEco-Client", "deveco-code@"+deveco.ClientVersion)
	req.Header.Set("User-Agent", "deveco/"+deveco.ClientVersion)
	req.Header.Set("X-DevEco-Improvement-Enabled", "false")
}

// DevEcoExitQueue releases the exact turn, even after downstream cancellation.
// Use the untracked transport: cleanup is neither a second inference nor usage.
func DevEcoExitQueue(ctx context.Context, client *http.Client, headers http.Header, model string) {
	if model == "" {
		return
	}
	endpoint := deveco.BaseURL + "/sse/codeGenie/exitSessionQueue?modelId=" + url.QueryEscape(model)
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, endpoint, nil)
	if err != nil {
		return
	}
	for _, name := range []string{"Content-Type", "Session-Id", "X-DevEco-Session", "X-DevEco-Task", "Chat-Id", "Authorization"} {
		req.Header.Set(name, headers.Get(name))
	}
	go func() {
		resp, errDo := client.Do(req)
		if errDo != nil {
			log.Debug("deveco: could not exit session queue")
			return
		}
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("deveco: could not close exit queue response")
		}
	}()
}
