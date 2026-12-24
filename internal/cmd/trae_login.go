package cmd

import (
	"context"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// DoTraeLogin saves the credential after the user pastes the loopback callback.
func DoTraeLogin(cfg *config.Config, options *LoginOptions) error {
	if options == nil {
		options = &LoginOptions{}
	}
	prompt := options.Prompt
	if prompt == nil {
		prompt = defaultProjectPrompt()
	}
	_, saved, err := newAuthManager().Login(context.Background(), "trae", cfg, &sdkAuth.LoginOptions{
		NoBrowser: options.NoBrowser, ProxyURL: options.ProxyURL, Prompt: prompt,
	})
	if err != nil {
		return fmt.Errorf("TRAE authentication failed: %w", err)
	}
	if saved != "" {
		fmt.Printf("Authentication saved to %s\n", saved)
	}
	return nil
}
