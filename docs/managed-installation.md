# Managed installation through Nextcloud

This guide describes installation of **MCP Server** as an AppAPI-managed ExApp. Nextcloud owns the app's installation, enable/disable state, updates and removal; HaRP creates and reaches its container or Kubernetes workload. The app ID remains `nc_mcp`, and the image is `ghcr.io/gstenzel/nextcloud_mcp`.

**Release status:** App Store registration and a clean managed-installation acceptance run are still pending. The steps below describe the supported target and how to verify it before publication. Successful operation of an existing manually registered Argo workload does not by itself verify this path. Maintainers should also follow [release.md](release.md).

## 1. Prepare the deployment platform

Use Nextcloud 35 with AppAPI enabled and a working HaRP deploy daemon. Before installing MCP Server, use the daemon's **Test deploy** action in AppAPI administration. The basic daemon connection check does not exercise all image-pull, workload-creation and public routing permissions.

Configure the daemon's Nextcloud URL as a public HTTPS URL reachable from ExApp containers, including any installation subdirectory. This value becomes `NEXTCLOUD_URL`, and is the default origin for the OIDC issuer and discovery endpoint. The app permits HTTP only on loopback; an internal URL such as `http://nextcloud` is not a suitable default for this implementation.

Forward the Nextcloud site's `/exapps/` route to HaRP using the instructions for your reverse proxy. AppAPI uses this public route during installation as well as for client requests. A missing route can leave installation waiting for heartbeat even when the daemon's connection check succeeds.

Sources: [AppAPI and External Apps](https://docs.nextcloud.com/server/stable/admin_manual/exapps_management/AppAPIAndExternalApps.html), [HaRP v0.4.8 routing and backend documentation](https://github.com/nextcloud/HaRP/blob/v0.4.8/README.md).

### Docker

Set up HaRP for the Docker host and register it as the desired deploy daemon. In a supported Nextcloud AIO Docker installation, enabling the HaRP container provides the corresponding integration. For other installations, follow the official HaRP deployment guide rather than registering a `manual-install` daemon.

AppAPI supplies `APP_ID`, `APP_VERSION`, `APP_SECRET`, bind settings, Nextcloud URL and HaRP transport variables. The image includes the FRP client. In FRP mode it serves an ephemeral Unix socket under `/tmp`; that directory must be writable if the root filesystem is read-only. Transport certificates, when supplied, must be readable by the image's UID 65532.

### Kubernetes

AppAPI's `stable35` implementation and HaRP `v0.4.8` support the Kubernetes backend. A Kubernetes daemon uses **`kubernetes-install`**, `--harp` and `--k8s`; it connects through HaRP directly to the ExApp's Service, without the Docker/FRP tunnel. The app selects its TCP transport when the FRP variables are absent.

For an in-cluster setup:

1. Run HaRP with `HP_K8S_ENABLED=true`, an existing target namespace and a suitable ServiceAccount.
2. Grant the ServiceAccount the namespaced permissions documented by HaRP for deployments, services, PVCs and pods. Use `clusterip` exposure when HaRP can reach Services within the cluster; this avoids the extra cluster-scoped node-list permission needed by NodePort.
3. Configure the storage class and default PVC size. HaRP currently creates its standard per-app PVC even for this stateless application; no application database or token storage is introduced.
4. Register the Kubernetes daemon in AppAPI and verify **Test deploy**.
5. Keep the public `/exapps/` routing in place.

For the current Nextcloud AIO Helm chart, `HARP_ENABLED: "yes"` enables HaRP's Kubernetes backend. The chart requires you to create the ServiceAccount/RBAC, set `HARP_SERVICE_ACCOUNT_NAME`, and register the daemon yourself. Confirm that your deployed chart version supports these values before changing it. The chart's target namespace is its configured `NAMESPACE`.

An example registration for the AIO Helm service is shown below. Run it with your normal `occ` invocation, replace the URL and shared-key placeholder, and set it as the default only if that is the intended platform-wide choice:

```sh
occ app_api:daemon:register k8s_harp 'Kubernetes HaRP' \
  kubernetes-install http nextcloud-aio-harp:8780 \
  'https://cloud.example.org' \
  --harp --harp_shared_key '<existing-HaRP-shared-key>' \
  --k8s --k8s_expose_type clusterip --set-default
```

This registers a deployment backend; it does not install MCP Server. Do not copy the shared key into the MCP application's configuration. Check the installed command's `--help` and use the actual HaRP service address for your installation.

Sources: [AIO Helm HaRP configuration](https://github.com/nextcloud/all-in-one/blob/main/nextcloud-aio-helm-chart/readme.md#harp--appapi-exapps-configuration), [HaRP Kubernetes backend and RBAC](https://github.com/nextcloud/HaRP/blob/v0.4.8/README.md#kubernetes-backend), [AppAPI stable35 daemon options](https://github.com/nextcloud/app_api/blob/stable35/lib/Command/Daemon/RegisterDaemon.php).

## 2. Choose the canonical MCP URL

With the default app ID and Nextcloud URL, the server derives:

```text
https://cloud.example.org/exapps/nc_mcp/mcp
```

It derives this only from trusted deployment configuration. An incoming `Host` or forwarded header cannot select the OAuth resource or audience. An installation under a subdirectory retains that prefix.

Leave **Public MCP resource URL** empty in Deploy options when this standard HaRP path is correct. Set an explicit `NCMCP_RESOURCE_URL` for another route, for example the PHP proxy:

```text
https://cloud.example.org/index.php/apps/app_api/proxy/nc_mcp/mcp
```

The URL must be absolute HTTPS, end in `/mcp` and have no trailing slash. The same exact URL is used in the provider's allowed resource, the access token audience and the MCP client's server configuration. Moving between the PHP proxy and HaRP changes this resource unless you deliberately retain the original public route; update the OAuth client configuration and reconnect the MCP client accordingly.

Issuer and discovery settings can normally retain their defaults. For a nonstandard OIDC configuration, set the exact issuer and discovery URL in **Deploy options**. These variables are installation configuration; OAuth client IDs and tool switches belong in the Nextcloud admin form.

Source: [AppAPI Deploy options](https://docs.nextcloud.com/server/stable/admin_manual/exapps_management/AdvancedDeployOptions.html).

## 3. Install and configure MCP Server

Once the Store release is available:

1. Open Nextcloud **Apps**, find **MCP Server**, and confirm that the intended deploy daemon is configured as the default.
2. Check **Deploy options** if you need URL/issuer overrides or a nondefault log level.
3. Select **Deploy and Enable**. AppAPI retrieves the signed release manifest and deploys its versioned image.
4. Open **`/settings/admin/declarative_settings` → MCP Server**. The settings form can be registered before the OAuth provider is ready.
5. Install/configure **OpenID Connect Provider (`oidc`, H2CK/oidc)** and register the MCP client's OAuth application. The reference provider version is 2.6.5; it must issue RS256 access JWTs with `typ=at+jwt`, the internal Nextcloud UID as subject, and the exact MCP URL as resource audience. Enable PKCE S256 and register the client's exact redirect URIs.
6. Enter the allowed OAuth client IDs in the MCP Server admin form. Enable only the desired individual tools. An empty client list denies connections; when no tools are enabled, the tool list is empty and tool operations are denied.
7. Complete OAuth from your MCP client and make a read-only test call. Reload ChatGPT's tool list whenever the enabled tools change.

The built-in `oauth2` app and the `user_oidc` login integration do not replace the required OIDC provider. Nextcloud may keep its existing login/SSO backend. The MCP process needs no OAuth client secret, user-token database or separate administrator account.

If the provider is not ready yet, the process keeps heartbeat and lifecycle/settings handling available. Verification attempts retry discovery and keys on demand within bounded limits; MCP access remains closed until the provider is usable. Check the form's setup guidance and the app's setup warnings in Nextcloud's administration Overview. The latter is an optional AppAPI integration on supported versions, not a public status endpoint. Installing/configuring the provider does not require restarting a correctly configured process. Malformed deployment identity, URLs or secrets are still startup errors and must be fixed in the deployment options.

For the provider/client fields and interactive diagnostic commands, see [the OAuth setup section](../exapp/README.md#3-choose-public-urls-and-register-an-oauth-client).

## 4. Verify a managed install before Store publication

Use an isolated Nextcloud 35 test instance where `nc_mcp` is not already registered. Build and publish the intended version image and prepare the matching release archive as described in [release.md](release.md). Extract the archive and supply its **version-pinned** `nc_mcp/appinfo/info.xml`; do not test a different rolling `main` image and call that release acceptance.

Copy the manifest to a path readable by Nextcloud, then run:

```sh
occ app_api:app:register nc_mcp k8s_harp \
  --info-xml=/ABSOLUTE/PATH/nc_mcp/appinfo/info.xml \
  --wait-finish
occ app_api:app:list
```

For a Docker backend, replace `k8s_harp` with that daemon's name. If the canonical URL differs from the managed default, add the declared deployment override:

```sh
--env 'NCMCP_RESOURCE_URL=https://cloud.example.org/custom/mcp'
```

These commands use AppAPI to create the workload. They are different from registering an already-running process through a `manual-install` daemon. A manifest URL/local path is useful for this acceptance test; the App Store publication artifact is still the signed `.tar.gz` archive.

Record the actual Nextcloud, AppAPI, HaRP, OIDC, architecture, Git commit, image digest and tested public URL. Verify:

- Deployment without a ready OIDC provider still reaches heartbeat, enable and the admin settings form. Optional `/init` returning 404 is expected.
- Configure the provider afterwards and confirm MCP can recover without restarting the process.
- Public metadata and OAuth discovery work through the actual HaRP route without relying on a Nextcloud browser session. Complete OAuth and invoke one enabled read tool.
- A disabled tool is absent from discovery and cannot be invoked through a cached tool name. Removing a client ID denies subsequent requests using an otherwise valid token.
- Restart and disable/re-enable retain client/tool choices. An update from one test version to another loads the intended new image and preserves settings.
- Removal on the test instance removes the managed workload as intended. Check the platform's separate persistent-volume retention behavior.

Also test Docker/FRP on a real HaRP deployment before advertising that path as accepted. A successful direct TCP/Kubernetes run does not exercise FRP or its optional mTLS files. Only claim architectures and deployment paths actually exercised in release notes.

## 5. Move an existing Argo/manual deployment deliberately

A Store entry does not adopt an existing `manual-install` workload automatically. Keep the existing deployment serving users while the separate managed acceptance test is performed.

Before a planned cutover, record the current app ID, version, client IDs, tool settings, canonical URL and OAuth resource configuration. Decide whether to retain the public resource URL or migrate clients to `/exapps/nc_mcp/mcp`. Stop Argo from recreating the old MCP workload before giving AppAPI ownership of the replacement. Do not run both controllers against the same workload or register the same app ID twice.

Daemon transfer/removal details depend on the installed AppAPI version. Take an appropriate settings/configuration backup and verify retention on the test instance before touching the live registration. Routine upgrades within one deployment method only require the normal update/enable flow; unregistering an existing live app is not a generic upgrade instruction.
