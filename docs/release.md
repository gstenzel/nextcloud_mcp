# Release preparation

## Current state

The public source repository is [gstenzel/nextcloud_mcp](https://github.com/gstenzel/nextcloud_mcp). `0.2.0` remains an **unreleased** app version; the manifest, registration template and runtime use that version consistently.

GitHub Actions runs code checks before building and publishing `ghcr.io/gstenzel/nextcloud_mcp` for `linux/amd64` and `linux/arm64`. A successful `main` build publishes `main` and `sha-<full commit SHA>` tags. A stable version tag `vX.Y.Z` publishes `X.Y.Z`, `X.Y`, `latest` and the commit tag. A prerelease tag such as `vX.Y.Z-rc.N` publishes its full version and commit tag without updating `latest` or `X.Y`. Pull requests are checked and built without publishing; manual publishing is limited to `main`. The workflow uses `GITHUB_TOKEN` with package write permission only in the publishing job.

The development manifest and Kubernetes example select `ghcr.io/gstenzel/nextcloud_mcp:main`. `latest` follows the most recently published stable version tag and is not updated by development or prerelease builds. Before an App Store release, pin the manifest to an actually published version tag. A configured publishing workflow does not establish that a run succeeded or that a newly created GHCR package is publicly accessible: verify both and record the digest.

Fresh-installation acceptance and App Store submission remain outstanding. Current implementation checks and their results belong in [verification.md](verification.md).

## Metadata and prerequisites

[appinfo/info.xml](../appinfo/info.xml) declares the app ID, name, summary, description, version, MIT license, authors, documentation, categories, project/issue/repository links and Nextcloud 35 compatibility. It declares the MCP/protected-resource routes and the supported deployment variables. OAuth client IDs are configured in Nextcloud and are not deployment variables.

Nextcloud AppAPI and **OpenID Connect Provider (`oidc`, H2CK/oidc)** are functional prerequisites. The current App Store dependency schema cannot express dependencies on other Nextcloud apps, so these requirements appear in the description and setup guide. Optional Mail and Collectives tools require their respective apps and user access. Do not broaden the declared Nextcloud version range without checking the target versions.

The App Store schema requires a recognized SPDX license identifier; this project uses `MIT` with the matching [LICENSE](../LICENSE). The application's license does not replace the licenses/notices of Go dependencies, the container base or the bundled FRP binary. The Dockerfile copies the project license, the Go runtime/module license files and the FRP archive's license/notice files into `/usr/share/licenses`. Preserve applicable third-party notices when packaging images and archives.

Sources: [App Store metadata](https://nextcloudappstore.readthedocs.io/en/latest/developer.html#app-metadata), [published info.xml schema](https://apps.nextcloud.com/schema/apps/info.xsd), [Nextcloud metadata guide](https://docs.nextcloud.com/server/stable/developer_manual/app_development/info.html).

## Known App Store schema mismatch

Checked on **2026-12-11**: both the [published App Store XSD](https://apps.nextcloud.com/schema/apps/info.xsd) and [nextcloud/appstore's source XSD](https://github.com/nextcloud/appstore/blob/master/nextcloudappstore/api/v1/release/info.xsd) omit `external-app/routes` from their allowed elements. At the same time, [Nextcloud 35's ExApp route documentation](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/api/routes.html) requires routes in that location, and [Context Agent's manifest](https://github.com/nextcloud/context_agent/blob/main/appinfo/info.xml) declares them there.

This project's manifest preserves those required routes. Full validation against that published XSD will therefore report the route element as unsupported. Do not remove routes, silently alter the upstream schema or describe a reduced/custom check as successful official App Store validation.

For preparation, check XML well-formedness, required metadata, supported deployment variables, version agreement and route agreement with [registration.template.json](../exapp/registration.template.json). Before App Store submission, recheck the then-current official schema and actual App Store handling of ExApp routes. Record any unresolved mismatch explicitly. A successful manual JSON registration does not establish that the store accepts the XML archive.

## Release and installation checklist

1. **Verify the first GHCR publication.** Check [GitHub Actions](https://github.com/gstenzel/nextcloud_mcp/actions) for a successful check and publish run on the intended commit. Confirm that the [container package](https://github.com/gstenzel/nextcloud_mcp/pkgs/container/nextcloud_mcp) is public; if GitHub created it as private, set its visibility to public in the package settings. Verify a fresh host can pull it without GitHub credentials and record the resulting digest. Do not equate public repository visibility with public package visibility.
2. **Prepare the release version.** Align the app version across the manifest, runtime and registration template, update the changelog and set the manifest image tag to that release version. Tag the reviewed commit as `vX.Y.Z`; the workflow checks it before publishing `X.Y.Z`, `X.Y` and `latest`. Confirm those tags exist and refer to the expected digest. Use the exact release version for App Store references, not moving aliases such as `main` or `latest`.
3. **Test a fresh installation.** Use a clean Nextcloud 35 test instance with AppAPI and the supported OIDC provider. Exercise the intended managed deployment path using the actual published image. Check heartbeat/init/enable, settings registration, public proxy routes and first OAuth connection without relying on existing state. Test HaRP or Docker Socket Proxy configurations that will be advertised. Both image architectures are built, but live installation on one architecture does not establish acceptance on the other.
4. **Test administrator operation and upgrade.** Configure client IDs and a small set of read tools at `/settings/admin/declarative_settings`. Test client removal, disabled tools including cached calls, process restart, ExApp disable/re-enable, log visibility and user separation. Verify an existing deployment keeps `tool_status` while gaining the new client-ID field. Reload ChatGPT's tool list after changing tools and test a real call.
5. **Validate and package for the App Store.** Resolve or explicitly track the schema mismatch above. Follow Nextcloud's signing/submission process, with an archive whose top-level directory matches `nc_mcp` and contains `appinfo/info.xml`. Check the package and image independently; building a container is not App Store acceptance. Retain the project's and dependencies' license notices in the distributed artifacts.
6. **Publish release notes and installation evidence.** State the tested Nextcloud/AppAPI/OIDC versions, deployment path and optional app coverage. Replace the unreleased notices only after those checks succeed. Keep the known adapter and revocation limitations visible.

The detailed read-only diagnostic procedure is in [exapp/README.md](../exapp/README.md). Write adapters remain verification-gated; public release preparation does not unlock them. A separate human-approval service is outside this version's scope.

Sources: [ExApp packaging and publishing](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/development_overview/ExAppDevelopmentSteps.html), [App Store publishing/signing](https://nextcloudappstore.readthedocs.io/en/latest/developer.html#publishing-apps-on-the-app-store), [ExApp deployment](https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/Deployment.html).
