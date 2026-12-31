package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestDevEcoCLIRefusesEmptyJWTFileWithoutBrowserFallback(t *testing.T) {
	file := filepath.Join(t.TempDir(), "JWT.json")
	if err := os.WriteFile(file, []byte(`{"jwtToken":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AuthDir: t.TempDir()}
	err := DoDevEcoLogin(cfg, &LoginOptions{NoBrowser: true, CallbackPort: 1}, file)
	if !errors.Is(err, deveco.ErrInvalidJWT) {
		t.Fatalf("invalid JWT file did not fail headless login: %v", err)
	}
}
