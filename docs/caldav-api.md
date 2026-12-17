# Calendar and Tasks tools

The CalDAV adapter exposes separate tools for distinct operations. A task field patch is a single operation; sending invitations, changing a task's hierarchy, moving an object, and deleting a collection are not hidden behind an `action` enum. Administrators enable each tool independently. The adapter uses the existing authenticated user session, and Nextcloud checks that user's actual DAV privileges on every request.

These routes and data formats were checked against the standards and the Nextcloud/Sabre sources linked below. The automated tests use deterministic request/response fixtures. They are not a claim of end-to-end testing against a live Nextcloud installation.

**Reference target:** Nextcloud Server 35. The independent source review checked [v35.0.4](https://github.com/nextcloud/server/tree/v35.0.4/apps/dav) and compared [v35.0.0](https://github.com/nextcloud/server/tree/v35.0.0/apps/dav). The shipped Sabre code is pinned to Nextcloud's [3rdparty commit `a2e20ba126c51583e07729c488e9c4caaf7f7066`](https://github.com/nextcloud/3rdparty/tree/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre). The source pin matters: the native free/busy implementation has limits that the protocol alone does not reveal. This is a source/fixture compatibility target, not a live-version certification.

## Inventory and contracts

`calendar_id` is the final path segment of a collection under the authenticated user's calendar home. `resource_id` is the final path segment of an `.ics` resource in that collection. They are identifiers, not arbitrary paths or URLs. A shared calendar appears under the user's accessible calendar home and must pass the same checks.

| Tools | Behavior | Important limits |
| --- | --- | --- |
| `calendar_list`, `tasks_list_lists` | Discover accessible calendars supporting VEVENT or VTODO, including display name, color, component types and reported read-only status. | Up to 100 collections; `truncated` reports the limit. |
| `calendar_get_event`, `calendar_list_events` | Read event resources. The list applies a bounded time filter. | Recurring resources are represented by their master, not by each occurrence. Unsupported resources cause a list to be marked `truncated`. |
| `calendar_list_occurrences` | Request server expansion of actual event instances, then return them ordered by start. `recurrence_id` preserves the original instance identity when an exception changes its actual start. | Uses the server's recurrence, exception, calendar timezone and DST calculations. Invalid or unexpanded responses fail. Limit 1–100, default 20; `truncated=true` means the returned schedule is incomplete. |
| `calendar_freebusy` | Read server-reported busy periods for one accessible calendar. Every response includes `completeness: "server_reported_unverified"`. | Missing periods and empty results do not prove availability. The shipped generator can omit RDATE-only instances and silently cap recurrence expansion. Scope is exactly the named calendar, without arbitrary-attendee discovery or combined schedules. |
| `calendar_create_event` | Create one event with title, start/end, description, location and optional presentation timezone. | No recurrence, attendees, organizer, invitations or alarm creation. Creates a random resource ID and UID; not idempotent. |
| `calendar_update_event`, `calendar_delete_event` | Update or delete a single event using its strong ETag. | Only non-recurring objects without scheduling properties or email alarms. Update preserves unpatched iCalendar properties and nested alarms/timezones. |
| `calendar_move_event` | Move one event to another writable calendar, keeping UID and resource ID. | Same supported event subset; strong ETag and `Overwrite: F`. A destination name or UID conflict is returned without retry. |
| `calendar_create`, `calendar_update` | Create an event-only collection; change an event calendar's display name or color. | Creation uses a caller-selected stable collection ID. Color is `#RRGGBB` or `#RRGGBBAA`. On shared calendars metadata updates affect the caller's view properties. They do not alter component types, sharing or events. |
| `tasks_get`, `tasks_list` | Read tasks, their status/progress/priority, dates, completion timestamp, parent UID, tags, location and URL. Filter a list by status, due cutoff, title/description text, parent UID or all supplied tags. | Recurring tasks are represented by their master and marked `recurring`. The list is bounded to 1–100 matching results, default 20. `truncated` indicates additional matching tasks beyond the limit; `skipped_rows` counts report rows that could not be evaluated or represented; `incomplete` is true in either case. Check `incomplete` before treating the returned list as complete. Nonmatching parsed tasks are filtered before converting unsupported dates or output fields. |
| `tasks_create`, `tasks_update` | Create a task or patch selected fields. Create supports an optional open parent in the same list. | Object updates support only non-recurring tasks without scheduling data. Tags are at most 32 distinct nonempty values, each at most 128 bytes; associated URLs are HTTP(S) without credentials. A due date does not create a reminder. |
| `tasks_complete`, `tasks_delete` | Complete or delete exactly one non-recurring task using its ETag. | No cascading completion or deletion of children. These operations reject recurrence and scheduling data. Deleting a parent does not rewrite other tasks' relationships. |
| `tasks_set_parent` | Assign an open parent in the same list, or detach with `parent: null`. Uses `RELATED-TO;RELTYPE=PARENT`. | Rejects self-parenting, cross-list parents, cycles visible in the bounded list snapshot, and unsupported parent-side `RELATED-TO;RELTYPE=CHILD` relations. Preserves `SIBLING`. This is hierarchy, not a blocking dependency. |
| `tasks_move` | Move one task from a list owned by the authenticated user to another writable task list, keeping UID and resource ID. | Ownership is required on the source because shared queries can hide private children. Only standalone, non-recurring tasks without parent, children or scheduling data; reverse `CHILD` relations are unsupported. The destination may be shared if writable. |
| `tasks_create_list`, `tasks_update_list` | Create a VTODO-only collection; rename/recolor a task list. | Stable ID creation, metadata updates only. On shared lists, metadata updates affect the caller's view properties. |
| `tasks_delete_list` | Delete an owned task-only list and all contained tasks, including recurring tasks. | Requires verified current-user ownership and a component set containing only VTODO. Rejects shared lists, mixed event/task collections and scheduled tasks. It deletes nonempty lists too. |

Calendar interval queries accept RFC3339 timestamps with second precision and an explicit offset, with exclusive `to` at most 366 days after `from`. All-day object dates use `YYYY-MM-DD`; event end dates are exclusive. Plain object reads support UTC and IANA TZID date-times; unsupported floating/custom-zone data is reported rather than silently shifted. The occurrence query delegates expansion to the server, which applies its collection timezone to floating source data.

The resource parser is bounded to 256 KiB and a DAV multistatus report to 4 MiB. Occurrence processing accepts at most 10,000 expanded instances before applying the output limit; an excessive response fails. Free/busy accepts up to 1,000 busy periods and fails on malformed or excessive results. Busy periods retain `BUSY`, `BUSY-TENTATIVE` or `BUSY-UNAVAILABLE`; intervals are clipped to the requested range. Successful parsing does not establish that the server returned all occurrences.

### Native free/busy completeness

In the pinned Nextcloud 35 vendor code, [FreeBusyGenerator expands a VEVENT with `EventIterator` only when `RRULE` is present](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/vobject/lib/FreeBusyGenerator.php#L381-L409). A recurrence described only by RDATE can therefore contribute its base DTSTART while additional RDATE instances are omitted. The same loop silently stops at the `Settings::$maxRecurrences` bound, whose [default is 3500](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/vobject/lib/Settings.php#L41-L57), without including a completeness flag in the report. Dense recurrence sets may reach that bound even within this adapter's bounded query interval.

Consequently, `calendar_freebusy` always returns the required single-value enum `completeness: "server_reported_unverified"`, including when `periods` is empty. A gap or empty report means only that the server reported no busy interval there. The adapter does not infer free slots or add a second recurrence engine to compensate for the server.

## Write behavior and concurrency

Single-object writes fetch the full resource, retain unknown properties, and use `If-Match` with the supplied strong ETag. A mismatch fails without overwriting newer content. Creation uses `If-None-Match: *`. MOVE uses a destination constructed only from the configured Nextcloud base URL, authenticated user and validated identifiers, with `Overwrite: F` and `If-Match`. No write is retried automatically. After a successful PUT or MOVE, the tool reads the stored resource (at the destination for MOVE) and returns its current representation and strong ETag if the UID matches. If this verification fails, the write still reports success with the locally projected result and an empty `etag`; obtain a fresh resource before another conditional write.

Collection creation uses MKCALENDAR with an explicit VEVENT-only or VTODO-only component set. Repeating the same collection ID cannot create a second collection. Display name/color updates use PROPPATCH and require successful propstats for every requested property; an HTTP 207 alone is insufficient. Collection metadata changes and collection deletion do not have a whole-collection optimistic transaction. Parent cycle and child-presence checks use a complete bounded read snapshot, not locks across concurrent clients. The child object's own ETag remains enforced.

Before task-list deletion or task movement, a separate `PROPFIND` with `Depth: 0` reads `DAV:owner` and `DAV:current-user-principal` on the source collection. The guard requires one unambiguous successful value for each property, each containing exactly one nested `DAV:href`. Both hrefs must be on the configured origin, remain under its base path and identify the same canonical principal path. Missing, failed, ambiguous or foreign properties fail closed before mutation. This prevents a shared-list DELETE from merely unsharing it while claiming deletion and prevents a filtered shared query from proving that no private child exists. These behaviors are defined by [Nextcloud's Calendar ownership, delete and shared-query implementation](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/Calendar.php#L246-L352) and [the shipped DAVACL principal/owner properties](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/dav/lib/DAVACL/Plugin.php#L990-L1027).

Hierarchy changes, including detachment, inspect the bounded task graph and reject parent-side `RELATED-TO;RELTYPE=CHILD` links. Ignoring reverse links could leave contradictory parentage or miss a cycle. Ordinary task field patches still preserve CHILD and SIBLING properties. On shared lists, name/color PROPPATCH modifies the caller's view; it does not rename/recolor the owner's collection for everyone. See [Nextcloud's shared-calendar metadata handling](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/Calendar.php#L276-L283).

The tool schemas do not contain a `human_has_given_approval` boolean. Model-supplied self-attestation does not enforce human approval. Admin allowlists and actual user permissions are the server's access controls; the MCP client can provide its normal user review of actions. Tool annotations separately describe read-only, destructive and idempotent behavior. The internal reads required to perform a permitted write are part of that tool's operation, not a requirement to enable additional public read tools.

## Write route and fixture matrix

All 15 exposed write tools below target the Nextcloud Server 35 CalDAV interface reviewed at **v35.0.4**, with the vendor pin above. In this table, `C` is the exact collection path `{base_path}/remote.php/dav/calendars/{authenticated_user_id}/{calendar_id}` and `R` is `C/{resource_id}`. A trailing `/` is sent for collection requests. `D` is the absolute destination `{base_url}/remote.php/dav/calendars/{authenticated_user_id}/{destination_calendar_id}/{resource_id}`. Identifiers are escaped as individual path segments, and origin/base path and user ID come from the authenticated session.

| Tool(s) | HTTP route and request | Effect and concurrency | Exact fixture evidence under `internal/tools/caldav/` |
| --- | --- | --- | --- |
| `calendar_create_event` | `PUT C/{new_resource_id}` with `text/calendar`, VEVENT, `If-None-Match: *`; expects 201. | Creates one unscheduled non-recurring event with generated UID/resource ID; no overwrite, no automatic retry. | `caldav_test.go`: `eventFixture`, `TestCalDAVEventCreateEscapesContent`, `TestCalDAVSuccessfulSingleResourceOperations`. |
| `tasks_create` | `PUT C/{new_resource_id}` with `text/calendar`, VTODO, `If-None-Match: *`; expects 201. Optional parent is read with `GET R`. | Creates one open task; optional same-list parent; no overwrite or reminder creation. | `caldav_test.go`: `taskFixture`, `TestCalDAVSuccessfulSingleResourceOperations`; `relations_test.go`: `TestTaskCreationTagsAndParentRoundTrip`. |
| `calendar_update_event`, `tasks_update` | `GET R`, then `PUT R` with full preserved iCalendar and `If-Match`; expects 200/204. | Updates selected fields only, preserving unknown properties. Rejects stale ETags, recurrence and scheduling data. | `caldav_test.go`: `TestCalDAVTaskUpdatePreservesAndClears`, `TestCalDAVSuccessfulSingleResourceOperations`, `TestCalDAVMutationRejectsUnsafeObject`; `relations_test.go`: `TestTaskPatchClearsMetadataAndRejectsUnsafeURL`. |
| `tasks_complete` | `GET R`, then `PUT R` with `If-Match`; expects 200/204. | Sets STATUS=COMPLETED, progress=100 and completion timestamp for one task; no child cascade. | `caldav_test.go`: `taskFixture`, `TestCalDAVSuccessfulSingleResourceOperations`, `TestCalDAVMutationRejectsUnsafeObject`. |
| `tasks_set_parent` | `GET R`, `REPORT C/` for the VTODO graph, then conditional `PUT R`; expects 200/204. | Sets/removes the PARENT relation, with cycle/cross-list/CHILD checks. Child ETag is enforced; the graph is a read snapshot. | `relations_test.go`: `TestTaskParentPreservesOtherRelationsAndRejectsCycles`, `TestTaskParentDetachmentAndCrossListValidation`, `TestTaskParentChangeRejectsContradictoryReverseRelations`. |
| `calendar_delete_event`, `tasks_delete` | `GET R`, then `DELETE R` with `If-Match`; expects 200/204. | Deletes one supported resource, not a collection or subtree. Native trash handling remains the server's behavior. | `caldav_test.go`: `eventFixture`, `taskFixture`, `TestCalDAVSuccessfulSingleResourceOperations`, `TestCalDAVMutationRejectsUnsafeObject`. |
| `calendar_move_event` | `GET R`, then `MOVE R` with `Destination: D`, `Overwrite: F`, `If-Match`; expects 201. | Moves a supported event and preserves UID/resource ID. Destination must support VEVENT and be writable. | `relations_test.go`: `TestMoveUsesConditionalSameOriginDestination`. |
| `tasks_move` | `GET R`, ownership `PROPFIND C/`, VTODO `REPORT C/`, then `MOVE R` with the same conditional headers; expects 201. | Moves one standalone task from an owned source; rejects hidden-child uncertainty on shared sources and unsupported CHILD links. Destination may be writable shared VTODO storage. | `relations_test.go`: `TestMoveUsesConditionalSameOriginDestination`, `TestTaskMoveRejectsLinkedTasksWithoutMutating`, `TestTaskMoveRejectsParentSideChildRelation`; `ownership_test.go`: `TestTaskMoveRequiresOwnedSource`. |
| `calendar_create`, `tasks_create_list` | `MKCALENDAR C/`, explicit supported-calendar-component-set VEVENT or VTODO, `If-None-Match: *`; expects 201. | Creates one collection at the stable supplied ID. Repeated ID conflicts cannot create a second collection. | `collections_test.go`: `TestCreateCollectionsSpecifyOnlyRequestedComponent`, `TestCollectionCreationDoesNotRetryConflicts`. |
| `calendar_update`, `tasks_update_list` | `PROPPATCH C/` for DAV:displayname and/or Apple calendar-color; expects 207 with each requested propstat successful. | Sets collection/view metadata. Shared-list changes affect the caller's view. No collection ETag transaction is claimed. | `collections_test.go`: `TestCollectionMetadataChecksEveryPropstat`. |
| `tasks_delete_list` | Ownership `PROPFIND C/`, VTODO `REPORT C/`, then `DELETE C/`; expects 200/204. | Deletes the owned VTODO-only collection and all its tasks. Rejects shared/mixed/scheduled collections; no snapshot-wide deletion ETag is available. | `collections_test.go`: `TestDeleteTaskListRejectsMixedAndScheduledCollections`; `ownership_test.go`: `TestTaskListDeletionRequiresUnambiguousOwnerProof`, `TestOwnerProofRejectsFailedDuplicateAndForeignResponseRows`. |

The mutating routes use [the pinned Sabre CalDAV plugin](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/dav/lib/CalDAV/Plugin.php) and [Nextcloud v35.0.4 CalDavBackend](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/CalDavBackend.php). Collection/object permission checks use `PROPFIND C/` before existing-resource writes; read-only status is only an early check, and Nextcloud still enforces the actual privileges on the write. Ownership checks are additional preconditions on the two routes stated above.

## Examples

Update selected task fields and clear a due date:

```json
{
  "ref": {"calendar_id": "research", "resource_id": "task.ics"},
  "expected_etag": "\"version-from-tasks-get\"",
  "patch": {
    "title": "Review experiment results",
    "due": null,
    "tags": ["research", "review"],
    "url": "https://example.org/experiment"
  }
}
```

Detach a task from its parent without changing sibling relations:

```json
{
  "ref": {"calendar_id": "research", "resource_id": "task.ics"},
  "expected_etag": "\"version-from-tasks-get\"",
  "parent": null
}
```

Request actual calendar occurrences, including recurring exceptions:

```json
{
  "calendar_id": "work",
  "from": "2026-03-28T00:00:00+01:00",
  "to": "2026-03-31T00:00:00+02:00",
  "limit": 100
}
```

To inspect reported busy periods, use `calendar_freebusy` with the same calendar and range but no `limit`. Repeat explicitly for each calendar to be considered. Each report remains unverified, even for one calendar. An empty successful report has this shape and must not be interpreted as proof that the interval is free:

```json
{
  "calendar_id": "work",
  "from": "2026-03-28T00:00:00Z",
  "to": "2026-03-29T00:00:00Z",
  "completeness": "server_reported_unverified",
  "periods": []
}
```

## Source mapping

| Behavior | Primary sources |
| --- | --- |
| Nextcloud calendar home and native Sabre CalDAV implementation | [Nextcloud v35.0.4 CalDAV Plugin](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/Plugin.php); [Nextcloud v35.0.4 CalDavBackend](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/CalDavBackend.php) |
| Calendar creation and explicit component sets | [RFC 4791 §5.3.1](https://www.rfc-editor.org/rfc/rfc4791#section-5.3.1); [Nextcloud CDAV calendar creation](https://github.com/nextcloud-libraries/cdav-library/blob/main/src/models/calendarHome.js); [shipped Sabre CalDAV Plugin `httpMkCalendar`](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/dav/lib/CalDAV/Plugin.php) |
| Metadata, preserving full object data and conditional PUT | [Sabre CalDAV client guide](https://sabre.io/dav/building-a-caldav-client/); [Nextcloud CDAV object update/metadata](https://github.com/nextcloud-libraries/cdav-library/blob/main/src/models/davObject.js); [RFC 4918 PROPPATCH](https://www.rfc-editor.org/rfc/rfc4918#section-9.2) |
| Object MOVE, overwrite protection and conditional requests | [Nextcloud CDAV object move](https://github.com/nextcloud-libraries/cdav-library/blob/main/src/models/davObject.js); [RFC 4918 MOVE](https://www.rfc-editor.org/rfc/rfc4918#section-9.9); [RFC 4791 object creation/preconditions](https://www.rfc-editor.org/rfc/rfc4791#section-5.3.2) |
| Actual recurrence expansion and free/busy REPORT | [RFC 4791 expanded retrieval](https://www.rfc-editor.org/rfc/rfc4791#section-7.8.3), [expand semantics](https://www.rfc-editor.org/rfc/rfc4791#section-9.6.5), [free-busy-query](https://www.rfc-editor.org/rfc/rfc4791#section-7.10); [shipped CalDAV Plugin `calendarQueryReport` and `freeBusyQueryReport`](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/dav/lib/CalDAV/Plugin.php); [shipped FreeBusyGenerator](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/vobject/lib/FreeBusyGenerator.php#L381-L409) |
| Owned-list deletion, owner identity and private tasks hidden from shared queries | [Nextcloud v35.0.4 Calendar](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/Calendar.php#L246-L352); [shipped DAVACL Plugin](https://github.com/nextcloud/3rdparty/blob/a2e20ba126c51583e07729c488e9c4caaf7f7066/sabre/dav/lib/DAVACL/Plugin.php#L990-L1027) |
| Task parent semantics and preservation of other relation types | [Nextcloud Tasks model `related`/`getParent`](https://github.com/nextcloud/tasks/blob/main/src/models/task.js); [RFC 5545 RELATED-TO](https://www.rfc-editor.org/rfc/rfc5545#section-3.8.4.5) |
| Task fields, categories, progress and task recurrence behavior | [Nextcloud Tasks model](https://github.com/nextcloud/tasks/blob/main/src/models/task.js); [Nextcloud Tasks store](https://github.com/nextcloud/tasks/blob/main/src/store/tasks.js); [RFC 5545 VTODO](https://www.rfc-editor.org/rfc/rfc5545#section-3.6.2) |
| Reminder limits and scheduling are separate concerns | [Nextcloud v35.0.4 ReminderService only processes VEVENT](https://github.com/nextcloud/server/blob/v35.0.4/apps/dav/lib/CalDAV/Reminder/ReminderService.php); [Nextcloud calendar administration](https://docs.nextcloud.com/server/stable/admin_manual/groupware/calendar.html); [CalDAV scheduling RFC 6638](https://www.rfc-editor.org/rfc/rfc6638) |

## Verification

Run the adapter fixtures with the repository's Go toolchain:

```sh
go test ./internal/tools/caldav
```

Fixtures are inline in `internal/tools/caldav/caldav_test.go` (`eventFixture`, `taskFixture`, DAV multistatus builders), `collections_test.go`, `relations_test.go`, `ownership_test.go` (owner/current-principal href variants), and `availability_test.go` (`freeBusyFixture` and empty-report fixture). The external recurrence fixture is exactly `internal/tools/caldav/testdata/expanded_dst.ics`.

Tests cover conditional CRUD, escaping and unknown-property preservation; separate calendar/task component sets; failed PROPPATCH properties; refusal to delete mixed, shared or scheduled collections; missing/failed/ambiguous ownership properties and equivalent absolute/path principal hrefs; parent cycle and cross-list rejection; parent-side CHILD rejection during moves/reparenting/detachment; preservation of CHILD/SIBLING during ordinary field patches; tag/URL clearing; same-origin non-overwriting MOVE and shared-source rejection; expanded DST with a moved exception; all-day exclusive ends; explicit truncation; malformed occurrence failures; native free/busy periods, duration forms, clipping, invalid intervals and mandatory unverified completeness on empty reports; and nullable/closed tool schemas.

## Deliberate exclusions

This adapter does not yet expose recurrence creation/editing, completing a single recurring task occurrence, attendees, invitations, cancellation/RSVP scheduling, arbitrary-attendee free/busy, task blocking dependencies, task reminder creation, collection sharing, subtree movement, ICS import/export or event-calendar collection deletion. Those need explicit data semantics and separate fixtures; generic iCalendar storage is not sufficient evidence for their full user-visible behavior. Task VALARM storage in a recent Tasks client must not be advertised as guaranteed server email/push delivery.
