package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestCapabilitiesRouteAndGroupFilter(t *testing.T) {
	t.Parallel()
	session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet || !slices.Equal(req.Segments, []string{"ocs", "v2.php", "cloud", "capabilities"}) || req.Header.Get("OCS-APIRequest") != "true" || req.Query.Get("format") != "json" {
			t.Fatal("incorrect capabilities request")
		}
		return nextcloud.Response{Status: 200, Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"version":{"string":"35.0.0"},"capabilities":{"core":{"webdav-root":"remote.php/webdav"},"mail":{"version":"5.13.6"}}}}}`)}, nil
	}}
	out, err := capabilities(t.Context(), session, input{App: "mail"})
	if err != nil || out.Version != "35.0.0" || len(out.Capabilities) != 1 || out.Capabilities["mail"] == nil {
		t.Fatalf("capabilities: %+v %v", out, err)
	}
	_, err = capabilities(t.Context(), session, input{App: "missing"})
	if !errors.Is(err, nextcloud.NotFound) {
		t.Fatalf("missing group: %v", err)
	}
}

func TestCapabilitiesFailsClosedOnOCSOrMalformedData(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{"ocs":{"meta":{"status":"failure","statuscode":403},"data":{}}}`, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"version":{"string":"35.0.0"}}}}`} {
		session := &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
			return nextcloud.Response{Status: 200, Body: []byte(body)}, nil
		}}
		if _, err := capabilities(t.Context(), session, input{}); err == nil {
			t.Fatal("accepted invalid capabilities")
		}
	}
}
