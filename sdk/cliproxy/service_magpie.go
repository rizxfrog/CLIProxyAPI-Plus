package cliproxy

import "github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"

// MagpieAccounts operates only on live, locally approved plugin accounts.
// SDK callers supply a trusted principal for each interactive session, never
// a client-selected value. Use RefreshPluginModels to synchronize catalogs.
type MagpieAccounts = magpie.Accounts
type MagpieLoginInput = magpie.LoginInput
type MagpieLoginAnswer = magpie.LoginAnswer
type MagpieLoginStatus = magpie.LoginStatus
type MagpieLoginMethod = magpie.LoginMethod
type MagpieLoginMethods = magpie.MethodList
type MagpieLoginPrompt = magpie.LoginPrompt
type MagpieLoginOption = magpie.LoginOption
type MagpieImportResult = magpie.ImportResult

func (s *Service) MagpieAccounts() *MagpieAccounts {
	if s == nil {
		return nil
	}
	return magpie.NewAccounts(s.pluginHost, s.coreManager)
}

// MagpieAccountErrorCode returns a stable, non-secret error category.
func MagpieAccountErrorCode(err error) string { return magpie.ErrorCode(err) }
