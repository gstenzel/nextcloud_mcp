# Setup and test guide

This guide runs MCP Server as a local Go process or a manually deployed container, registers it as an ExApp and exercises OAuth through the real Nextcloud PHP proxy. For installation controlled by the Apps UI and HaRP, use the [managed installation guide](../docs/managed-installation.md). That guide also covers testing the versioned release manifest before Store publication. This manual guide verifies your network, provider and optional apps; release acceptance remains tracked in the [release guide](../docs/release.md).

The runtime has one authentication path: Nextcloud's `oidc` provider issues access JWTs, Go validates them, and AppAPI supplies the verified user's context to Nextcloud APIs. Nextcloud stores OAuth clients, grants, consent, client-ID permissions and tool settings. The process does not store user tokens and needs no database or persistent volume.

## 1. Prerequisites

- Nextcloud 35 with AppAPI enabled. Use a test instance or dedicated test account/resources for acceptance checks.
- The additional **OpenID Connect Provider (`oidc`, H2CK/oidc)** app for OAuth/MCP use; the implementation reference is **2.6.5**. Heartbeat and ExApp enable/settings registration can run before the provider is configured. The built-in `oauth2` app and the `user_oidc` login app serve different roles.
- A Nextcloud administrator to register the ExApp and OAuth clients and configure the admin settings.
- Go 1.27.5 for a source build, or Docker for a local image build.
- Network access in both directions: Go → Nextcloud over HTTPS, and Nextcloud → Go for lifecycle and proxy requests. Outbound access from a laptop alone is insufficient for an ExApp.

A `manual-install` deploy-daemon entry is a Nextcloud configuration record; no additional daemon container or HaRP service is required for this path. Nextcloud may use Authentik, LDAP or another login backend internally. Neither this server nor the diagnostic client needs its own Authentik connection.

## 2. Run local checks

From the repository root:

```sh
go mod tidy -diff
go vet -tags integration ./...
go test -race ./...
go build ./cmd/nc-mcp ./cmd/exapp-check
```

These tests use local HTTP fixtures and synthetic credentials. They do not require a live Nextcloud account. `cmd/exapp-check` has tests for PKCE, callback state/host/replay checks, bounded responses and safe diagnostic output. Local tests do not establish compatibility with every installed OIDC/AppAPI version or reverse proxy; the following steps test those boundaries.

## 3. Choose public URLs and register an OAuth client

Example for Nextcloud installed at the origin root:

| Purpose | Example |
|---|---|
| Nextcloud base | `https://cloud.example.org` |
| Canonical MCP resource | `https://cloud.example.org/index.php/apps/app_api/proxy/nc_mcp/mcp` |
| Protected-resource metadata | `https://cloud.example.org/index.php/apps/app_api/proxy/nc_mcp/oauth-protected-resource` |
| OIDC discovery | `https://cloud.example.org/index.php/apps/oidc/openid-configuration` |
| Expected issuer | Exactly the `issuer` returned by discovery; the reference provider uses the Nextcloud base URL. |
| Local diagnostic callback | `http://127.0.0.1:8765/callback` |

These examples explicitly select the manual PHP-proxy path. Managed HaRP instead uses `/exapps/nc_mcp/mcp`, which is the default when `NCMCP_RESOURCE_URL` is empty. Choose the correct route and keep it consistent throughout this guide. For an installation under `/nextcloud`, preserve that prefix in all URLs. Do not use the discovery URL as the issuer. The MCP resource includes the proxy prefix and has no trailing slash; it must agree between the server, provider and client. Go derives the managed default only from trusted deployment configuration, never an incoming Host or forwarded header.

In Nextcloud's **OpenID Connect Provider** administration, register a dedicated diagnostic client:

1. Use Authorization Code with PKCE S256. A public client is sufficient for the local test. A confidential diagnostic client must permit `client_secret_post`.
2. Register exactly `http://127.0.0.1:8765/callback` as its redirect URI.
3. Enable **JWT access tokens**. Opaque access tokens are rejected. The reference provider issues RS256 access JWTs with `typ=at+jwt`.
4. Configure the full MCP URL as the client's `resource_url`/permitted resource. The diagnostic client sends that same URL in the OAuth `resource` parameter.
5. Allow `openid offline_access`. The server requires `openid` by default, while the optional refresh check needs `offline_access`. Apply additional required scopes to client and provider/group policy as appropriate.
6. Permit the test user's group, if the provider limits client access by group. The user must be able to complete Nextcloud's consent flow.
7. Keep the client ID for the MCP Server admin setting and diagnostic client. The Go server does not need the OAuth client secret.

H2CK/oidc 2.6.5 places the internal Nextcloud UID in the access token's `sub`. No email-to-account or Authentik claim mapping is needed.

Sources: [OIDC provider 2.6.5](https://github.com/H2CK/oidc/tree/2.6.5), [JWT access tokens](https://github.com/H2CK/oidc/blob/2.6.5/README.md#jwt-access-tokens-rfc9068), [resource policy](https://github.com/H2CK/oidc/blob/2.6.5/lib/Service/ResourcePolicyService.php).

## 4. Start and register the process

### Process configuration

The full example is [config.example.env](../config.example.env). Store real secrets in your secret manager or a private file outside the checkout. The binary reads exported variables and does not load dotenv files. Avoid shell tracing when loading secrets.

```sh
export APP_ID=nc_mcp
export APP_VERSION=0.2.0
export APP_HOST=0.0.0.0
export APP_PORT=8080
export NEXTCLOUD_URL='https://cloud.example.org'
export NCMCP_RESOURCE_URL='https://cloud.example.org/index.php/apps/app_api/proxy/nc_mcp/mcp'
export NCMCP_OIDC_ISSUER='https://cloud.example.org'
export NCMCP_OIDC_DISCOVERY_URL='https://cloud.example.org/index.php/apps/oidc/openid-configuration'
export NCMCP_REQUIRED_SCOPES='openid'
export NCMCP_LOG_LEVEL='info'
```

Also set `APP_SECRET` securely to a random value of at least 32 characters. Manual registration must use the **same value** as the process. A container deployed by AppAPI receives its platform secret automatically. Do not place OAuth client IDs or client secrets in this server environment: client IDs are configured in Nextcloud in step 5.

`NEXTCLOUD_URL` is the API base for AppAPI and the other Nextcloud APIs; use a container-reachable HTTPS URL. Keep the explicit `NCMCP_RESOURCE_URL` above for this PHP-proxy example: omitting it selects the managed HaRP route. Issuer and discovery overrides may be omitted when their defaults match the provider. `APP_HOST` is the process's bind address; it is not the hostname to register with Nextcloud.

```sh
go run ./cmd/nc-mcp
```

In a second terminal:

```sh
curl --fail http://127.0.0.1:8080/heartbeat
```

Expected response: `{"status":"ok"}`. The process can answer heartbeat before registration or OIDC provider readiness while MCP operations remain unavailable. It obtains its enabled state and admin settings from Nextcloud. OIDC discovery and signing-key initialization run on demand with bounded retries, so a provider configured later can recover without a process restart.

The address registered with AppAPI must be reachable **from Nextcloud**. `127.0.0.1` inside a Nextcloud container points at that container, not at your laptop. Use an appropriately reachable host or service, or a deliberately configured tunnel. Restrict access to the direct process port to the Nextcloud network path; remote MCP clients use the public Nextcloud proxy URL.

### AppAPI registration

Run the following on the Nextcloud side. `occ` means your usual invocation as the webserver user, for example `sudo -u www-data php occ`. Check the installed version's options first:

```sh
occ app_api:daemon:register --help
occ app_api:app:register --help
```

For a dedicated manual test daemon without HaRP:

```sh
occ app_api:daemon:register nc_mcp_manual 'NC MCP local test' \
  manual-install http HOST-REACHABLE-FROM-NEXTCLOUD \
  'https://cloud.example.org'
```

Replace `HOST-REACHABLE-FROM-NEXTCLOUD` with the actual hostname/IP, without a port. The application port comes from its registration. An existing correctly configured manual daemon can be reused; do not make a test daemon the global default.

Create a private copy of [registration.template.json](registration.template.json) outside the checkout, and fill in the real `id`, `version`, `secret` and `port`. `secret` must equal the running process's `APP_SECRET`. Host and protocol belong to the daemon configuration; similarly named root fields in registration JSON are not a substitute. The file is JSON: `occ` does not expand environment placeholders within it.

```sh
occ app_api:app:register nc_mcp nc_mcp_manual \
  --json-info="$(cat /ABSOLUTE/PRIVATE/PATH/nc-mcp-registration.json)" \
  --silent --wait-finish
occ app_api:app:enable nc_mcp
occ app_api:app:list
```

The CLI takes a JSON **string**, not a JSON file path. For this administrative command the expanded argument therefore briefly contains the shared secret; use a trusted administration context and do not log the expanded command. AppAPI also accepts a local absolute XML path with `--info-xml` for the manifest-based path.

The process must already be reachable before `--wait-finish`. If `nc_mcp` is registered, follow the [upgrade steps](../README.md#upgrading-an-existing-exapp-deployment) rather than unregistering it. An HTTP 404 for optional `/init` is intentional: this app has no long-running initialization job. The authenticated `/enabled` callback registers its settings forms and, where supported, setup checks for Nextcloud administration Overview. OIDC provider availability is not a prerequisite for that callback.

The MCP and metadata routes are **PUBLIC** in the AppAPI manifest. This avoids requiring a PHP browser session. Go still validates the AppAPI envelope and, for MCP, the client's resource access JWT. Calling the container directly without the AppAPI envelope does not exercise the public OAuth path.

Sources: [ExApp lifecycle](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/development_overview/ExAppLifecycle.html), [AppAPI daemon CLI](https://github.com/nextcloud/app_api/blob/stable35/lib/Command/Daemon/RegisterDaemon.php), [registration CLI](https://github.com/nextcloud/app_api/blob/stable35/lib/Command/ExApp/Register.php), [ExApp routes](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/api/routes.html).

## 5. Configure clients and tools in Nextcloud

As a Nextcloud administrator, open **`/settings/admin/declarative_settings` → MCP Server**. Include your installation's subdirectory prefix if necessary; without URL rewriting use `/index.php/settings/admin/declarative_settings`.

The General form description shows the build version, available-tool count, canonical MCP URL and setup guidance. Native switches are grouped by domain; read-only operations appear before writes, with destructive operations labeled. If OAuth is not ready, review the app's setup warnings in Nextcloud administration Overview on supported AppAPI versions. The setup-check callback is authenticated and is not a public manifest route.

In **Allowed OAuth client IDs**, enter the diagnostic client's exact ID. For more than one client, use a comma-separated list such as `diagnostic-client-id, chatgpt-client-id`. These are IDs, not client secrets. An empty field denies all clients. This field is stored as AppConfig key `oidc_client_ids` and has no environment-variable fallback.

All tools start disabled. For the first test, enable the following read tools where the corresponding data/app is available:

- `files_list`
- `search_list_providers`
- `mail_list_accounts` if Mail is installed and the user has an account
- `calendar_list`
- `tasks_list_lists`
- `collectives_list` if Collectives is installed and the user has access

Each process caches client and tool settings for up to two seconds and rechecks them before requests and upstream operations; an expired cache requires a fresh settings fetch. Missing/new tools remain disabled. Every registered tool is independently selectable, including writes; no additional verification gate overrides administrator grants. The [API coverage matrix](../docs/api-coverage.md) distinguishes fixtures from live acceptance. An unavailable or malformed settings source fails closed after the bounded cache lifetime.

When upgrading an already enabled deployment, startup refreshes the registered forms even without an enable callback. Reload the settings page and check the displayed build version and available-tool count. The general form retains ID `tool_settings` and key `oidc_client_ids`. On upgrade from the old combined list, manually re-enable the desired tools: the legacy `tool_status` value is ignored (not deleted) and every new per-tool key starts disabled. Subsequent upgrades retain the individual `tool_<tool_name>` settings. If registration fails, the process logs the error and retries every ten seconds; the normal disable/re-enable callback also registers the forms. See the [complete upgrade procedure](../README.md#upgrading-an-existing-exapp-deployment).

After any tool change, **reload the tool list in ChatGPT's configuration for this app**. The server enforces the new policy even when the client's displayed list is stale.

Source: [AppAPI Declarative Settings](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/api/settings.html).

## 6. Exercise OAuth and MCP through Nextcloud

Run the diagnostic client on the computer with your browser. It listens only on the configured loopback IP. This terminal needs the public URLs and diagnostic client ID, and its client secret only if using a confidential client. It does **not** need `APP_SECRET`.

```sh
export NEXTCLOUD_URL='https://cloud.example.org'
export NCMCP_RESOURCE_URL='https://cloud.example.org/index.php/apps/app_api/proxy/nc_mcp/mcp'
export NCMCP_OIDC_ISSUER='https://cloud.example.org'
export NCMCP_OIDC_DISCOVERY_URL='https://cloud.example.org/index.php/apps/oidc/openid-configuration'
export NCMCP_TEST_CLIENT_ID='OIDC-DIAGNOSTIC-CLIENT-ID'
export NCMCP_TEST_REDIRECT_URI='http://127.0.0.1:8765/callback'
```

For a confidential client, load `NCMCP_TEST_CLIENT_SECRET` securely. A public PKCE client does not need it. Set `NCMCP_REQUIRED_SCOPES` to any additional server-required scopes; the diagnostic client also requests `openid offline_access`.

Start with public discovery, without issuing an OAuth grant:

```sh
go run ./cmd/exapp-check --discovery-only
```

Expected checks: anonymous MCP rejected with HTTP 401; protected-resource metadata contains the exact resource and issuer; discovery advertises PKCE S256. The diagnostic client obtains the metadata URL from the HTTP challenge. `NCMCP_TEST_METADATA_URL` can override it if needed, but must have the same origin as the MCP URL.

Then perform interactive OAuth:

```sh
go run ./cmd/exapp-check
```

Open the one-time authorization URL printed by the tool, sign in through Nextcloud as the test user and grant access. The program exchanges the code with its PKCE verifier and checks invalid-bearer and ID-token rejection, MCP initialization, `tools/list` and the six enabled read tools above.

Diagnostic results contain statuses, counts and token lifetimes, without tokens or returned file/message data. A disabled tool is `SKIP`; a selected tool that fails is `FAIL`. `files_list` requests at most one root entry. Mail probing lists accounts without reading message bodies or changing flags. The diagnostic client does not invoke mutation tools.

Optional refresh check:

```sh
go run ./cmd/exapp-check --refresh
```

This creates a new diagnostic grant and performs one refresh. It verifies MCP use after refresh; it does not independently prove immediate invalidation of the earlier access token or identity equality through a separate UserInfo/OCS call. Tokens stay in process memory. Nextcloud retains the grant/consent until it is revoked there.

### Verify policy and lifecycle changes

Use a real MCP test client and retain a permitted access token while checking the following:

1. List tools and run an enabled read tool successfully.
2. Disable that tool in Nextcloud, wait at least two seconds and list again. It must disappear. Calling its old cached name directly must fail as well.
3. Remove the test client's ID from the admin allowlist, wait at least two seconds and retry MCP with the same otherwise valid token. Access must fail. Restore the ID and check it works again after the cache interval.
4. Restart the Go process. Client IDs and tool choices must be restored from Nextcloud; newly introduced tools must remain off.
5. Disable the ExApp in Nextcloud. Subsequent MCP access must be blocked. Re-enable it and confirm the existing settings remain selected.
6. Use a second dedicated test account to check user separation for the data you enable, without publishing private contents in issues or logs.

For an outage check, use a test deployment: if Nextcloud's AppConfig source becomes unreachable, a cached permission must not stay usable after its two-second TTL. An already dispatched operation cannot be recalled by a later settings change.

## 7. Connect ChatGPT or another remote MCP client

Create a separate OIDC client for each external integration, using the redirect URIs supplied by that client. Configure JWT access tokens, PKCE and the resource URL as above, and add its exact ID under **MCP Server** at `/settings/admin/declarative_settings`. The external MCP client owns the OAuth credentials and callback; the Go ExApp has no separate login/callback service.

Use the canonical public MCP resource URL when connecting. Verify the actual client's discovery, consent, refresh and selected tools. Clients that require an origin-root `/.well-known/...` URL may need a corresponding reverse-proxy rewrite in addition to the advertised challenge metadata.

**Reload the tool list in ChatGPT after enabling or disabling tools in Nextcloud.** If the client continues to display a stale list, reconnect or use a fresh conversation after reloading. The server denies disabled tools independently of client cache state.

## 8. Containers, Kubernetes and optional HaRP

Build and run an image from the checked-out source:

```sh
docker build -t nc-mcp:local .
docker run --rm --name nc-mcp-local \
  --env-file /ABSOLUTE/PRIVATE/PATH/nc-mcp.env \
  --read-only --cap-drop=ALL --security-opt=no-new-privileges \
  -p 8080:8080 nc-mcp:local
```

This uses TCP/manual-install. Limit the published port's network reachability to Nextcloud; MCP clients use the Nextcloud proxy. The container runs as UID 65532 and needs no database or persistent volume.

To test an image produced by GitHub Actions, pull `ghcr.io/gstenzel/nextcloud_mcp:main` and substitute that image for `nc-mcp:local` in the run command. `main` tracks the development branch; `latest` is updated only when a stable version tag is published; use `sha-<full commit SHA>`, a published version or an image digest for repeatable tests. Confirm that the corresponding workflow completed and that the package is publicly pullable before testing a fresh installation. See [container tag behavior](../README.md#container-builds).

The [Kubernetes examples](../deploy/) target a manually registered service managed by Argo or equivalent deployment tooling. ConfigMap `nc-mcp-config` contains the nonsecret deployment values from the example; Secret `nc-mcp-appapi`, key `app-secret`, contains `APP_SECRET`. OAuth client IDs and tool choices are stored in Nextcloud, not in this ConfigMap. The example selects `ghcr.io/gstenzel/nextcloud_mcp:main`; pin a published version or digest and set appropriate network selectors. Nextcloud must be able to reach the Service.

Liveness and readiness use **`/heartbeat`** so a disabled or not-yet-registered process remains reachable for enable callbacks. `/readyz` is an enabled-state/settings/OIDC diagnostic and must not remove that process from the callback path while configuration is incomplete.

For managed **Docker/FRP** HaRP, the platform supplies `HP_SHARED_KEY`, `HP_FRP_ADDRESS`, `HP_FRP_PORT` and `APP_PORT`. Managed Kubernetes uses direct TCP and does not inject the FRP variables; see the [managed installation guide](../docs/managed-installation.md). The image contains FRP 0.71.0, downloaded with a release checksum check during build. Go supervises FRP and serves `/tmp/exapp.sock` instead of TCP. Provide a writable ephemeral `/tmp` when the container uses a read-only root filesystem; for a Docker-based HaRP test this can be `--tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777`.

The transport uses mTLS when `/certs/frp` contains `client.crt`, `client.key` and `ca.crt` readable by UID 65532. Without that directory the internal FRP connection is unencrypted and belongs in an isolated trusted network. Public OAuth/MCP and Nextcloud API connections still use HTTPS. Test the actual HaRP network path separately; a manual TCP test does not exercise it.

[appinfo/info.xml](../appinfo/info.xml) declares the routes and deployment variables and points to `ghcr.io/gstenzel/nextcloud_mcp:main` for development. Release packaging stamps a staged manifest with the exact matching version image tag. Complete the [installation and publication checks](../docs/release.md) with that final manifest before Store submission. Argo and an AppAPI-managed deploy daemon should not manage the same deployment concurrently.

## 9. Logs and troubleshooting

`NCMCP_LOG_LEVEL` accepts `debug`, `info`, `warn` or `error`, defaulting to `info`. The Go process writes JSON to stdout; the container platform handles collection and rotation. Tool arguments/results, credentials and request/response bodies are not logged. Debug mode adds operational detail, not raw OAuth exchanges or returned documents. FRP's raw subprocess output is intentionally not forwarded; its supervisor reports lifecycle failures.

```sh
kubectl logs deployment/nc-mcp --container nc-mcp
docker logs nc-mcp-local
```

| Observation | Check |
|---|---|
| Registration hangs or heartbeat fails | Process running; registered host and port reachable from Nextcloud; correct firewall, tunnel or Service routing. |
| Heartbeat works but `/readyz` returns 503 | ExApp enabled, AppConfig reachable and OIDC discovery/signing keys usable. Keep heartbeat as the deployment probe; incomplete provider setup must not block callbacks. |
| MCP returns 503 with `Retry-After: 5` | The verifier is unavailable. Correct the configured provider/discovery endpoint or restore its availability, then retry after the cooldown. No restart is required for provider recovery. |
| MCP or metadata returns 404/403 at the proxy | ExApp enabled; correct ID and PUBLIC routes; correct URL prefix. |
| Access token is rejected | JWT access tokens enabled; exact issuer/resource audience; client ID saved in the MCP Server field; clock and JWKS availability. |
| Valid login but scope denial | Required scopes and provider/client/group permissions. |
| `tools/list` is empty | Enable individual tools in `/settings/admin/declarative_settings`. All are off by default. |
| New setting is missing after upgrading | Disable and re-enable the ExApp once to register its new form; preserve the app ID and existing AppConfig. |
| Old tool list shown in ChatGPT | Reload the app's tool list in ChatGPT, then reconnect or start a fresh conversation if needed. |
| A tool fails after OAuth succeeds | AppAPI user context and the installed app/API version. HTTP 200 alone does not establish OCS success. |
| No refresh token | Provider/client/group permission for `offline_access` and user consent. |
| Restart does not preserve effective permissions | AppConfig reachability, app ID, shared secret and enable state. No environment client-ID fallback is used. |

The verifier accepts RS256 JWTs up to 16 KiB with exactly one matching resource audience. Expiry is strict; `iat`/`nbf` have 30 seconds of tolerance, and the maximum accepted token lifetime is 24 hours. Configure a substantially shorter issuance lifetime for normal use. JWKS cache lifetime is bounded to five minutes; unknown keys and failed initialization retry at most every five seconds. Discovery/key loading has a ten-second total deadline and respects request cancellation; the administrator setup check uses a shorter deadline. These retries are triggered by requests, not a background worker.

Local validation has no immediate per-user revocation signal. Grant revocation and user/group changes may not affect an already issued JWT until expiry; ExApp enabled state and the administrator's client/tool settings are checked separately. No introspection credential or token database is introduced.

The AppAPI secret is a trusted application delegation credential. Go chooses the user only from a validated access JWT, not from caller-provided IDs or a forwarded browser identity. For current adapter limits, including unavailable PDF extraction, write preconditions and Mail draft/send semantics, see the [README](../README.md#compatibility-and-limitations). Record the actual versions and acceptance results for your deployment in your own operational notes; [repository verification notes](../docs/verification.md) describe the evidence available for this code.
