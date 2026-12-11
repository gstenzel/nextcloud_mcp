package nextcloud

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRequestBoundaries(t *testing.T) {
	t.Parallel()
	var calls int
	client := &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.EscapedPath() != "/installation/remote.php/dav/files/a%20b/" ||
			req.Header.Get("Authorization-App-Api") != base64.StdEncoding.EncodeToString([]byte("a b:synthetic-secret")) ||
			req.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected upstream path or authentication: %v", req.URL.EscapedPath())
		}
		resp := &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://foreign.example.test/"}},
			Body:       io.NopCloser(strings.NewReader("discard")),
		}
		return resp, nil
	})}
	session := NewAppAPISession("https://cloud.example.test/installation", "a b", "nc_mcp", "0.2.0", "synthetic-secret", client)
	req := Request{
		Method: "PROPFIND", Segments: []string{"remote.php", "dav", "files", "a b"},
		TrailingSlash: true, Expected: []int{http.StatusMultiStatus},
	}
	if _, err := session.Request(t.Context(), req); err != Unavailable || calls != 1 {
		t.Fatalf("redirect followed or misclassified: calls=%d, error=%v", calls, err)
	}
	for _, bad := range []string{"..", ".", "%2e%2e", "%252F", "a/b", "a\\b", "a\x00b", "https://external.test"} {
		req.Segments[3] = bad
		if _, err := session.Request(t.Context(), req); err != InvalidArgument {
			t.Fatalf("accepted unsafe segment %q", bad)
		}
	}
	if calls != 1 {
		t.Fatal("unsafe input reached upstream")
	}
}

func TestAppAPISessionBindsUserAndStripsOtherCredentials(t *testing.T) {
	t.Parallel()
	const secret = "synthetic-AppAPI-secret"
	var calls int
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("https://cloud.example.test")
	jar.SetCookies(base, []*http.Cookie{{Name: "session", Value: "never-forward"}})
	client := &http.Client{Jar: jar, Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://cloud.example.test/nextcloud/remote.php/dav/files/a%20b/" {
			t.Errorf("unexpected bound URL: %s", req.URL)
		}
		if req.Header.Get("Authorization-App-Api") != base64.StdEncoding.EncodeToString([]byte("a b:"+secret)) ||
			req.Header.Get("Ex-App-Id") != "nc_mcp" || req.Header.Get("Ex-App-Version") != "0.1.0" || req.Header.Get("Aa-Version") != "2.2.0" {
			t.Error("AppAPI credential/account was replaced")
		}
		for key := range req.Header {
			switch strings.ToLower(key) {
			case "authorization", "cookie", "x-original-authorization", "proxy-authorization":
				t.Errorf("untrusted credential reached Nextcloud: %s", key)
			}
		}
		if req.Header.Get("Depth") != "1" {
			t.Error("ordinary DAV header was removed")
		}
		return &http.Response{StatusCode: 207, Header: http.Header{"Location": {"https://foreign.example.test"}}, Body: io.NopCloser(strings.NewReader("<multistatus/>"))}, nil
	})}
	session := NewAppAPISession(base.String()+"/nextcloud", "a b", "nc_mcp", "0.1.0", secret, client)
	spec := Request{Method: "PROPFIND", Segments: []string{"remote.php", "dav", "files", "a b"}, TrailingSlash: true, Expected: []int{207},
		Header: http.Header{
			"Authorization": {"Bearer never-forward"}, "authorization-app-api": {"spoof"},
			"Ex-App-Id": {"spoof"}, "Cookie": {"session=never-forward"}, "cookie": {"again=never"},
			"X-Original-Authorization": {"Bearer never-forward"}, "Proxy-Authorization": {"Basic never-forward"}, "Depth": {"1"},
		}}
	if _, err := session.Request(t.Context(), spec); err != nil || calls != 1 {
		t.Fatalf("AppAPI request failed: %v", err)
	}
	if len(spec.Header[strings.ToLower("Authorization-App-Api")]) != 1 {
		t.Fatal("request specification was modified")
	}
	bad := NewAppAPISession(base.String(), "admin:other", "nc_mcp", "0.1.0", secret, client)
	if _, err := bad.Request(t.Context(), spec); err != InvalidArgument || calls != 1 {
		t.Fatal("delimiter in AppAPI account was accepted")
	}
}

func TestResponseLimitAndOCSStatus(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("abc"))}, nil
	})}
	session := NewAppAPISession("https://cloud.example.test", "user", "nc_mcp", "0.2.0", "synthetic-secret", client)
	_, err := session.Request(t.Context(), Request{
		Method: http.MethodGet, Segments: []string{"status.php"}, Expected: []int{200}, MaxBytes: 2,
	})
	if err != SizeLimit {
		t.Fatalf("expected size limit, got %v", err)
	}
	var out struct{ ID string }
	if err := DecodeOCS([]byte(`{"ocs":{"meta":{"status":"failure","statuscode":403},"data":{"id":"user"}}}`), &out); err != Forbidden {
		t.Fatalf("accepted unsuccessful OCS envelope: %v", err)
	}
	if err := DecodeOCS([]byte(`{"ocs":{"meta":{"status":"ok","statuscode":"200"},"data":{"id":"user"}}}`), &out); err != nil || out.ID != "user" {
		t.Fatalf("rejected valid OCS envelope: %v", err)
	}
}
