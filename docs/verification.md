# Verification for the ExApp release preparation

## Scope and live evidence

The test suite uses synthetic credentials and local HTTP fixtures. It covers the server's authentication, policy enforcement, native API adapters, MCP transport and operational logging without accessing a production account.

Targeted read-only smoke tests on an existing Nextcloud deployment succeeded on 2026-12-11 for `calendar_list`, `tasks_list_lists`, `mail_list_accounts`, `collectives_list` and `search_list_providers`, with Nextcloud Assistant and Context Agent disabled. These observations cover those list operations on one deployment; they do not establish fresh installation from GHCR, file download behavior or write support.

## Automated checks

The [GitHub Actions workflow](../.github/workflows/ci.yml) runs these code and packaging gates before its container build and publish jobs:

```sh
python3 -m unittest discover -s scripts/tests -v
python3 scripts/release.py package --output /tmp/nc-mcp-package
gofmt -s -l cmd internal
go mod tidy -diff
go vet -tags integration ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -tags integration ./...
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```

The runtime and diagnostic CLI are built with Go 1.27.5. Pull requests build the image without pushing it; main and release-tag runs publish to GHCR only after checks pass. Consult the corresponding [workflow run](https://github.com/gstenzel/nextcloud_mcp/actions) for the actual result and image digest. Image construction does not test anonymous registry access, App Store acceptance or installation.

Local verification of the release-preparation changes on 2026-12-11 passed: formatting, `go mod tidy -diff`, `go vet`, staticcheck, the complete race-test suite, binary builds, release-tool tests, unsigned package preparation and govulncheck. Govulncheck reported **No vulnerabilities found**. The workflow definitions passed actionlint. XML metadata, registration routes/versions and documentation links were checked. The corresponding GitHub Actions run remains the authoritative evidence for the pushed commit and its container build.

The manifest also passed the actual Store metadata-validation process on 2026-12-11: preprocessing with `pre-info.xslt`, then XSD validation. This is different from applying the XSD to the unprocessed file. AppAPI restores the routes from the original signed archive; the route declarations remain present. See [the verified metadata path and sources](release.md#metadata-validation-and-signatures).

### Security and integration boundaries covered by fixtures

- Signed JWT verification: access/ID token separation, issuer, audience, scopes, client identity, `azp`, time, malformed/duplicate claims, Nextcloud UID binding, bounded JWKS rotation and outages.
- AppAPI request envelopes and delegation: shared secret, conflicting or duplicate authorization headers, verified subject as downstream user, no bearer/cookie forwarding, OCS status, path confinement and redirect rejection.
- Nextcloud admin policy: default-off tools, empty client list denies access while lifecycle/settings remain usable, exact client matching, bounded/strict parsing, missing values, client and tool updates, expired-policy outages, recovery, restart and concurrent lifecycle events.
- Integrated MCP SDK flow: adding/removing/restoring a client without replacing its JWT or restarting the process; cached calls rejected after removal; repeated authorization before each upstream operation; expired discovery snapshots not reused after a delayed request body.
- Safe JSON logs: levels, generated request IDs shared by HTTP/MCP events, tool-list visibility, authentication failures, policy changes/recovery, successful probes at debug level, preserved streaming/deadline behavior, and exclusion of credentials, arbitrary paths/methods, protocol contents and raw errors.
- MCP handler panics: contained at the SDK receiving boundary, reported with a fixed error code, and never written with their raw panic value. HTTP server panic/error output is similarly sanitized.
- Diagnostic CLI: PKCE known vector, callback state/replay, safe read-only probes, bounded outputs and retries for safe HTTP 429 responses. OAuth exchanges are never automatically retried.
- TCP/FRP supervision and temporary configuration. The real Unix-socket integration test skips when the local executor forbids AF_UNIX creation; Linux CI is expected to run it normally.

### Release preparation checks

The release tooling uses local fixtures for package identity, version/tag matching, the `nc_mcp/` archive root, deterministic staging and preservation of the original routes. It checks release/source/image provenance before submission, refuses to replace differing existing assets, and keeps signing/Store submission behind an explicit command. These tests do not contact the Store or use a real signing credential.

The OIDC onboarding fixtures exercise startup without a provider, default resource derivation from trusted configuration, bounded discovery recovery, diagnostic readiness and authenticated setup checks. An empty allowlist remains a valid configuration that denies access; it produces an administrator warning rather than removing the process from the callback path.

A separate local process test ran the built server against a loopback fixture with no OIDC provider. Startup, heartbeat and protected-resource metadata succeeded without provider I/O; the resource included the configured Nextcloud subdirectory. Diagnostic readiness and MCP access returned retryable HTTP 503 responses, repeated requests respected the retry cooldown, heartbeat continued working and SIGTERM completed a clean shutdown. This tests the real entrypoint and HTTP listener, without production credentials or a container deployment.

The fixtures use synthetic data. They do not prove compatibility with every Nextcloud Mail/Collectives version or validate mutations against a live server. The tool expansion checks write contracts against official documentation and versioned upstream source, with per-route request/response fixtures. Those adapters become individually selectable and remain default-off. [API coverage](api-coverage.md) maps each module's evidence and limitations; [tool design](tool-design.md) records the operation and optional-prompt boundaries. No new live write or email-delivery evidence is claimed.

The additional fixtures cover conditional file edits, share type/recipient boundaries and OCS failures, Collectives metadata/content/trash routes, broader provider discovery and opaque cursors, capability groups, Mail state/draft/send outcomes, CalDAV hierarchy/collection/occurrence contracts, and passive prompt discovery with prerequisite revocation. Final local and CI results must be recorded for the actual reviewed commit; earlier release-preparation results above do not establish that commit's status.

### Tool expansion verification — 2026-12-14

The compiled registry contains **88 tools: 38 read-only and 50 write operations**,
plus **3 passive prompts**. Every tool name matches the README inventory, every
write appears in the combined [central](api-coverage.md), [Mail](mail-api.md) and
[CalDAV](caldav-api.md) source matrices, and local documentation links resolve.
New tool settings remain opt-in; existing settings and Files-only Search grants
retain their meanings.

Independent source/contract reviews for the core, CalDAV and Mail adapters were
completed, with the following corrections covered by regression fixtures:

- Native capability objects pass actual MCP output-schema validation; empty PHP
  search attributes are accepted; overlapping text matches cannot write; recipient
  pagination honors the server's next-page signal; Collectives deletion reports
  native trash evidence without promising recovery from permanent deletion.
- Task-list deletion and task moves require source ownership where shared/private
  resources would invalidate the operation. Parent-side child relations cannot
  silently break hierarchy. Free/busy reports retain explicit unverified completeness.
- IMAP rewrites reject unrepresentable Reply-To and flowed-text semantics. Draft
  replacement creates and verifies a new object before moving only the original,
  avoiding the upstream folder-wide expunge path. Public-send attachments require
  verified account ownership, and nonconfirmed draft attachment linkage retains a
  separate uploaded-attachment recovery reference. Delegated-outbox scope and local
  draft migration losses are explicit in the Mail contract.

On the corrected snapshot, local checks passed with Go 1.27.5: `go test -race
-count=1 ./...`, `go vet -tags integration ./...`, staticcheck v0.8.2, `go mod tidy
-diff`, both executable builds, all 21 release-tool tests, unsigned metadata archive
preparation, formatting and `git diff --check`. Govulncheck v1.10.0 reported
**No vulnerabilities found**. The final GitHub Actions run on the pull request is
the evidence for its pushed commit and both container architectures; local binary
and package checks alone do not establish that container result.

No live domain writes or real emails were used in this verification. AppAPI and
optional-app compatibility, SMTP delivery, server background-job behavior and
managed installation acceptance remain deployment-specific checks.

## Manual acceptance still required

Follow [the setup and test guide](../exapp/README.md) to verify the new client-ID field and its upgrade path, existing tool selections, real OAuth/PKCE, logs, restart and user isolation on the target deployment. After changing tools, reload ChatGPT's tool list.

Fresh-installation acceptance using the published GHCR image and a real AppAPI/HaRP deploy daemon remains pending. Follow [managed-installation.md](managed-installation.md) on an isolated instance before migrating an existing Argo deployment. Docker/FRP and Kubernetes/direct paths require their own acceptance results. App Store certificate registration, signed submission and installation through the Apps UI remain separate steps in [release.md](release.md).
