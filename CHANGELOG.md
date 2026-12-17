# Changelog

## 0.2.0 — Unreleased

Initial public source version of the standalone Go ExApp. GitHub Actions builds images for GHCR; fresh-installation acceptance and App Store publication are pending. See [the release checklist](docs/release.md).

### Added

- Opt-in administrator integration tests using the Go SDK in-memory MCP transport and isolated synthetic fixtures, including publicly disabled tools. Live Nextcloud acceptance remains pending.

- Stateless Nextcloud ExApp using Streamable HTTP MCP, AppAPI user delegation and JWT access tokens from Nextcloud's `oidc` provider.
- Administrator-controlled OAuth client IDs and individual tools in Nextcloud's Declarative Settings at `/settings/admin/declarative_settings`.
- Default-off tool selection with checks for discovery, execution and downstream operations; bounded settings caches fail closed.
- Read tools for Files, Unified Search, Mail, Calendar, Tasks and Collectives. File tools include bounded Office/ODT text extraction and binary chunk downloads.
- Source-checked, default-off file CRUD/copy/move and exact text editing, local/public sharing, Collectives page/content/trash management, broader app-provider search and capability discovery.
- Mail draft/reply/forward, attachment, flag/move/trash/delete and send/outbox workflows, with explicit draft identities, delivery states and version-sensitive API limits.
- Calendar occurrence expansion and native accessible-calendar free/busy, calendar metadata and event moves; task hierarchy, task-list management and conditional task moves.
- Passive MCP prompts for inbox review, reply drafting and day planning, visible only with their required tools. API source/fixture coverage and a tool-design decision document.
- Structured JSON logs on stdout with `NCMCP_LOG_LEVEL`, excluding credentials, message/document bodies and tool arguments/results.
- Server-generated request IDs across HTTP/MCP events, safe handler-panic recovery, and policy change/recovery diagnostics.
- OCI image metadata and bundled project, Go runtime/module and FRP license files.
- GitHub Actions code checks followed by multi-platform GHCR builds. Main builds publish rolling tags; version tags publish release tags.
- App metadata, MIT license, administrator setup/upgrade instructions, a local OAuth/PKCE diagnostic guide and a release checklist.
- Managed HaRP resource URL derived from the trusted Nextcloud URL and app ID, with an explicit override for the PHP proxy or another public route.
- Lifecycle/settings availability before OIDC is configured; bounded on-demand discovery and signing-key recovery without restarting the process.
- Setup guidance in the administrator form and authenticated Nextcloud Overview checks on supported AppAPI versions.
- Version-pinned App Store archives rooted at `nc_mcp/`, GitHub release assets with source/image provenance, and a manually dispatched verification/signing/submission workflow.
- Managed Docker/HaRP and Kubernetes installation guidance, including an isolated acceptance procedure and a deliberate migration path from Argo.

### Changed

- The public display name is **MCP Server**, following App Store naming rules. App ID `nc_mcp`, repository, image name and MIT license are unchanged.
- OAuth client IDs are read from Nextcloud AppConfig key `oidc_client_ids`, using a comma-separated text setting. An empty value denies all clients.
- `NCMCP_OIDC_CLIENT_IDS` no longer authorizes clients. Existing ExApp deployments must configure their IDs in Nextcloud after upgrading. The forms are refreshed at startup or through the enable callback; the OAuth client allowlist is retained.
- Documentation describes ChatGPT's required tool-list reload after changes and distinguishes automated and targeted live verification from fresh-installation acceptance.
- The settings form keeps the corrected `tool_settings` ID so Nextcloud's form-ID handling does not silently discard saved choices.
- Expired discovery snapshots are not reused when a slow request body outlives the policy cache.
- Every registered tool, including mutation adapters, is selectable individually without an independent verification gate. Missing/new tool settings remain disabled. Existing Files-only Search grants keep their scope.
- Enabled manual-install ExApps refresh the persisted settings forms on process startup. The General form reports the compiled manifest version and total selectable tool count; the MCP handshake also advertises the compiled version.
- Separate native Nextcloud forms group permissions by domain, with one checkbox per tool and clear read/write/destructive labels. The previous combined grant map is no longer read; administrators upgrading from it must reselect their tools. OAuth client IDs and subsequent per-tool selections persist.
- Removed model-supplied approval booleans from write schemas; actual client/user/tool policy remains enforced at discovery, execution and each upstream request.

### Limitations

- PDF text extraction is unavailable. Office/ODT extraction and binary reads have explicit size limits.
- Write verification uses official source contracts and synthetic fixtures, not real Nextcloud mutations or email delivery. AppAPI and optional-app versions require deployment acceptance. Writes are not automatically retried; uncertain outcomes require inspection.
- Mail internal draft/message/outbox APIs are version-sensitive; local and IMAP identities can change. Scheduling/queued outcomes are distinct from successful delivery.
- Individual user/grant revocation is not observed immediately by local JWT verification; short access-token lifetimes are required for an appropriate revocation window.
- The development manifest uses the rolling GHCR `main` tag. A published version tag and completed installation checks are required before App Store submission.
- Managed fresh-installation acceptance, Nextcloud certificate registration and actual App Store submission remain pending. Metadata passes the Store's preprocessing and XSD-validation sequence; required routes remain in the signed original archive.
