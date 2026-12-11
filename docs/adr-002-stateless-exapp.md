# ADR 002: Stateless Nextcloud MCP ExApp

Status: implemented. Fresh-installation acceptance and App Store publication remain release steps.
Date: 2026-12-11.

## Decision

Run one Go ExApp. Nextcloud AppAPI authenticates proxy/lifecycle requests and grants trusted app-level user delegation. Nextcloud's additional `oidc` provider (H2CK/oidc 2.6.5 reference) issues resource-bound JWT access tokens to MCP clients. The ExApp validates tokens, binds the verified `sub` to the AppAPI user context, and calls bounded Nextcloud API adapters. It is not an authorization server and does not store or refresh user credentials.

The built-in `oauth2` app, the `user_oidc` login integration and the `oidc` provider are distinct. This implementation requires the last of these to issue the expected JWT access tokens. Nextcloud can itself use Authentik or another SSO provider for login; neither this service nor its diagnostic client contacts Authentik.

## State and administration

Nextcloud stores OAuth clients, grants, consent and the ExApp's settings. The Go process retains only bounded caches and rate limits in RAM. It has no database, keyring, browser sessions or persistent volume. `APP_SECRET` is a platform delegation credential, not a per-user scope-limited credential.

The generated, administrator-only Declarative Settings form is available at `/settings/admin/declarative_settings` under Nextcloud MCP. It has the stable form ID `tool_settings`. AppAPI stores two keys in Nextcloud AppConfig:

| Key | Representation | Default |
|---|---|---|
| `oidc_client_ids` | Text containing comma-separated, exact OAuth client IDs | Empty; deny every client |
| `tool_status` | JSON object mapping tool names to booleans | Missing/new tool names are disabled |

Client permissions belong to Nextcloud administration rather than deployment environment variables. There is no `NCMCP_OIDC_CLIENT_IDS` fallback. Both keys are requested together and published as one validated in-process configuration; this is not a claim that AppAPI reads them in a database transaction. Invalid or unavailable data fails closed.

The settings cache has a maximum two-second TTL per process, with no stale-while-revalidate. The policy is rechecked at MCP boundaries and before upstream operations; a refresh may add network latency. Verification-gated write tools remain unavailable regardless of stored settings. An operation already dispatched before a setting was changed cannot be recalled.

Changing the server's tool configuration does not refresh ChatGPT's cached tool list. Administrators must reload the app's tool list in ChatGPT after changes. Server-side restrictions apply even to clients using cached tool names.

During an upgrade that adds a form field, disable and re-enable the ExApp once if the field is not visible. The enable callback registers the current form schema, while the existing AppConfig values remain. An unregister/re-register cycle is not part of this upgrade procedure.

## Lifecycle

The authenticated AppAPI `/enabled` callback closes the local gate immediately on disable. Unique CAS tickets prevent an older concurrent enable from defeating a later disable. A fresh process reads current state and settings from Nextcloud.

`/heartbeat` is transport health; `/readyz` reflects enabled-state/configuration availability. Kubernetes uses heartbeat for both liveness and readiness so registration and re-enable callbacks can reach the process. There is no initialization workload: optional `/init` intentionally returns HTTP 404 through the router, as allowed by the ExApp protocol.

## OAuth and transport

The exact public MCP URL is the JWT audience and the protected-resource metadata `resource`. Metadata is advertised in the HTTP 401 challenge. Origin-root well-known routing required by a particular client remains an ingress integration concern. The default issuer is Nextcloud's public base URL; H2CK discovery is under `/index.php/apps/oidc/openid-configuration` and is configured separately. Derived endpoints are confined to the configured origins, responses are bounded, and credentials never follow redirects.

Access tokens require RS256, `at+jwt`, signed `iss/sub/aud/client_id/jti/scope/iat/exp`, valid time bounds and a client ID currently permitted by the administrator. ID tokens, opaque tokens, delegated tokens and sender-constrained tokens are rejected. The subject is the exact internal Nextcloud UID. Public proxy routes do not waive bearer authorization. `X-Original-Authorization` is trusted only within a verified AppAPI shared-secret envelope, and ambiguous credentials are rejected. Downstream requests use AppAPI authentication and the verified UID; the incoming access token is not forwarded.

Local validation has a documented per-user revocation delay until JWT expiry. JWKS refresh is bounded; expired key caches fail closed. Immediate user/group/consent revocation would require an online check, outside the minimal design. Removing an OAuth client ID, disabling a tool or disabling the ExApp applies separately through the administrator policy and enabled-state checks.

Manual-install is one process plus a Nextcloud daemon configuration record. Managed HaRP optionally adds FRP inside the same image, following Context Agent's transport convention. Only one replica is included in the example; multi-replica lifecycle and availability behavior are not claimed as tested.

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
- [H2CK/oidc JWT generator](https://github.com/H2CK/oidc/blob/2.6.5/lib/Util/JwtGenerator.php)
- [H2CK/oidc resource policy](https://github.com/H2CK/oidc/blob/2.6.5/lib/Service/ResourcePolicyService.php)
