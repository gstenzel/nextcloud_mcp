package caldav

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/url"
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
	CalendarID      string   `json:"calendar_id"`
	ResourceID      string   `json:"resource_id"`
	UID             string   `json:"uid"`
	ETag            string   `json:"etag"`
	Title           string   `json:"title"`
	Description     string   `json:"description,omitempty"`
	Due             string   `json:"due,omitempty"`
	Start           string   `json:"start,omitempty"`
	Status          string   `json:"status"`
	PercentComplete *int     `json:"percent_complete,omitempty"`
	Priority        *int     `json:"priority,omitempty"`
	CompletedAt     string   `json:"completed_at,omitempty"`
	RelatedTo       string   `json:"related_to,omitempty"`
	Location        string   `json:"location,omitempty"`
	URL             string   `json:"url,omitempty"`
	Tags            []string `json:"tags,omitempty"`
	Recurring       bool     `json:"recurring"`
}

type TaskList struct {
	CalendarID string   `json:"calendar_id" jsonschema:"Identifier returned by tasks_list_lists."`
	Status     string   `json:"status,omitempty" jsonschema:"One of all, open, or completed. Open includes needs-action and in-process."`
	DueBefore  string   `json:"due_before,omitempty" jsonschema:"Exclusive RFC3339 or YYYY-MM-DD cutoff. A date compares calendar dates."`
	Query      string   `json:"query,omitempty" jsonschema:"Case-insensitive text in the title or description."`
	ParentUID  string   `json:"parent_uid,omitempty" jsonschema:"Only immediate children of this task UID in the same list. This is hierarchy, not a blocking dependency."`
	Tags       []string `json:"tags,omitempty" jsonschema:"Require all these tags, matched exactly."`
	Limit      *int     `json:"limit,omitempty" jsonschema:"Maximum number of results, from 1 to 100. Defaults to 20."`
}

type TaskCreate struct {
	CalendarID  string     `json:"calendar_id" jsonschema:"Identifier returned by tasks_list_lists."`
	Title       string     `json:"title" jsonschema:"Nonempty task title."`
	Description string     `json:"description,omitempty"`
	Due         string     `json:"due,omitempty" jsonschema:"RFC3339 with an offset, or YYYY-MM-DD."`
	Start       string     `json:"start,omitempty" jsonschema:"RFC3339 with an offset, or YYYY-MM-DD."`
	Priority    *int       `json:"priority,omitempty" jsonschema:"Priority from 0 to 9, with 1 the highest priority."`
	Location    string     `json:"location,omitempty"`
	URL         string     `json:"url,omitempty" jsonschema:"Optional http or https link associated with the task."`
	Tags        []string   `json:"tags,omitempty" jsonschema:"Up to 32 nonempty tags."`
	Parent      *EntityRef `json:"parent,omitempty" jsonschema:"Optional open parent task in the same task list."`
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
	Title           *string            `json:"title,omitempty"`
	Description     nullable[string]   `json:"description,omitempty"`
	Due             nullable[string]   `json:"due,omitempty"`
	Start           nullable[string]   `json:"start,omitempty"`
	Priority        nullable[int]      `json:"priority,omitempty"`
	PercentComplete nullable[int]      `json:"percent_complete,omitempty"`
	Status          *string            `json:"status,omitempty"`
	Location        nullable[string]   `json:"location,omitempty"`
	URL             nullable[string]   `json:"url,omitempty"`
	Tags            nullable[[]string] `json:"tags,omitempty"`
}

type TaskUpdate struct {
	Ref          EntityRef `json:"ref"`
	ExpectedETag string    `json:"expected_etag"`
	Patch        TaskPatch `json:"patch"`
}

// TaskListResult separates exceeding the requested result limit from rows
// that could not be evaluated or represented. Neither case proves completeness.
type TaskListResult struct {
	Items       []Task `json:"items"`
	Truncated   bool   `json:"truncated" jsonschema:"True only if more matching tasks were found than the result limit."`
	Incomplete  bool   `json:"incomplete" jsonschema:"True if the result limit was exceeded or report rows could not be evaluated or returned."`
	SkippedRows int    `json:"skipped_rows" jsonschema:"Number of report rows that could not be evaluated or represented; may include potential matches."`
}

func taskList(ctx context.Context, s *nextcloud.Session, in TaskList) (TaskListResult, error) {
	out := TaskListResult{Items: []Task{}}
	limit, err := limitOrDefault(in.Limit)
	if err != nil {
		return out, err
	}
	switch in.Status {
	case "", "all", "open", "completed":
	default:
		return out, nextcloud.InvalidArgument
	}
	if validateText(in.Query, 1024, false) != nil || validateText(in.ParentUID, 1024, false) != nil || validateTags(in.Tags) != nil {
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
			out.SkippedRows++
			continue
		}
		if seen[ref.ResourceID] {
			continue
		}
		o, err := parseObject(body, taskKind)
		if err != nil {
			out.SkippedRows++
			continue
		}
		// Filter on fields available in the parsed component before projecting
		// dates and bounded output fields. An unrelated task with an unsupported
		// date, for example, cannot make a title/parent-filtered result incomplete.
		c := o.main
		candidate := Task{
			Title: c.text("SUMMARY"), Description: c.text("DESCRIPTION"),
			RelatedTo: taskParent(c), Tags: taskTags(c), Status: taskStatus(c),
		}
		if in.ParentUID != "" && candidate.RelatedTo != in.ParentUID || !matchesTaskText(candidate, in.Query, in.Tags) {
			continue
		}
		if validTaskStatus(candidate.Status) && !taskMatches(candidate, calendarTime{}, in.Status) {
			continue
		}
		item, err := toTask(ref, tag, o)
		if err != nil {
			out.SkippedRows++
			continue
		}
		seen[ref.ResourceID] = true
		if !taskMatches(item, cutoff, in.Status) {
			continue
		}
		if len(out.Items) == limit {
			out.Truncated = true
			continue
		}
		out.Items = append(out.Items, item)
	}
	out.Incomplete = out.Truncated || out.SkippedRows > 0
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
	title, description, related := c.text("SUMMARY"), c.text("DESCRIPTION"), taskParent(c)
	if !boundedOutput(title, description, related) {
		return Task{}, nextcloud.SizeLimit
	}
	location, taskURL, tags := c.text("LOCATION"), c.prop("URL").value, taskTags(c)
	if len(location) > 1024 || len(taskURL) > 2048 || validateTags(tags) != nil {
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
		Location: location, URL: taskURL, Tags: tags, Recurring: o.recurring,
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
		Location: nullable[string]{Present: in.Location != "", Value: &in.Location},
		URL:      nullable[string]{Present: in.URL != "", Value: &in.URL},
		Tags:     nullable[[]string]{Present: len(in.Tags) > 0, Value: &in.Tags},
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
	if in.Parent != nil {
		if !validRef(*in.Parent) {
			return Task{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "The parent must be a valid task resource reference.")
		}
		if in.Parent.CalendarID != in.CalendarID {
			return Task{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "The parent must belong to the same task list.")
		}
		parent, _, err := getObject(ctx, s, *in.Parent, taskKind, false)
		if err != nil {
			return Task{}, err
		}
		status := taskStatus(parent.main)
		if !parent.mutable() {
			return Task{}, nextcloud.WithMessage(nextcloud.Unsupported, "The selected parent is recurring or contains unsupported scheduling or calendar data.")
		}
		if status != taskOpen && status != taskDoing {
			return Task{}, nextcloud.WithMessage(nextcloud.Unsupported, "The selected parent must be an open task.")
		}
		setTaskParent(o.main, parent.main.text("UID"))
	}
	if err := checkCollection(ctx, s, in.CalendarID, taskKind, true); err != nil {
		return Task{}, err
	}
	return saveTask(ctx, s, ref, o, "")
}

func validateTaskPatch(p TaskPatch) error {
	if p == (TaskPatch{}) {
		return nextcloud.WithMessage(nextcloud.InvalidArgument, "The task patch must contain at least one field.")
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
	if p.Location.Value != nil && validateText(*p.Location.Value, 1024, false) != nil {
		return nextcloud.InvalidArgument
	}
	if p.URL.Value != nil && *p.URL.Value != "" {
		u, err := url.Parse(*p.URL.Value)
		if err != nil || len(*p.URL.Value) > 2048 || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return nextcloud.InvalidArgument
		}
	}
	if p.Tags.Value != nil && validateTags(*p.Tags.Value) != nil {
		return nextcloud.InvalidArgument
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
		return nextcloud.WithMessage(nextcloud.InvalidArgument, "Start and due must both be dates or both be date-times, and due must be after start.")
	}
	updateText(c, "SUMMARY", p.Title)
	if p.Description.Present {
		c.remove("DESCRIPTION")
		updateText(c, "DESCRIPTION", p.Description.Value)
	}
	if p.Location.Present {
		c.remove("LOCATION")
		updateText(c, "LOCATION", p.Location.Value)
	}
	if p.URL.Present {
		c.remove("URL")
		if p.URL.Value != nil && *p.URL.Value != "" {
			c.setValue("URL", *p.URL.Value)
		}
	}
	if p.Tags.Present {
		c.remove("CATEGORIES")
		if p.Tags.Value != nil && len(*p.Tags.Value) != 0 {
			values := make([]string, len(*p.Tags.Value))
			for i, tag := range *p.Tags.Value {
				values[i] = textEscape.Replace(tag)
			}
			c.setValue("CATEGORIES", strings.Join(values, ","))
		}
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
			return nextcloud.WithMessage(nextcloud.InvalidArgument, "A completed task must have 100 percent progress.")
		}
		markComplete(c)
		return nil
	}
	if n != nil && *n == 100 {
		return nextcloud.WithMessage(nextcloud.InvalidArgument, "Set status to COMPLETED when setting progress to 100 percent.")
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
		Ref: in.Ref, ExpectedETag: in.ExpectedETag,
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
	if err := putObject(ctx, s, ref, obj, expected); err != nil {
		return Task{}, err
	}
	return readAfterWrite(ctx, s, ref, obj, out, toTask), nil
}

func matchesTaskText(item Task, query string, tags []string) bool {
	if query != "" && !strings.Contains(strings.ToLower(item.Title+"\n"+item.Description), strings.ToLower(query)) {
		return false
	}
	for _, want := range tags {
		found := false
		for _, have := range item.Tags {
			found = found || want == have
		}
		if !found {
			return false
		}
	}
	return true
}

func validateTags(tags []string) error {
	if len(tags) > 32 {
		return nextcloud.InvalidArgument
	}
	seen := map[string]bool{}
	for _, tag := range tags {
		if validateText(tag, 128, true) != nil || strings.ContainsAny(tag, "\r\n") || seen[tag] {
			return nextcloud.InvalidArgument
		}
		seen[tag] = true
	}
	return nil
}

// CATEGORIES is a list of escaped TEXT values; an escaped comma is not a separator.
func taskTags(c *component) []string {
	var result []string
	seen := map[string]bool{}
	for _, p := range c.props {
		if p.name != "CATEGORIES" {
			continue
		}
		start, escaped := 0, false
		for i := 0; i <= len(p.value); i++ {
			if i == len(p.value) || p.value[i] == ',' && !escaped {
				tag := textUnescape.Replace(p.value[start:i])
				if tag != "" && !seen[tag] {
					result = append(result, tag)
					seen[tag] = true
				}
				start = i + 1
			}
			if i < len(p.value) {
				if p.value[i] == '\\' && !escaped {
					escaped = true
				} else {
					escaped = false
				}
			}
		}
	}
	return result
}
