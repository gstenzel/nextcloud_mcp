# API contracts and tool coverage

## Evidence and compatibility

The selectable write adapters are checked against the primary sources below and
synthetic request/response fixtures. They are **default-off** administrator options.
No live Nextcloud writes or real emails were used to validate this change. Source
and fixture verification establishes the request contract; it does not establish
deployment acceptance, every app version, SMTP delivery or AppAPI access to each
optional-app route.

The application targets **Nextcloud 35**. Shares are checked against server
**v35.0.0**, Collectives against **v4.8.0 / OCS API v1.0**, and Mail against the
version documented in [mail-api.md](mail-api.md). The Calendar/Tasks contract and
fixtures are detailed in [caldav-api.md](caldav-api.md). Administrators must install
the corresponding app, grant the current user access, and enable the desired
tools. An installed public API alone does not establish that an ExApp may use it;
check the target deployment's [AppAPI authentication][appapi-auth] and
[supported OCS APIs][appapi-ocs].

All paths below are relative to the configured Nextcloud installation, including
its subdirectory. `uid` always comes from the verified JWT subject. Adapters cannot
choose a different user, host, arbitrary URL or authorization header. HTTP and OCS
status are both checked. Runtime policy is checked before each upstream request,
including the read and write parts of composite tools.

The MCP adapters do not automatically retry write requests. Nextcloud Mail may
independently retry outgoing delivery, as documented in [mail-api.md](mail-api.md).
A timeout, connection loss, policy revocation
between requests, or failed result read can occur after a mutation has committed.
Inspect the relevant object before retrying. An `idempotentHint` describes repeated
effects, not guaranteed success or a stored idempotency key. A repeat with a stale
ETag can fail safely. OCS operations without preconditions remain vulnerable to
concurrent changes; their descriptions state that limitation.

Fixture paths in the tables are relative to `internal/tools/`.

## Files

Contract: [Nextcloud WebDAV basic operations][dav], Nextcloud 35. File root is
`D = /remote.php/dav/files/{uid}`. Files use paths or IDs resolved under this root;
copy/move destinations remain on the configured Nextcloud origin. Uploaded content
is UTF-8 or strict base64, at most **1 MiB decoded**. Source and destination folders
are not recursively moved, copied or deleted by these tools.

| Write tool | HTTP contract | Effects and concurrency | Fixture evidence |
|---|---|---|---|
| `files_create_folder` | `MKCOL D/{path}` | Creates one folder under an existing parent; `If-None-Match: *`, then stat. Existing path is preserved. | `files/write_test.go` |
| `files_create` | `PUT D/{path}` | Creates one file; `If-None-Match: *`, then stat. Existing resources are preserved. | `files/write_test.go` |
| `files_update` | `PUT D/{path}` | Replaces bytes after stat and strong ETag comparison; `If-Match`, then stat. | `files/write_test.go` |
| `files_edit_text` | `GET`, then `PUT D/{path}` | Reads with `If-Match`, applies 1–50 exact unique replacements in memory, then one conditional write. Overlapping matches are ambiguous. All edits must match; no partial patch is written. | `files/edit_test.go` |
| `files_copy` | `COPY D/{source}` | Copies one file to a new path; source `If-Match`, trusted `Destination`, `Overwrite: F`, then destination stat. | `files/write_test.go` |
| `files_move` | `MOVE D/{source}` | Moves/renames one file with the same source and destination preconditions. | `files/write_test.go` |
| `files_delete` | `DELETE D/{path}` | Deletes one file after stat; `If-Match`. Trash behavior depends on Nextcloud storage and configuration. No folder deletion. | `files/write_test.go` |

All seven have bounded inputs and precondition-aware, idempotent semantics. The
fixtures cover source revision changes, invalid references, path confinement,
destination preservation, exact request headers and successful response handling.
A failed post-write stat is an uncertain outcome, not evidence that the write was
rolled back.

## Shares

Contract: [OCS Share API][shares-api] and [Sharee API][sharees-api], checked against
the server v35.0.0 [share controller][shares-source] and
[recipient controller][sharees-source]. Base is
`S = /ocs/v2.php/apps/files_sharing/api/v1`; `format=json` and
`OCS-APIRequest: true` are set. Forms use the upstream camelCase keys.

| Write tool | HTTP contract | Effects and concurrency | Fixture evidence |
|---|---|---|---|
| `shares_create` | `POST S/shares` | Creates a local user/group share (`shareType` 0/1), exact recipient ID, default read-only permission. Sends `sendMail=false`. Non-idempotent; list shares after an uncertain result. | `shares/shares_test.go`, create/defaults cases |
| `shares_create_link` | `POST S/shares` | Creates a public link (`shareType` 3), optional password, expiry and label; `sendMail=false`. Separate admin grant because it creates public access. Non-idempotent. | `shares/shares_test.go`, link/secret cases |
| `shares_update` | `GET S/shares/{id}`, `PUT S/shares/{id}` | Changes only supplied fields on local user/group/link shares. Existing type is checked; public-link fields cannot change a user/group share into a public link. OCS has no ETag precondition. `sendMail=false`; no implicit email-send operation. | `shares/shares_test.go`, partial-update cases |
| `shares_delete` | `DELETE S/shares/{id}` | Revokes an owned share, or removes a received share from the current account according to Nextcloud ownership rules. Does not delete the file. Repeating may report not found. | `shares/shares_test.go`, HTTP/OCS failure and success cases |

Read companions are `shares_list`, `shares_get` and `shares_search_recipients`.
Recipient search requests `shareType[]=0&shareType[]=1`, `lookup=false`, a bounded
first page, and returns only user/group IDs. It honors the native `Link: rel=next`
signal when marking a result truncated, including when a server autocomplete cap
returns fewer items than requested. Pagination URLs are never followed. Nextcloud's
global-scale and sharing policies still determine the upstream search behavior. Results strip password and
standalone token fields; an intentionally created public share URL includes its
access token. Permissions, expiration and password policy are ultimately validated
by Nextcloud. `shares_update` is an assignment operation, not a toggle; no atomic
compare-and-swap is claimed. Normal server share notifications/activity may occur.

## Collectives

Contract: the published [Collectives v4.8.0 OpenAPI][collectives-api],
[page controller][collectives-controller] and [page service][collectives-service].
Base is `C = /ocs/v2.php/apps/collectives/api/v1.0/collectives/{collective_id}`.
The API returns named `page`/`pages` envelopes. There is no Markdown-content field
on the OCS page-update route; content uses the page's actual DAV mount/path.

| Write tool | HTTP contract | Effects and concurrency | Fixture evidence |
|---|---|---|---|
| `collectives_create_page` | `POST C/pages/{parent_id}`, body `title` | Creates a page; Nextcloud maintains parent storage and metadata. No assumed body-content parameter. Non-idempotent. | `collectives/collectives_test.go` |
| `collectives_update_page` | OCS metadata/read; `PUT /remote.php/dav/files/{uid}/{validated page path}` | Replaces complete Markdown, at most 1 MiB. Strong ETag comparison and `If-Match`; no rename/move. | `collectives/write_test.go`, content/revision cases |
| `collectives_rename_page` | `GET C/pages/{id}`, `PUT C/pages/{id}`, body `title` | Checks expected title before rename. No atomic OCS precondition. Server updates page metadata and may notify members. | `collectives/write_test.go`, route/title cases |
| `collectives_move_page` | Same GET/PUT, body `parentId`, `copy=false` | Moves page/subpages within one collective; destination insertion uses upstream default index 0. Expected-title pre-read; no atomic precondition. | `collectives/write_test.go` |
| `collectives_copy_page` | Same GET/PUT, body `parentId`, `copy=true` | Copies page/subpages. Non-idempotent; inspect destination before retry. Expected-title pre-read. | `collectives/write_test.go` |
| `collectives_delete_page` | `GET C/pages/{id}`, `DELETE C/pages/{id}` | Deletes page/subpages, potentially permanently when the server has no trash backend. Returns `recoverability=trash_reported` and native `page.trash_timestamp` when supplied, otherwise `not_reported`. Rejects the collective's landing page. Expected-title pre-read; no atomic precondition. | `collectives/write_test.go`, landing-page/title and trash/permanent-delete cases |
| `collectives_restore_page` | `PATCH C/pages/trash/{id}` | Restores a trashed page to the server-selected location. No invented parent/body parameter. Treat uncertain outcomes as non-idempotent. | `collectives/write_test.go` |

`collectives_list_deleted_pages` supplies restore candidates using
`GET C/pages/trash`. Rename/move/delete metadata checks help detect a stale target
but do not lock the page. These tools leave normal Collectives access controls,
storage restructuring, activity and notifications to the app. A successful DAV
content write is not a collaborative-editor session or a claim that every connected
editor has acknowledged the update.

In v4.8.0, `PageService::trash` returns an ordinary successful page response after
direct deletion if the trash backend is unavailable. The adapter does not invent a
trash-only preflight or infer recoverability from HTTP success. It preserves the
native `trashTimestamp` from [PageInfo][collectives-pageinfo]. `trash_reported`
records that response's trash evidence; subsequent retention and permissions still
control restoration. `not_reported` gives no recovery guarantee and may represent
permanent deletion.

## Mail and Calendar/Tasks

The complete tool-by-tool write contract, app version, routes, concurrency/retry
semantics, side effects and fixture coverage are maintained alongside each adapter:

- [Mail API coverage](mail-api.md): separate drafts, message state/move/delete,
  attachments and sending; explicit local-draft, IMAP and outbox identities and
  delivery/partial-result limitations.
- [CalDAV API coverage](caldav-api.md): tasks, hierarchy, lists, event/calendar
  writes, conditional resource operations, recurring/scheduled-object restrictions,
  occurrence expansion and accessible-calendar free/busy. Task-list deletion and
  task-move sources require verified ownership. Native free/busy reports explicitly
  retain unverified completeness; an empty report is not proof of availability.

These are part of this coverage matrix. Enabling one semantic tool authorizes all
of its documented effects; an attachment-to-file tool does not silently acquire a
mail-send capability. Optional prompts require their referenced tools separately.

## Search and capability discovery

The existing `search_list_providers` and `search_query` retain their Files-only
scope. The separately enabled `search_list_app_providers` and `search_query_app`
use [Unified Search][search-api] for any discovered provider accessible to the
account. The query tool discovers the provider before invoking it, treats cursors
as opaque query values, and does not fan out across every app. No arbitrary request
or remote URL fetch is exposed. Providers may have their own external integrations;
enabling this wider search intentionally grants access to their results.
Native empty PHP `attributes: []` and populated attribute objects are accepted;
nonempty attribute arrays and scalar payloads fail validation.

`nextcloud_capabilities` reads `GET /ocs/v2.php/cloud/capabilities` from the
[OCS overview][capabilities-api], with an optional capability-group filter. It does
not enable tools. `search/apps_test.go` covers discovered-provider enforcement,
opaque cursors and confined result URLs; `server/capabilities_test.go` covers
route/group handling and malformed/denied OCS responses.
The MCP runtime fixture also validates native nested capability objects, arrays,
booleans, numbers and null against the advertised output schema.

## Review and deployment acceptance

`TestCatalogCompilesWithoutPersistence` resolves all schemas and checks default-off
policy. Existing runtime tests cover discovery, stale tool names, client revocation,
and policy rechecks between requests. Prompt tests cover passive generation and
current prerequisite grants. Tests use synthetic data throughout.

Before enabling writes on a target deployment, use an isolated account and known
disposable data to check the selected tools, exact Nextcloud/app versions,
AppAPI delegation, precondition failures, native side effects and policy revocation.
Mail delivery acceptance requires an explicitly authorized test recipient and
inspection of send/outbox outcomes. No such test is performed automatically.
Record the deployment results separately from [repository verification](verification.md).

[dav]: https://docs.nextcloud.com/server/stable/developer_manual/client_apis/WebDAV/basic.html
[shares-api]: https://docs.nextcloud.com/server/stable/developer_manual/client_apis/OCS/ocs-share-api.html
[sharees-api]: https://docs.nextcloud.com/server/stable/developer_manual/client_apis/OCS/ocs-sharee-api.html
[shares-source]: https://github.com/nextcloud/server/blob/v35.0.0/apps/files_sharing/lib/Controller/ShareAPIController.php
[sharees-source]: https://github.com/nextcloud/server/blob/v35.0.0/apps/files_sharing/lib/Controller/ShareesAPIController.php
[collectives-api]: https://github.com/nextcloud/collectives/blob/v4.8.0/openapi.json
[collectives-controller]: https://github.com/nextcloud/collectives/blob/v4.8.0/lib/Controller/PageController.php
[collectives-service]: https://github.com/nextcloud/collectives/blob/v4.8.0/lib/Service/PageService.php
[collectives-pageinfo]: https://github.com/nextcloud/collectives/blob/v4.8.0/lib/Model/PageInfo.php
[search-api]: https://docs.nextcloud.com/server/stable/developer_manual/digging_deeper/search.html
[capabilities-api]: https://docs.nextcloud.com/server/stable/developer_manual/client_apis/OCS/ocs-api-overview.html
[appapi-auth]: https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/Authentication.html
[appapi-ocs]: https://docs.nextcloud.com/server/stable/developer_manual/exapp_development/tech_details/api/other_ocs.html
