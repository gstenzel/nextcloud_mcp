// Package server provides bounded discovery of public Nextcloud capabilities.
package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

type input struct {
	App string `json:"app,omitempty" jsonschema:"Optional capabilities key such as mail, spreed or core. Omit for all capability groups."`
}
type output struct {
	Version      string         `json:"server_version"`
	Capabilities map[string]any `json:"capabilities"`
}

func Definitions() []tool.Definition {
	return []tool.Definition{tool.New(tool.Definition{Name: "nextcloud_capabilities", App: "Nextcloud", Description: "Read server version and app capability groups to identify supported API features. Does not grant access to disabled tools.", ReadOnly: true, Idempotent: true}, capabilities)}
}

func capabilities(ctx context.Context, s *nextcloud.Session, in input) (output, error) {
	if len(in.App) > 128 || in.App != "" && !nextcloud.SegmentOK(in.App) {
		return output{}, nextcloud.InvalidArgument
	}
	header := http.Header{"Accept": {"application/json"}}
	header.Set("OCS-APIRequest", "true")
	response, err := s.Request(ctx, nextcloud.Request{Method: http.MethodGet, Segments: []string{"ocs", "v2.php", "cloud", "capabilities"}, Query: url.Values{"format": {"json"}}, Header: header, MaxBytes: 256 << 10, Expected: []int{http.StatusOK}})
	if err != nil {
		return output{}, err
	}
	var raw struct {
		Version struct {
			String string `json:"string"`
		} `json:"version"`
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := nextcloud.DecodeOCS(response.Body, &raw); err != nil {
		return output{}, err
	}
	if raw.Capabilities == nil || raw.Version.String == "" || len(raw.Version.String) > 128 || strings.ContainsAny(raw.Version.String, "\r\n") {
		return output{}, nextcloud.Unavailable
	}
	out := output{Version: raw.Version.String, Capabilities: raw.Capabilities}
	if in.App != "" {
		value, ok := out.Capabilities[in.App]
		if !ok {
			return output{}, nextcloud.NotFound
		}
		out.Capabilities = map[string]any{in.App: value}
	}
	return out, nil
}
