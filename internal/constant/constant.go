// Package constant defines provider name constants used throughout the CLI Proxy API.
// These constants identify different AI service providers and their variants,
// ensuring consistent naming across the application.
package constant

const (
	// Gemini represents the Google Gemini provider identifier.
	Gemini = "gemini"

	// GeminiInteractions represents the native Google Interactions API provider identifier.
	GeminiInteractions = "gemini-interactions"

	// Codex represents the OpenAI Codex provider identifier.
	Codex = "codex"

	// Claude represents the Anthropic Claude provider identifier.
	Claude = "claude"

	// OpenAI represents the OpenAI provider identifier.
	OpenAI = "openai"

	// OpenaiResponse represents the OpenAI response format identifier.
	OpenaiResponse = "openai-response"

	// Antigravity represents the Antigravity response format identifier.
	Antigravity = "antigravity"

	// CodeBuddyCN represents the CodeBuddy CN (Tencent) provider identifier.
	CodeBuddyCN = "codebuddy-cn"

	// CodeBuddyAI represents the CodeBuddy AI (international) provider identifier.
	CodeBuddyAI = "codebuddy-ai"

	// Minimax represents the MiniMax Code international managed-account provider
	// identifier. It authenticates with an OAuth 2.0 device-code grant against
	// account.minimax.io and speaks Anthropic Messages to the managed agent
	// backend at agent.minimax.io.
	Minimax = "minimax"

	// MinimaxCN represents the MiniMax Code mainland-China managed-account
	// provider identifier (account.minimax.cn / agent.minimax.cn).
	MinimaxCN = "minimax-cn"

	// DevEco represents Huawei DevEco Studio CodeGenie, not CodeArts.
	DevEco = "deveco"

	// DeepSeekWeb represents the DeepSeek authenticated web-session provider identifier.
	DeepSeekWeb = "deepseek-web"

	// Trae represents the TRAE SOLO CN desktop client provider identifier.
	Trae = "trae"

	// Cline represents the Cline (cline.bot) provider identifier. Cline's
	// OpenAI-compatible API (api.cline.bot) is authenticated with a WorkOS OAuth
	// token and only implements streaming chat completions.
	Cline = "cline"

	// Interactions represents the Google Interactions API format identifier.
	Interactions = "interactions"

	// Xiaohuanxiong represents the SenseTime Xiaohuanxiong (Raccoon) office
	// assistant provider identifier. It authenticates with the desktop-app
	// OAuth authorization-code flow against xiaohuanxiong.com.
	Xiaohuanxiong = "xiaohuanxiong"

	// CodeArts represents the Huawei Cloud CodeArts (CodeArts Work desktop
	// client) provider identifier. It authenticates with an OAuth2 + PKCE +
	// DPoP flow against Huawei Cloud STS, which returns a temporary AK/SK
	// credential triple used to sign every subsequent request.
	CodeArts = "codearts"

	// QoderCN represents the Qoder CN (qoder.cn / qoder.com.cn) provider
	// identifier. It authenticates with a browser + PKCE device polling flow
	// (/device/selectAccounts followed by /api/v1/deviceToken/poll), then sends
	// COSY-signed inference requests to the Qoder agent gateway's
	// /algo/api/v2/service/pro/sse/agent_chat_generation endpoint.
	QoderCN = "qoder-cn"

	// QoderAI represents the Qoder AI (international: qoder.com / qoder.sh)
	// provider identifier. It shares the entire device-poll flow, COSY signature
	// and request envelope with Qoder CN; only the hosts and account system
	// differ.
	QoderAI = "qoder-ai"

	// Floatboat represents the FloatBoat (aoe.chat "Agent OS") managed-account
	// provider identifier. It logs in through the product web + aoe:// deep link
	// against floatboat.ai and speaks Anthropic Messages to the managed gateway
	// at newapi.aoe.chat.
	Floatboat = "floatboat"

	// LobsteraiServer represents the LobsterAI (NetEase/Youdao) managed-account
	// provider identifier. It signs in through a browser authorization-code flow
	// with a loopback callback against lobsterai-server.youdao.com and forwards
	// inference to that same origin's /api/proxy gateway, which accepts OpenAI
	// Chat Completions, OpenAI Responses and Anthropic Messages per model.
	LobsteraiServer = "lobsterai-server"

	// Loomy represents the iFlytek Loomy (讯飞 Loomy) managed-account provider
	// identifier. It signs in with a phone SMS code (or WeChat QR scan) against
	// the iFlytek CAccount service and speaks OpenAI Chat Completions to the
	// business gateway at loomyad.xunfei.cn. Its session has no refresh
	// counterpart; refresh only probes liveness.
	Loomy = "loomy"

	// AirJelly uses a Supabase session and a signed OpenAI-style gateway.
	AirJelly = "airjelly"

	// Dumate represents Baidu Dumate (百度搭子) desktop client provider
	// identifier. Dumate has no OAuth authorization server: the desktop app runs
	// a local Go backend (dumate-main-server) that authenticates with a
	// per-process in-app key plus the signed-in account id, and forwards OpenAI
	// Chat Completions to dumate-svc.baidu.com. Credentials are supplied by
	// uploading a credential JSON file exported from the running client, so this
	// provider has no login flow and no token refresh.
	Dumate = "dumate"
	// GoogleUltra represents the Google AI Ultra OAuth provider identifier.
	GoogleUltra = "google-ultra"
)
