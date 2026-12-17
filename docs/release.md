# Publishing MCP Server

## Current state and identifiers

The public repository is [gstenzel/nextcloud_mcp](https://github.com/gstenzel/nextcloud_mcp). **Version `0.2.0` is still unreleased.** App Store registration, its certificate and a clean managed-installation acceptance run are pending. The tooling can prepare an unsigned package without publishing to the Store; submission is a separate, explicit action after registration.

| Item | Value |
|---|---|
| Display name | `MCP Server` |
| App ID and certificate CN | `nc_mcp` |
| Repository / Go module | `github.com/gstenzel/nextcloud_mcp` |
| OCI image | `ghcr.io/gstenzel/nextcloud_mcp` |
| Archive root | `nc_mcp/` |
| Example release tag / app version | `v0.2.0` / `0.2.0` |

Do not derive the app ID from the repository name: `nextcloud_mcp` and `nc_mcp` deliberately differ. The display name follows the [App Store rule against including “Nextcloud” in an app name](https://docs.nextcloud.com/server/stable/developer_manual/app_publishing_maintenance/publishing.html). The chosen license remains MIT.

The development manifest and manual Kubernetes example use the rolling `main` image. Release packaging validates the requested Git tag against `<version>` and stamps **only the packaged copy** of `info.xml` with the exact image version. It does not silently change a mismatched source version. A published version's archive and image must remain unchanged; corrections require a new version.

## 1. Plan managed-installation acceptance

Follow [managed-installation.md](managed-installation.md) on an isolated Nextcloud 35 test instance. Preliminary checks can use a development build. After the version image and archive are available in step 4, test that final version-pinned manifest and public image using a real AppAPI/HaRP deploy daemon, before Store submission. `occ app_api:app:register ... --info-xml ...` can exercise this managed deployment path without a Store listing. Publisher registration can proceed independently.

Record the Git commit, image digest, Nextcloud/AppAPI/HaRP/OIDC versions, architecture and public MCP URL. Verify initial installation, settings registration before OIDC is ready, provider recovery, real OAuth/MCP, client/tool restrictions, restart, disable/re-enable, a version update and removal on the test instance. Test Docker/FRP and Kubernetes/direct paths separately before claiming both as accepted. The existing manually registered Argo deployment is useful evidence of operation but does not replace these checks.

The current manifest declares Nextcloud 35 only. AppAPI and **OpenID Connect Provider (`oidc`, H2CK/oidc)** are functional prerequisites; the current App Store dependency schema does not automatically install other Nextcloud apps. Mail and Collectives are optional prerequisites for their respective tools. [API coverage](api-coverage.md) records source-verified selectable writes and app-version limits. Packaging must preserve the documented adapter contracts and must not broaden version support. Verification status is documented, not an additional authorization gate.

## 2. Register the app once

This step is performed by the maintainer, independently of building a container:

1. Sign in to the [Nextcloud App Store](https://apps.nextcloud.com/).
2. Open [Submit app for review](https://apps.nextcloud.com/developer/apps/submit). Use app ID **`nc_mcp`** and the public repository URL.
3. Generate an RSA-4096 private key/CSR with CN `nc_mcp`, either locally or with the Store form's browser-side generator. The generator downloads the private key locally and submits the CSR; keep the private key for release signing outside the checkout.
4. Follow the certificate-request review until Nextcloud issues the signed `nc_mcp.crt`. A manually submitted certificate PR must preserve the upstream template and carry the human contributor's own DCO sign-off; follow the repository's current contribution rules.
5. [Register the app](https://apps.nextcloud.com/developer/apps/new?app_id=nc_mcp) with the signed certificate and proof of possession: a SHA-512 signature over the exact app-ID string `nc_mcp`.
6. Obtain the App Store API token from the Store account settings. It is separate from GitHub's `GITHUB_TOKEN`.

No signing key, certificate request or Store registration is created by the packaging scripts. Source publication alone does not reserve the app ID or create the Store listing.

Sources: [App Store developer guide](https://nextcloudappstore.readthedocs.io/en/latest/developer.html#publishing-apps-on-the-app-store), [certificate-request rules](https://github.com/nextcloud/app-certificate-requests/blob/master/README.md), [Store API authentication](https://nextcloudappstore.readthedocs.io/en/latest/api/restapi.html#authentication).

## 3. Prepare the version and unsigned archive

Before creating a release tag:

- Review the intended commit and run the code and preliminary installation checks. Complete final managed acceptance with the version image after step 4, before Store submission.
- Set the intended app version in `appinfo/info.xml`; keep runtime/manual-registration defaults and OCI metadata consistent where they contain a version.
- Update `CHANGELOG.md` with the actual release date and tested changes. Review README, manifest description and release-status wording so an **Unreleased** notice is not accidentally presented as an already published stable release. Do not claim App Store publication before submission succeeds.
- Verify that the GHCR package is public and the image can be pulled without registry credentials.

A local package preview needs Python 3 and no signing credentials:

```sh
python3 scripts/release.py package --tag v0.2.0 --output dist
```

The example tag must match the manifest version. It produces `dist/nc_mcp-0.2.0.tar.gz` with the required `nc_mcp/` root and a version-pinned manifest. The archive contains `appinfo/info.xml`, `README.md`, `LICENSE` and `CHANGELOG.md`; the Go executable and its dependencies remain in the OCI image. A local preview is not proof that the corresponding tag/image/release exists.

Do not upload GitHub's automatic source archive unchanged: its top-level directory does not match the app ID. The App Store requires a `.tar.gz` containing `nc_mcp/appinfo/info.xml`. Keep the original MCP/OAuth route declarations in that file.

The image contains the project license and Go runtime/module/FRP notices under `/usr/share/licenses`; preserve applicable notices when changing the image or package contents.

## 4. Publish the version image and GitHub release assets

After committing the reviewed version, create and push its `vX.Y.Z` Git tag. The [check/build workflow](../.github/workflows/ci.yml) runs the code gates first, then builds and publishes the image for `linux/amd64` and `linux/arm64`.

| Git ref | Container tags |
|---|---|
| `main` | `main`, `sha-<full commit SHA>` |
| Stable `vX.Y.Z` | `X.Y.Z`, `X.Y`, `latest`, commit tag |
| Prerelease `vX.Y.Z-rc.N` | Full prerelease version and commit tag; no `latest` or stable minor alias |
| Pull request | Checks/build only; no registry push |

The tag-only release packaging job runs after the successful image publication. It attaches `nc_mcp-X.Y.Z.tar.gz` and `nc_mcp-X.Y.Z.release.json` to the GitHub release. The receipt records the commit, published image digest, archive hash and producing workflow run. Keep both assets unchanged: the later Store workflow verifies that they belong to the requested tag and successful build.

Before a tag build, CI refuses to overwrite an existing version image; only an explicit registry `404` permits the first publication. If image publication succeeded but release attachment failed, use GitHub's **Re-run failed jobs** so the successful image job is retained. A full workflow rerun deliberately stops before overwriting that image. If the image job failed after already pushing, prepare a new app version instead of replacing the published image.

For example, the eventual archive URL is:

```text
https://github.com/gstenzel/nextcloud_mcp/releases/download/v0.2.0/nc_mcp-0.2.0.tar.gz
```

This URL becomes usable only after that version has actually been published. A successful `main` image build does not produce a versioned Store release and does not submit anything to the Store.

Run the final managed-installation acceptance against this exact image and packaged manifest. Keep the results with the release notes before proceeding to Store submission.

## 5. Verify, then explicitly submit to the Store

Configure these repository Actions secrets only after registration:

| Secret | Content |
|---|---|
| `APP_PRIVATE_KEY` | PEM private key corresponding to the Nextcloud-registered `nc_mcp` certificate |
| `APPSTORE_TOKEN` | The maintainer's Nextcloud App Store API token |

The private key must match the certificate registered for this app. A GitHub signing key, GHCR token or OAuth client secret cannot substitute for it. Do not put these values in release assets, repository files or ordinary workflow inputs.

Use the manually dispatched [App Store workflow](../.github/workflows/appstore.yml) from **`main`**:

1. Set **`release_tag`** to the existing version tag, for example `v0.2.0`.
2. Leave **`publish`** false for verification. This checks the tag/commit, the successful originating CI run, release assets/receipt and anonymous image access without needing signing secrets or submitting a release.
3. Inspect the result. After publisher registration and managed-installation acceptance are complete, run it again with **`publish` true** to sign the exact archive and submit it.

Publishing signs the complete `.tar.gz` bytes with SHA-512 and sends its base64 signature, HTTPS download URL and release type to `POST https://apps.nextcloud.com/api/v1/apps/releases`. It authenticates with the Store token. The Nextcloud-issued application certificate and archive signature establish the app's identity; a generated `info.xml` URL alone is not the Store upload artifact.

Pushes and pull requests never automatically submit to the Store. The signing key and Store token are passed only to the signing/submission step; unsigned preparation and verification do not need them. GitHub's ordinary `GITHUB_TOKEN` is still used for GitHub release access and GHCR publication with the relevant job permissions.

After a successful submission, verify the listing and download through Nextcloud's Apps UI on a fresh instance, then test an update using a later test release. Record the actual result in the release notes, including which installation paths and architectures were exercised.

Source: [App Store release API and detached archive signatures](https://nextcloudappstore.readthedocs.io/en/latest/api/restapi.html#publish-a-new-app-release).

## Metadata validation and signatures

The Store runs metadata through `pre-info.xslt` before its XSD validation. Checked on **2026-12-11**, this project's manifest passes that process, including categories `tools`/`ai` and namespace `NcMcp`. An isolated raw-XSD rejection of `<external-app><routes>` is not the Store's full validation process.

The Store omits routes from normalized catalogue data, but AppAPI `stable35` downloads the original signed archive, verifies its detached SHA-512 signature and parses the full original `info.xml`. It preserves the MCP/public metadata routes during registration. Do not remove them to appease a raw schema check.

The verified ExApp archive-download path does not require the PHP-style inner `appinfo/signature.json`; its mandatory release check is the detached signature over the whole archive. The official Context Agent workflow additionally creates that inner signature for its packaging convention. Our Go ExApp uses the supported archive signature without introducing PHP application scaffolding.

Sources: [Store preprocessor](https://github.com/nextcloud/appstore/blob/master/nextcloudappstore/api/v1/release/pre-info.xslt), [Store schema](https://github.com/nextcloud/appstore/blob/master/nextcloudappstore/api/v1/release/info.xsd), [AppAPI archive verification](https://github.com/nextcloud/app_api/blob/stable35/lib/Fetcher/ExAppArchiveFetcher.php), [AppAPI original manifest parsing](https://github.com/nextcloud/app_api/blob/stable35/lib/Service/ExAppService.php), [Context Agent release workflow](https://github.com/nextcloud/context_agent/blob/main/.github/workflows/appstore-build-publish.yml).
