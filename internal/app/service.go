package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/observability"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
	"github.com/gstenzel/nextcloud_mcp/internal/tools/caldav"
	"github.com/gstenzel/nextcloud_mcp/internal/tools/collectives"
	"github.com/gstenzel/nextcloud_mcp/internal/tools/files"
	"github.com/gstenzel/nextcloud_mcp/internal/tools/mail"
	"github.com/gstenzel/nextcloud_mcp/internal/tools/search"
)

type Service struct {
	identity  *identity.Service
	appapi    *appapi.Client
	policy    *policy
	runtime   *mcpRuntime
	log       *slog.Logger
	origin    string
	lifecycle sync.Mutex
	beforeJWT *rate.Limiter
	perUser   principalLimits
	active    chan struct{}
}

func New(ctx context.Context, config Config, log *slog.Logger) (*Service, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	next, err := appapi.New(config.AppAPI, client)
	if err != nil {
		return nil, err
	}
	policy, err := newPolicy(next, definitions())
	if err != nil {
		return nil, err
	}
	policy.log = log
	resource, err := url.Parse(config.ResourceURL)
	if err != nil || !validURL(resource) {
		return nil, errors.New("invalid resource URL")
	}
	service := &Service{
		appapi: next, policy: policy, log: log,
		origin:    resource.Scheme + "://" + resource.Host,
		beforeJWT: preAuthenticationLimiter(), active: make(chan struct{}, 24),
	}
	service.identity, err = identity.New(ctx, config.Identity, client)
	if err != nil {
		return nil, err
	}
	service.runtime, err = newMCP(policy, func(_ context.Context, p identity.Principal) (*nextcloud.Session, error) {
		return next.Session(p.Account), nil
	}, next.BaseURL(), log)
	if err != nil {
		return nil, err
	}
	return service, nil
}

// There are no stores, background refreshers or credential sessions to close.
func (s *Service) Close() error { return nil }

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("PUT /enabled", s.enabled)
	mux.HandleFunc("GET /oauth-protected-resource", s.identity.Metadata)
	// Also useful with a dedicated ingress. The challenge always advertises the
	// configured public metadata URL, which works behind the Nextcloud prefix.
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.identity.Metadata)
	handler := s.authenticate(singleMCPMessage(s.runtime.handler()))
	mux.Handle("/mcp", handler)
	mux.Handle("/mcp/{$}", handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) ready(w http.ResponseWriter, r *http.Request) {
	if err := s.policy.refresh(r.Context()); err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) enabled(w http.ResponseWriter, r *http.Request) {
	if s.appapi.Authenticate(r) != nil {
		s.denied(r, "lifecycle", "invalid_appapi_envelope")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	values := r.URL.Query()["enabled"]
	if len(values) != 1 || (values[0] != "0" && values[0] != "1") {
		http.Error(w, "invalid enabled state", http.StatusBadRequest)
		return
	}
	// Every event closes the gate and receives a ticket before waiting. A newer
	// disable invalidates an in-flight enable ticket.
	ticket := s.policy.disable()
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var err error
	if values[0] == "0" {
		err = s.appapi.UnregisterSettings(ctx)
	} else {
		err = s.appapi.RegisterSettings(ctx, s.policy.defs)
		if err == nil {
			err = s.policy.enable(ctx, ticket)
		}
	}
	if err != nil {
		s.log.WarnContext(ctx, "ExApp lifecycle failed", "operation", "enabled", "state", values[0],
			"request_id", observability.RequestID(ctx), "code", string(nextcloud.ErrorCode(err)))
		writeJSON(w, map[string]string{"error": "Nextcloud settings unavailable; tools remain disabled"})
		return
	}
	s.log.InfoContext(ctx, "ExApp lifecycle applied", "enabled", values[0] == "1", "request_id", observability.RequestID(ctx))
	writeJSON(w, map[string]string{"error": ""})
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Service) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && origin != s.origin {
			s.denied(r, "mcp", "origin_not_allowed")
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !s.beforeJWT.Allow() {
			s.denied(r, "mcp", "pre_auth_rate_limit")
			rateLimited(w)
			return
		}
		forwarded, err := s.appapi.BearerRequest(r)
		if err != nil {
			s.denied(r, "mcp", "invalid_appapi_envelope")
			s.identity.Challenge(w, err)
			return
		}
		principal, err := s.identity.Authenticate(forwarded)
		if err != nil {
			s.denied(r, "mcp", "invalid_access_token")
			s.identity.Challenge(w, err)
			return
		}
		if !s.perUser.allow([2]string{principal.Issuer, principal.Subject}) {
			s.denied(r, "mcp", "principal_rate_limit")
			rateLimited(w)
			return
		}
		if err := s.policy.requireClient(r.Context(), principal.ClientID); err != nil {
			s.denied(r, "mcp", "client_or_policy_"+string(nextcloud.ErrorCode(err)))
			code := http.StatusServiceUnavailable
			if errors.Is(err, nextcloud.Forbidden) {
				code = http.StatusForbidden
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
		select {
		case s.active <- struct{}{}:
			defer func() { <-s.active }()
		default:
			s.denied(r, "mcp", "concurrency_limit")
			rateLimited(w)
			return
		}
		ctx := context.WithValue(forwarded.Context(), principalKey{}, principal)
		next.ServeHTTP(w, forwarded.WithContext(ctx))
	})
}

func (s *Service) denied(r *http.Request, route, reason string) {
	// The reason is an internal code. Never include a raw token validation error,
	// header, subject, URL, or user-provided request body in authentication logs.
	s.log.WarnContext(r.Context(), "request denied", "route", route, "reason", reason,
		"request_id", observability.RequestID(r.Context()))
}

func rateLimited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "rate_limited", http.StatusTooManyRequests)
}

func definitions() []tool.Definition {
	defs := files.Definitions()
	defs = append(defs, search.Definitions([]string{"files"})...)
	defs = append(defs, mail.Definitions()...)
	defs = append(defs, caldav.Definitions()...)
	defs = append(defs, collectives.Definitions()...)
	return defs
}

// The SDK accepts batch envelopes for older protocol versions. One message per
// request keeps the HTTP admission and tool concurrency limits aligned.
func singleMCPMessage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				http.Error(w, "size_limit", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid_argument", http.StatusBadRequest)
			return
		}
		if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
			http.Error(w, "invalid_argument", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}
