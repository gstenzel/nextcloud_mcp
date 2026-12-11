package nextcloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

const maxResponse = 16 << 20

// NewAppAPISession binds the account to a trusted ExApp credential. It never
// forwards the caller's OAuth token, cookies, or caller-controlled auth headers.
// An empty user is reserved for AppAPI app-level operations.
func NewAppAPISession(base, user, appID, appVersion, appSecret string, client *http.Client) *Session {
	var auth http.Header
	if appID != "" && appVersion != "" && appSecret != "" &&
		!strings.Contains(user, ":") && (user == "" || SegmentOK(user)) {
		auth = http.Header{
			"Aa-Version":            {"2.2.0"},
			"Ex-App-Id":             {appID},
			"Ex-App-Version":        {appVersion},
			"Authorization-App-Api": {base64.StdEncoding.EncodeToString([]byte(user + ":" + appSecret))},
		}
	}
	return newSession(base, user, auth, client)
}

func newSession(base, user string, auth http.Header, client *http.Client) *Session {
	if client == nil {
		client = http.DefaultClient
	}
	transport := *client
	transport.Jar = nil // Never attach cookies retained by an injected client.
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Session{
		UserID:  user,
		BaseURL: base,
		Request: func(ctx context.Context, spec Request) (Response, error) {
			return request(ctx, &transport, base, auth, spec)
		},
	}
}

// SegmentOK accepts a single decoded path segment.
func SegmentOK(value string) bool {
	if value == "" || value == "." || value == ".." ||
		strings.ContainsAny(value, "/\\") || strings.ContainsFunc(value, unicode.IsControl) {
		return false
	}
	lower := strings.ToLower(value)
	for _, escaped := range []string{"%2f", "%5c", "%2e", "%25", "%00"} {
		if strings.Contains(lower, escaped) {
			return false
		}
	}
	return len(value) <= 1024
}

func request(ctx context.Context, client *http.Client, base string, auth http.Header, spec Request) (Response, error) {
	if len(spec.Segments) == 0 || len(spec.Expected) == 0 || len(auth) == 0 || len(spec.Body) > 4<<20 {
		return Response{}, InvalidArgument
	}
	target, err := url.Parse(base)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return Response{}, Unavailable
	}
	segments := make([]string, len(spec.Segments))
	for i, value := range spec.Segments {
		if !SegmentOK(value) && !(value == "" && i > 0 && i == len(segments)-1) {
			return Response{}, InvalidArgument
		}
		segments[i] = url.PathEscape(value)
	}
	target.RawPath = strings.TrimSuffix(target.EscapedPath(), "/") + "/" + strings.Join(segments, "/")
	if spec.TrailingSlash && !strings.HasSuffix(target.RawPath, "/") {
		target.RawPath += "/"
	}
	target.Path, err = url.PathUnescape(target.RawPath)
	if err != nil {
		return Response{}, InvalidArgument
	}
	target.RawQuery = spec.Query.Encode()
	req, err := http.NewRequestWithContext(ctx, spec.Method, target.String(), bytes.NewReader(spec.Body))
	if err != nil {
		return Response{}, InvalidArgument
	}
	req.Header = spec.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	// Strip any supplied credential, including non-canonical header spellings.
	// The adapter can choose ordinary protocol headers, never authentication.
	for key := range req.Header {
		switch strings.ToLower(key) {
		case "authorization", "authorization-app-api", "x-original-authorization", "proxy-authorization",
			"cookie", "aa-version", "aa-request-id", "ex-app-id", "ex-app-version":
			delete(req.Header, key)
		}
	}
	for key, values := range auth {
		req.Header[key] = slices.Clone(values)
	}
	req.Header.Set("OCS-APIRequest", "true")

	response, err := client.Do(req)
	if err != nil {
		return Response{}, Unavailable
	}
	defer response.Body.Close()
	result := Response{Status: response.StatusCode, Header: response.Header.Clone()}
	if !slices.Contains(spec.Expected, result.Status) {
		return result, statusError(result.Status)
	}
	limit := spec.MaxBytes
	if limit <= 0 {
		limit = 2 << 20
	}
	limit = min(limit, maxResponse)
	if response.ContentLength > limit {
		return result, SizeLimit
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return result, Unavailable
	}
	if int64(len(data)) > limit {
		return result, SizeLimit
	}
	result.Body = data
	return result, nil
}

func statusError(status int) Error {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return InvalidArgument
	case http.StatusUnauthorized:
		return ReconnectRequired
	case http.StatusForbidden:
		return Forbidden
	case http.StatusNotFound, http.StatusGone:
		return NotFound
	case http.StatusConflict, http.StatusPreconditionFailed, http.StatusLocked:
		return Conflict
	case http.StatusRequestEntityTooLarge:
		return SizeLimit
	case http.StatusTooManyRequests:
		return RateLimited
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return Unsupported
	default:
		return Unavailable
	}
}

// ErrorCode maps internal errors to a stable, sanitized public code.
func ErrorCode(err error) Error {
	var code Error
	if errors.As(err, &code) {
		switch code {
		case InvalidArgument, NotFound, Forbidden, Conflict, RateLimited, Unavailable,
			ReconnectRequired, Unsupported, SizeLimit:
			return code
		}
	}
	return Unavailable
}
