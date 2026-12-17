// Package shares adapts the documented OCS files sharing API. It never requests
// email delivery; link creation is a separate administrator-selectable action.
package shares

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

var base = []string{"ocs", "v2.php", "apps", "files_sharing", "api", "v1"}

const maxBytes = 2 << 20

type share struct {
	ID          string `json:"share_id"`
	Type        int    `json:"share_type"`
	Path        string `json:"path"`
	Recipient   string `json:"recipient_id,omitempty"`
	Permissions int    `json:"permissions"`
	URL         string `json:"url,omitempty"`
	Expiration  string `json:"expiration,omitempty"`
	Note        string `json:"note,omitempty"`
	Label       string `json:"label,omitempty"`
}
type rawShare struct {
	ID          json.RawMessage `json:"id"`
	Type        int             `json:"share_type"`
	Path        string          `json:"path"`
	Recipient   string          `json:"share_with"`
	Permissions int             `json:"permissions"`
	URL         string          `json:"url"`
	Expiration  string          `json:"expiration"`
	Note        string          `json:"note"`
	Label       string          `json:"label"`
}
type reference struct {
	ID string `json:"share_id" jsonschema:"Positive local share ID returned by a shares tool."`
}
type listInput struct {
	Path         string `json:"path,omitempty" jsonschema:"Optional user-relative file/folder path."`
	SharedWithMe bool   `json:"shared_with_me,omitempty"`
	Limit        *int   `json:"limit,omitempty" jsonschema:"Result limit 1 to 100. Defaults to 20."`
}
type listResult struct {
	Items     []share `json:"items"`
	Truncated bool    `json:"truncated"`
}
type createInput struct {
	Path          string `json:"path"`
	RecipientType string `json:"recipient_type" jsonschema:"user or group; obtain exact recipient_id with shares_search_recipients."`
	RecipientID   string `json:"recipient_id"`
	Permissions   *int   `json:"permissions,omitempty" jsonschema:"Permission bitmask 1..31. Defaults to read-only (1)."`
	Note          string `json:"note,omitempty"`
}
type linkInput struct {
	Path        string `json:"path"`
	Permissions *int   `json:"permissions,omitempty" jsonschema:"Permission bitmask for this public link (1..15). Defaults to read-only (1); Nextcloud validates permissions for the file/folder."`
	Password    string `json:"password,omitempty" jsonschema:"Optional link password, subject to server policy. Never returned."`
	ExpireDate  string `json:"expire_date,omitempty" jsonschema:"Optional expiration YYYY-MM-DD."`
	Label       string `json:"label,omitempty"`
}
type updateInput struct {
	reference
	Permissions *int    `json:"permissions,omitempty"`
	Password    *string `json:"password,omitempty" jsonschema:"For an existing public link. Empty string removes its password if server policy permits."`
	ExpireDate  *string `json:"expire_date,omitempty" jsonschema:"YYYY-MM-DD, or empty string to remove expiration if permitted."`
	Note        *string `json:"note,omitempty"`
	Label       *string `json:"label,omitempty"`
}
type deleteResult struct {
	Deleted bool   `json:"deleted"`
	ID      string `json:"share_id"`
}
type recipientInput struct {
	Query string `json:"query"`
	Limit *int   `json:"limit,omitempty"`
}
type recipient struct {
	ID    string `json:"recipient_id"`
	Type  string `json:"recipient_type"`
	Label string `json:"label"`
}
type recipientsResult struct {
	Items     []recipient `json:"items"`
	Truncated bool        `json:"truncated"`
}

func Definitions() []tool.Definition {
	defs := []tool.Definition{
		tool.New(def("shares_list", "List shares, optionally for a file/folder or shares received by this account.", true, false, true), listShares),
		tool.New(def("shares_get", "Read a local share's recipients, permissions and link.", true, false, true), getShare),
		tool.New(def("shares_search_recipients", "Find local user/group IDs permitted as share recipients. Requests local share types and lookup=false; server sharing policy still applies.", true, false, true), searchRecipients),
		tool.New(def("shares_create", "Share a file/folder with one local user or group. Requests no email. Do not retry an uncertain create without listing existing shares.", false, false, false), createShare),
		tool.New(def("shares_create_link", "Create a public file/folder link with optional password and expiry. Requests no email. Do not retry an uncertain create without listing shares.", false, false, false), createLink),
		tool.New(def("shares_update", "Change supplied share fields. No atomic ETag support; other fields are preserved. Does not send email or change the share type.", false, true, true), updateShare),
		tool.New(def("shares_delete", "Revoke an owned share, or remove a received share from this account according to Nextcloud ownership rules, without deleting the underlying file.", false, true, true), deleteShare),
	}
	for i := range defs {
		p := defs[i].InputSchema.Properties
		if x := p["share_id"]; x != nil {
			x.Pattern = "^[1-9][0-9]{0,18}$"
		}
		if x := p["limit"]; x != nil {
			x.Minimum, x.Maximum = new(1.0), new(100.0)
		}
		if x := p["permissions"]; x != nil {
			x.Minimum, x.Maximum = new(1.0), new(31.0)
		}
		if x := p["recipient_type"]; x != nil {
			x.Enum = []any{"user", "group"}
		}
	}
	return defs
}
func def(name, description string, readOnly, destructive, idempotent bool) tool.Definition {
	return tool.Definition{Name: name, App: "Shares", Description: description, ReadOnly: readOnly, Destructive: destructive, Idempotent: idempotent}
}
func validID(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}
func textOK(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}
func pathOK(s string) bool {
	if len(s) == 0 || len(s) > 4096 || s == "/" {
		return false
	}
	for _, part := range strings.Split(strings.TrimPrefix(s, "/"), "/") {
		if !nextcloud.SegmentOK(part) {
			return false
		}
	}
	return true
}
func dateOK(s string) bool {
	if s == "" {
		return true
	}
	d, err := time.Parse("2006-01-02", s)
	return err == nil && d.Format("2006-01-02") == s
}
func permission(value *int, max int) (int, error) {
	p := 1
	if value != nil {
		p = *value
	}
	if p < 1 || p > max {
		return 0, nextcloud.InvalidArgument
	}
	return p, nil
}
func request(ctx context.Context, s *nextcloud.Session, method string, tail []string, params url.Values, out any) error {
	r, err := requestResponse(ctx, s, method, tail, params)
	if err != nil {
		return err
	}
	return nextcloud.DecodeOCS(r.Body, out)
}

func requestResponse(ctx context.Context, s *nextcloud.Session, method string, tail []string, params url.Values) (nextcloud.Response, error) {
	if params == nil {
		params = url.Values{}
	}
	h := http.Header{"Accept": {"application/json"}}
	h.Set("OCS-APIRequest", "true")
	q := url.Values{"format": {"json"}}
	var body []byte
	if method == http.MethodGet {
		for k, v := range params {
			q[k] = v
		}
	} else if len(params) > 0 {
		body = []byte(params.Encode())
		h.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return s.Request(ctx, nextcloud.Request{Method: method, Segments: append(append([]string{}, base...), tail...), Query: q, Header: h, Body: body, MaxBytes: maxBytes, Expected: []int{http.StatusOK}})
}
func normalize(s *nextcloud.Session, raw rawShare) (share, error) {
	var id string
	if json.Unmarshal(raw.ID, &id) != nil {
		id = string(raw.ID)
	}
	if !validID(id) || raw.Permissions < 0 || raw.Permissions > 31 || len(raw.Path) > 4096 || !textOK(raw.Recipient, 512) {
		return share{}, nextcloud.Unavailable
	}
	out := share{ID: id, Type: raw.Type, Path: raw.Path, Recipient: raw.Recipient, Permissions: raw.Permissions, Expiration: raw.Expiration, Note: raw.Note, Label: raw.Label}
	out.Note = string([]rune(out.Note)[:min(4096, len([]rune(out.Note)))])
	out.Label = string([]rune(out.Label)[:min(256, len([]rune(out.Label)))])
	u, err := url.Parse(raw.URL)
	b, _ := url.Parse(s.BaseURL)
	if err == nil && u.User == nil && u.Opaque == "" && u.RawQuery == "" && u.Fragment == "" && len(raw.URL) <= 4096 && strings.EqualFold(u.Scheme, b.Scheme) && strings.EqualFold(u.Host, b.Host) {
		p, ok := strings.CutPrefix(u.Path, strings.TrimSuffix(b.Path, "/")+"/")
		p = strings.TrimPrefix(p, "index.php/")
		if token, found := strings.CutPrefix(p, "s/"); ok && found && nextcloud.SegmentOK(token) {
			out.URL = u.String()
		}
	}
	return out, nil
}
func listShares(ctx context.Context, s *nextcloud.Session, in listInput) (listResult, error) {
	limit := 20
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > 100 || in.Path != "" && !pathOK(in.Path) {
		return listResult{}, nextcloud.InvalidArgument
	}
	params := url.Values{}
	if in.Path != "" {
		params.Set("path", in.Path)
	}
	if in.SharedWithMe {
		params.Set("shared_with_me", "true")
	}
	var raw []rawShare
	if err := request(ctx, s, http.MethodGet, []string{"shares"}, params, &raw); err != nil {
		return listResult{}, err
	}
	if raw == nil {
		return listResult{}, nextcloud.Unavailable
	}
	out := listResult{Items: []share{}, Truncated: len(raw) > limit}
	for _, r := range raw[:min(limit, len(raw))] {
		v, err := normalize(s, r)
		if err != nil {
			return listResult{}, err
		}
		out.Items = append(out.Items, v)
	}
	return out, nil
}
func getShare(ctx context.Context, s *nextcloud.Session, in reference) (share, error) {
	if !validID(in.ID) {
		return share{}, nextcloud.InvalidArgument
	}
	var raw json.RawMessage
	if err := request(ctx, s, http.MethodGet, []string{"shares", in.ID}, nil, &raw); err != nil {
		return share{}, err
	}
	var r rawShare
	if len(raw) > 0 && raw[0] == '[' {
		var list []rawShare
		if json.Unmarshal(raw, &list) != nil || len(list) != 1 {
			return share{}, nextcloud.Unavailable
		}
		r = list[0]
	} else if json.Unmarshal(raw, &r) != nil {
		return share{}, nextcloud.Unavailable
	}
	out, err := normalize(s, r)
	if err != nil {
		return share{}, err
	}
	if out.ID != in.ID {
		return share{}, nextcloud.Unavailable
	}
	return out, nil
}
func createShare(ctx context.Context, s *nextcloud.Session, in createInput) (share, error) {
	p, err := permission(in.Permissions, 31)
	if err != nil {
		return share{}, err
	}
	typ := "0"
	if in.RecipientType == "group" {
		typ = "1"
	} else if in.RecipientType != "user" {
		return share{}, nextcloud.InvalidArgument
	}
	if !pathOK(in.Path) || in.RecipientID == "" || !textOK(in.RecipientID, 512) || !textOK(in.Note, 4096) {
		return share{}, nextcloud.InvalidArgument
	}
	params := url.Values{"path": {in.Path}, "shareType": {typ}, "shareWith": {in.RecipientID}, "permissions": {strconv.Itoa(p)}, "note": {in.Note}, "sendMail": {"false"}}
	var raw rawShare
	if err := request(ctx, s, http.MethodPost, []string{"shares"}, params, &raw); err != nil {
		return share{}, err
	}
	if strconv.Itoa(raw.Type) != typ {
		return share{}, nextcloud.Unavailable
	}
	return normalize(s, raw)
}
func createLink(ctx context.Context, s *nextcloud.Session, in linkInput) (share, error) {
	p, err := permission(in.Permissions, 15)
	if err != nil {
		return share{}, err
	}
	if !pathOK(in.Path) || !textOK(in.Password, 1024) || !textOK(in.Label, 255) || !dateOK(in.ExpireDate) {
		return share{}, nextcloud.InvalidArgument
	}
	params := url.Values{"path": {in.Path}, "shareType": {"3"}, "permissions": {strconv.Itoa(p)}, "sendMail": {"false"}}
	if in.Password != "" {
		params.Set("password", in.Password)
	}
	if in.ExpireDate != "" {
		params.Set("expireDate", in.ExpireDate)
	}
	if in.Label != "" {
		params.Set("label", in.Label)
	}
	var raw rawShare
	if err := request(ctx, s, http.MethodPost, []string{"shares"}, params, &raw); err != nil {
		return share{}, err
	}
	if raw.Type != 3 {
		return share{}, nextcloud.Unavailable
	}
	return normalize(s, raw)
}
func updateShare(ctx context.Context, s *nextcloud.Session, in updateInput) (share, error) {
	if !validID(in.ID) {
		return share{}, nextcloud.InvalidArgument
	}
	params := url.Values{}
	if in.Permissions != nil {
		p, err := permission(in.Permissions, 31)
		if err != nil {
			return share{}, err
		}
		params.Set("permissions", strconv.Itoa(p))
	}
	if in.Password != nil {
		if !textOK(*in.Password, 1024) {
			return share{}, nextcloud.InvalidArgument
		}
		params.Set("password", *in.Password)
	}
	if in.ExpireDate != nil {
		if !dateOK(*in.ExpireDate) {
			return share{}, nextcloud.InvalidArgument
		}
		params.Set("expireDate", *in.ExpireDate)
	}
	if in.Note != nil {
		if !textOK(*in.Note, 4096) {
			return share{}, nextcloud.InvalidArgument
		}
		params.Set("note", *in.Note)
	}
	if in.Label != nil {
		if !textOK(*in.Label, 255) {
			return share{}, nextcloud.InvalidArgument
		}
		params.Set("label", *in.Label)
	}
	if len(params) == 0 {
		return share{}, nextcloud.InvalidArgument
	}
	current, err := getShare(ctx, s, in.reference)
	if err != nil {
		return share{}, err
	}
	if current.Type != 0 && current.Type != 1 && current.Type != 3 {
		return share{}, nextcloud.Unsupported
	}
	if current.Type != 3 && (in.Password != nil || in.ExpireDate != nil || in.Label != nil) {
		return share{}, nextcloud.InvalidArgument
	}
	if current.Type == 3 && in.Permissions != nil && *in.Permissions > 15 {
		return share{}, nextcloud.InvalidArgument
	}
	params.Set("sendMail", "false")
	var raw rawShare
	if err := request(ctx, s, http.MethodPut, []string{"shares", in.ID}, params, &raw); err != nil {
		return share{}, err
	}
	result, err := normalize(s, raw)
	if err != nil {
		return share{}, err
	}
	if result.ID != in.ID || result.Type != current.Type {
		return share{}, nextcloud.Unavailable
	}
	return result, nil
}
func deleteShare(ctx context.Context, s *nextcloud.Session, in reference) (deleteResult, error) {
	if !validID(in.ID) {
		return deleteResult{}, nextcloud.InvalidArgument
	}
	var out json.RawMessage
	if err := request(ctx, s, http.MethodDelete, []string{"shares", in.ID}, nil, &out); err != nil {
		return deleteResult{}, err
	}
	return deleteResult{Deleted: true, ID: in.ID}, nil
}
func searchRecipients(ctx context.Context, s *nextcloud.Session, in recipientInput) (recipientsResult, error) {
	query := strings.TrimSpace(in.Query)
	limit := 20
	if in.Limit != nil {
		limit = *in.Limit
	}
	if query == "" || !textOK(query, 512) || limit < 1 || limit > 100 {
		return recipientsResult{}, nextcloud.InvalidArgument
	}
	type rawRecipient struct {
		Label string `json:"label"`
		Value struct {
			Type int    `json:"shareType"`
			ID   string `json:"shareWith"`
		} `json:"value"`
	}
	var raw struct {
		Users  []rawRecipient `json:"users"`
		Groups []rawRecipient `json:"groups"`
		Exact  struct {
			Users  []rawRecipient `json:"users"`
			Groups []rawRecipient `json:"groups"`
		} `json:"exact"`
	}
	params := url.Values{"search": {query}, "lookup": {"false"}, "shareType[]": {"0", "1"}, "perPage": {strconv.Itoa(limit)}, "itemType": {"file"}, "page": {"1"}}
	response, err := requestResponse(ctx, s, http.MethodGet, []string{"sharees"}, params)
	if err != nil {
		return recipientsResult{}, err
	}
	if err := nextcloud.DecodeOCS(response.Body, &raw); err != nil {
		return recipientsResult{}, err
	}
	items := append(append(append(raw.Exact.Users, raw.Exact.Groups...), raw.Users...), raw.Groups...)
	out := recipientsResult{Items: []recipient{}, Truncated: hasNextLink(response.Header)}
	seen := map[string]bool{}
	for _, r := range items {
		if r.Value.Type != 0 && r.Value.Type != 1 || r.Value.ID == "" || !textOK(r.Value.ID, 512) {
			continue
		}
		kind := "user"
		if r.Value.Type == 1 {
			kind = "group"
		}
		key := kind + ":" + r.Value.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		if len(out.Items) == limit {
			out.Truncated = true
			break
		}
		label := r.Label
		if len(label) > 512 {
			label = r.Value.ID
		}
		out.Items = append(out.Items, recipient{ID: r.Value.ID, Type: kind, Label: label})
	}
	out.Truncated = out.Truncated || len(raw.Users) >= limit || len(raw.Groups) >= limit
	return out, nil
}

// Observe the server's pagination signal without following or returning a URL.
// Nextcloud may cap perPage below the requested limit, so result counts alone
// cannot establish completeness.
func hasNextLink(header http.Header) bool {
	for _, value := range header.Values("Link") {
		for _, link := range strings.Split(value, ",") {
			_, parameters, found := strings.Cut(link, ">")
			if !found {
				continue
			}
			for _, parameter := range strings.Split(parameters, ";") {
				name, value, found := strings.Cut(parameter, "=")
				if !found || !strings.EqualFold(strings.TrimSpace(name), "rel") {
					continue
				}
				for _, relation := range strings.Fields(strings.Trim(strings.TrimSpace(value), `"`)) {
					if relation == "next" {
						return true
					}
				}
			}
		}
	}
	return false
}
