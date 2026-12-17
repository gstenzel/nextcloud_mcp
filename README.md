# MCP Server

Connect MCP clients such as ChatGPT to your Nextcloud files, mail, calendars, tasks and Collectives. This Go External App (ExApp) uses Nextcloud for authentication, user access and administrator settings. Administrators decide which OAuth clients may connect and which individual tools are available.

The server runs as one stateless process or container. It uses AppAPI and the Nextcloud **OpenID Connect Provider** app, serves Streamable HTTP at `/mcp`, and has no separate database, user-token store, account-linking page or administrator account. It is independent of Context Agent and does not contact Authentik. Your Nextcloud instance can continue to use its existing login or SSO configuration.

**Release status:** `0.2.0` is unreleased. GitHub Actions checks the code and builds container images at `ghcr.io/gstenzel/nextcloud_mcp`. The `main` tag tracks successful development builds; `latest` is published with stable version tags. Use a version tag or digest for reproducible deployments. App Store packaging and a manually triggered publication workflow are provided; publisher registration and managed fresh-installation acceptance remain open. See the [release guide](docs/release.md). An opt-in [live integration test suite](docs/integration-tests.md) is available to administrators.

## Getting started

1. Prepare Nextcloud 35 with AppAPI and a working HaRP deploy daemon. Follow the [managed installation guide](docs/managed-installation.md) for Docker or Kubernetes.
2. Install **MCP Server** through Nextcloud's Apps page once the first App Store release is available. Before publication, use the same managed deployment path with the release manifest as described in that guide. A [manual process/container guide](exapp/README.md) is available for development and Argo-managed installations.
3. Install and configure [OpenID Connect Provider (`oidc`, H2CK/oidc)](https://github.com/H2CK/oidc). The implementation's provider reference is [version 2.6.5](https://github.com/H2CK/oidc/tree/2.6.5). Register an OAuth client with JWT access tokens, PKCE, the client's exact redirect URIs and the public MCP resource URL.
4. Open **`/settings/admin/declarative_settings`** in Nextcloud as an administrator. Under **MCP Server**, enter the allowed OAuth client IDs and enable the tools you want to expose.
5. Connect your MCP client to the public MCP URL, sign in through Nextcloud, and reload the client's tool list whenever the enabled tools change.

The process can register its settings and answer heartbeat before the OIDC provider is ready. MCP authorization remains unavailable until discovery and usable signing keys have been obtained; later requests retry within bounded limits without restarting the process. The built-in Nextcloud `oauth2` app and the `user_oidc` login app do not provide the required token contract. The `oidc` **provider** issues the JWT access tokens; the MCP client handles OAuth authorization and refresh. The Go server does not need that client's secret.

## Deployment

For installation from Nextcloud's Apps page, **AppAPI and HaRP manage the container**. Docker deployments use HaRP's FRP transport; Kubernetes deployments use HaRP's Kubernetes backend and a directly reachable Service. The app itself remains one stateless process. The [managed installation guide](docs/managed-installation.md) covers the platform prerequisites, initial setup and acceptance checks.

The [Kubernetes examples](deploy/) instead describe a workload managed by Argo or equivalent deployment tooling and registered with AppAPI as `manual-install`. This path needs no additional deployment daemon container: the manual daemon entry is a Nextcloud configuration record pointing at the process. The supplied workload uses one replica, a Service, a ConfigMap and an AppAPI Secret, with no database or persistent volume. It selects `ghcr.io/gstenzel/nextcloud_mcp:main`; pin a published version or digest for production.

Choose one deployment owner. Argo can manage Nextcloud, HaRP and its RBAC while AppAPI manages ExApps, but both must not reconcile the same MCP workload. Nextcloud must be able to reach the ExApp for lifecycle callbacks and the selected proxy path; the ExApp must be able to reach Nextcloud over HTTPS. Managed Docker/FRP uses an ephemeral Unix socket under `/tmp`, which must be writable when the container root filesystem is read-only. HaRP's Kubernetes backend may provision its standard PVC even though this app does not persist data.

### Deployment configuration

Start from [config.example.env](config.example.env). The server reads exported environment variables; it does not load dotenv files itself. In a managed deployment AppAPI supplies its standard `APP_*` values and `NEXTCLOUD_URL`; in a manual deployment supply them yourself and use the same registration secret on both sides.

| Variable | Purpose / default |
|---|---|
| `NEXTCLOUD_URL` | Nextcloud base URL, including any installation subdirectory. HTTPS is required except for loopback development. |
| `APP_SECRET` | AppAPI shared secret. In manual mode use the same securely generated value in the process and AppAPI registration. |
| `APP_ID` | `nc_mcp`; must match the registered ExApp. |
| `APP_VERSION` | Defaults to the version embedded from the manifest; keep it aligned with the AppAPI registration. The settings form and MCP handshake report the compiled build version, independent of this deployment value. |
| `APP_HOST`, `APP_PORT` | Bind address and port for manual TCP operation; defaults `0.0.0.0` and `8080`. |
| `NCMCP_RESOURCE_URL` | Optional exact public HTTPS MCP URL and token audience, ending in `/mcp` without a trailing slash. Empty defaults to normalized `NEXTCLOUD_URL` + `/exapps/<APP_ID>/mcp` for standard HaRP. Set an override for the PHP proxy or a dedicated endpoint. |
| `NCMCP_OIDC_ISSUER` | Exact discovery `issuer`; defaults to the normalized Nextcloud base URL. |
| `NCMCP_OIDC_DISCOVERY_URL` | Defaults to the Nextcloud base plus `/index.php/apps/oidc/openid-configuration`. |
| `NCMCP_REQUIRED_SCOPES` | Comma-separated required scopes; defaults to `openid`. |
| `NCMCP_LOG_LEVEL` | `debug`, `info`, `warn` or `error`; defaults to `info`. Logs are JSON on stdout. |

For a standard HaRP deployment, the default canonical resource is:

```text
https://cloud.example.org/exapps/nc_mcp/mcp
```

A manually registered deployment using Nextcloud's PHP proxy instead sets `NCMCP_RESOURCE_URL=https://cloud.example.org/index.php/apps/app_api/proxy/nc_mcp/mcp` explicitly. The default comes only from the trusted deployment configuration, never an incoming Host or forwarded header.

Preserve the installation's URL prefix throughout OAuth configuration. Issuer, discovery endpoint and MCP resource URL serve different purposes and must not be interchanged. The server advertises its protected-resource metadata URL in the HTTP 401 challenge. Clients that also require an origin-root `/.well-known/...` URL may need a reverse-proxy rewrite; the app does not change ingress rules automatically.

## Administration in Nextcloud

Open **Settings → Administration → Declarative Settings → MCP Server**, at **`/settings/admin/declarative_settings`**. For an installation under a subdirectory, include that prefix. Installations without rewritten URLs may use `/index.php/settings/admin/declarative_settings`. The native forms appear when the ExApp is registered and enabled, even if OIDC setup is incomplete. **MCP Server – General** shows the running build version, available-tool count, canonical MCP URL and setup guidance. Separate Mail, Files, Sharing, Calendar, Tasks, Collectives, Search and System forms present individual switches, with read-only operations first and write/destructive operations labeled. Each switch shows its exact tool name and effect in the hint. On supported AppAPI versions, the Nextcloud administration Overview also reports the app's setup checks; those callbacks are authenticated and do not expose a new public endpoint.

| Setting | Meaning |
|---|---|
| Allowed OAuth client IDs (`oidc_client_ids`) | Comma-separated, exact client IDs registered in Nextcloud's OIDC provider. Enter IDs, not client secrets. An empty value denies every client. |
| Individual tool switches (`tool_<tool_name>`) | One native checkbox per registered operation. All tools start disabled; missing or newly introduced tools remain disabled. |

Settings are stored in Nextcloud AppConfig. Each process caches them for up to two seconds and rechecks them before requests and upstream operations; applying changes also depends on the next settings fetch completing. No Go process restart is needed. If settings cannot be fetched after that lifetime, or the stored value is malformed, the server denies access rather than using an expired configuration. The client allowlist is administrator-managed; there is no environment-variable fallback.

Tool selection is enforced for both `tools/list` and tool execution. A disabled tool cannot be called using an old cached tool name. Removing a client ID prevents subsequent MCP use by that client even while an already issued JWT is otherwise valid. An operation already dispatched before a setting was changed cannot be recalled.

**After changing enabled tools, reload the tool list in ChatGPT's configuration for this app.** Changes in Nextcloud do not automatically refresh ChatGPT's cached tool list. Reconnect or start a fresh conversation if that client still shows an old list. This client-side refresh affects discovery; the server's restrictions apply independently.

### Available tool areas

The selectable catalog includes reads and independently enabled writes. Mail and Collectives require their respective Nextcloud apps and user access; Calendar and Tasks use Nextcloud's CalDAV service. All tool switches remain off unless an administrator enables them. Existing Files-only Search grants keep their original scope; wider app search has separate switches.

| Area | Tools |
|---|---|
| Files — read | `files_list`, `files_stat`, `files_resolve_link`, `files_search`, `files_read_text`, `files_extract_text`, `files_download_chunk` |
| Files — write | `files_create_folder`, `files_create`, `files_update`, `files_edit_text`, `files_copy`, `files_move`, `files_delete` |
| Shares | `shares_list`, `shares_get`, `shares_search_recipients`, `shares_create`, `shares_create_link`, `shares_update`, `shares_delete` |
| Search and capabilities | Files-only `search_list_providers`, `search_query`; wider `search_list_app_providers`, `search_query_app`; `nextcloud_capabilities` |
| Mail — read | `mail_list_accounts`, `mail_list_mailboxes`, `mail_list_messages`, `mail_get_message`, `mail_get_thread`, `mail_download_attachment`, `mail_list_drafts`, `mail_get_draft`, `mail_list_outbox`, `mail_get_outbox` |
| Mail — drafts and attachments | `mail_create_draft`, `mail_update_draft`, `mail_delete_draft`, `mail_reply_draft`, `mail_forward_draft`, `mail_attach_file`, `mail_remove_attachment`, `mail_save_attachment` |
| Mail — message state and sending | `mail_set_flags`, `mail_move_message`, `mail_archive_message`, `mail_trash_message`, `mail_delete_message`, `mail_send`, `mail_send_draft`, `mail_reschedule_outbox`, `mail_cancel_outbox` |
| Calendar — read | `calendar_list`, `calendar_list_events`, `calendar_get_event`, `calendar_list_occurrences`, `calendar_freebusy` |
| Calendar — write | `calendar_create`, `calendar_update`, `calendar_create_event`, `calendar_update_event`, `calendar_delete_event`, `calendar_move_event` |
| Tasks — read | `tasks_list_lists`, `tasks_list`, `tasks_get` |
| Tasks — write | `tasks_create`, `tasks_update`, `tasks_complete`, `tasks_delete`, `tasks_set_parent`, `tasks_move`, `tasks_create_list`, `tasks_update_list`, `tasks_delete_list` |
| Collectives — read | `collectives_list`, `collectives_list_pages`, `collectives_get_page`, `collectives_search_pages`, `collectives_list_deleted_pages` |
| Collectives — write | `collectives_create_page`, `collectives_update_page`, `collectives_rename_page`, `collectives_move_page`, `collectives_copy_page`, `collectives_delete_page`, `collectives_restore_page` |

The [API coverage matrix](docs/api-coverage.md) records each write's upstream contract, versions, effects, concurrency and fixture evidence. These adapters were checked against official documentation/source and local fixtures; live write acceptance on your target deployment remains separate. The MCP adapters never automatically retry write requests; Nextcloud Mail may independently retry outgoing delivery. After an uncertain response, inspect the object or Mail outbox before repeating an action.

Each tool grants its complete documented operation. Draft creation and sending, message trashing and permanent deletion, and local sharing and public-link creation have separate switches. Typed updates set supplied state; they are not generic dispatchers. The removed `human_has_given_approval` input was model self-attestation, not independent consent. Clients retain their normal user-review policies; the server enforces the real client/user/tool permissions.

### Optional workflow prompts

Clients that support MCP prompts can select `inbox_review`, `reply_draft` or `plan_day`. A prompt appears only when all referenced tools are enabled. Retrieving it produces a text template without reading domain data or executing tool actions; policy checks may refresh administrator settings through AppAPI. Subsequent tool calls use normal authorization. The workflows also work through direct tools. Claude Code and the OpenAI Agents SDK document prompt support; arbitrary prompt discovery/UI behavior in ChatGPT is unverified. See the [tool-design decision](docs/tool-design.md) for client sources and prerequisites.

## Upgrading an existing ExApp deployment

For installations upgrading from the former combined tool list (`tool_status`), plan a short reconnect window. **The grouped individual switches deliberately start disabled; reselect the desired tools manually.** The previous combined setting is ignored and left untouched for rollback; existing OAuth client IDs are retained. The new individual selections persist across subsequent upgrades/restarts.

1. Update the process/container while retaining the same ExApp ID and AppAPI shared secret.
2. Open `/settings/admin/declarative_settings`. An already enabled ExApp refreshes the settings forms at process startup (including manual/container-only upgrades). If the forms still look old, inspect the settings registration log, then disable and re-enable once through Nextcloud if necessary using the commands below. Both registration paths retain the existing AppConfig values; do not unregister the app as an upgrade step.
3. Check the allowed IDs in **MCP Server – General**. Use the same exact IDs as the OIDC clients. In the corresponding domain forms, explicitly enable the intended individual tools; the legacy combined grants are not migrated automatically. Subsequent grouped-layout upgrades keep those individual selections.
4. Remove the obsolete `NCMCP_OIDC_CLIENT_IDS` variable from the deployment. It no longer authorizes any client.
5. Wait at least two seconds, reconnect the MCP client if needed and reload its tool list. Confirm a permitted read tool succeeds and a disabled tool is rejected.

Run these commands using your installation's normal `occ` invocation:

```sh
occ app_api:app:disable nc_mcp
occ app_api:app:enable nc_mcp
```

No local token database needs to be migrated. Nextcloud remains the owner of the OAuth clients, grants and admin settings. The general form keeps its stable ID and the existing OAuth client key, replacing the obsolete combined UI. Each individual permission is now stored under its own stable key; the application does not rewrite saved choices. The full tool catalog is selectable by the administrator; missing/new grants remain off. Reload the admin page after startup registration and explicitly select any desired new operations. Refresh client schemas as well: old approval-boolean inputs are no longer part of write tools.

## Logs and health

The Go process writes structured JSON logs to stdout. The default `info` level provides operational events; use `debug` temporarily for additional diagnostics. The logging contract excludes credentials, bearer tokens, request/response bodies and tool arguments or results. Logs contain bounded operational metadata rather than document or message content. Changing `NCMCP_LOG_LEVEL` requires restarting the process; tool and client settings do not.

For the example Kubernetes deployment or local container:

```sh
kubectl logs deployment/nc-mcp --container nc-mcp
docker logs nc-mcp-local
```

Use the namespace or container name appropriate to your deployment. Collect and rotate these logs through your normal container logging system; the app does not create log files or require a volume. Optional FRP subprocess output is not forwarded because its errors can contain private transport configuration; the Go supervisor reports its lifecycle status.

`GET /heartbeat` reports transport health independently of OIDC readiness. Liveness **and Service readiness** use this endpoint so Nextcloud can reach the process before registration, during provider setup and while the ExApp is disabled. `/readyz` diagnoses enabled state, settings and OIDC readiness; it must not be used to exclude an unregistered, disabled or incompletely configured process from the callback path. Discovery/JWKS initialization is on demand and retried with a cooldown, without a permanent background worker. Existing JWT validation and key-cache expiry checks still apply after initialization.

## Compatibility and limitations

- **Authentication:** The server validates RS256 access JWTs with `typ=at+jwt`, the exact issuer and resource audience, the allowed client, the internal Nextcloud subject, required scopes and expiry. It delegates through AppAPI using that verified subject and does not forward the user's bearer token to downstream APIs. An AppAPI credential is required even on the public proxy routes.
- **Revocation:** Local JWT validation does not immediately observe individual grant revocation or changes to users/groups. Choose short access-token lifetimes. Disabling the ExApp, removing a client ID or disabling a tool applies separately through the AppAPI/configuration checks.
- **Documents and downloads:** Text extraction supports bounded DOCX, XLSX, PPTX and ODT archives up to 2 MiB compressed; it is not layout rendering or formula recalculation. PDF extraction is unavailable. Binary file downloads return base64 in chunks of at most 64 KiB, with ETag checks across chunks; the MCP client must consume or reconstruct the bytes.
- **Files and Collectives:** File uploads/replacements and page Markdown writes are bounded to 1 MiB. File writes use strong ETags or create-only conditions. Folder copy/move/delete are not exposed. Collectives metadata mutations use the app API; its title pre-read is not an atomic lock. `collectives_delete_page` can permanently delete a page and its subpages when the server's trash backend is unavailable. Its result preserves the native trash timestamp when reported and distinguishes `trash_reported` from `not_reported`; it does not promise recovery.
- **Shares:** Local user/group sharing and public-link creation have separate tools. Share writes request `sendMail=false`; server activity and notification policies still apply. The OCS share-update API has no ETag precondition.
- **Search:** `search_query` remains Files-only. Explicitly enabling `search_query_app` broadens access to discovered installed providers, which may have their own external integrations. Capability discovery never enables tools.
- **Calendar/tasks:** Resource lists return recurring masters; `calendar_list_occurrences` requests actual server-expanded instances. Free/busy reports one accessible calendar with `completeness=server_reported_unverified`; an empty result does not prove availability. It does not query arbitrary attendees. Object writes support non-recurring resources without scheduling data; invitations, recurring edits and delivered task reminders are not implemented. Task-list deletion and task-move sources require verified ownership, and hierarchy is distinct from blocking dependencies. See [CalDAV details](docs/caldav-api.md).
- **Mail:** Reads may populate Mail caches; timestamp pagination can omit boundary ties on affected versions. Mail v5.13.6 is the source reference; internal draft/message/outbox routes are version-sensitive. Draft IDs may change or migrate between local storage and IMAP. Queued or retrying mail is not delivered mail, and an uncertain send must not be blindly repeated. See [Mail contracts and limitations](docs/mail-api.md).
- **Deployment:** The supplied example is a single replica. Other Nextcloud versions, optional app versions, multiple replicas and the chosen HaRP/proxy path need their own acceptance checks. Successful checks on one deployment do not cover every installation combination.

## Container builds

[GitHub Actions](https://github.com/gstenzel/nextcloud_mcp/actions) runs checks before building and publishing images to [GitHub Container Registry](https://github.com/gstenzel/nextcloud_mcp/pkgs/container/nextcloud_mcp). Published images target `linux/amd64` and `linux/arm64`.

| Git ref | Container tags |
|---|---|
| `main` | `main`, `sha-<full commit SHA>` |
| Stable version tag `vX.Y.Z` | `X.Y.Z`, `X.Y`, `latest`, `sha-<full commit SHA>` |
| Prerelease tag `vX.Y.Z-rc.N` | `X.Y.Z-rc.N`, `sha-<full commit SHA>` |
| Pull request | Build check only; no registry push |

`latest` follows the most recently published stable version tag; development and prerelease builds do not update it. A manual workflow run can publish only from `main`. Publishing uses the workflow's short-lived `GITHUB_TOKEN`; maintainers do not need to configure a separate registry password. Before deploying a newly created package, confirm that its visibility is public and the selected image can be pulled anonymously.

```sh
docker pull ghcr.io/gstenzel/nextcloud_mcp:main
```

## Development and verification

Use Go 1.27.5, matching `go.mod` and the container build. From the repository root:

```sh
go mod tidy -diff
go vet -tags integration ./...
go test -race ./...
go build ./cmd/nc-mcp ./cmd/exapp-check
docker build -t nc-mcp:local .
```

The [managed installation guide](docs/managed-installation.md) covers the Apps UI, HaRP and first-install acceptance. The [manual setup and test guide](exapp/README.md) covers real OAuth/PKCE, read-only MCP probes, changing policy and testing restart behavior. [Verification notes](docs/verification.md) separate local fixtures from live observations, and [API coverage](docs/api-coverage.md) maps tools to source contracts and tests. [ADR 002](docs/adr-002-stateless-exapp.md) explains the authentication/state model; [tool design](docs/tool-design.md) explains semantic operations and optional prompts. The [changelog](CHANGELOG.md) and [release checklist](docs/release.md) describe this release candidate and the remaining publication steps.

## License and project links

MIT, copyright 2026 Gerhard Stenzel and contributors. See [LICENSE](LICENSE).

[Source repository](https://github.com/gstenzel/nextcloud_mcp) · [Issue tracker](https://github.com/gstenzel/nextcloud_mcp/issues) · [Nextcloud ExApp documentation](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/index.html)
