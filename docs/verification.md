# Verification for the ExApp release preparation

## Scope and live evidence

The test suite uses synthetic credentials and local HTTP fixtures. It covers the server's authentication, policy enforcement, native API adapters, MCP transport and operational logging without accessing a production account.

Targeted read-only smoke tests on an existing Nextcloud deployment succeeded on 2026-12-11 for `calendar_list`, `tasks_list_lists`, `mail_list_accounts`, `collectives_list` and `search_list_providers`, with Nextcloud Assistant and Context Agent disabled. These observations cover those list operations on one deployment; they do not establish fresh installation from GHCR, file download behavior or write support.

## Automated checks

The [GitHub Actions workflow](../.github/workflows/ci.yml) runs these code gates before its container build and publish jobs:

```sh
gofmt -s -l cmd internal
go mod tidy -diff
go vet -tags integration ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -tags integration ./...
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```

The runtime and diagnostic CLI are built with Go 1.27.5. Pull requests build the image without pushing it; main and release-tag runs publish to GHCR only after checks pass. Consult the corresponding [workflow run](https://github.com/gstenzel/nextcloud_mcp/actions) for the actual result and image digest. Image construction does not test anonymous registry access, App Store acceptance or installation.

Local run on 2026-12-11: formatting, `go vet`, staticcheck, the complete race-test suite, binary builds and govulncheck passed. Govulncheck reported **No vulnerabilities found**. XML metadata, registration routes/versions, YAML and documentation links were checked. Official App Store XSD validation still rejects `external-app/routes`, as recorded in the release document; it is not reported as passing.

### Security and integration boundaries covered by fixtures

- Signed JWT verification: access/ID token separation, issuer, audience, scopes, client identity, `azp`, time, malformed/duplicate claims, Nextcloud UID binding, bounded JWKS rotation and outages.
- AppAPI request envelopes and delegation: shared secret, conflicting or duplicate authorization headers, verified subject as downstream user, no bearer/cookie forwarding, OCS status, path confinement and redirect rejection.
- Nextcloud admin policy: default-off tools, empty client list denies access while lifecycle/settings remain usable, exact client matching, bounded/strict parsing, missing values, client and tool updates, expired-policy outages, recovery, restart and concurrent lifecycle events.
- Integrated MCP SDK flow: adding/removing/restoring a client without replacing its JWT or restarting the process; cached calls rejected after removal; repeated authorization before each upstream operation; expired discovery snapshots not reused after a delayed request body.
- Safe JSON logs: levels, generated request IDs shared by HTTP/MCP events, tool-list visibility, authentication failures, policy changes/recovery, successful probes at debug level, preserved streaming/deadline behavior, and exclusion of credentials, arbitrary paths/methods, protocol contents and raw errors.
- MCP handler panics: contained at the SDK receiving boundary, reported with a fixed error code, and never written with their raw panic value. HTTP server panic/error output is similarly sanitized.
- Diagnostic CLI: PKCE known vector, callback state/replay, safe read-only probes, bounded outputs and retries for safe HTTP 429 responses. OAuth exchanges are never automatically retried.
- TCP/FRP supervision and temporary configuration. The real Unix-socket integration test skips when the local executor forbids AF_UNIX creation; Linux CI is expected to run it normally.

The fixtures use synthetic data. They do not prove compatibility with every Nextcloud Mail/Collectives version or validate mutations against a live server. Write adapters remain unavailable until their upstream contracts have been checked separately.

## Manual acceptance still required

Follow [the setup and test guide](../exapp/README.md) to verify the new client-ID field and its upgrade path, existing tool selections, real OAuth/PKCE, logs, restart and user isolation on the target deployment. After changing tools, reload ChatGPT's tool list.

Fresh-installation acceptance using the published GHCR image and App Store submission remain separate checks. Their concrete steps, GHCR visibility verification and the current App Store schema/routes mismatch are recorded in [release.md](release.md).
