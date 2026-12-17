package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/observability"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

// No stale-while-revalidate: expired policy is unusable, including during an outage.
const policyTTL = 2 * time.Second

type policySource interface {
	State(context.Context) (bool, error)
	AccessPolicy(context.Context, []tool.Definition) (appapi.Policy, error)
}

type policySnapshot struct {
	enabled map[string]bool
	clients map[string]bool
	expires time.Time
}

type policyGate struct{ enabled bool }

type policy struct {
	mu         sync.Mutex
	state      atomic.Pointer[policySnapshot]
	gate       atomic.Pointer[policyGate]
	retryAfter time.Time
	source     policySource
	available  map[string]bool
	defs       []tool.Definition
	now        func() time.Time
	log        *slog.Logger
	lastStatus string
	lastLoaded *policySnapshot
}

func newPolicy(source policySource, defs []tool.Definition) (*policy, error) {
	available := make(map[string]bool, len(defs))
	for _, def := range defs {
		if _, exists := available[def.Name]; exists || def.Name == "" {
			return nil, fmt.Errorf("invalid or duplicate tool %q", def.Name)
		}
		available[def.Name] = true
	}
	if source == nil {
		return nil, errors.New("nextcloud policy source is required")
	}
	p := &policy{source: source, available: available, defs: defs, now: time.Now, log: slog.New(slog.DiscardHandler)}
	p.gate.Store(&policyGate{enabled: true})
	return p, nil
}

func (p *policy) refresh(ctx context.Context) error {
	if !p.gate.Load().enabled {
		return nextcloud.Forbidden
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.gate.Load().enabled {
		return nextcloud.Forbidden
	}
	now := p.now()
	if s := p.state.Load(); s != nil && now.Before(s.expires) {
		return nil
	}
	p.state.Store(nil)
	if now.Before(p.retryAfter) {
		return nextcloud.Unavailable
	}
	// Bound recovery polling as well as successful reads.
	p.retryAfter = now.Add(policyTTL)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	enabled, err := p.source.State(ctx)
	if err != nil {
		p.report(ctx, "state_unavailable", nil)
		return nextcloud.Unavailable
	}
	if !enabled {
		p.report(ctx, "disabled", nil)
		return nextcloud.Forbidden
	}
	values, err := p.source.AccessPolicy(ctx, p.defs)
	if err != nil {
		p.report(ctx, "policy_unavailable", nil)
		return nextcloud.Unavailable
	}
	allowed := make(map[string]bool, len(values.Tools))
	for name, value := range values.Tools {
		if value && p.available[name] {
			allowed[name] = true
		}
	}
	clients := make(map[string]bool, len(values.ClientIDs))
	for _, id := range values.ClientIDs {
		if id != "" {
			clients[id] = true
		}
	}
	if !p.gate.Load().enabled {
		return nextcloud.Forbidden
	}
	snapshot := &policySnapshot{enabled: allowed, clients: clients, expires: p.now().Add(policyTTL)}
	p.state.Store(snapshot)
	p.report(ctx, "loaded", snapshot)
	return nil
}

// report runs under mu and remembers diagnostic state independently of the
// usable snapshot. Failed reads clear grants, but repetitive outages should not
// fill logs every two seconds. Client IDs and upstream error bodies never log.
func (p *policy) report(ctx context.Context, status string, snapshot *policySnapshot) {
	changed := status != p.lastStatus
	if status == "loaded" {
		changed = changed || p.lastLoaded == nil || !maps.Equal(snapshot.enabled, p.lastLoaded.enabled) ||
			!maps.Equal(snapshot.clients, p.lastLoaded.clients)
		p.lastLoaded = snapshot
	}
	p.lastStatus = status
	if !changed {
		return
	}
	level := slog.LevelInfo
	if status == "state_unavailable" || status == "policy_unavailable" {
		level = slog.LevelWarn
	}
	attrs := []any{"event", "policy_state", "status", status, "request_id", observability.RequestID(ctx)}
	if snapshot != nil {
		attrs = append(attrs, "enabled_tools", len(snapshot.enabled), "available_tools", len(p.defs), "allowed_clients", len(snapshot.clients))
	}
	p.log.Log(ctx, level, "Nextcloud authorization policy", attrs...)
}

func (p *policy) allowed(snapshot *policySnapshot, name string) bool {
	return p.gate.Load().enabled && snapshot != nil && p.now().Before(snapshot.expires) && p.available[name] && snapshot.enabled[name]
}

func (p *policy) clientAllowed(snapshot *policySnapshot, clientID string) bool {
	return p.gate.Load().enabled && snapshot != nil && p.now().Before(snapshot.expires) && clientID != "" && snapshot.clients[clientID]
}

func (p *policy) requireClient(ctx context.Context, clientID string) error {
	if err := p.refresh(ctx); err != nil {
		return err
	}
	if !p.clientAllowed(p.state.Load(), clientID) {
		return nextcloud.Forbidden
	}
	return nil
}

func (p *policy) require(ctx context.Context, name, clientID string) error {
	if err := p.refresh(ctx); err != nil {
		return err
	}
	snapshot := p.state.Load()
	if !p.clientAllowed(snapshot, clientID) || !p.allowed(snapshot, name) {
		return nextcloud.Forbidden
	}
	return nil
}

// A distinct gate object is a lifecycle ticket. Compare-and-swap prevents an
// older enable callback from reopening access after a newer disable callback.
func (p *policy) disable() *policyGate {
	gate := &policyGate{}
	p.gate.Store(gate)
	p.state.Store(nil)
	return gate
}

func (p *policy) enable(ctx context.Context, expected *policyGate) error {
	p.mu.Lock()
	p.state.Store(nil)
	p.retryAfter = time.Time{}
	activated := p.gate.CompareAndSwap(expected, &policyGate{enabled: true})
	p.mu.Unlock()
	if !activated {
		return nextcloud.Forbidden
	}
	if err := p.refresh(ctx); err != nil {
		p.disable()
		return err
	}
	return nil
}
