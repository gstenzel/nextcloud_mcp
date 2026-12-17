package caldav

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type TaskParentChange struct {
	Ref          EntityRef  `json:"ref"`
	ExpectedETag string     `json:"expected_etag" jsonschema:"Strong ETag from tasks_get or tasks_list."`
	Parent       *EntityRef `json:"parent" jsonschema:"Parent task in the same list, or null to make this task a root. Sets hierarchy only; not a blocking dependency."`
}

type Move struct {
	Ref                   EntityRef `json:"ref"`
	ExpectedETag          string    `json:"expected_etag" jsonschema:"Strong ETag from the previous get or list."`
	DestinationCalendarID string    `json:"destination_calendar_id" jsonschema:"Different writable calendar or task-list identifier. The destination resource must not exist."`
}

// Keep unrelated RFC 5545 relations, including CHILD and SIBLING, intact.
func parentProperty(p property) bool {
	return p.name == "RELATED-TO" && (p.param("RELTYPE") == "" || strings.EqualFold(p.param("RELTYPE"), "PARENT"))
}

// Parent-side CHILD links encode the same hierarchy in the reverse direction.
// Until the graph models both representations, ignoring one would falsely
// establish that a task is standalone or that a reassignment cannot form a cycle.
func hasChildRelation(c *component) bool {
	for _, p := range c.props {
		if p.name == "RELATED-TO" && strings.EqualFold(p.param("RELTYPE"), "CHILD") {
			return true
		}
	}
	for _, child := range c.children {
		if hasChildRelation(child) {
			return true
		}
	}
	return false
}

func taskParent(c *component) string {
	for _, p := range c.props {
		if parentProperty(p) {
			return textUnescape.Replace(p.value)
		}
	}
	return ""
}

func setTaskParent(c *component, uid string) {
	props := c.props[:0]
	for _, p := range c.props {
		if !parentProperty(p) {
			props = append(props, p)
		}
	}
	c.props = props
	if uid != "" {
		c.props = append(c.props, property{name: "RELATED-TO", params: "RELTYPE=PARENT", value: textEscape.Replace(uid)})
	}
}

type hierarchyTask struct {
	ref         EntityRef
	parent      string
	status      string
	unsupported bool
}

// Read the full bounded report. An incomplete graph must not be used to approve
// a relationship or move, because it could hide a cycle or orphan a child.
func taskHierarchy(ctx context.Context, s *nextcloud.Session, id string) (map[string]hierarchyTask, error) {
	rows, err := report(ctx, s, id, taskKind, "")
	if err != nil {
		return nil, err
	}
	result := map[string]hierarchyTask{}
	for _, row := range rows {
		ref, _, body, ok := rowObject(s, id, row)
		if !ok {
			return nil, nextcloud.Unsupported
		}
		o, err := parseObject(body, taskKind)
		if err != nil {
			return nil, err
		}
		if hasChildRelation(o.calendar) {
			return nil, nextcloud.Unsupported
		}
		uid := o.main.text("UID")
		if _, duplicate := result[uid]; duplicate || len(result) >= 10000 {
			return nil, nextcloud.Unsupported
		}
		parents := 0
		for _, p := range o.main.props {
			if parentProperty(p) {
				parents++
			}
		}
		if parents > 1 {
			return nil, nextcloud.Unsupported
		}
		result[uid] = hierarchyTask{ref: ref, parent: taskParent(o.main), status: taskStatus(o.main), unsupported: !o.mutable()}
	}
	return result, nil
}

func taskSetParent(ctx context.Context, s *nextcloud.Session, in TaskParentChange) (Task, error) {
	if in.Parent != nil {
		if !validRef(*in.Parent) {
			return Task{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "The parent must be a valid task resource reference.")
		}
		if in.Parent.CalendarID != in.Ref.CalendarID {
			return Task{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "The parent must belong to the same task list.")
		}
		if *in.Parent == in.Ref {
			return Task{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "A task cannot be its own parent.")
		}
	}
	o, err := checkedMutation(ctx, s, Change{Ref: in.Ref, ExpectedETag: in.ExpectedETag}, taskKind)
	if err != nil {
		return Task{}, err
	}
	if hasChildRelation(o.calendar) {
		return Task{}, nextcloud.Unsupported
	}
	// Detachment also needs this check: an existing parent's CHILD link could
	// otherwise contradict removal of the child's PARENT link.
	graph, err := taskHierarchy(ctx, s, in.Ref.CalendarID)
	if err != nil {
		return Task{}, err
	}
	parentUID := ""
	if in.Parent != nil {
		for uid, task := range graph {
			if task.ref == *in.Parent {
				if task.unsupported {
					return Task{}, nextcloud.WithMessage(nextcloud.Unsupported, "The selected parent is recurring or contains unsupported scheduling or calendar data.")
				}
				if task.status != taskOpen && task.status != taskDoing {
					return Task{}, nextcloud.WithMessage(nextcloud.Unsupported, "The selected parent must be an open task.")
				}
				parentUID = uid
				break
			}
		}
		if parentUID == "" {
			return Task{}, nextcloud.WithMessage(nextcloud.NotFound, "The selected parent task was not found in the list snapshot.")
		}
		visited := map[string]bool{o.main.text("UID"): true}
		for uid := parentUID; uid != ""; {
			if visited[uid] {
				return Task{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "Setting this parent would create or encounter a task hierarchy cycle.")
			}
			visited[uid] = true
			ancestor, exists := graph[uid]
			if !exists {
				return Task{}, nextcloud.WithMessage(nextcloud.Unsupported, "The parent hierarchy contains a missing ancestor; the assignment cannot be validated safely.")
			}
			uid = ancestor.parent
		}
	}
	setTaskParent(o.main, parentUID)
	o.main.setValue("LAST-MODIFIED", time.Now().UTC().Format(utcLayout))
	return saveTask(ctx, s, in.Ref, o, in.ExpectedETag)
}

func moveObject(ctx context.Context, s *nextcloud.Session, in Move, kind string) (calendarObject, error) {
	if !validSegment(in.DestinationCalendarID) || in.DestinationCalendarID == in.Ref.CalendarID {
		return calendarObject{}, nextcloud.InvalidArgument
	}
	o, err := checkedMutation(ctx, s, Change{Ref: in.Ref, ExpectedETag: in.ExpectedETag}, kind)
	if err != nil {
		return calendarObject{}, err
	}
	// Validate the result before the move so that unsupported data cannot turn a
	// successful mutation into an apparent failure that invites a retry.
	if kind == taskKind {
		_, err = toTask(in.Ref, "", o)
	} else {
		_, err = toEvent(in.Ref, "", o)
	}
	if err != nil {
		return calendarObject{}, err
	}
	if kind == taskKind {
		if err := requireOwnedCollection(ctx, s, in.Ref.CalendarID); err != nil {
			return calendarObject{}, err
		}
		if taskParent(o.main) != "" || hasChildRelation(o.calendar) {
			return calendarObject{}, nextcloud.Unsupported
		}
		graph, err := taskHierarchy(ctx, s, in.Ref.CalendarID)
		if err != nil {
			return calendarObject{}, err
		}
		for _, task := range graph {
			if task.parent == o.main.text("UID") {
				return calendarObject{}, nextcloud.Unsupported
			}
		}
	}
	if err := checkCollection(ctx, s, in.DestinationCalendarID, kind, true); err != nil {
		return calendarObject{}, err
	}
	parts := home(s, in.DestinationCalendarID, in.Ref.ResourceID)
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	destination := strings.TrimSuffix(s.BaseURL, "/") + "/" + strings.Join(parts, "/")
	_, err = s.Request(ctx, nextcloud.Request{
		Method: "MOVE", Segments: home(s, in.Ref.CalendarID, in.Ref.ResourceID),
		Header:   http.Header{"Destination": []string{destination}, "Overwrite": []string{"F"}, "If-Match": []string{in.ExpectedETag}},
		MaxBytes: maxObject, Expected: []int{http.StatusCreated},
	})
	if err != nil {
		return calendarObject{}, err
	}
	return o, nil
}

func taskMove(ctx context.Context, s *nextcloud.Session, in Move) (Task, error) {
	o, err := moveObject(ctx, s, in, taskKind)
	if err != nil {
		return Task{}, err
	}
	ref := EntityRef{CalendarID: in.DestinationCalendarID, ResourceID: in.Ref.ResourceID}
	out, err := toTask(ref, "", o)
	if err != nil {
		return Task{}, err
	}
	return readAfterWrite(ctx, s, ref, o, out, toTask), nil
}

func eventMove(ctx context.Context, s *nextcloud.Session, in Move) (Event, error) {
	o, err := moveObject(ctx, s, in, eventKind)
	if err != nil {
		return Event{}, err
	}
	ref := EntityRef{CalendarID: in.DestinationCalendarID, ResourceID: in.Ref.ResourceID}
	out, err := toEvent(ref, "", o)
	if err != nil {
		return Event{}, err
	}
	return readAfterWrite(ctx, s, ref, o, out, toEvent), nil
}
