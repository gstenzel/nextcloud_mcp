package nextcloud

import (
	"context"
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
