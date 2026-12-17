package collectives

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

type pageReference struct {
	ID     int64 `json:"collective_id"`
	PageID int64 `json:"page_id"`
}

type pageMutation struct {
	pageReference
	ExpectedTitle string `json:"expected_title" jsonschema:"Current full title from collectives_list_pages. Checked before the operation; the OCS API has no atomic metadata precondition."`
}

type renameInput struct {
	pageMutation
	Title string `json:"title" jsonschema:"New page title without path separators."`
}

type moveInput struct {
	pageMutation
	ParentID int64 `json:"parent_page_id" jsonschema:"Destination parent within the same collective."`
}

type contentInput struct {
	pageReference
	ExpectedETag string `json:"expected_etag" jsonschema:"Strong ETag from collectives_get_page."`
	Markdown     string `json:"markdown" jsonschema:"Complete replacement Markdown, up to 1 MiB UTF-8."`
}

type contentResult struct {
	Page    page `json:"page"`
	Updated bool `json:"updated"`
}

type deletionResult struct {
	Page           page   `json:"page"`
	Deleted        bool   `json:"deleted"`
	Recoverability string `json:"recoverability" jsonschema:"trash_reported when the native response supplies a valid trash timestamp; not_reported means recovery is not confirmed and deletion may be permanent."`
}

func writeDefinitions() []tool.Definition {
	return []tool.Definition{
		tool.New(write("collectives_update_page", "Replace a page's Markdown using If-Match. Does not rename or move the page.", true, true), updateContent),
		tool.New(write("collectives_rename_page", "Rename a page after checking its title. Metadata changes have no atomic ETag support.", true, true), renamePage),
		tool.New(write("collectives_move_page", "Move a page and its subpages within a collective after checking its title. Metadata changes have no atomic ETag support.", true, true), movePage(false)),
		tool.New(write("collectives_copy_page", "Copy a page and its subpages within a collective. Do not retry an uncertain result without inspecting destination pages.", false, false), movePage(true)),
		tool.New(write("collectives_delete_page", "Delete a page and its subpages after checking its title. May permanently delete them when the server has no trash backend. The result reports whether the server confirmed trash storage.", true, true), deletePage),
		tool.New(read("collectives_list_deleted_pages", "List trashed pages that may be restored."), listDeletedPages),
		tool.New(write("collectives_restore_page", "Restore a page from the collective's trash. The server chooses its restored location.", false, false), restorePage),
	}
}

func write(name, description string, destructive, idempotent bool) tool.Definition {
	return tool.Definition{Name: name, App: "Collectives", Description: description, Destructive: destructive, Idempotent: idempotent}
}

func metadata(ctx context.Context, s *nextcloud.Session, ref pageReference) (apiPage, error) {
	if !validID(ref.ID) || !validID(ref.PageID) {
		return apiPage{}, nextcloud.InvalidArgument
	}
	var out pageEnvelope
	if err := ocs(ctx, s, http.MethodGet, collectivePath(ref.ID, "pages", strconv.FormatInt(ref.PageID, 10)), nil, nil, &out); err != nil {
		return apiPage{}, err
	}
	if out.Page == nil || out.Page.ID != ref.PageID {
		return apiPage{}, nextcloud.Unavailable
	}
	if _, err := normalizePage(ref.ID, *out.Page); err != nil {
		return apiPage{}, err
	}
	return *out.Page, nil
}

func checkedPage(ctx context.Context, s *nextcloud.Session, in pageMutation) (apiPage, error) {
	if !validText(in.ExpectedTitle, 256) {
		return apiPage{}, nextcloud.InvalidArgument
	}
	raw, err := metadata(ctx, s, in.pageReference)
	if err != nil {
		return apiPage{}, err
	}
	if raw.Title != in.ExpectedTitle {
		return apiPage{}, nextcloud.Conflict
	}
	return raw, nil
}

func writePage(ctx context.Context, s *nextcloud.Session, ref pageReference, method string, path []string, data any) (page, error) {
	var body []byte
	if data != nil {
		var err error
		body, err = json.Marshal(data)
		if err != nil {
			return page{}, nextcloud.InvalidArgument
		}
	}
	var out pageEnvelope
	if err := ocs(ctx, s, method, path, nil, body, &out); err != nil {
		return page{}, err
	}
	if out.Page == nil {
		return page{}, nextcloud.Unavailable
	}
	return normalizePage(ref.ID, *out.Page)
}

func renamePage(ctx context.Context, s *nextcloud.Session, in renameInput) (page, error) {
	title := strings.TrimSpace(in.Title)
	if !validText(title, 200) || !nextcloud.SegmentOK(title) {
		return page{}, nextcloud.InvalidArgument
	}
	if _, err := checkedPage(ctx, s, in.pageMutation); err != nil {
		return page{}, err
	}
	return writePage(ctx, s, in.pageReference, http.MethodPut, collectivePath(in.ID, "pages", strconv.FormatInt(in.PageID, 10)), map[string]any{"title": title})
}

func movePage(copyPage bool) func(context.Context, *nextcloud.Session, moveInput) (page, error) {
	return func(ctx context.Context, s *nextcloud.Session, in moveInput) (page, error) {
		if !validID(in.ParentID) || in.ParentID == in.PageID {
			return page{}, nextcloud.InvalidArgument
		}
		if _, err := checkedPage(ctx, s, in.pageMutation); err != nil {
			return page{}, err
		}
		return writePage(ctx, s, in.pageReference, http.MethodPut, collectivePath(in.ID, "pages", strconv.FormatInt(in.PageID, 10)), map[string]any{"parentId": in.ParentID, "copy": copyPage})
	}
}

func deletePage(ctx context.Context, s *nextcloud.Session, in pageMutation) (deletionResult, error) {
	raw, err := checkedPage(ctx, s, in)
	if err != nil {
		return deletionResult{}, err
	}
	if raw.ParentID == 0 {
		return deletionResult{}, nextcloud.Unsupported
	}
	deleted, err := writePage(ctx, s, in.pageReference, http.MethodDelete, collectivePath(in.ID, "pages", strconv.FormatInt(in.PageID, 10)), nil)
	if err != nil {
		return deletionResult{}, err
	}
	recovery := "not_reported"
	if deleted.TrashTimestamp != nil {
		recovery = "trash_reported"
	}
	return deletionResult{Page: deleted, Deleted: true, Recoverability: recovery}, nil
}

func listDeletedPages(ctx context.Context, s *nextcloud.Session, in pagesInput) (list[page], error) {
	count, ok := bounded(in.Limit, 20, maxListItems)
	if !validID(in.ID) || !ok {
		return list[page]{}, nextcloud.InvalidArgument
	}
	var out pagesEnvelope
	if err := ocs(ctx, s, http.MethodGet, collectivePath(in.ID, "pages", "trash"), nil, nil, &out); err != nil {
		return list[page]{}, err
	}
	if out.Pages == nil {
		return list[page]{}, nextcloud.Unavailable
	}
	result := list[page]{Items: []page{}, Truncated: len(out.Pages) > count}
	for _, raw := range out.Pages[:min(len(out.Pages), count)] {
		p, err := normalizePage(in.ID, raw)
		if err != nil {
			return list[page]{}, err
		}
		result.Items = append(result.Items, p)
	}
	return result, nil
}

func restorePage(ctx context.Context, s *nextcloud.Session, in pageReference) (page, error) {
	if !validID(in.ID) || !validID(in.PageID) {
		return page{}, nextcloud.InvalidArgument
	}
	return writePage(ctx, s, in, http.MethodPatch, collectivePath(in.ID, "pages", "trash", strconv.FormatInt(in.PageID, 10)), nil)
}

func updateContent(ctx context.Context, s *nextcloud.Session, in contentInput) (contentResult, error) {
	if etag(in.ExpectedETag) == "" || !validID(in.ID) || !validID(in.PageID) {
		return contentResult{}, nextcloud.InvalidArgument
	}
	if len(in.Markdown) > maxMarkdownBytes {
		return contentResult{}, nextcloud.SizeLimit
	}
	if !markdown(nextcloud.Response{Body: []byte(in.Markdown)}) {
		return contentResult{}, nextcloud.InvalidArgument
	}
	current, err := getPage(ctx, s, pageInput{ID: in.ID, PageID: in.PageID, MaxChars: new(1)})
	if err != nil {
		return contentResult{}, err
	}
	if current.ETag != in.ExpectedETag {
		return contentResult{}, nextcloud.Conflict
	}
	parts := strings.Split(strings.TrimPrefix(current.Page.Path, "/"), "/")
	response, err := s.Request(ctx, nextcloud.Request{Method: http.MethodPut, Segments: append([]string{"remote.php", "dav", "files", s.UserID}, parts...), Header: http.Header{"If-Match": {in.ExpectedETag}, "Content-Type": {"text/markdown; charset=utf-8"}}, Body: []byte(in.Markdown), MaxBytes: maxResultBytes, Expected: []int{http.StatusNoContent}})
	if err != nil {
		return contentResult{}, err
	}
	current.Page.ETag = etag(response.Header.Get("ETag"))
	return contentResult{Page: current.Page, Updated: true}, nil
}
