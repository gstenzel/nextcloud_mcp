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
	calCreate := writeDefinition("calendar_create_event", "calendar",
		"Create one event in an existing calendar without attendees or invitations.", false, false)
	calUpdate := writeDefinition("calendar_update_event", "calendar",
		"Update one non-recurring event without attendees, conditional on its ETag.", true, true)
	calDelete := writeDefinition("calendar_delete_event", "calendar",
		"Delete one non-recurring event without attendees, conditional on its ETag.", true, true)

	taskLists := readDefinition("tasks_list_lists", "tasks", "List accessible calendars that support tasks.")
	tasks := readDefinition("tasks_list", "tasks", "List tasks in a task list, optionally filtered by status and due date.")
	task := readDefinition("tasks_get", "tasks", "Read a task by calendar and resource identifiers.")
	newTask := writeDefinition("tasks_create", "tasks", "Create one open task in an existing task list.", false, false)
	editTask := writeDefinition("tasks_update", "tasks", "Update one task conditional on its ETag.", true, true)
	editTask.InputSchema = taskUpdateSchema()
	complete := writeDefinition("tasks_complete", "tasks", "Mark one task complete conditional on its ETag.", true, true)
	remove := writeDefinition("tasks_delete", "tasks", "Delete one task conditional on its ETag.", true, true)

	eventListTool := tool.New(calEvents, eventList)
	eventListTool.InputSchema.Properties["limit"] = boundedInt(1, 100, false, "Result limit. Defaults to 20.")
	taskListTool := tool.New(tasks, taskList)
	taskListTool.InputSchema.Properties["limit"] = boundedInt(1, 100, false, "Result limit. Defaults to 20.")
	taskListTool.InputSchema.Properties["status"].Enum = []any{"all", "open", "completed"}
	taskCreateTool := tool.New(newTask, taskCreate)
	taskCreateTool.InputSchema.Properties["priority"] = boundedInt(0, 9, false, "Priority from 0 to 9.")

	return []tool.Definition{
		tool.New(calList, func(ctx context.Context, s *nextcloud.Session, _ struct{}) (List[Collection], error) {
			return listCollections(ctx, s, eventKind)
		}),
		eventListTool,
		tool.New(calEvent, eventGet),
		tool.New(calCreate, eventCreate),
		tool.New(calUpdate, eventUpdate),
		tool.New(calDelete, func(ctx context.Context, s *nextcloud.Session, in Change) (Deleted, error) {
			return deleteObject(ctx, s, in, eventKind)
		}),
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
	}
}

func readDefinition(name, app, description string) tool.Definition {
	return tool.Definition{Name: name, App: app, Description: description, ReadOnly: true, Idempotent: true}
}

func writeDefinition(name, app, description string, destructive, approval bool) tool.Definition {
	return tool.Definition{
		Name: name, App: app, Description: description, Destructive: destructive,
		Idempotent: approval, Approval: approval, NeedsWriteVerification: true,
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
		[]string{"ref", "expected_etag", "patch", "human_has_given_approval"},
		map[string]*jsonschema.Schema{
			"ref": objectSchema([]string{"calendar_id", "resource_id"}, map[string]*jsonschema.Schema{
				"calendar_id": textSchema(255, false, "Identifier returned by tasks_list_lists."),
				"resource_id": textSchema(255, false, "Task resource identifier returned by tasks_list."),
			}),
			"expected_etag":            textSchema(256, false, "Strong ETag from the previous get or list."),
			"patch":                    patch,
			"human_has_given_approval": {Type: "boolean"},
		},
	)
}
