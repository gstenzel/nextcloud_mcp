package caldav

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

func Definitions() []tool.Definition {
	calList := readDefinition("calendar_list", "calendar", "List accessible calendars that support events.")
	calEvents := readDefinition("calendar_list_events", "calendar",
		"List event resources overlapping a bounded interval. A recurring series is represented by its master.")
	calEvent := readDefinition("calendar_get_event", "calendar", "Read an event by calendar and resource identifiers.")
	occurrences := readDefinition("calendar_list_occurrences", "calendar",
		"List actual event occurrences in a bounded interval, expanded by the server with recurrence exceptions and DST. Returns the earliest results and truncated=true when limited; unsupported expansion fails instead of returning masters. Occurrences are read-only; recurring writes are unsupported.")
	freebusy := readDefinition("calendar_freebusy", "calendar",
		"Read server-reported busy intervals for one accessible event calendar. Completeness is unverified: the report can omit RDATE-only instances and silently cap recurrence expansion, so absence of busy time does not prove availability. Does not query arbitrary attendees or combine a person's calendars.")
	calNew := writeDefinition("calendar_create", "calendar", "Create an event-only calendar with a stable collection identifier, display name and optional color.", false, true)
	calEdit := writeDefinition("calendar_update", "calendar", "Set the display name or color of an accessible event calendar. For shared calendars these are the caller's view properties. Does not change sharing or events.", true, true)
	calCreate := writeDefinition("calendar_create_event", "calendar",
		"Create one event in an existing calendar without attendees or invitations.", false, false)
	calUpdate := writeDefinition("calendar_update_event", "calendar",
		"Update one non-recurring event without attendees, conditional on its ETag.", true, true)
	calDelete := writeDefinition("calendar_delete_event", "calendar",
		"Delete one non-recurring event without attendees, conditional on its ETag.", true, true)
	calMove := writeDefinition("calendar_move_event", "calendar",
		"Move one non-recurring event without attendees to a different writable calendar, conditional on its ETag. Preserves its UID and resource identifier; never overwrites a destination resource.", true, true)

	taskLists := readDefinition("tasks_list_lists", "tasks", "List accessible calendars that support tasks.")
	tasks := readDefinition("tasks_list", "tasks", "List tasks, optionally filtered by status, due date, title/description text, parent UID and tags. Recurring tasks are represented by their master. truncated means the matching result limit was exceeded; incomplete also covers skipped report rows. Check incomplete before treating results as complete.")
	task := readDefinition("tasks_get", "tasks", "Read a task by calendar and resource identifiers.")
	newTask := writeDefinition("tasks_create", "tasks", "Create one open non-recurring task with optional dates, priority, tags, location, URL and an open parent in the same list. Due dates do not create reminders.", false, false)
	editTask := writeDefinition("tasks_update", "tasks", "Update one non-recurring task without scheduling data, conditional on its ETag. Omitted fields are preserved and null clears nullable fields; due dates do not create reminders.", true, true)
	editTask.InputSchema = taskUpdateSchema()
	complete := writeDefinition("tasks_complete", "tasks", "Mark one non-recurring task without scheduling data complete, conditional on its ETag. Does not complete children.", true, true)
	remove := writeDefinition("tasks_delete", "tasks", "Delete one non-recurring task without scheduling data, conditional on its ETag. Does not delete children.", true, true)
	parent := writeDefinition("tasks_set_parent", "tasks", "Set or clear the parent of one non-recurring task, conditional on its ETag. Requires an open parent in the same list; rejects cycles in the current list snapshot and unsupported parent-side CHILD relations. This is hierarchy, not a blocking dependency.", true, true)
	move := writeDefinition("tasks_move", "tasks", "Move one non-recurring task without scheduling data from a list owned by the authenticated user to a different writable list, conditional on its ETag. Only standalone tasks with no parent or children can move; parent-side CHILD relations are unsupported. Preserves UID and never overwrites a destination resource.", true, true)
	listNew := writeDefinition("tasks_create_list", "tasks", "Create a task-only list with a stable collection identifier, display name and optional color.", false, true)
	listEdit := writeDefinition("tasks_update_list", "tasks", "Set the display name or color of an accessible task list. For shared lists these are the caller's view properties. Does not change sharing or tasks.", true, true)
	listDelete := writeDefinition("tasks_delete_list", "tasks", "Delete a task-only list owned by the authenticated user and all its tasks. Rejects shared lists, calendars supporting other component types and lists containing scheduled tasks. Requires writable access and verified ownership.", true, true)

	eventListTool := tool.New(calEvents, eventList)
	eventListTool.InputSchema.Properties["limit"] = boundedInt(1, 100, false, "Result limit. Defaults to 20.")
	occurrenceTool := tool.New(occurrences, eventOccurrences)
	occurrenceTool.InputSchema.Properties["limit"] = boundedInt(1, 100, false, "Result limit. Defaults to 20. Check truncated before treating the returned schedule as complete.")
	freeBusyTool := tool.New(freebusy, calendarFreeBusy)
	freeBusyTool.OutputSchema.Properties["completeness"].Enum = []any{freeBusyUnverified}
	taskListTool := tool.New(tasks, taskList)
	taskListTool.InputSchema.Properties["limit"] = boundedInt(1, 100, false, "Result limit. Defaults to 20.")
	taskListTool.InputSchema.Properties["status"].Enum = []any{"all", "open", "completed"}
	taskListTool.InputSchema.Properties["tags"] = tagsSchema(false)
	taskCreateTool := tool.New(newTask, taskCreate)
	taskCreateTool.InputSchema.Properties["priority"] = boundedInt(0, 9, false, "Priority from 0 to 9.")
	taskCreateTool.InputSchema.Properties["tags"] = tagsSchema(false)
	parentTool := tool.New(parent, taskSetParent)
	parentTool.InputSchema.Properties["parent"] = &jsonschema.Schema{
		AnyOf:       []*jsonschema.Schema{taskRefSchema(), {Type: "null"}},
		Description: "Parent task in the same list, or null to detach. This is hierarchy only.",
	}

	return []tool.Definition{
		tool.New(calList, func(ctx context.Context, s *nextcloud.Session, _ struct{}) (List[Collection], error) {
			return listCollections(ctx, s, eventKind)
		}),
		eventListTool,
		occurrenceTool,
		freeBusyTool,
		tool.New(calEvent, eventGet),
		tool.New(calNew, func(ctx context.Context, s *nextcloud.Session, in CollectionCreate) (Collection, error) {
			return createCollection(ctx, s, in, eventKind)
		}),
		tool.New(calEdit, func(ctx context.Context, s *nextcloud.Session, in CollectionUpdate) (Collection, error) {
			return updateCollection(ctx, s, in, eventKind)
		}),
		tool.New(calCreate, eventCreate),
		tool.New(calUpdate, eventUpdate),
		tool.New(calDelete, func(ctx context.Context, s *nextcloud.Session, in Change) (Deleted, error) {
			return deleteObject(ctx, s, in, eventKind)
		}),
		tool.New(calMove, eventMove),
		tool.New(taskLists, func(ctx context.Context, s *nextcloud.Session, _ struct{}) (List[Collection], error) {
			return listCollections(ctx, s, taskKind)
		}),
		taskListTool,
		tool.New(task, taskGet),
		taskCreateTool,
		tool.New(editTask, taskUpdate),
		tool.New(complete, taskComplete),
		tool.New(remove, func(ctx context.Context, s *nextcloud.Session, in Change) (Deleted, error) {
			return deleteObject(ctx, s, in, taskKind)
		}),
		parentTool,
		tool.New(move, taskMove),
		tool.New(listNew, func(ctx context.Context, s *nextcloud.Session, in CollectionCreate) (Collection, error) {
			return createCollection(ctx, s, in, taskKind)
		}),
		tool.New(listEdit, func(ctx context.Context, s *nextcloud.Session, in CollectionUpdate) (Collection, error) {
			return updateCollection(ctx, s, in, taskKind)
		}),
		tool.New(listDelete, deleteTaskList),
	}
}

func readDefinition(name, app, description string) tool.Definition {
	return tool.Definition{Name: name, App: app, Description: description, ReadOnly: true, Idempotent: true}
}

func writeDefinition(name, app, description string, destructive, idempotent bool) tool.Definition {
	return tool.Definition{
		Name: name, App: app, Description: description, Destructive: destructive,
		Idempotent: idempotent,
	}
}

func boundedInt(minimum, maximum float64, nullable bool, description string) *jsonschema.Schema {
	s := &jsonschema.Schema{Type: "integer", Minimum: &minimum, Maximum: &maximum, Description: description}
	if nullable {
		s.Type = ""
		s.Types = []string{"integer", "null"}
	}
	return s
}

func textSchema(maximum int, nullable bool, description string) *jsonschema.Schema {
	s := &jsonschema.Schema{Type: "string", MaxLength: &maximum, Description: description}
	if nullable {
		s.Type = ""
		s.Types = []string{"string", "null"}
	}
	return s
}

func objectSchema(required []string, properties map[string]*jsonschema.Schema) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object", Required: required, Properties: properties,
		AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
	}
}

func taskUpdateSchema() *jsonschema.Schema {
	patch := objectSchema(nil, map[string]*jsonschema.Schema{
		"title":            textSchema(1024, false, "Nonempty task title."),
		"description":      textSchema(8192, true, "Task description. Null clears the field."),
		"location":         textSchema(1024, true, "Task location. Null clears the field."),
		"url":              textSchema(2048, true, "An http or https URL without credentials. Null clears the field."),
		"tags":             tagsSchema(true),
		"due":              textSchema(32, true, "RFC3339 with an offset, or YYYY-MM-DD. Null clears the due date."),
		"start":            textSchema(32, true, "RFC3339 with an offset, or YYYY-MM-DD. Null clears the start."),
		"priority":         boundedInt(0, 9, true, "Priority from 0 to 9. Null clears the field."),
		"percent_complete": boundedInt(0, 100, true, "Percentage from 0 to 100. Null clears when the task is open."),
		"status": {
			Type: "string", Enum: []any{taskOpen, taskDoing, taskDone, taskCancelled},
			Description: "Task status. Explicitly reopening a completed task clears its completion timestamp.",
		},
	})
	return objectSchema(
		[]string{"ref", "expected_etag", "patch"},
		map[string]*jsonschema.Schema{
			"ref":           taskRefSchema(),
			"expected_etag": textSchema(256, false, "Strong ETag from the previous get or list."),
			"patch":         patch,
		},
	)
}

func taskRefSchema() *jsonschema.Schema {
	return objectSchema([]string{"calendar_id", "resource_id"}, map[string]*jsonschema.Schema{
		"calendar_id": textSchema(255, false, "Identifier returned by tasks_list_lists."),
		"resource_id": textSchema(255, false, "Task resource identifier returned by tasks_list."),
	})
}

func tagsSchema(nullable bool) *jsonschema.Schema {
	maximum := 32
	s := &jsonschema.Schema{Type: "array", Items: textSchema(128, false, "Nonempty tag."), MaxItems: &maximum, UniqueItems: true, Description: "Up to 32 distinct nonempty tags. Null or an empty array clears tags in an update."}
	if nullable {
		s.Type = ""
		s.Types = []string{"array", "null"}
	}
	return s
}
