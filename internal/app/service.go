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
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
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
	"github.com/gstenzel/nextcloud_mcp/internal/tools/server"
	"github.com/gstenzel/nextcloud_mcp/internal/tools/shares"
)

type Service struct {
	identity       *identity.Service
	appapi         *appapi.Client
	policy         *policy
	runtime        *mcpRuntime
	log            *slog.Logger
	origin         string
	resource       string
	lifecycle      sync.Mutex
	settingsSynced bool // protected by lifecycle
	beforeJWT      *rate.Limiter
	perUser        principalLimits
	active         chan struct{}
	integration    integrationState
}

func New(_ context.Context, config Config, log *slog.Logger) (*Service, error) {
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
		origin: resource.Scheme + "://" + resource.Host, resource: config.ResourceURL,
		beforeJWT: preAuthenticationLimiter(), active: make(chan struct{}, 24),
	}
	service.identity, err = identity.NewDeferred(config.Identity, client)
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

// There are no stores or credential sessions to close. Startup settings sync
// uses the caller-owned process context.
func (s *Service) Close() error { return nil }

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("PUT /enabled", s.enabled)
	mux.HandleFunc("GET /setup_checks", s.setupChecks)
	mux.HandleFunc("/integration-tests.html", s.integrationTests)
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
	if err := s.identity.EnsureReady(r.Context()); err != nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "OIDC verification unavailable", http.StatusServiceUnavailable)
		return
	}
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
		s.settingsSynced = false
		err = s.appapi.UnregisterSettings(ctx)
		err = errors.Join(err, s.registerSetupChecks(ctx, false))
	} else {
		err = s.registerSettings(ctx)
		if err == nil {
			err = s.registerSetupChecks(ctx, true)
		}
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

// SyncSettings updates the persisted form after an image-only upgrade, where
// AppAPI may not send another /enabled callback. Registering the same form ID
// replaces its schema, not the administrator's stored AppConfig values.
// It retries transient failures without blocking heartbeat, OIDC or MCP.
func (s *Service) SyncSettings(ctx context.Context) {
	for ctx.Err() == nil {
		if err := s.syncSettingsOnce(ctx); err == nil {
			return
		} else if ctx.Err() == nil {
			s.log.WarnContext(ctx, "Nextcloud settings sync failed; will retry",
				"code", string(nextcloud.ErrorCode(err)))
		}
		timer := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) syncSettingsOnce(ctx context.Context) error {
	// Serialize with the authenticated enable/disable callbacks. A pending
	// disable closes the lifecycle gate before acquiring this same lock.
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if s.settingsSynced || !s.policy.gate.Load().enabled {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	enabled, err := s.appapi.State(ctx)
	if err != nil || !enabled {
		// A disabled or fresh installation is registered by /enabled.
		return err
	}
	return s.registerSettings(ctx)
}

// Caller holds lifecycle. Never writes administrator grants or oidc_client_ids.
func (s *Service) registerSettings(ctx context.Context) error {
	if err := s.appapi.RegisterSettings(ctx, s.policy.defs, s.resource); err != nil {
		return err
	}
	s.settingsSynced = true
	s.log.InfoContext(ctx, "Nextcloud settings forms registered",
		"event", "settings_registered", "version", appinfo.Version(),
		"available_tools", len(s.policy.defs))
	return nil
}

func (s *Service) registerSetupChecks(ctx context.Context, enabled bool) error {
	err := s.appapi.SetSetupChecks(ctx, enabled)
	if errors.Is(err, appapi.ErrUnsupported) {
		s.log.WarnContext(ctx, "Nextcloud setup checks unavailable", "code", "unsupported_setup_checks",
			"request_id", observability.RequestID(ctx))
		return nil
	}
	return err
}

type setupCheck struct {
	Status    string `json:"status"`
	Text      string `json:"text"`
	LinkURL   string `json:"link_url,omitempty"`
	LinkLabel string `json:"link_label,omitempty"`
}

// AppAPI polls this private callback for Administration > Overview. No browser
// session or OAuth bearer can substitute for the trusted AppAPI envelope.
func (s *Service) setupChecks(w http.ResponseWriter, r *http.Request) {
	if s.appapi.Authenticate(r) != nil {
		s.denied(r, "setup_checks", "invalid_appapi_envelope")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// AppAPI's callback budget is five seconds. Read configuration directly so a
	// policy-refresh mutex cannot delay this diagnostic beyond its own deadline.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	checks := map[string]setupCheck{}
	warning := func(text string) setupCheck {
		return setupCheck{Status: "warning", Text: text,
			LinkURL: "https://github.com/gstenzel/nextcloud_mcp/blob/main/exapp/README.md", LinkLabel: "Setup instructions"}
	}
	policy, err := s.appapi.AccessPolicy(ctx, s.policy.defs)
	if err != nil {
		checks["policy"] = warning("MCP Server cannot read its Nextcloud admin settings. Tool access remains denied when the current policy expires. Check AppAPI connectivity and configuration.")
	} else {
		if len(policy.ClientIDs) == 0 {
			checks["clients"] = warning("MCP Server has no allowed OAuth clients. Register a client in the OpenID Connect Provider and add its exact ID under Administration > Declarative settings > MCP Server.")
		}
		enabled := false
		for name, allowed := range policy.Tools {
			enabled = enabled || (allowed && s.policy.available[name])
		}
		if !enabled {
			checks["tools"] = warning("MCP Server has no enabled tools. Select tools under Administration > Declarative settings > MCP Server, then reload the tool list in ChatGPT.")
		}
	}
	if s.identity.EnsureReady(ctx) != nil {
		checks["oidc"] = warning("MCP Server cannot verify access tokens. Enable and configure Nextcloud's OpenID Connect Provider; verify the configured issuer and its discovery and signing-key endpoints. Access stays denied until verification is ready. A later request retries automatically after the cooldown.")
	}
	// AppAPI rejects responses without a numeric Content-Length, even if small.
	body, _ := json.Marshal(checks)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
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
			s.denied(r, "mcp", "access_token_verification_failed")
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
	defs = append(defs, search.AppDefinitions()...)
	defs = append(defs, server.Definitions()...)
	defs = append(defs, shares.Definitions()...)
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
