package app

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
)

// Config contains deployment identity only. Tool and client policy lives in Nextcloud.
type Config struct {
	Identity    identity.Config
	AppAPI      appapi.Config
	ListenAddr  string
	ResourceURL string
}

func LoadConfig(get func(string) string) (Config, error) {
	base := strings.TrimSuffix(strings.TrimSuffix(get("NEXTCLOUD_URL"), "/"), "/index.php")
	appID := cmp.Or(get("APP_ID"), "nc_mcp")
	deployment := appapi.Config{
		BaseURL: base, AppID: appID,
		AppVersion: cmp.Or(get("APP_VERSION"), appinfo.Version()), AppSecret: get("APP_SECRET"),
	}
	if deployment.AppSecret == "" {
		return Config{}, errors.New("APP_SECRET is required")
	}
	// Reuse AppAPI's path and identity validation before deriving public URLs.
	next, err := appapi.New(deployment, nil)
	if err != nil {
		return Config{}, errors.New("invalid Nextcloud ExApp deployment identity")
	}
	base = next.BaseURL()
	deployment.BaseURL = base
	resource := get("NCMCP_RESOURCE_URL")
	if resource == "" {
		// Managed HaRP deployments expose ExApps under this public prefix. Only
		// trusted deployment configuration determines the OAuth resource; Host
		// and forwarded request headers must never influence its identity.
		resource = base + "/exapps/" + appID + "/mcp"
	}
	u, err := url.Parse(resource)
	if err != nil || !validURL(u) || !strings.HasSuffix(u.Path, "/mcp") || u.RawPath != "" {
		return Config{}, errors.New("NCMCP_RESOURCE_URL must be an absolute HTTPS URL ending in /mcp without a trailing slash")
	}
	metadata := *u
	metadata.Path = strings.TrimSuffix(metadata.Path, "/mcp") + "/oauth-protected-resource"
	port, err := strconv.Atoi(cmp.Or(get("APP_PORT"), "8080"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, errors.New("APP_PORT must be a port number")
	}
	host := cmp.Or(get("APP_HOST"), "0.0.0.0")
	if host != "localhost" && net.ParseIP(host) == nil {
		return Config{}, errors.New("APP_HOST must be a bind IP address or localhost")
	}
	scopes, err := names(cmp.Or(get("NCMCP_REQUIRED_SCOPES"), "openid"))
	if err != nil {
		return Config{}, errors.New("invalid NCMCP_REQUIRED_SCOPES")
	}
	cfg := Config{
		Identity: identity.Config{
			Issuer:       cmp.Or(get("NCMCP_OIDC_ISSUER"), base),
			DiscoveryURL: cmp.Or(get("NCMCP_OIDC_DISCOVERY_URL"), base+"/index.php/apps/oidc/openid-configuration"),
			Audience:     resource, MetadataURL: metadata.String(),
			RequiredScopes: scopes,
		},
		AppAPI:     deployment,
		ListenAddr: net.JoinHostPort(host, strconv.Itoa(port)), ResourceURL: resource,
	}
	for _, v := range []struct{ name, value string }{
		{"NEXTCLOUD_URL", base}, {"NCMCP_OIDC_ISSUER", cfg.Identity.Issuer},
		{"NCMCP_OIDC_DISCOVERY_URL", cfg.Identity.DiscoveryURL},
	} {
		target, e := url.Parse(v.value)
		if e != nil || !validURL(target) {
			return Config{}, fmt.Errorf("%s must be an HTTPS URL (HTTP allowed only on loopback)", v.name)
		}
	}
	return cfg, nil
}

func validURL(u *url.URL) bool {
	if u == nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
}

func names(value string) ([]string, error) {
	out := []string{}
	if value == "" {
		return out, nil
	}
	seen := map[string]bool{}
	for _, part := range strings.Split(value, ",") {
		name := strings.TrimSpace(part)
		if name == "" || len(name) > 256 || strings.ContainsAny(name, " \t\r\n\"\\") || seen[name] {
			return nil, errors.New("empty, invalid or duplicate entry")
		}
		out = append(out, name)
		seen[name] = true
	}
	return out, nil
}
