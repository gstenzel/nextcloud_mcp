package caldav

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func taskWithUID(uid, props string) string {
	return strings.Replace(strings.Replace(taskFixture, "UID:test-task", "UID:"+uid, 1), "END:VTODO", props+"END:VTODO", 1)
}

func TestTaskParentPreservesOtherRelationsAndRejectsCycles(t *testing.T) {
	t.Parallel()
	parent := EntityRef{CalendarID: "work", ResourceID: "parent.ics"}
	for _, cycle := range []bool{false, true} {
		t.Run(map[bool]string{false: "parent", true: "cycle"}[cycle], func(t *testing.T) {
			child := taskWithUID("child", "RELATED-TO;RELTYPE=SIBLING:other\r\nRELATED-TO:old-parent\r\n")
			parentProps := ""
			if cycle {
				parentProps = "RELATED-TO;RELTYPE=PARENT:child\r\n"
			}
			put := false
			var stored string
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case http.MethodGet:
					if stored != "" {
						return fixtureResponse(stored, `"v2"`, http.StatusOK), nil
					}
					return fixtureResponse(child, `"v1"`, http.StatusOK), nil
				case "REPORT":
					return multistatusFixture(objectFixture(calFixtureRoot+"work/resource.ics", child), objectFixture(calFixtureRoot+"work/parent.ics", taskWithUID("parent", parentProps))), nil
				case http.MethodPut:
					put = true
					if cycle {
						t.Fatal("cyclic parent assignment reached PUT")
					}
					if req.Header.Get("If-Match") != `"v1"` {
						t.Fatal("parent update missing ETag")
					}
					o, err := parseObject(string(req.Body), taskKind)
					if err != nil || taskParent(o.main) != "parent" || o.main.count("RELATED-TO") != 2 || !strings.Contains(string(req.Body), "RELATED-TO;RELTYPE=SIBLING:other") || !strings.Contains(string(req.Body), "X-KEEP:original") {
						t.Fatalf("parent update altered other relationships/data: %s, %v", req.Body, err)
					}
					stored = string(req.Body)
					return fixtureResponse("", `"v2"`, http.StatusNoContent), nil
				}
				return nextcloud.Response{}, nextcloud.InvalidArgument
			})
			out, err := taskSetParent(t.Context(), s, TaskParentChange{Ref: testRef, ExpectedETag: `"v1"`, Parent: &parent})
			if cycle {
				if !errors.Is(err, nextcloud.InvalidArgument) || put {
					t.Fatalf("cycle accepted: %v", err)
				}
				if !strings.Contains(nextcloud.ClientMessage(err), "hierarchy cycle") {
					t.Fatalf("missing cycle diagnostic: %v", err)
				}
			} else if err != nil || !put || out.RelatedTo != "parent" || out.ETag != `"v2"` {
				t.Fatalf("parent update = %+v, %v", out, err)
			}
		})
	}
}

func TestTaskParentDetachmentAndCrossListValidation(t *testing.T) {
	t.Parallel()
	child := taskWithUID("child", "RELATED-TO;RELTYPE=SIBLING:sibling\r\nRELATED-TO;RELTYPE=PARENT:parent\r\n")
	var stored string
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		switch req.Method {
		case "PROPFIND":
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
		case http.MethodGet:
			if stored != "" {
				return fixtureResponse(stored, `"v2"`, http.StatusOK), nil
			}
			return fixtureResponse(child, `"v1"`, http.StatusOK), nil
		case "REPORT":
			return multistatusFixture(objectFixture(calFixtureRoot+"work/resource.ics", child)), nil
		case http.MethodPut:
			o, err := parseObject(string(req.Body), taskKind)
			if err != nil || taskParent(o.main) != "" || o.main.count("RELATED-TO") != 1 || o.main.prop("RELATED-TO").param("RELTYPE") != "SIBLING" {
				t.Fatalf("detach removed unrelated relation: %s, %v", req.Body, err)
			}
			stored = string(req.Body)
			return fixtureResponse("", `"v2"`, http.StatusNoContent), nil
		default:
			t.Fatalf("unexpected detachment request: %s", req.Method)
		}
		return nextcloud.Response{}, nil
	})
	if out, err := taskSetParent(t.Context(), s, TaskParentChange{Ref: testRef, ExpectedETag: `"v1"`}); err != nil || out.RelatedTo != "" {
		t.Fatalf("detach = %+v, %v", out, err)
	}
	noRequests := fakeSession(func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		t.Fatal("invalid parent reached server")
		return nextcloud.Response{}, nil
	})
	for _, tc := range []struct {
		parent EntityRef
		want   string
	}{
		{parent: EntityRef{CalendarID: "other", ResourceID: "parent.ics"}, want: "same task list"},
		{parent: testRef, want: "own parent"},
		{parent: EntityRef{CalendarID: "work"}, want: "valid task resource reference"},
	} {
		_, err := taskSetParent(t.Context(), noRequests, TaskParentChange{Ref: testRef, ExpectedETag: `"v1"`, Parent: &tc.parent})
		if !errors.Is(err, nextcloud.InvalidArgument) || !strings.Contains(nextcloud.ClientMessage(err), tc.want) {
			t.Fatalf("invalid parent accepted or diagnostic missing: %v", err)
		}
	}
}

func TestTaskCreationTagsAndParentRoundTrip(t *testing.T) {
	t.Parallel()
	parent := EntityRef{CalendarID: "work", ResourceID: "parent.ics"}
	var stored, writtenResource string
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		switch req.Method {
		case "PROPFIND":
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
		case http.MethodGet:
			if stored != "" && req.Segments[len(req.Segments)-1] == writtenResource {
				return fixtureResponse(stored, `"v1"`, http.StatusOK), nil
			}
			if req.Segments[len(req.Segments)-1] != "parent.ics" {
				t.Fatal("wrong parent resource")
			}
			return fixtureResponse(taskWithUID("parent", ""), `"parent-v1"`, http.StatusOK), nil
		case http.MethodPut:
			o, err := parseObject(string(req.Body), taskKind)
			if err != nil || taskParent(o.main) != "parent" || o.main.text("LOCATION") != "Desk; room 1" || o.main.prop("URL").value != "https://example.org/a?x=1&y=2" || !slices.Equal(taskTags(o.main), []string{"research,ML", "a\\b", "semi;colon"}) {
				t.Fatalf("task fields failed round trip: %s, %v", req.Body, err)
			}
			if containsScheduling(o.calendar) {
				t.Fatal("creation added scheduling data")
			}
			stored, writtenResource = string(req.Body), req.Segments[len(req.Segments)-1]
			return fixtureResponse("", `"v1"`, http.StatusCreated), nil
		}
		return nextcloud.Response{}, nextcloud.InvalidArgument
	})
	out, err := taskCreate(t.Context(), s, TaskCreate{CalendarID: "work", Title: "New child", Parent: &parent, Location: "Desk; room 1", URL: "https://example.org/a?x=1&y=2", Tags: []string{"research,ML", "a\\b", "semi;colon"}})
	if err != nil || out.RelatedTo != "parent" || len(out.Tags) != 3 {
		t.Fatalf("create child = %+v, %v", out, err)
	}
}

func TestTaskPatchClearsMetadataAndRejectsUnsafeURL(t *testing.T) {
	t.Parallel()
	o, err := parseObject(taskWithUID("child", "LOCATION:Desk\r\nURL:https://example.org\r\nCATEGORIES:one,two\r\nRELATED-TO;RELTYPE=SIBLING:other\r\nRELATED-TO;RELTYPE=CHILD:descendant\r\n"), taskKind)
	if err != nil {
		t.Fatal(err)
	}
	var patch TaskPatch
	if err := json.Unmarshal([]byte(`{"tags":null,"location":null,"url":null}`), &patch); err != nil {
		t.Fatal(err)
	}
	if err := applyTaskPatch(o, patch); err != nil || o.main.has("CATEGORIES") || o.main.has("LOCATION") || o.main.has("URL") || o.main.count("RELATED-TO") != 2 || !strings.Contains(o.encode(), "RELATED-TO;RELTYPE=CHILD:descendant") {
		t.Fatalf("metadata clear failed: %v", err)
	}
	for _, raw := range []string{`{"url":"javascript:alert(1)"}`, `{"url":"https://user:secret@example.org"}`, `{"tags":["one","one"]}`, `{"tags":[""]}`} {
		var p TaskPatch
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		if err := validateTaskPatch(p); !errors.Is(err, nextcloud.InvalidArgument) {
			t.Fatalf("invalid metadata accepted: %s, %v", raw, err)
		}
	}
}

func TestMoveUsesConditionalSameOriginDestination(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{eventKind, taskKind} {
		t.Run(kind, func(t *testing.T) {
			fixture := eventFixture
			if kind == taskKind {
				fixture = taskFixture
			}
			moves := 0
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if ownershipRequest(req) {
					return ownedCollectionFixture("work"), nil
				}
				switch req.Method {
				case "PROPFIND":
					id := req.Segments[len(req.Segments)-1]
					return multistatusFixture(collectionFixture(calFixtureRoot+strings.ReplaceAll(id, " ", "%20")+"/", `<c:comp name="`+kind+`"/>`)), nil
				case http.MethodGet:
					if moves > 0 {
						if !slices.Equal(req.Segments, []string{"remote.php", "dav", "calendars", "alice", "Other list", "resource.ics"}) {
							t.Fatal("read-back did not use move destination")
						}
						return fixtureResponse(fixture, `"v2"`, http.StatusOK), nil
					}
					return fixtureResponse(fixture, `"v1"`, http.StatusOK), nil
				case "REPORT":
					return multistatusFixture(objectFixture(calFixtureRoot+"work/resource.ics", fixture)), nil
				case "MOVE":
					moves++
					if req.Header.Get("Destination") != "https://cloud.example/cloud/remote.php/dav/calendars/alice/Other%20list/resource.ics" || req.Header.Get("Overwrite") != "F" || req.Header.Get("If-Match") != `"v1"` || !slices.Equal(req.Expected, []int{201}) {
						t.Fatalf("unsafe MOVE: %+v", req)
					}
					return fixtureResponse("", "", http.StatusCreated), nil
				}
				return nextcloud.Response{}, nextcloud.InvalidArgument
			})
			in := Move{Ref: testRef, ExpectedETag: `"v1"`, DestinationCalendarID: "Other list"}
			if kind == taskKind {
				out, err := taskMove(t.Context(), s, in)
				if err != nil || out.CalendarID != in.DestinationCalendarID || out.UID != "test-task" || out.ETag != `"v2"` {
					t.Fatalf("moved task = %+v, %v", out, err)
				}
			} else {
				out, err := eventMove(t.Context(), s, in)
				if err != nil || out.CalendarID != in.DestinationCalendarID || out.UID != "test-event" || out.ETag != `"v2"` {
					t.Fatalf("moved event = %+v, %v", out, err)
				}
			}
			if moves != 1 {
				t.Fatalf("MOVE count = %d", moves)
			}
		})
	}
}

func TestTaskMoveRejectsLinkedTasksWithoutMutating(t *testing.T) {
	t.Parallel()
	for _, child := range []bool{false, true} {
		t.Run(map[bool]string{false: "has parent", true: "has child"}[child], func(t *testing.T) {
			body := taskFixture
			if !child {
				body = taskWithUID("test-task", "RELATED-TO:parent\r\n")
			}
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if ownershipRequest(req) {
					return ownedCollectionFixture("work"), nil
				}
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case http.MethodGet:
					return fixtureResponse(body, `"v1"`, http.StatusOK), nil
				case "REPORT":
					return multistatusFixture(objectFixture(calFixtureRoot+"work/resource.ics", body), objectFixture(calFixtureRoot+"work/child.ics", taskWithUID("child", "RELATED-TO:test-task\r\n"))), nil
				default:
					t.Fatalf("linked task reached %s", req.Method)
				}
				return nextcloud.Response{}, nil
			})
			if _, err := taskMove(t.Context(), s, Move{Ref: testRef, ExpectedETag: `"v1"`, DestinationCalendarID: "other"}); !errors.Is(err, nextcloud.Unsupported) {
				t.Fatalf("linked task moved: %v", err)
			}
		})
	}
}

func TestTaskMoveRejectsParentSideChildRelation(t *testing.T) {
	t.Parallel()
	body := taskWithUID("parent", "RELATED-TO;RELTYPE=CHILD:private-child\r\n")
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if ownershipRequest(req) {
			return ownedCollectionFixture("work"), nil
		}
		switch req.Method {
		case "PROPFIND":
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
		case http.MethodGet:
			return fixtureResponse(body, `"v1"`, http.StatusOK), nil
		default:
			t.Fatalf("parent-side CHILD relation reached %s", req.Method)
		}
		return nextcloud.Response{}, nil
	})
	if _, err := taskMove(t.Context(), s, Move{Ref: testRef, ExpectedETag: `"v1"`, DestinationCalendarID: "other"}); !errors.Is(err, nextcloud.Unsupported) {
		t.Fatalf("parent-side CHILD task moved: %v", err)
	}
}

func TestTaskParentChangeRejectsContradictoryReverseRelations(t *testing.T) {
	t.Parallel()
	newParent := EntityRef{CalendarID: "work", ResourceID: "new-parent.ics"}
	for _, parent := range []*EntityRef{&newParent, nil} {
		name := "reparent"
		if parent == nil {
			name = "detach"
		}
		t.Run(name, func(t *testing.T) {
			child := taskWithUID("child", "RELATED-TO;RELTYPE=PARENT:old-parent\r\n")
			oldParent := taskWithUID("old-parent", "RELATED-TO;RELTYPE=CHILD:child\r\n")
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case http.MethodGet:
					return fixtureResponse(child, `"v1"`, http.StatusOK), nil
				case "REPORT":
					return multistatusFixture(
						objectFixture(calFixtureRoot+"work/resource.ics", child),
						objectFixture(calFixtureRoot+"work/old-parent.ics", oldParent),
						objectFixture(calFixtureRoot+"work/new-parent.ics", taskWithUID("new-parent", "")),
					), nil
				default:
					t.Fatalf("conflicting CHILD relation reached %s", req.Method)
				}
				return nextcloud.Response{}, nil
			})
			if _, err := taskSetParent(t.Context(), s, TaskParentChange{Ref: testRef, ExpectedETag: `"v1"`, Parent: parent}); !errors.Is(err, nextcloud.Unsupported) {
				t.Fatalf("contradictory reparent/detach accepted: %v", err)
			}
		})
	}
}
