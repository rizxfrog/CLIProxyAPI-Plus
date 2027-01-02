package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/managementv8"
	apimiddleware "github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// registerManagementV8Routes registers the built-in management API.
// Configuration paths mirror the v8 YAML tree; operational routes use its groups.
func (s *Server) registerManagementV8Routes() {
	const prefix = "/v8/management"
	antiBot := apimiddleware.ManagementAntiBotMiddleware(s.cfg.RemoteManagement.AntiBot, nil)
	s.engine.GET(prefix+"/oauth/callback", s.managementAvailabilityMiddleware(), antiBot, s.mgmt.GetOAuthCallbackV8)
	s.engine.POST(prefix+"/oauth/callback", s.managementAvailabilityMiddleware(), antiBot, s.mgmt.PostOAuthCallbackV8)

	v8 := s.engine.Group(prefix)
	v8.Use(s.managementAvailabilityMiddleware(), antiBot, s.mgmt.Middleware(), func(c *gin.Context) {
		c.Set(management.ConfigV8ContextKey, true)
	})
	v8.GET("/config", s.mgmt.ConfigV8)
	v8.PUT("/config", s.mgmt.ConfigV8)
	v8.PATCH("/config", s.mgmt.ConfigV8)
	v8.GET("/config.yaml", s.mgmt.ConfigV8)
	v8.PUT("/config.yaml", s.mgmt.ConfigV8)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		v8.Handle(method, "/config/*path", s.mgmt.ConfigV8)
	}

	v8.GET("/automation/checkin/providers", s.mgmt.GetAutoCheckinProviders)
	v8.GET("/automation/checkin/status", s.mgmt.GetAutoCheckinStatus)

	// Operator-authored scheduled HTTP requests.
	v8.GET("/automation/schedule/status", s.mgmt.GetScheduleStatus)
	v8.GET("/automation/schedule/groups", s.mgmt.ListScheduleGroups)
	v8.POST("/automation/schedule/groups", s.mgmt.CreateScheduleGroup)
	v8.POST("/automation/schedule/parse-curl", s.mgmt.ParseScheduleCurl)
	v8.GET("/automation/schedule/groups/:id", s.mgmt.GetScheduleGroup)
	v8.PUT("/automation/schedule/groups/:id", s.mgmt.PutScheduleGroup)
	v8.DELETE("/automation/schedule/groups/:id", s.mgmt.DeleteScheduleGroup)
	v8.POST("/automation/schedule/groups/:id/tasks", s.mgmt.AddScheduleTasks)
	v8.PUT("/automation/schedule/groups/:id/tasks/:task", s.mgmt.PutScheduleTask)
	v8.DELETE("/automation/schedule/groups/:id/tasks/:task", s.mgmt.DeleteScheduleTask)
	v8.POST("/automation/schedule/groups/:id/tasks/:task/run", s.mgmt.RunScheduleTask)

	v8.GET("/server/server-id", s.mgmt.GetServerID)
	v8.GET("/server/latest-version", s.mgmt.GetLatestVersion)
	v8.POST("/requests/api-call", s.mgmt.APICall)
	v8.POST("/routing/cooldown/reset", s.mgmt.ResetQuota)
	mgmtV8 := s.mgmtV8
	if mgmtV8 == nil {
		var authMgr *coreauth.Manager
		if s.handlers != nil {
			authMgr = s.handlers.AuthManager
		}
		mgmtV8 = managementv8.NewHandler(authMgr)
	}
	v8.DELETE("/routing/session-affinity", mgmtV8.DeleteSessionAffinity)
	v8.GET("/routing/model-definitions/:channel", s.mgmt.GetStaticModelDefinitions)
	v8.POST("/routing/model-definitions/refresh", s.mgmt.RefreshModelDefinitions)
	v8.POST("/models/refresh", s.mgmt.RefreshModelDefinitions)

	// Provider model management.
	v8.GET("/provider-models", s.mgmt.GetProviderModels)
	v8.GET("/provider-models/:provider", s.mgmt.GetProviderModel)
	v8.PUT("/provider-models/:provider", s.mgmt.PutProviderModel)
	v8.DELETE("/provider-models/:provider", s.mgmt.DeleteProviderModel)

	// Per-provider quota reads and account operations.
	v8.GET("/floatboat-quota", s.mgmt.GetFloatboatQuota)
	v8.GET("/xiaohuanxiong-quota", s.mgmt.GetXiaohuanxiongQuota)
	v8.GET("/lobsterai-server-quota", s.mgmt.GetLobsteraiServerQuota)
	v8.GET("/loomy-quota", s.mgmt.GetLoomyQuota)
	v8.POST("/loomy-web-session", s.mgmt.PostLoomyWebSession)
	v8.POST("/loomy-checkin", s.mgmt.PostLoomyCheckIn)
	v8.GET("/airjelly-quota", s.mgmt.GetAirJellyQuota)
	v8.GET("/codearts-quota", s.mgmt.GetCodeArtsQuota)
	v8.GET("/deveco-quota", s.mgmt.GetDevEcoQuota)
	v8.GET("/qoder-cn-quota", s.mgmt.GetQoderCNQuota)
	v8.GET("/qoder-ai-quota", s.mgmt.GetQoderCNQuota)
	v8.GET("/minimax-quota", s.mgmt.GetMinimaxQuota)
	v8.GET("/dumate-quota", s.mgmt.GetDumateQuota)

	v8.GET("/observability/logs", s.mgmt.GetLogs)
	v8.DELETE("/observability/logs", s.mgmt.DeleteLogs)
	v8.GET("/observability/logs/errors", s.mgmt.GetRequestErrorLogs)
	v8.GET("/observability/logs/errors/:name", s.mgmt.DownloadRequestErrorLog)
	v8.GET("/observability/logs/requests/:id", s.mgmt.GetRequestLogByID)
	v8.GET("/observability/usage/api-keys", s.mgmt.GetAPIKeyUsage)
	v8.GET("/observability/usage/queue", s.mgmt.GetUsageQueue)
	v8.GET("/observability/requests/in-flight", s.mgmt.GetInFlightRequests)

	v8.GET("/credentials", s.mgmt.ListAuthFiles)
	v8.POST("/credentials", s.mgmt.UploadAuthFileV8)
	v8.DELETE("/credentials", s.mgmt.DeleteAuthFileV8)
	v8.GET("/credentials/models", s.mgmt.GetAuthFileModels)
	v8.GET("/credentials/download", s.mgmt.DownloadAuthFile)
	v8.PATCH("/credentials/status", s.mgmt.PatchAuthFileStatus)
	v8.PATCH("/credentials/fields", s.mgmt.PatchAuthFileFields)
	v8.POST("/credentials/refresh", s.mgmt.RefreshAuthFiles)
	v8.POST("/credentials/verify", s.mgmt.VerifyAuthFileV8)
	v8.POST("/oauth/import", s.mgmt.ImportOAuthV8)
	v8.GET("/oauth/auth-url", s.mgmt.StartOAuthV8)
	v8.POST("/oauth/auth-url", s.mgmt.StartOAuthV8)
	v8.POST("/oauth/siwc/bind", s.mgmt.StartSIWCBind)
	v8.GET("/oauth/siwc/status", s.mgmt.GetSIWCStatus)
	v8.GET("/credentials/siwc/status", s.mgmt.GetSIWCStatus)
	v8.GET("/oauth/status", s.mgmt.GetAuthStatus)
	v8.DELETE("/oauth/session", s.mgmt.CancelAuthSession)
	// Provider-specific loopback and deep-link callbacks pasted into the panel.
	v8.POST("/trae-auth-callback", s.mgmt.PostTraeAuthCallback)
	v8.POST("/cline-auth-callback", s.mgmt.PostClineAuthCallback)
	v8.POST("/xiaohuanxiong-auth-callback", s.mgmt.PostXiaohuanxiongAuthCallback)
	v8.POST("/codearts-auth-callback", s.mgmt.PostCodeArtsAuthCallback)
	v8.POST("/floatboat-auth-callback", s.mgmt.PostFloatboatAuthCallback)
	v8.POST("/lobsterai-server-auth-callback", s.mgmt.PostLobsteraiServerAuthCallback)

	// Web-session login persists a credential like any other acquisition flow, so
	// it belongs to the same authenticated v8 surface the panel calls.
	v8.POST("/web-login/qwen-web", s.mgmt.LoginQwenWeb)
	// Loomy uses SMS, validated session imports or a server-polled WeChat QR.
	v8.POST("/loomy-sms-code", s.mgmt.RequestLoomySMSCode)
	v8.POST("/loomy-login", s.mgmt.PostLoomyLogin)
	v8.POST("/loomy-import", s.mgmt.PostLoomyImport)
	v8.POST("/loomy-wechat", s.mgmt.LoomyWeChatHandler())
	v8.POST("/deveco-login", s.mgmt.PostDevEcoLogin)
	v8.POST("/airjelly/oauth/start", s.mgmt.StartAirJellyOAuth)
	v8.POST("/airjelly/oauth/complete", s.mgmt.CompleteAirJellyOAuth)
	v8.POST("/airjelly/login", s.mgmt.LoginAirJellyPassword)
	v8.POST("/airjelly/signup", s.mgmt.SignUpAirJelly)
	v8.POST("/airjelly/signup/verify", s.mgmt.VerifyAirJellySignUp)
	v8.POST("/airjelly/signup/resend", s.mgmt.ResendAirJellySignUpCode)

	v8.GET("/plugin-runtimes", s.mgmt.ListPluginRuntimes)
	v8.GET("/magpie-store/catalog", s.mgmt.GetMagpieCatalog)
	v8.PUT("/magpie-store/runtime", s.mgmt.SetMagpieRuntime)
	v8.PUT("/magpie-store/updates", s.mgmt.SetMagpieUpdates)
	v8.PUT("/magpie-store/sources/:id", s.mgmt.SetMagpieSource)
	v8.POST("/magpie-store/plans", s.mgmt.PreviewMagpieInstallation)
	v8.POST("/magpie-store/plans/:id/apply", s.mgmt.ApplyMagpieInstallation)
	v8.GET("/magpie-store/installations", s.mgmt.ListMagpieInstallations)
	v8.DELETE("/magpie-store/installations/:id", s.mgmt.RemoveMagpieInstallation)
	v8.GET("/plugins", s.mgmt.ListPlugins)
	v8.DELETE("/plugins/:id", s.mgmt.DeletePlugin)
	v8.GET("/plugins/store", s.mgmt.ListPluginStore)
	v8.POST("/plugins/store/:id/install", s.mgmt.InstallPluginFromStore)
	v8.GET("/plugins/:id/quota", s.mgmt.GetPluginQuota)
	v8.POST("/plugins/:id/quota", s.mgmt.FetchPluginQuota)
	v8.DELETE("/plugins/:id/quota", s.mgmt.ResetPluginQuota)
	v8.POST("/plugins/:id/models/refresh", s.mgmt.RefreshPluginModels)
	v8.GET("/plugins/:id/login-methods", s.mgmt.MagpieLoginMethods)
	v8.POST("/plugins/:id/login-sessions", s.mgmt.StartMagpieLogin)
	v8.GET("/plugins/:id/login-sessions/:state", s.mgmt.GetMagpieLogin)
	v8.POST("/plugins/:id/login-sessions/:state/continue", s.mgmt.ContinueMagpieLogin)
	v8.DELETE("/plugins/:id/login-sessions/:state", s.mgmt.CancelMagpieLogin)
	v8.POST("/plugins/:id/import", s.mgmt.ImportMagpieAccounts)
	v8.GET("/plugins/:id/accounts/:authID/models", s.mgmt.MagpieAccountModels)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead} {
		v8.Handle(method, "/plugin-routes/:id/*subpath", s.mgmt.InvokePluginManagementRoute)
	}
}
