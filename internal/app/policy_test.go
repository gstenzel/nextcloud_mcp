package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

type fixturePolicy struct {
	mu      sync.Mutex
	enabled bool
	values  map[string]bool
	clients []string
	failure error
	reads   int
}

func (f *fixturePolicy) State(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled, f.failure
}
func (f *fixturePolicy) AccessPolicy(context.Context, []tool.Definition) (appapi.Policy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return appapi.Policy{Tools: maps.Clone(f.values), ClientIDs: slices.Clone(f.clients)}, f.failure
}
func (f *fixturePolicy) set(v map[string]bool) { f.mu.Lock(); defer f.mu.Unlock(); f.values = v }

func TestPolicyExpirationOutageRecoveryAndRestart(t *testing.T) {
	t.Parallel()
	f := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"read": true, "unknown": true, "write": true}}
	write := fixtureTool("write")
	write.ReadOnly = false
	defs := []tool.Definition{fixtureTool("read"), fixtureTool("new_tool"), write}
	p, err := newPolicy(f, defs)
	if err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	p.now = func() time.Time { return time.Unix(0, clock.Load()) }
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !p.allowed(p.state.Load(), "read") || !p.allowed(p.state.Load(), "write") {
		t.Fatal("admin grant not loaded")
	}
	for _, n := range []string{"unknown", "new_tool"} {
		if p.allowed(p.state.Load(), n) {
			t.Fatalf("unavailable tool %q enabled", n)
		}
	}
	f.mu.Lock()
	f.failure = errors.New("offline")
	f.mu.Unlock()
	clock.Add(int64(policyTTL) + 1)
	if p.allowed(p.state.Load(), "read") {
		t.Fatal("stale snapshot still accepted")
	}
	if err := p.require(t.Context(), "read", "test-client"); !errors.Is(err, nextcloud.Unavailable) {
		t.Fatalf("outage: %v", err)
	}
	if p.state.Load() != nil {
		t.Fatal("failed refresh retained stale grants")
	}
	f.mu.Lock()
	f.failure = nil
	f.values = map[string]bool{}
	f.mu.Unlock()
	clock.Add(int64(policyTTL) + 1)
	if err := p.require(t.Context(), "read", "test-client"); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("revoked grant: %v", err)
	}
	// A new process restores only Nextcloud's current state; no local database.
	f.set(map[string]bool{"read": true})
	restarted, err := newPolicy(f, defs)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.require(t.Context(), "read", "test-client"); err != nil {
		t.Fatal(err)
	}
	ticket := restarted.disable()
	if err := restarted.require(t.Context(), "read", "test-client"); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatal("disable gate failed")
	}
	if err := restarted.enable(t.Context(), ticket); err != nil {
		t.Fatal(err)
	}
	if !restarted.allowed(restarted.state.Load(), "read") {
		t.Fatal("enable did not restore policy")
	}
}

type delayedPolicy struct{ started, release chan struct{} }

func (d *delayedPolicy) State(context.Context) (bool, error) { return true, nil }
func (d *delayedPolicy) AccessPolicy(ctx context.Context, _ []tool.Definition) (appapi.Policy, error) {
	close(d.started)
	select {
	case <-d.release:
		return appapi.Policy{Tools: map[string]bool{"read": true}, ClientIDs: []string{"test-client"}}, nil
	case <-ctx.Done():
		return appapi.Policy{}, ctx.Err()
	}
}
func TestDisableWinsAgainstInFlightRefresh(t *testing.T) {
	t.Parallel()
	source := &delayedPolicy{make(chan struct{}), make(chan struct{})}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("read")})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.refresh(t.Context()) }()
	<-source.started
	p.disable()
	close(source.release)
	if err := <-done; !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("refresh: %v", err)
	}
	if p.allowed(p.state.Load(), "read") {
		t.Fatal("in-flight refresh undid disable")
	}
}

func TestDisabledUpstreamAndConcurrentReads(t *testing.T) {
	t.Parallel()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"read": true}}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("read")})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := p.require(t.Context(), "read", "test-client"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	source.mu.Lock()
	if source.reads != 1 {
		t.Errorf("expected one coalesced read, got %d", source.reads)
	}
	source.enabled = false
	source.mu.Unlock()
	restarted, err := newPolicy(source, p.defs)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.refresh(t.Context()); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("disabled state: %v", err)
	}
}

func TestNewerDisableInvalidatesAnOlderEnableTicket(t *testing.T) {
	t.Parallel()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"read": true}}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("read")})
	if err != nil {
		t.Fatal(err)
	}
	olderEnable := p.disable()
	newerDisable := p.disable()
	if err := p.enable(t.Context(), olderEnable); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatal("old enable defeated newer disable")
	}
	if p.allowed(p.state.Load(), "read") {
		t.Fatal("old enable reopened gate")
	}
	if err := p.enable(t.Context(), newerDisable); err != nil {
		t.Fatal(err)
	}
}

func TestClientAuthorizationChangesWithoutRestart(t *testing.T) {
	t.Parallel()
	source := &fixturePolicy{enabled: true, values: map[string]bool{"read": true}}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("read")})
	if err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	p.now = func() time.Time { return time.Unix(0, clock.Load()) }
	for _, id := range []string{"", "test-client", "TEST-CLIENT"} {
		if err := p.requireClient(t.Context(), id); !errors.Is(err, nextcloud.Forbidden) {
			t.Fatalf("empty admin client setting authorized %q", id)
		}
		if err := p.require(t.Context(), "read", id); !errors.Is(err, nextcloud.Forbidden) {
			t.Fatalf("enabled tool bypassed client deny for %q", id)
		}
	}
	source.mu.Lock()
	source.clients = []string{"test-client"}
	source.mu.Unlock()
	clock.Add(int64(policyTTL) + 1)
	if err := p.require(t.Context(), "read", "test-client"); err != nil {
		t.Fatalf("new admin client grant not loaded: %v", err)
	}
	for _, id := range []string{"", "TEST-CLIENT", "test-client-suffix"} {
		if err := p.requireClient(t.Context(), id); !errors.Is(err, nextcloud.Forbidden) {
			t.Fatalf("client comparison not exact for %q", id)
		}
	}
	source.mu.Lock()
	source.clients = []string{"other-client"}
	source.mu.Unlock()
	clock.Add(int64(policyTTL) + 1)
	if err := p.require(t.Context(), "read", "test-client"); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("revoked client retained enabled tool access: %v", err)
	}
	if err := p.require(t.Context(), "read", "other-client"); err != nil {
		t.Fatalf("replacement client not authorized: %v", err)
	}
	source.mu.Lock()
	source.failure = errors.New("upstream failure")
	source.mu.Unlock()
	clock.Add(int64(policyTTL) + 1)
	if err := p.requireClient(t.Context(), "other-client"); !errors.Is(err, nextcloud.Unavailable) {
		t.Fatalf("stale client grant survived failed refresh: %v", err)
	}
	if p.clientAllowed(p.state.Load(), "other-client") {
		t.Fatal("failed refresh retained stale client authorization")
	}
}

func TestPolicyLogsChangesAndRecoveryWithoutSensitiveValues(t *testing.T) {
	t.Parallel()
	source := &fixturePolicy{enabled: true, values: map[string]bool{"read": true}, clients: []string{"private-client-one"}}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("read")})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	p.log = slog.New(slog.NewJSONHandler(&output, nil))
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	p.now = func() time.Time { return time.Unix(0, clock.Load()) }
	refresh := func() {
		t.Helper()
		clock.Add(int64(policyTTL) + 1)
		_ = p.refresh(t.Context())
	}
	refresh() // Initial complete authorization state.
	refresh() // Unchanged settings should not add periodic info logs.
	source.mu.Lock()
	source.clients = []string{"private-client-two"} // Same count, different membership.
	source.mu.Unlock()
	refresh()
	source.mu.Lock()
	source.failure = errors.New("sensitive-upstream-error-with-token")
	source.mu.Unlock()
	refresh()
	refresh() // Repeated outage should not flood logs.
	source.mu.Lock()
	source.failure = nil
	source.mu.Unlock()
	refresh()
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected initial, change, outage, recovery log; got %d: %s", len(lines), output.String())
	}
	for i, line := range lines {
		var record struct {
			Level   string `json:"level"`
			Status  string `json:"status"`
			Clients int    `json:"allowed_clients"`
			Tools   int    `json:"enabled_tools"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			if record.Status != "state_unavailable" || record.Level != "WARN" {
				t.Fatal("outage lacks safe warning state")
			}
		} else if record.Status != "loaded" || record.Clients != 1 || record.Tools != 1 || record.Level != "INFO" {
			t.Fatal("policy load lacks grant counts")
		}
	}
	for _, forbidden := range []string{"private-client-one", "private-client-two", "sensitive-upstream-error-with-token"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatal("policy logs contain sensitive values")
		}
	}
}
