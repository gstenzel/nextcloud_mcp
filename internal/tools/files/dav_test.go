package files

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestDAVRejectsForeignHrefs(t *testing.T) {
	t.Parallel()
	for _, href := range []string{
		"/cloud/remote.php/dav/files/other/docs/a",
		"/cloud/remote.php/dav/files/demo/%2e%2e/a",
		"/cloud/remote.php/dav/files/demo/docs%2fa",
		"/cloud/remote.php/dav/files/demo/docs/%252Fa",
		"https://outside.example/cloud/remote.php/dav/files/demo/docs/a",
	} {
		t.Run(href, func(t *testing.T) {
			t.Parallel()
			_, err := readMultiStatus(fakeSession(nil), multistatusFixture(davFixture(href, 10, false, 5)).Body)
			if !errors.Is(err, nextcloud.Unavailable) {
				t.Fatalf("got %v, want upstream_unavailable", err)
			}
		})
	}
}

func TestDAVSearch(t *testing.T) {
	t.Parallel()
	s := fakeSession(func(_ context.Context, request nextcloud.Request) (nextcloud.Response, error) {
		if request.Method != "SEARCH" || !request.TrailingSlash {
			t.Fatalf("unexpected request: %+v", request)
		}
		query := string(request.Body)
		for _, required := range []string{
			"<d:href>/files/demo/docs</d:href>",
			"<d:literal>%Work &amp; Life%</d:literal>",
			"<d:literal>2026-01-02T03:04:05Z</d:literal>",
			"<d:gte><d:prop><oc:size/>",
			"<d:lte><d:prop><oc:size/>",
			"<d:nresults>3</d:nresults>",
		} {
			if !strings.Contains(query, required) {
				t.Fatalf("expected %q in %s", required, query)
			}
		}
		return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
	})
	out, err := search(t.Context(), s, searchInput{
		Path: "/docs", Name: "Work & Life", Limit: new(2), ModifiedAfter: "2026-01-02T04:04:05+01:00",
		MinSize: new(int64(0)), MaxSize: new(int64(10)),
	})
	if err != nil || len(out.Items) != 1 || out.Items[0].Path != samplePath || out.Truncated {
		t.Fatalf("unexpected search response: %+v, %v", out, err)
	}
}
