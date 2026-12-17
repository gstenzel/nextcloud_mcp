# ADR 002: Stateless MCP Server ExApp

Status: implemented. Fresh-installation acceptance and App Store publication remain release steps.
Date: 2026-12-11.

## Decision

Run one Go ExApp. Nextcloud AppAPI authenticates proxy/lifecycle requests and grants trusted app-level user delegation. Nextcloud's additional `oidc` provider (H2CK/oidc 2.6.5 reference) issues resource-bound JWT access tokens to MCP clients. The ExApp validates tokens, binds the verified `sub` to the AppAPI user context, and calls bounded Nextcloud API adapters. It is not an authorization server and does not store or refresh user credentials.

The built-in `oauth2` app, the `user_oidc` login integration and the `oidc` provider are distinct. This implementation requires the last of these to issue the expected JWT access tokens. Nextcloud can itself use Authentik or another SSO provider for login; neither this service nor its diagnostic client contacts Authentik.

## State and administration

Nextcloud stores OAuth clients, grants, consent and the ExApp's settings. The Go process retains only bounded caches and rate limits in RAM. It needs no database, keyring, browser sessions or persistent volume; an AppAPI-managed Kubernetes backend may still allocate a volume as part of its deployment convention. `APP_SECRET` is a platform delegation credential, not a per-user scope-limited credential.

Generated administrator-only Declarative Settings forms are available at `/settings/admin/declarative_settings` under MCP Server. The General form retains ID `tool_settings`; domain forms use stable IDs `permissions_mail`, `permissions_files`, `permissions_sharing`, `permissions_calendar`, `permissions_tasks`, `permissions_collectives`, `permissions_search`, and `permissions_system`. Nextcloud stores a separate AppConfig key per tool:

| Key | Representation | Default |
|---|---|---|
| `oidc_client_ids` | Text containing comma-separated, exact OAuth client IDs | Empty; deny every client |
| `tool_<tool_name>` | String `1` or `0` from the native checkbox; empty is false | Missing/new tools are disabled |

Client permissions belong to Nextcloud administration rather than deployment environment variables. There is no `NCMCP_OIDC_CLIENT_IDS` fallback. The client key and all known tool keys are requested together and published as one validated in-process configuration; this is not a claim that AppAPI reads them in a database transaction. Invalid or unavailable data fails closed.

The settings cache has a maximum two-second TTL per process, with no stale-while-revalidate. The policy is rechecked at MCP boundaries and before upstream operations; a refresh may add network latency. Every registered tool is selectable by the administrator; unknown or missing tool grants deny access, including for writes. An operation already dispatched before a setting was changed cannot be recalled.

Changing the server's tool configuration does not refresh ChatGPT's cached tool list. Administrators must reload the app's tool list in ChatGPT after changes. Server-side restrictions apply even to clients using cached tool names.

The startup sync and enable callback idempotently register the current forms without overwriting AppConfig. After upgrading from the obsolete combined `tool_status` layout, administrators must explicitly reselect tool grants. The old map is ignored and retained for rollback; existing OAuth IDs and later individual selections persist. An unregister/re-register cycle is not part of this upgrade procedure. The native checkbox frontend submits integer 0/1 (Nextcloud server stable35, `apps/settings/src/components/DeclarativeSettings/DeclarativeSection.vue`); AppAPI converts the values to strings (`lib/Service/ExAppConfigService.php`). No custom Vue/JS frontend is required.

## Lifecycle

The authenticated AppAPI `/enabled` callback closes the local gate immediately on disable. Unique CAS tickets prevent an older concurrent enable from defeating a later disable. A fresh process reads current state and settings from Nextcloud.

OIDC discovery and key loading do not run during startup or the enable callback. Lifecycle and settings registration remain available before the provider is configured. Token validation and diagnostics initialize the verifier on demand, with a five-second retry cooldown and bounded request deadlines. MCP access stays closed while no usable verifier is available and can recover after provider setup without restarting the process.

`/heartbeat` is transport health. `/readyz` returns HTTP 204 when the app is enabled, its policy is readable and usable OIDC keys are available, or HTTP 503 otherwise. An empty client/tool allowlist is a valid default-deny configuration and does not by itself fail `/readyz`. Kubernetes uses heartbeat for both liveness and readiness so registration and re-enable callbacks can reach the process. There is no initialization workload: optional `/init` intentionally returns HTTP 404 through the router, as allowed by the ExApp protocol.

The form description explains the provider, client and tool setup and shows the canonical MCP URL. On AppAPI versions supporting the setup-check API, the enable callback also registers checks for Nextcloud administration Overview. Their `/setup_checks` callback requires the AppAPI envelope and has a short total deadline; it needs no public manifest route. An unsupported setup-check registration endpoint logs a warning without blocking lifecycle. These checks report incomplete setup, including empty allowlists, without exposing credentials or user data.

## OAuth and transport

The exact public MCP URL is the JWT audience and the protected-resource metadata `resource`. The managed default is the trusted normalized `NEXTCLOUD_URL` plus `/exapps/<APP_ID>/mcp`; `NCMCP_RESOURCE_URL` can override it for the PHP proxy or another public endpoint. Incoming Host/forwarded headers never select that resource. Metadata remains available before OIDC setup and is advertised in the HTTP 401 challenge. Origin-root well-known routing required by a particular client remains an ingress integration concern. The default issuer is Nextcloud's public base URL; H2CK discovery is under `/index.php/apps/oidc/openid-configuration` and is configured separately. Derived endpoints are confined to the configured origins, responses are bounded, and credentials never follow redirects.

Access tokens require RS256, `at+jwt`, signed `iss/sub/aud/client_id/jti/scope/iat/exp`, valid time bounds and a client ID currently permitted by the administrator. ID tokens, opaque tokens, delegated tokens and sender-constrained tokens are rejected. The subject is the exact internal Nextcloud UID. Public proxy routes do not waive bearer authorization. `X-Original-Authorization` is trusted only within a verified AppAPI shared-secret envelope, and ambiguous credentials are rejected. Downstream requests use AppAPI authentication and the verified UID; the incoming access token is not forwarded.

Local validation has a documented per-user revocation delay until JWT expiry. JWKS refresh is bounded; expired key caches fail closed. Immediate user/group/consent revocation would require an online check, outside the minimal design. Removing an OAuth client ID, disabling a tool or disabling the ExApp applies separately through the administrator policy and enabled-state checks.

Manual-install is one process plus a Nextcloud daemon configuration record. Managed Docker/HaRP adds FRP inside the same image, following Context Agent's transport convention. AppAPI's managed Kubernetes backend connects by direct TCP instead. The [managed installation guide](managed-installation.md) records the platform prerequisites and acceptance procedure; those fresh-installation paths still need a real test. Only one replica is included in the manual example; multi-replica lifecycle and availability behavior are not claimed as tested.

## Operational logging

The Go service emits structured JSON on stdout for collection by the deployment platform. `NCMCP_LOG_LEVEL` selects `debug`, `info`, `warn` or `error`, with `info` as default. The logging contract permits bounded operational metadata and excludes credentials, raw request/response bodies, tool arguments and tool results. The service needs no log file or volume. Raw FRP subprocess output is not forwarded because error messages can include private transport configuration.

## Implementation references

- [ExApp lifecycle](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/development_overview/ExAppLifecycle.html)
- [AppAPI authentication](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/Authentication.html)
- [Declarative Settings](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/api/settings.html)
- [ExApp route registration](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/api/routes.html)
- [Context Agent lifecycle/settings implementation](https://github.com/nextcloud/context_agent/blob/main/ex_app/lib/main.py)
- [Context Agent transport](https://github.com/nextcloud/context_agent/blob/main/start.sh)
- [AppAPI proxy](https://github.com/nextcloud/app_api/blob/stable35/lib/Controller/ExAppProxyController.php)
- [AppAPI configuration storage](https://github.com/nextcloud/app_api/blob/stable35/lib/Service/ExAppConfigService.php)
- [AppAPI setup-check registration](https://github.com/nextcloud/app_api/blob/stable35/lib/Controller/SetupCheckController.php)
- [Authenticated setup-check callback and deadline](https://github.com/nextcloud/app_api/blob/stable35/lib/Service/ExAppSetupCheckRefreshService.php)
- [H2CK/oidc JWT generator](https://github.com/H2CK/oidc/blob/2.6.5/lib/Util/JwtGenerator.php)
- [H2CK/oidc resource policy](https://github.com/H2CK/oidc/blob/2.6.5/lib/Service/ResourcePolicyService.php)
