package caldav

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const (
	taskOpen      = "NEEDS-ACTION"
	taskDoing     = "IN-PROCESS"
	taskDone      = "COMPLETED"
	taskCancelled = "CANCELLED"
)

type Task struct {
	CalendarID      string `json:"calendar_id"`
	ResourceID      string `json:"resource_id"`
	UID             string `json:"uid"`
	ETag            string `json:"etag"`
	Title           string `json:"title"`
	Description     string `json:"description,omitempty"`
	Due             string `json:"due,omitempty"`
	Start           string `json:"start,omitempty"`
	Status          string `json:"status"`
	PercentComplete *int   `json:"percent_complete,omitempty"`
	Priority        *int   `json:"priority,omitempty"`
	CompletedAt     string `json:"completed_at,omitempty"`
	RelatedTo       string `json:"related_to,omitempty"`
}

type TaskList struct {
	CalendarID string `json:"calendar_id" jsonschema:"Identifier returned by tasks_list_lists."`
	Status     string `json:"status,omitempty" jsonschema:"One of all, open, or completed. Open includes needs-action and in-process."`
	DueBefore  string `json:"due_before,omitempty" jsonschema:"Exclusive RFC3339 or YYYY-MM-DD cutoff. A date compares calendar dates."`
	Limit      *int   `json:"limit,omitempty" jsonschema:"Maximum number of results, from 1 to 100. Defaults to 20."`
}

type TaskCreate struct {
	CalendarID  string `json:"calendar_id" jsonschema:"Identifier returned by tasks_list_lists."`
	Title       string `json:"title" jsonschema:"Nonempty task title."`
	Description string `json:"description,omitempty"`
	Due         string `json:"due,omitempty" jsonschema:"RFC3339 with an offset, or YYYY-MM-DD."`
	Start       string `json:"start,omitempty" jsonschema:"RFC3339 with an offset, or YYYY-MM-DD."`
	Priority    *int   `json:"priority,omitempty" jsonschema:"Priority from 0 to 9, with 1 the highest priority."`
}

// nullable distinguishes an omitted field from one explicitly cleared with null.
type nullable[T any] struct {
	Present bool
	Value   *T
}

func (n *nullable[T]) UnmarshalJSON(data []byte) error {
	n.Present = true
	if bytes.Equal(data, []byte("null")) {
		n.Value = nil
		return nil
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	n.Value = &value
	return nil
}

type TaskPatch struct {
	Title           *string          `json:"title,omitempty"`
	Description     nullable[string] `json:"description,omitempty"`
	Due             nullable[string] `json:"due,omitempty"`
	Start           nullable[string] `json:"start,omitempty"`
	Priority        nullable[int]    `json:"priority,omitempty"`
	PercentComplete nullable[int]    `json:"percent_complete,omitempty"`
	Status          *string          `json:"status,omitempty"`
}

type TaskUpdate struct {
	Ref                   EntityRef `json:"ref"`
	ExpectedETag          string    `json:"expected_etag"`
	Patch                 TaskPatch `json:"patch"`
	HumanHasGivenApproval bool      `json:"human_has_given_approval"`
}

func taskList(ctx context.Context, s *nextcloud.Session, in TaskList) (List[Task], error) {
	out := List[Task]{Items: []Task{}}
	limit, err := limitOrDefault(in.Limit)
	if err != nil {
		return out, err
	}
	switch in.Status {
	case "", "all", "open", "completed":
	default:
		return out, nextcloud.InvalidArgument
	}
	var cutoff calendarTime
	if in.DueBefore != "" {
		cutoff, err = parseInputTime(in.DueBefore)
		if err != nil {
			return out, err
		}
	}
	rows, err := report(ctx, s, in.CalendarID, taskKind, "")
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, row := range rows {
		ref, tag, body, ok := rowObject(s, in.CalendarID, row)
		if !ok {
			out.Truncated = true
			continue
		}
		if seen[ref.ResourceID] {
			continue
		}
		o, err := parseObject(body, taskKind)
		if err != nil {
			out.Truncated = true
			continue
		}
		item, err := toTask(ref, tag, o)
		if err != nil {
			out.Truncated = true
			continue
		}
		if !taskMatches(item, cutoff, in.Status) {
			continue
		}
		if len(out.Items) == limit {
			out.Truncated = true
			break
		}
		seen[ref.ResourceID] = true
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func taskMatches(item Task, cutoff calendarTime, status string) bool {
	if status == "completed" && item.Status != taskDone {
		return false
	}
	if status == "open" && item.Status != taskOpen && item.Status != taskDoing {
		return false
	}
	if !cutoff.present {
		return true
	}
	if item.Due == "" {
		return false
	}
	if cutoff.date {
		return item.Due[:10] < cutoff.String()
	}
	due, err := parseInputTime(item.Due)
	return err == nil && due.value.Before(cutoff.value)
}

func taskTimes(c *component) (calendarTime, calendarTime, error) {
	start, err := readTime(c, "DTSTART")
	if err != nil {
		return start, calendarTime{}, err
	}
	due, err := readTime(c, "DUE")
	if err != nil {
		return start, due, err
	}
	duration := c.prop("DURATION").value
	if duration != "" {
		if due.present || !start.present {
			return start, due, nextcloud.Unavailable
		}
		due, err = durationEnd(start, duration)
		if err != nil {
			return start, due, err
		}
	}
	if !validTaskTimes(start, due) {
		return start, due, nextcloud.Unavailable
	}
	return start, due, nil
}

func validTaskTimes(start, due calendarTime) bool {
	return !start.present || !due.present || start.date == due.date && due.value.After(start.value)
}

func taskStatus(c *component) string {
	status := c.prop("STATUS").value
	if status == "" {
		return taskOpen
	}
	return status
}

func validTaskStatus(status string) bool {
	switch status {
	case taskOpen, taskDoing, taskDone, taskCancelled:
		return true
	default:
		return false
	}
}

func toTask(ref EntityRef, tag string, o calendarObject) (Task, error) {
	c := o.main
	start, due, err := taskTimes(c)
	if err != nil {
		return Task{}, err
	}
	title, description, related := c.text("SUMMARY"), c.text("DESCRIPTION"), c.text("RELATED-TO")
	if !boundedOutput(title, description, related) {
		return Task{}, nextcloud.SizeLimit
	}
	status := taskStatus(c)
	if !validTaskStatus(status) {
		return Task{}, nextcloud.Unsupported
	}
	completed, err := readTime(c, "COMPLETED")
	if err != nil {
		return Task{}, err
	}
	if completed.present && !strings.HasSuffix(c.prop("COMPLETED").value, "Z") {
		return Task{}, nextcloud.Unavailable
	}
	return Task{
		CalendarID: ref.CalendarID, ResourceID: ref.ResourceID, UID: c.text("UID"), ETag: tag,
		Title: title, Description: description, Due: due.String(), Start: start.String(), Status: status,
		PercentComplete: optionalInt(c.prop("PERCENT-COMPLETE").value, 100),
		Priority:        optionalInt(c.prop("PRIORITY").value, 9), CompletedAt: completed.String(), RelatedTo: related,
	}, nil
}

func taskGet(ctx context.Context, s *nextcloud.Session, in Read) (Task, error) {
	o, tag, err := getObject(ctx, s, in.Ref, taskKind, false)
	if err != nil {
		return Task{}, err
	}
	return toTask(in.Ref, tag, o)
}

func taskCreate(ctx context.Context, s *nextcloud.Session, in TaskCreate) (Task, error) {
	p := TaskPatch{
		Title: &in.Title, Description: nullable[string]{Present: true, Value: &in.Description},
		Priority: nullable[int]{Present: in.Priority != nil, Value: in.Priority},
	}
	if in.Start != "" {
		p.Start = nullable[string]{Present: true, Value: &in.Start}
	}
	if in.Due != "" {
		p.Due = nullable[string]{Present: true, Value: &in.Due}
	}
	if err := validateTaskPatch(p); err != nil {
		return Task{}, err
	}
	ref := newRef(in.CalendarID)
	o := newObject(taskKind, rand.Text()+"@nc-mcp")
	o.main.setValue("STATUS", taskOpen)
	if err := applyTaskPatch(o, p); err != nil {
		return Task{}, err
	}
	if err := checkCollection(ctx, s, in.CalendarID, taskKind, true); err != nil {
		return Task{}, err
	}
	return saveTask(ctx, s, ref, o, "")
}

func validateTaskPatch(p TaskPatch) error {
	if p == (TaskPatch{}) {
		return nextcloud.InvalidArgument
	}
	if p.Title != nil {
		if err := validateText(*p.Title, 1024, true); err != nil {
			return err
		}
	}
	if p.Description.Value != nil {
		if err := validateText(*p.Description.Value, 8192, false); err != nil {
			return err
		}
	}
	for _, field := range []nullable[string]{p.Start, p.Due} {
		if field.Value == nil {
			continue
		}
		if _, err := parseInputTime(*field.Value); err != nil {
			return err
		}
	}
	if p.Status != nil && !validTaskStatus(*p.Status) {
		return nextcloud.InvalidArgument
	}
	if n := p.Priority.Value; n != nil && (*n < 0 || *n > 9) {
		return nextcloud.InvalidArgument
	}
	if n := p.PercentComplete.Value; n != nil && (*n < 0 || *n > 100) {
		return nextcloud.InvalidArgument
	}
	return nil
}

func applyTaskPatch(o calendarObject, p TaskPatch) error {
	c := o.main
	start, due, err := taskTimes(c)
	if err != nil {
		return err
	}
	if p.Start.Present {
		start, err = patchTime(p.Start)
		if err != nil {
			return err
		}
		setTime(c, "DTSTART", start)
	}
	if p.Due.Present {
		due, err = patchTime(p.Due)
		if err != nil {
			return err
		}
	}
	if p.Due.Present || p.Start.Present && c.has("DURATION") {
		setTime(c, "DUE", due)
		c.remove("DURATION")
	}
	if !validTaskTimes(start, due) {
		return nextcloud.InvalidArgument
	}
	updateText(c, "SUMMARY", p.Title)
	if p.Description.Present {
		c.remove("DESCRIPTION")
		updateText(c, "DESCRIPTION", p.Description.Value)
	}
	updateInt(c, "PRIORITY", p.Priority)
	return updateProgress(c, p)
}

func patchTime(p nullable[string]) (calendarTime, error) {
	if p.Value == nil {
		return calendarTime{}, nil
	}
	return parseInputTime(*p.Value)
}

func updateInt(c *component, name string, p nullable[int]) {
	if !p.Present {
		return
	}
	c.remove(name)
	if p.Value != nil {
		c.setValue(name, strconv.Itoa(*p.Value))
	}
}

func updateProgress(c *component, p TaskPatch) error {
	if p.Status == nil && !p.PercentComplete.Present {
		return nil
	}
	before := taskStatus(c)
	after := before
	if p.Status != nil {
		after = *p.Status
	}
	n := p.PercentComplete.Value
	if after == taskDone {
		if p.PercentComplete.Present && (n == nil || *n != 100) {
			return nextcloud.InvalidArgument
		}
		markComplete(c)
		return nil
	}
	if n != nil && *n == 100 {
		return nextcloud.InvalidArgument
	}
	c.setValue("STATUS", after)
	c.remove("COMPLETED")
	if before == taskDone {
		c.remove("PERCENT-COMPLETE")
	}
	updateInt(c, "PERCENT-COMPLETE", p.PercentComplete)
	return nil
}

func markComplete(c *component) {
	if taskStatus(c) != taskDone || !c.has("COMPLETED") {
		c.setValue("COMPLETED", time.Now().UTC().Format(utcLayout))
	}
	c.setValue("PERCENT-COMPLETE", "100")
	c.setValue("STATUS", taskDone)
}

func taskUpdate(ctx context.Context, s *nextcloud.Session, in TaskUpdate) (Task, error) {
	if err := validateTaskPatch(in.Patch); err != nil {
		return Task{}, err
	}
	o, err := checkedMutation(ctx, s, Change{
		Ref: in.Ref, ExpectedETag: in.ExpectedETag, HumanHasGivenApproval: in.HumanHasGivenApproval,
	}, taskKind)
	if err != nil {
		return Task{}, err
	}
	if err := applyTaskPatch(o, in.Patch); err != nil {
		return Task{}, err
	}
	o.main.setValue("LAST-MODIFIED", time.Now().UTC().Format(utcLayout))
	return saveTask(ctx, s, in.Ref, o, in.ExpectedETag)
}

func taskComplete(ctx context.Context, s *nextcloud.Session, in Change) (Task, error) {
	o, err := checkedMutation(ctx, s, in, taskKind)
	if err != nil {
		return Task{}, err
	}
	markComplete(o.main)
	o.main.setValue("LAST-MODIFIED", time.Now().UTC().Format(utcLayout))
	return saveTask(ctx, s, in.Ref, o, in.ExpectedETag)
}

func saveTask(ctx context.Context, s *nextcloud.Session, ref EntityRef, obj calendarObject, expected string) (Task, error) {
	out, err := toTask(ref, "", obj)
	if err != nil {
		return Task{}, err
	}
	out.ETag, err = putObject(ctx, s, ref, obj, expected)
	return out, err
}
