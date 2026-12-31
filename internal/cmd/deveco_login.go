package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// DoDevEcoLogin reads headless credentials from a file, never from argv.
func DoDevEcoLogin(cfg *config.Config, options *LoginOptions, jwtFile string) error {
	if options == nil {
		options = &LoginOptions{}
	}
	opts := &sdkAuth.LoginOptions{
		NoBrowser: options.NoBrowser, CallbackPort: options.CallbackPort, ProxyURL: options.ProxyURL,
	}
	if jwtFile != "" {
		raw, err := os.ReadFile(jwtFile)
		if err != nil {
			return errors.New("could not read the DevEco JWT file")
		}
		opts.Metadata = map[string]string{"jwt": string(raw)}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	_, saved, err := newAuthManager().Login(ctx, constant.DevEco, cfg, opts)
	if err != nil {
		return fmt.Errorf("DevEco authentication failed: %w", err)
	}
	if saved != "" {
		fmt.Printf("Authentication saved to %s\n", saved)
	}
	return nil
}
