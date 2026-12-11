package mail

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const maxList = 100

type list[T any] struct {
	Items      []T   `json:"items"`
	NextCursor int64 `json:"next_cursor,omitempty"`
	Truncated  bool  `json:"truncated"`
}

type account struct {
	ID      int    `json:"account_id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

type mailbox struct {
	ID          int      `json:"mailbox_id"`
	AccountID   int      `json:"account_id"`
	Name        string   `json:"name"`
	SpecialUse  []string `json:"special_use,omitempty"`
	UnreadCount *int     `json:"unread_count,omitempty"`
}

type address struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

type message struct {
	ID             int             `json:"message_id"`
	MailboxID      int             `json:"mailbox_id"`
	Subject        string          `json:"subject"`
	From           []address       `json:"from"`
	To             []address       `json:"to,omitempty"`
	ReceivedAt     string          `json:"received_at,omitempty"`
	Snippet        string          `json:"snippet,omitempty"`
	Flags          map[string]bool `json:"flags,omitempty"`
	Tags           []string        `json:"tags,omitempty"`
	HasAttachments bool            `json:"has_attachments"`
}

type accountInput struct {
	ID int `json:"account_id" jsonschema:"Mail account database ID from mail_list_accounts"`
}

type listInput struct {
	MailboxID int    `json:"mailbox_id" jsonschema:"Mailbox database ID from mail_list_mailboxes"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Number of results (default 20, maximum 100)"`
	Cursor    int64  `json:"cursor,omitempty" jsonschema:"Unix-seconds cursor returned by the previous page"`
	Filter    string `json:"filter,omitempty" jsonschema:"Nextcloud Mail search filter"`
	View      string `json:"view,omitempty" jsonschema:"singleton or threaded"`
}

type messageInput struct {
	ID       int `json:"message_id" jsonschema:"Message database ID from mail_list_messages"`
	MaxChars int `json:"max_chars,omitempty" jsonschema:"Maximum body characters (default 8000, maximum 20000)"`
}

type threadInput struct {
	ID       int `json:"message_id" jsonschema:"Message database ID within the thread"`
	Limit    int `json:"limit,omitempty" jsonschema:"Number of messages (default 20, maximum 100)"`
	MaxChars int `json:"max_chars,omitempty" jsonschema:"Maximum combined snippet characters (default 8000, maximum 20000)"`
}

type apiAddress struct {
	Email string `json:"email"`
	Label string `json:"label"`
}

type messageResponse struct {
	DatabaseID int             `json:"databaseId"`
	MailboxID  int             `json:"mailboxId"`
	Subject    string          `json:"subject"`
	Date       int64           `json:"dateInt"`
	MessageID  string          `json:"messageId"`
	From       []apiAddress    `json:"from"`
	To         []apiAddress    `json:"to"`
	Flags      map[string]bool `json:"flags"`
	Tags       json.RawMessage `json:"tags"`
	Preview    string          `json:"previewText"`
}

func Definitions() []tool.Definition {
	return []tool.Definition{
		tool.New(read("mail_list_accounts", "List mail accounts and their display addresses."), listAccounts),
		tool.New(read("mail_list_mailboxes", "List mailboxes for a mail account. Use mailbox_id for message queries."), listMailboxes),
		tool.New(read("mail_list_messages", "List recent messages in a mailbox. Pagination uses timestamps. Nextcloud may synchronize its mail cache."), listMessages),
		tool.New(read("mail_get_message", "Read a mail body as text and list attachment IDs. Nextcloud may cache the body."), getMessage),
		tool.New(read("mail_get_thread", "List messages and available snippets in a thread without fetching each body."), getThread),
		tool.New(read("mail_download_attachment", "Download one small attachment as base64 from the specified message."), downloadAttachment),
		tool.New(tool.Definition{
			Name: "mail_create_draft", App: "Mail",
			Description:            "Create a plain text draft for manual sending in Nextcloud Mail.",
			NeedsWriteVerification: true,
		}, createDraft),
	}
}

func read(name, description string) tool.Definition {
	return tool.Definition{Name: name, App: "Mail", Description: description, ReadOnly: true}
}

func getJSON(ctx context.Context, s *nextcloud.Session, query url.Values, out any, path ...string) error {
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: http.MethodGet, Segments: mailPath(path...),
		Query: query, Expected: []int{http.StatusOK},
		Header: http.Header{"Accept": {"application/json"}},
	})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return nextcloud.Unavailable
	}
	return nil
}

func mailPath(path ...string) []string {
	return append([]string{"index.php", "apps", "mail", "api"}, path...)
}

func listAccounts(ctx context.Context, s *nextcloud.Session, _ struct{}) (list[account], error) {
	out := list[account]{Items: []account{}}
	var rows []struct {
		ID    int    `json:"id"`
		Name  string `json:"name"`
		Email string `json:"emailAddress"`
	}
	if err := getJSON(ctx, s, nil, &rows, "accounts"); err != nil {
		return out, err
	}
	if rows == nil {
		return out, nextcloud.Unavailable
	}
	for _, row := range rows[:min(len(rows), maxList)] {
		if row.ID <= 0 || row.Email == "" {
			return out, nextcloud.Unavailable
		}
		out.Items = append(out.Items, account{
			ID: row.ID, Name: clip(row.Name, 256), Address: clip(row.Email, 320),
		})
	}
	out.Truncated = len(rows) > maxList
	return out, nil
}

func listMailboxes(ctx context.Context, s *nextcloud.Session, input accountInput) (list[mailbox], error) {
	out := list[mailbox]{Items: []mailbox{}}
	if input.ID <= 0 {
		return out, nextcloud.InvalidArgument
	}
	var result struct {
		Mailboxes []struct {
			DatabaseID int      `json:"databaseId"`
			AccountID  int      `json:"accountId"`
			Name       string   `json:"name"`
			SpecialUse []string `json:"specialUse"`
			Unread     *int     `json:"unread"`
		} `json:"mailboxes"`
	}
	query := url.Values{"accountId": {strconv.Itoa(input.ID)}}
	if err := getJSON(ctx, s, query, &result, "mailboxes"); err != nil {
		return out, err
	}
	if result.Mailboxes == nil {
		return out, nextcloud.Unavailable
	}
	for _, row := range result.Mailboxes[:min(len(result.Mailboxes), maxList)] {
		if row.DatabaseID <= 0 || (row.AccountID != 0 && row.AccountID != input.ID) {
			return out, nextcloud.Unavailable
		}
		out.Items = append(out.Items, mailbox{
			ID: row.DatabaseID, AccountID: input.ID, Name: clip(row.Name, 512), UnreadCount: row.Unread,
			SpecialUse: row.SpecialUse[:min(len(row.SpecialUse), 16)],
		})
	}
	out.Truncated = len(result.Mailboxes) > maxList
	return out, nil
}

func listMessages(ctx context.Context, s *nextcloud.Session, input listInput) (list[message], error) {
	out := list[message]{Items: []message{}}
	if input.MailboxID <= 0 || input.Limit < 0 || input.Limit > maxList || input.Cursor < 0 ||
		len(input.Filter) > 512 || (input.View != "" && input.View != "singleton" && input.View != "threaded") {
		return out, nextcloud.InvalidArgument
	}
	limit := limitOrDefault(input.Limit, 20)
	query := url.Values{"mailboxId": {strconv.Itoa(input.MailboxID)}, "limit": {strconv.Itoa(limit)}}
	if input.Cursor > 0 {
		query.Set("cursor", strconv.FormatInt(input.Cursor, 10))
	}
	if input.Filter != "" {
		query.Set("filter", input.Filter)
	}
	if input.View != "" {
		query.Set("view", input.View)
	}
	var rows []messageResponse
	if err := getJSON(ctx, s, query, &rows, "messages"); err != nil {
		return out, err
	}
	if rows == nil {
		return out, nextcloud.Unavailable
	}
	for _, row := range rows[:min(len(rows), limit)] {
		if row.DatabaseID <= 0 || row.MailboxID != input.MailboxID {
			return out, nextcloud.Unavailable
		}
		out.Items = append(out.Items, row.public())
	}
	if len(out.Items) == limit {
		out.NextCursor = max(0, rows[limit-1].Date)
	}
	out.Truncated = len(rows) > limit
	return out, nil
}

func getThread(ctx context.Context, s *nextcloud.Session, input threadInput) (list[message], error) {
	out := list[message]{Items: []message{}}
	if input.ID <= 0 || input.Limit < 0 || input.Limit > maxList || !validChars(input.MaxChars) {
		return out, nextcloud.InvalidArgument
	}
	var rows []messageResponse
	if err := getJSON(ctx, s, nil, &rows, "messages", strconv.Itoa(input.ID), "thread"); err != nil {
		return out, err
	}
	if rows == nil {
		return out, nextcloud.Unavailable
	}
	limit := limitOrDefault(input.Limit, 20)
	remaining := limitOrDefault(input.MaxChars, 8000)
	out.Truncated = len(rows) > limit
	for _, row := range rows[:min(len(rows), limit)] {
		if row.DatabaseID <= 0 || row.MailboxID <= 0 {
			return out, nextcloud.Unavailable
		}
		item := row.public()
		clipped := clip(item.Snippet, remaining)
		out.Truncated = out.Truncated || clipped != item.Snippet
		item.Snippet = clipped
		remaining -= len([]rune(clipped))
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (row messageResponse) public() message {
	result := message{
		ID: row.DatabaseID, MailboxID: row.MailboxID,
		Subject: clip(row.Subject, 1024), Snippet: clip(row.Preview, 500),
		From: addresses(row.From), To: addresses(row.To),
		Flags: map[string]bool{}, HasAttachments: row.Flags["hasAttachments"],
	}
	if row.Date > 0 && row.Date < 253402300800 {
		result.ReceivedAt = time.Unix(row.Date, 0).UTC().Format(time.RFC3339)
	}
	for _, flag := range []string{"seen", "flagged", "answered", "draft", "important"} {
		if value, ok := row.Flags[flag]; ok {
			result.Flags[flag] = value
		}
	}
	var tags map[string]json.RawMessage
	if json.Unmarshal(row.Tags, &tags) == nil {
		for label := range tags {
			if len(label) <= 128 {
				result.Tags = append(result.Tags, label)
			}
		}
		sort.Strings(result.Tags)
		result.Tags = result.Tags[:min(len(result.Tags), 50)]
	}
	return result
}

func addresses(rows []apiAddress) []address {
	result := []address{}
	for _, raw := range rows[:min(len(rows), 20)] {
		if raw.Email != "" {
			result = append(result, address{Email: clip(raw.Email, 320), Name: clip(raw.Label, 128)})
		}
	}
	return result
}

func limitOrDefault(value, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

func clip(value string, length int) string {
	for i := range value {
		if length == 0 {
			return value[:i]
		}
		length--
	}
	return value
}

func validChars(n int) bool { return n >= 0 && n <= 20000 }

func mailID(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) != nil {
		var n int
		if json.Unmarshal(raw, &n) != nil || n <= 0 {
			return ""
		}
		id = strconv.Itoa(n)
	}
	if len(id) > 64 || !nextcloud.SegmentOK(id) || strings.ContainsAny(id, "?#") {
		return ""
	}
	return id
}

func formatMessageID(id string) string {
	if len(id) > 998 || strings.ContainsAny(id, "\r\n\x00") || !strings.Contains(id, "@") {
		return ""
	}
	return id
}
