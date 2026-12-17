package app

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"strings"
	"time"
)

func (s *integrationSuite) files() {
	root := "/" + s.id
	folder := s.call("files_create_folder", integrationArgs{"path": root})
	if folder == nil || field(folder, "path") != root || field(folder, "kind") != "folder" {
		s.check("files_create_folder", false, "Created folder identity mismatch.")
		return
	}
	s.fileRoot = true
	path := root + "/sample.txt"
	ref := integrationArgs{"path": path}
	file := s.call("files_create", integrationArgs{"path": path, "content": "alpha", "encoding": "utf8", "mime_type": "text/plain"})
	if !s.fileIdentity(file, path, nil) {
		s.check("files_create", false, "Created file identity or ETag mismatch.")
		return
	}
	// Always use the created file ID and its current ETag, not discovered data.
	ref = integrationArgs{"file_id": file["file_id"]}
	stat := s.call("files_stat", integrationArgs{"ref": ref})
	if s.fileIdentity(stat, path, file) {
		file = stat
	} else {
		s.check("files_stat", false, "File identity changed.")
		return
	}
	list := s.call("files_list", integrationArgs{"path": root})
	s.check("files_list", len(items(list)) == 1 && first(list)["file_id"] == file["file_id"] && list["truncated"] == false, "Expected exactly one synthetic file without truncation.")
	search := s.call("files_search", integrationArgs{"path": root, "name": "sample.txt"})
	s.check("files_search", len(items(search)) == 1 && first(search)["file_id"] == file["file_id"], "Synthetic file was not found.")
	if link := field(file, "url"); link != "" {
		resolved := s.call("files_resolve_link", integrationArgs{"url": link})
		s.check("files_resolve_link", resolved != nil && resolved["file_id"] == file["file_id"], "Resolved file identity mismatch.")
	}
	read := s.call("files_read_text", integrationArgs{"ref": ref})
	s.check("files_read_text", field(read, "text") == "alpha" && read["truncated"] == false, "Initial text mismatch.")
	chunk := s.call("files_download_chunk", integrationArgs{"ref": ref, "offset": 0, "length": 2})
	if chunk != nil {
		s.check("files_download_chunk", field(chunk, "bytes_base64") == "YWw=" && chunk["eof"] == false, "Initial chunk mismatch.")
		next := s.call("files_download_chunk", integrationArgs{"ref": ref, "offset": 2, "expected_etag": field(chunk, "etag")})
		s.check("files_download_chunk", field(next, "bytes_base64") == "cGhh" && next["eof"] == true, "Final chunk mismatch.")
	}
	updated := s.call("files_update", integrationArgs{"ref": ref, "expected_etag": file["etag"], "content": "beta", "encoding": "utf8"})
	if s.fileIdentity(updated, path, file) {
		file = updated
		verify := s.call("files_read_text", integrationArgs{"ref": ref})
		s.check("files_update", field(verify, "text") == "beta", "Replacement not persisted.")
		edited := s.call("files_edit_text", integrationArgs{"ref": ref, "expected_etag": file["etag"], "edits": []integrationArgs{{"old_text": "beta", "new_text": "gamma"}}})
		if s.fileIdentity(edited, path, file) {
			file = edited
			verify := s.call("files_read_text", integrationArgs{"ref": ref})
			s.check("files_edit_text", field(verify, "text") == "gamma", "Edit not persisted.")
		} else {
			s.check("files_edit_text", false, "Edited file identity mismatch.")
		}
	} else {
		s.check("files_update", false, "Updated file identity mismatch.")
	}
	s.sharing(path)
	copyPath := root + "/copy.txt"
	copied := s.call("files_copy", integrationArgs{"source": ref, "expected_source_etag": file["etag"], "destination_path": copyPath})
	if s.fileIdentity(copied, copyPath, nil) && copied["file_id"] != file["file_id"] {
		copyRef := integrationArgs{"file_id": copied["file_id"]}
		copyRead := s.call("files_read_text", integrationArgs{"ref": copyRef})
		original := s.call("files_read_text", integrationArgs{"ref": ref})
		s.check("files_copy", copyRead != nil && original != nil && field(copyRead, "text") == field(original, "text"), "Copy text mismatch.")
		movePath := root + "/moved.txt"
		moved := s.call("files_move", integrationArgs{"source": copyRef, "expected_source_etag": copied["etag"], "destination_path": movePath})
		if s.fileIdentity(moved, movePath, copied) {
			check := s.call("files_stat", integrationArgs{"ref": copyRef})
			s.check("files_move", s.fileIdentity(check, movePath, copied), "Move not persisted.")
			copied = moved
			copyPath = movePath
		} else {
			s.check("files_move", false, "Moved file identity mismatch.")
		}
		s.deleteFile(copied, copyPath)
	} else {
		s.check("files_copy", false, "Copied file identity mismatch.")
	}
	s.document(root)
	s.deleteFile(file, path)
	// files_delete intentionally does not delete directories. Leave the unique
	// empty folder (or recoverable synthetic leftovers on failures).
}

func (s *integrationSuite) fileIdentity(file integrationArgs, path string, original integrationArgs) bool {
	id, ok := file["file_id"].(float64)
	return ok && id > 0 && field(file, "path") == path && field(file, "kind") == "file" &&
		field(file, "etag") != "" && (original == nil || file["file_id"] == original["file_id"])
}

func (s *integrationSuite) deleteFile(file integrationArgs, path string) {
	if !s.fileIdentity(file, path, nil) || !strings.HasPrefix(path, "/"+s.id+"/") {
		return
	}
	ref := integrationArgs{"file_id": file["file_id"]}
	deleted := s.call("files_delete", integrationArgs{"ref": ref, "expected_etag": file["etag"]})
	if deleted != nil {
		_, code := s.invoke("files_stat", integrationArgs{"ref": integrationArgs{"path": path}})
		s.check("files_delete", deleted["deleted"] == true && code == "not_found", "Deletion not confirmed.")
	}
}

func (s *integrationSuite) document(root string) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	media, err := z.Create("mimetype")
	if err != nil {
		return
	}
	if _, err := media.Write([]byte("application/vnd.oasis.opendocument.text")); err != nil {
		return
	}
	f, err := z.Create("content.xml")
	if err != nil {
		return
	}
	_, err = f.Write([]byte(`<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>integration marker</text:p></office:text></office:body></office:document-content>`))
	if err != nil || z.Close() != nil {
		return
	}
	path := root + "/sample.odt"
	file := s.call("files_create", integrationArgs{"path": path, "content": base64.StdEncoding.EncodeToString(buf.Bytes()), "encoding": "base64", "mime_type": "application/vnd.oasis.opendocument.text"})
	if !s.fileIdentity(file, path, nil) {
		s.check("files_create", false, "Document identity mismatch.")
		return
	}
	result := s.call("files_extract_text", integrationArgs{"ref": integrationArgs{"file_id": file["file_id"]}})
	s.check("files_extract_text", strings.Contains(field(result, "text"), "integration marker"), "Document extraction mismatch.")
	s.deleteFile(file, path)
}

func (s *integrationSuite) sharing(path string) {
	s.call("shares_list", integrationArgs{"path": path})
	s.call("shares_search_recipients", integrationArgs{"query": s.id, "limit": 1})
	s.record("shares_create", "SKIP", "No dedicated recipient; do not share with existing users or groups.")
	// Only a password-protected, short-lived, read-only link to synthetic text.
	expiry := time.Now().UTC().Add(48 * time.Hour).Format("2006-01-02")
	link := s.call("shares_create_link", integrationArgs{"path": path, "password": "Aa1!" + integrationID(), "expire_date": expiry, "permissions": 1, "label": s.id})
	id := field(link, "share_id")
	if id == "" || field(link, "path") != path || link["share_type"] != float64(3) {
		s.check("shares_create_link", false, "Synthetic share identity not confirmed.")
		return
	}
	get := s.call("shares_get", integrationArgs{"share_id": id})
	if field(get, "path") != path || field(get, "share_id") != id || get["share_type"] != float64(3) {
		s.check("shares_get", false, "Share identity mismatch.")
		return
	}
	// Nextcloud may add PERMISSION_SHARE (16) to read-only public links
	// when outgoing federation is enabled. Never accept write permission bits.
	s.check("shares_create_link", get["permissions"] == float64(1) || get["permissions"] == float64(17), "Public link permissions must be READ, optionally SHARE.")
	s.check("shares_create_link", strings.HasPrefix(field(get, "expiration"), expiry), "Public link expiry not persisted.")
	update := s.call("shares_update", integrationArgs{"share_id": id, "label": s.id + "-updated"})
	if update != nil {
		verify := s.call("shares_get", integrationArgs{"share_id": id})
		s.check("shares_update", field(verify, "label") == s.id+"-updated", "Share label not persisted.")
	}
	del := s.call("shares_delete", integrationArgs{"share_id": id})
	if del != nil {
		_, code := s.invoke("shares_get", integrationArgs{"share_id": id})
		s.check("shares_delete", del["deleted"] == true && code == "not_found", "Share deletion not confirmed.")
	}
}

func entityRef(entity integrationArgs) integrationArgs {
	return integrationArgs{"calendar_id": field(entity, "calendar_id"), "resource_id": field(entity, "resource_id")}
}
func entityChange(entity integrationArgs) integrationArgs {
	return integrationArgs{"ref": entityRef(entity), "expected_etag": field(entity, "etag")}
}
func entityOK(entity integrationArgs, list, title string) bool {
	return field(entity, "calendar_id") == list && field(entity, "title") == title &&
		field(entity, "resource_id") != "" && field(entity, "uid") != ""
}
func sameEntity(current, previous integrationArgs, list string) bool {
	return field(current, "calendar_id") == list && field(current, "resource_id") != "" && field(current, "resource_id") == field(previous, "resource_id") &&
		field(current, "uid") != "" && field(current, "uid") == field(previous, "uid")
}

// readEntity distinguishes mutation success from verification and supplies the
// observed ETag for the next conditional operation. A missing write-response
// ETag is valid; a missing read-back validator is not.
func (s *integrationSuite) readEntity(get, mutation, stage string, previous integrationArgs, list string) integrationArgs {
	current := s.call(get, integrationArgs{"ref": entityRef(previous)}, stage)
	tag := field(current, "etag")
	if !sameEntity(current, previous, list) || len(tag) < 2 || len(tag) > 256 || tag[0] != '"' || tag[len(tag)-1] != '"' ||
		strings.ContainsFunc(tag[1:len(tag)-1], func(r rune) bool { return r < 0x21 || r == 0x7f || r == '"' || r == '\\' }) {
		s.check(mutation, false, stage+": read-back identity or strong ETag mismatch.")
		return nil
	}
	return current
}

func (s *integrationSuite) tasks() {
	a, b := s.id+"-tasks", s.id+"-tasks-move"
	s.call("tasks_list_lists", integrationArgs{})
	for _, list := range []string{a, b} {
		created := s.call("tasks_create_list", integrationArgs{"calendar_id": list, "name": list, "color": "#123456"})
		if field(created, "calendar_id") != list || field(created, "name") != list || created["supports_tasks"] != true || created["supports_events"] != false {
			s.check("tasks_create_list", false, "Task-only collection not confirmed.")
			return
		}
	}
	s.call("tasks_update_list", integrationArgs{"calendar_id": a, "name": a + "-updated", "color": "#654321"})
	lists := s.call("tasks_list_lists", integrationArgs{})
	found := false
	for _, list := range items(lists) {
		if field(list, "calendar_id") == a && field(list, "name") == a+"-updated" && strings.HasPrefix(strings.ToLower(field(list, "color")), "#654321") {
			found = true
		}
	}
	s.check("tasks_update_list", found, "List name/color not persisted.")
	parent := s.call("tasks_create", integrationArgs{"calendar_id": a, "title": s.id + "-parent"})
	if !entityOK(parent, a, s.id+"-parent") {
		s.check("tasks_create", false, "Parent identity mismatch.")
		return
	}
	parent = s.readEntity("tasks_get", "tasks_create", "create parent", parent, a)
	if parent == nil {
		return
	}
	child := s.call("tasks_create", integrationArgs{"calendar_id": a, "title": s.id + "-child", "parent": entityRef(parent)})
	other := s.call("tasks_create", integrationArgs{"calendar_id": a, "title": s.id + "-other"})
	if !entityOK(child, a, s.id+"-child") || !entityOK(other, a, s.id+"-other") || child["related_to"] != parent["uid"] {
		s.check("tasks_create", false, "Child creation or hierarchy mismatch.")
		return
	}
	child = s.readEntity("tasks_get", "tasks_create", "create child", child, a)
	other = s.readEntity("tasks_get", "tasks_create", "create other", other, a)
	if child == nil || other == nil {
		return
	}
	s.check("tasks_create", child["related_to"] == parent["uid"], "Child relation not persisted.")
	set := entityChange(other)
	set["parent"] = entityRef(parent)
	next := s.call("tasks_set_parent", set, "assign second child")
	if !sameEntity(next, other, a) {
		s.check("tasks_set_parent", false, "Child mutation identity mismatch.")
		return
	}
	other = next
	other = s.readEntity("tasks_get", "tasks_set_parent", "assign second child", other, a)
	if other == nil {
		return
	}
	s.check("tasks_set_parent", other["related_to"] == parent["uid"], "Parent relation not stored.")
	children := s.call("tasks_list", integrationArgs{"calendar_id": a, "parent_uid": parent["uid"], "limit": 10})
	s.check("tasks_list", len(items(children)) == 2 && children["truncated"] == false && children["incomplete"] == false, "Expected two child tasks without truncation/incompleteness.")
	cycle := entityChange(parent)
	cycle["parent"] = entityRef(child)
	_, code := s.invoke("tasks_set_parent", cycle)
	s.check("tasks_set_parent", code == "invalid_argument" || code == "conflict", "Cyclic hierarchy not rejected with a domain error.")
	parentRead := s.readEntity("tasks_get", "tasks_set_parent", "reject cycle", parent, a)
	if !sameEntity(parentRead, parent, a) || field(parentRead, "related_to") != "" {
		s.check("tasks_set_parent", false, "Rejected cycle changed parent.")
		return
	}
	parent = parentRead
	// Check exact truncation semantics with three test rows.
	short := s.call("tasks_list", integrationArgs{"calendar_id": a, "limit": 2})
	full := s.call("tasks_list", integrationArgs{"calendar_id": a, "limit": 3})
	s.check("tasks_list", len(items(short)) == 2 && short["truncated"] == true && len(items(full)) == 3 && full["truncated"] == false && full["incomplete"] == false, "Incorrect truncated/incomplete flags at result limit.")
	due := time.Now().UTC().Add(48 * time.Hour).Format("2006-01-02")
	patch := integrationArgs{"title": s.id + "-edited", "description": "synthetic description", "priority": 2, "due": due, "tags": []string{"e2e", s.id}, "percent_complete": 40}
	edit := entityChange(child)
	edit["patch"] = patch
	next = s.call("tasks_update", edit, "edit task fields")
	if !sameEntity(next, child, a) {
		s.check("tasks_update", false, "Updated task identity mismatch.")
		return
	}
	child = next
	verify := s.readEntity("tasks_get", "tasks_update", "edit task fields", child, a)
	if verify == nil {
		return
	}
	child = verify
	tags, _ := verify["tags"].([]any)
	hasTag := false
	for _, tag := range tags {
		hasTag = hasTag || tag == s.id
	}
	s.check("tasks_update", verify != nil && field(verify, "title") == s.id+"-edited" && field(verify, "description") == "synthetic description" && verify["priority"] == float64(2) && field(verify, "due") == due && verify["percent_complete"] == float64(40) && len(tags) == 2 && hasTag && verify["related_to"] == parent["uid"], "Task fields or parent not persisted.")
	next = s.call("tasks_complete", entityChange(child), "complete child")
	if !sameEntity(next, child, a) {
		s.check("tasks_complete", false, "Completed task identity mismatch.")
		return
	}
	child = next
	verify = s.readEntity("tasks_get", "tasks_complete", "complete child", child, a)
	if verify == nil {
		return
	}
	child = verify
	s.check("tasks_complete", field(verify, "status") == "COMPLETED" && verify["percent_complete"] == float64(100), "Completion not persisted.")
	reopen := entityChange(child)
	reopen["patch"] = integrationArgs{"status": "NEEDS-ACTION", "percent_complete": 0}
	next = s.call("tasks_update", reopen, "reopen completed task")
	if !sameEntity(next, child, a) {
		s.check("tasks_update", false, "Reopened task identity mismatch.")
		return
	}
	child = next
	verify = s.readEntity("tasks_get", "tasks_update", "reopen completed task", child, a)
	if verify == nil {
		return
	}
	child = verify
	s.check("tasks_update", field(verify, "status") == "NEEDS-ACTION" && field(verify, "completed_at") == "" && verify["percent_complete"] == float64(0), "Reopening not persisted.")
	for _, target := range []any{nil, entityRef(parent), nil} {
		change := entityChange(other)
		change["parent"] = target
		next = s.call("tasks_set_parent", change, "remove or restore parent")
		if !sameEntity(next, other, a) {
			s.check("tasks_set_parent", false, "Parent change identity mismatch.")
			return
		}
		other = next
		verify = s.readEntity("tasks_get", "tasks_set_parent", "remove or restore parent", other, a)
		if verify == nil {
			return
		}
		other = verify
		want := ""
		if target != nil {
			want = field(parent, "uid")
		}
		s.check("tasks_set_parent", verify != nil && field(verify, "related_to") == want, "Parent removal/restoration not persisted.")
	}
	move := entityChange(other)
	move["destination_calendar_id"] = b
	next = s.call("tasks_move", move)
	if !sameEntity(next, other, b) {
		s.check("tasks_move", false, "Moved task identity mismatch.")
		return
	}
	other = next
	verify = s.readEntity("tasks_get", "tasks_move", "verify destination", other, b)
	if verify == nil {
		return
	}
	other = verify
	_, code = s.invoke("tasks_get", integrationArgs{"ref": integrationArgs{"calendar_id": a, "resource_id": other["resource_id"]}})
	s.check("tasks_move", code == "not_found", "Source task still present or not verifiable after move.")
	for _, task := range []integrationArgs{child, other, parent} {
		deleted := s.call("tasks_delete", entityChange(task))
		_, code = s.invoke("tasks_get", integrationArgs{"ref": entityRef(task)})
		s.check("tasks_delete", deleted != nil && deleted["deleted"] == true && code == "not_found", "Task deletion not confirmed.")
	}
	for _, list := range []string{a, b} {
		remaining := s.call("tasks_list", integrationArgs{"calendar_id": list, "status": "all"})
		// Never use collection deletion as a fallback for failed task cleanup.
		if remaining != nil && len(items(remaining)) == 0 && remaining["truncated"] == false && remaining["incomplete"] == false {
			deleted := s.call("tasks_delete_list", integrationArgs{"calendar_id": list})
			s.check("tasks_delete_list", deleted != nil && deleted["deleted"] == true && field(deleted, "calendar_id") == list, "Empty test list deletion not confirmed.")
		}
	}
}

func (s *integrationSuite) calendars() {
	a, b := s.id+"-events", s.id+"-events-move"
	s.call("calendar_list", integrationArgs{})
	for _, cal := range []string{a, b} {
		created := s.call("calendar_create", integrationArgs{"calendar_id": cal, "name": cal, "color": "#123456"})
		if field(created, "calendar_id") != cal || field(created, "name") != cal || created["supports_events"] != true || created["supports_tasks"] != false {
			s.check("calendar_create", false, "Event-only calendar identity not confirmed.")
			return
		}
	}
	s.call("calendar_update", integrationArgs{"calendar_id": a, "name": a + "-updated", "color": "#654321"})
	lists := s.call("calendar_list", integrationArgs{})
	found := false
	for _, cal := range items(lists) {
		if field(cal, "calendar_id") == a && field(cal, "name") == a+"-updated" && strings.HasPrefix(strings.ToLower(field(cal, "color")), "#654321") {
			found = true
		}
	}
	s.check("calendar_update", found, "Calendar name/color not persisted.")
	start := time.Now().UTC().Truncate(time.Hour).Add(24 * time.Hour)
	end := start.Add(time.Hour)
	event := s.call("calendar_create_event", integrationArgs{"calendar_id": a, "title": s.id, "start": start.Format(time.RFC3339), "end": end.Format(time.RFC3339)})
	if !entityOK(event, a, s.id) {
		s.check("calendar_create_event", false, "Event identity mismatch.")
		return
	}
	read := s.readEntity("calendar_get_event", "calendar_create_event", "create event", event, a)
	if read == nil {
		return
	}
	event = read
	s.check("calendar_create_event", field(read, "title") == s.id, "Event not persisted.")
	query := integrationArgs{"calendar_id": a, "from": start.Add(-time.Hour).Format(time.RFC3339), "to": end.Add(time.Hour).Format(time.RFC3339)}
	list := s.call("calendar_list_events", query)
	s.check("calendar_list_events", len(items(list)) == 1 && sameEntity(first(list), event, a) && field(first(list), "etag") != "" && list["truncated"] == false, "Expected one event with no truncation.")
	occ := s.call("calendar_list_occurrences", query)
	s.check("calendar_list_occurrences", len(items(occ)) == 1 && field(first(occ), "uid") == field(event, "uid") && occ["truncated"] == false, "Expected one event occurrence.")
	busy := s.call("calendar_freebusy", query)
	s.check("calendar_freebusy", field(busy, "calendar_id") == a && field(busy, "completeness") == "server_reported_unverified", "Free/busy contract mismatch.")
	edit := entityChange(event)
	edit["patch"] = integrationArgs{"title": s.id + "-updated", "description": "synthetic event", "location": "test"}
	next := s.call("calendar_update_event", edit)
	if !sameEntity(next, event, a) {
		s.check("calendar_update_event", false, "Updated event identity mismatch.")
		return
	}
	event = next
	read = s.readEntity("calendar_get_event", "calendar_update_event", "edit event", event, a)
	if read == nil {
		return
	}
	event = read
	s.check("calendar_update_event", field(read, "title") == s.id+"-updated" && field(read, "description") == "synthetic event" && field(read, "location") == "test", "Event changes not persisted.")
	move := entityChange(event)
	move["destination_calendar_id"] = b
	next = s.call("calendar_move_event", move)
	if !sameEntity(next, event, b) {
		s.check("calendar_move_event", false, "Moved event identity mismatch.")
		return
	}
	event = next
	read = s.readEntity("calendar_get_event", "calendar_move_event", "verify destination", event, b)
	if read == nil {
		return
	}
	event = read
	_, sourceCode := s.invoke("calendar_get_event", integrationArgs{"ref": integrationArgs{"calendar_id": a, "resource_id": event["resource_id"]}})
	s.check("calendar_move_event", sourceCode == "not_found", "Source event still present or not verifiable after move.")
	del := s.call("calendar_delete_event", entityChange(event))
	_, code := s.invoke("calendar_get_event", integrationArgs{"ref": entityRef(event)})
	s.check("calendar_delete_event", del != nil && del["deleted"] == true && code == "not_found", "Event deletion not confirmed.")
	// No calendar-delete tool exists; leave the synthetic event-only calendars.
}

func (s *integrationSuite) reads() {
	for _, pair := range [][2]string{{"search_list_providers", "search_query"}, {"search_list_app_providers", "search_query_app"}} {
		providers := s.call(pair[0], integrationArgs{})
		if id := field(first(providers), "id"); id != "" {
			s.call(pair[1], integrationArgs{"provider_id": id, "query": s.id, "limit": 1})
		}
	}
	collectives := s.call("collectives_list", integrationArgs{})
	if id := first(collectives)["collective_id"]; id != nil {
		pages := s.call("collectives_list_pages", integrationArgs{"collective_id": id, "limit": 1})
		s.call("collectives_search_pages", integrationArgs{"collective_id": id, "query": s.id, "limit": 1})
		s.call("collectives_list_deleted_pages", integrationArgs{"collective_id": id, "limit": 1})
		if page := first(pages)["page_id"]; page != nil {
			s.call("collectives_get_page", integrationArgs{"collective_id": id, "page_id": page, "max_chars": 100})
		}
	}
	for _, name := range []string{"collectives_create_page", "collectives_update_page", "collectives_rename_page", "collectives_move_page", "collectives_copy_page", "collectives_delete_page", "collectives_restore_page"} {
		s.record(name, "SKIP", "No tool creates an isolated collective; existing collective trees are not modified.")
	}
}

func (s *integrationSuite) mail() {
	for _, name := range []string{"mail_send", "mail_send_draft", "mail_reschedule_outbox", "mail_cancel_outbox"} {
		s.record(name, "SKIP", "No external delivery or mutation of live outbox messages.")
	}
	for _, name := range []string{"mail_move_message", "mail_archive_message", "mail_trash_message", "mail_delete_message"} {
		s.record(name, "SKIP", "No message move or expunge outside the dedicated draft workflow.")
	}
	accounts := s.call("mail_list_accounts", integrationArgs{})
	outbox := s.call("mail_list_outbox", integrationArgs{"limit": 1})
	if ref := object(object(first(outbox), "delivery"), "outbox_ref"); ref != nil {
		s.call("mail_get_outbox", integrationArgs{"ref": ref})
	}
	account := first(accounts)["account_id"]
	if account == nil {
		return
	}
	boxes := s.call("mail_list_mailboxes", integrationArgs{"account_id": account})
	if box := first(boxes)["mailbox_id"]; box != nil {
		s.call("mail_list_messages", integrationArgs{"mailbox_id": box, "limit": 1, "filter": s.id})
	}
	s.call("mail_list_drafts", integrationArgs{"account_id": account, "limit": 1})
	// A draft without recipients cannot be accidentally sent to a real address.
	created := s.call("mail_create_draft", integrationArgs{"account_id": account, "to": []any{}, "subject": s.id, "body_text": "synthetic draft"})
	ref := object(created, "ref")
	if field(created, "state") != "draft" || field(ref, "kind") != "imap" || ref["account_id"] != account || ref["id"] == nil {
		s.check("mail_create_draft", false, "Persistent test draft not confirmed.")
		return
	}
	read := s.call("mail_get_draft", integrationArgs{"ref": ref})
	if field(object(read, "content"), "subject") != s.id {
		s.check("mail_create_draft", false, "Draft identity not verified; no further mutations.")
		return
	}
	s.call("mail_get_message", integrationArgs{"message_id": ref["id"], "max_chars": 100})
	s.call("mail_get_thread", integrationArgs{"message_id": ref["id"], "limit": 1, "max_chars": 100})
	s.call("mail_set_flags", integrationArgs{"message_id": ref["id"], "flags": integrationArgs{"flagged": true}})
	message := s.call("mail_get_message", integrationArgs{"message_id": ref["id"], "max_chars": 100})
	s.check("mail_set_flags", object(object(message, "message"), "flags")["flagged"] == true, "Draft flag not persisted.")
	update := s.call("mail_update_draft", integrationArgs{"ref": ref, "changes": integrationArgs{"subject": s.id + "-updated", "body": integrationArgs{"text": "updated synthetic draft"}}})
	next := object(update, "ref")
	if field(update, "state") != "draft" || field(next, "kind") != "imap" || next["account_id"] != account || next["id"] == nil {
		s.check("mail_update_draft", false, "Replacement draft not confirmed; inspect synthetic leftovers.")
		return
	}
	read = s.call("mail_get_draft", integrationArgs{"ref": next})
	if field(object(read, "content"), "subject") != s.id+"-updated" {
		s.check("mail_update_draft", false, "Replacement draft identity not verified.")
		return
	}
	s.check("mail_update_draft", field(object(object(read, "content"), "body"), "text") == "updated synthetic draft", "Draft body not persisted.")
	// Attachment writes use a newly created file and the verified test draft.
	// An IMAP-to-local replacement may leave the original synthetic draft in Trash.
	if s.fileRoot {
		path := "/" + s.id + "/mail-attachment.txt"
		file := s.call("files_create", integrationArgs{"path": path, "content": "synthetic attachment", "encoding": "utf8", "mime_type": "text/plain"})
		if s.fileIdentity(file, path, nil) {
			attached := s.call("mail_attach_file", integrationArgs{"ref": next, "file_path": path})
			s.deleteFile(file, path)
			local := object(attached, "ref")
			content := object(attached, "content")
			attachments, _ := content["attachments"].([]any)
			if field(attached, "state") != "draft" || field(local, "kind") != "local" ||
				local["account_id"] != account || local["id"] == nil ||
				field(content, "subject") != s.id+"-updated" || len(attachments) != 1 {
				s.check("mail_attach_file", false, "Replacement draft or attachment not confirmed; inspect synthetic leftovers.")
				return
			}
			attachment, _ := attachments[0].(map[string]any)
			if field(attachment, "name") != "mail-attachment.txt" || field(attachment, "id") == "" {
				s.check("mail_attach_file", false, "Attachment identity mismatch.")
				return
			}
			next = local
			removed := s.call("mail_remove_attachment", integrationArgs{"ref": local, "attachment_id": attachment["id"], "local_snapshot": content})
			updatedRef := object(removed, "ref")
			finalContent := object(removed, "content")
			remaining, _ := finalContent["attachments"].([]any)
			if field(removed, "state") != "draft" || field(updatedRef, "kind") != "local" ||
				updatedRef["account_id"] != account || updatedRef["id"] != local["id"] ||
				field(finalContent, "subject") != s.id+"-updated" || len(remaining) != 0 {
				s.check("mail_remove_attachment", false, "Attachment removal not confirmed; inspect synthetic leftovers.")
				return
			}
			next = updatedRef
		}
	}
	deleted := s.call("mail_delete_draft", integrationArgs{"ref": next})
	s.check("mail_delete_draft", field(deleted, "state") == "trashed" || field(deleted, "state") == "deleted", "Draft deletion not confirmed.")
	for _, name := range []string{"mail_download_attachment", "mail_save_attachment", "mail_reply_draft", "mail_forward_draft"} {
		s.record(name, "SKIP", "No isolated attachment/thread fixture or safe mailbox transition in this suite.")
	}
}
