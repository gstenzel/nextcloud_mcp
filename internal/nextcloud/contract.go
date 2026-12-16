package nextcloud

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

type Request struct {
	Method        string
	Segments      []string
	TrailingSlash bool
	Query         url.Values
	Header        http.Header
	Body          []byte
	MaxBytes      int64
	Expected      []int
}

type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Session represents one verified Nextcloud account for the duration of a tool call.
type Session struct {
	UserID  string
	BaseURL string
	Request func(context.Context, Request) (Response, error)
}

type Error string

func (e Error) Error() string { return string(e) }

const (
	InvalidArgument   Error = "invalid_argument"
	NotFound          Error = "not_found"
	Forbidden         Error = "forbidden"
	Conflict          Error = "conflict"
	RateLimited       Error = "rate_limited"
	Unavailable       Error = "upstream_unavailable"
	ReconnectRequired Error = "reconnect_required"
	Unsupported       Error = "unsupported"
	SizeLimit         Error = "size_limit"
)

// diagnosticError carries a client-safe explanation alongside the existing
// machine-readable error code. Never use upstream error text, request values,
// identifiers or other sensitive data as the message.
type diagnosticError struct {
	code    Error
	message string
}

func (e diagnosticError) Error() string { return e.code.Error() + ": " + e.message }
func (e diagnosticError) Unwrap() error { return e.code }

// WithMessage adds a fixed, developer-authored explanation to a tool error.
func WithMessage(code Error, message string) error {
	return diagnosticError{code: code, message: message}
}

// ClientMessage returns only explicitly marked, locally authored diagnostics.
// Unknown errors and raw upstream messages are never exposed to MCP callers.
func ClientMessage(err error) string {
	var diagnostic diagnosticError
	if errors.As(err, &diagnostic) {
		return diagnostic.message
	}
	return ""
}
