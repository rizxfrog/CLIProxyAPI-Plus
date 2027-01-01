package helps

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

var loomyNonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}

func loomyPublicIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && ip.As16()[0]&0xe0 != 0x20) {
		return false
	}
	for _, block := range loomyNonPublic {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

// LoomyVideoDownload follows exactly one Location with a fresh, unauthenticated
// request. Pin external hosts to a validated IP even through CONNECT proxies;
// keep the original Host and TLS server name for signed CDN URLs.
func LoomyVideoDownload(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, base *url.URL, location string) (*http.Response, error) {
	invalid := errors.New("unsafe Loomy video download location")
	target, err := base.Parse(location)
	if err != nil || strings.TrimSpace(location) == "" || target.User != nil || target.Hostname() == "" || target.Opaque != "" {
		return nil, invalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, invalid
	}
	client := NewProxyAwareHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if target.Scheme != base.Scheme || !strings.EqualFold(target.Host, base.Host) {
		host := strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")
		if target.Scheme != "https" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.Contains(host, "%") {
			return nil, invalid
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, invalid
		}
		for i, ip := range ips {
			ips[i] = ip.Unmap()
			if !loomyPublicIP(ips[i]) {
				return nil, invalid
			}
		}
		transport := client.Transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		original, ok := transport.(*http.Transport)
		if !ok {
			return nil, invalid
		}
		tr := original.Clone()
		tr.DisableKeepAlives = true
		tr.TLSClientConfig = &tls.Config{ServerName: host}
		client.Transport = tr
		port := target.Port()
		if port == "" {
			port = "443"
		}
		req.URL.Host = net.JoinHostPort(ips[0].String(), port)
	}
	return client.Do(req)
}
