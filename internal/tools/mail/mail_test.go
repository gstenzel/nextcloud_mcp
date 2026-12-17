package mail

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

func TestMailReadFixtureContracts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, path, body, public string
		query                    map[string]string
	}{
		{
			name: "mail_list_accounts", path: "accounts", body: `[{"id":7,"emailAddress":"fake@example.test","imapPassword":"test-filter"}]`,
			public: `"account_id":7`,
		},
		{
			name: "mail_list_mailboxes", path: "mailboxes", query: map[string]string{"accountId": "7"},
			body:   `{"mailboxes":[{"id":"string-folder-id","databaseId":9,"name":"Inbox","accountId":7}]}`,
			public: `"mailbox_id":9`,
		},
		{
			name: "mail_list_messages", path: "messages", query: map[string]string{
				"mailboxId": "9", "limit": "1", "cursor": "1770000001", "filter": "is:unread", "view": "singleton",
			},
			body:   `[{"databaseId":41,"uid":100,"dateInt":1770000000,"mailboxId":9,"subject":"Subject","from":[],"flags":{"seen":false}}]`,
			public: `"next_cursor":1770000000`,
		},
		{
			name: "mail_get_message", path: "messages/41/body",
			body:   `{"databaseId":41,"mailboxId":9,"body":"<p>Text <a href='https://invalid.test'>link</a><script>test-filter</script></p>","attachments":[{"id":"2.1","fileName":"fixture.txt","mime":"text/plain","size":3}]}`,
			public: `"body_text":"Text link"`,
		},
		{
			name: "mail_get_thread", path: "messages/41/thread", body: `[{"databaseId":41,"mailboxId":9,"previewText":"Snippet"}]`,
			public: `"snippet":"Snippet"`,
		},
		{
			name: "mail_download_attachment", path: "messages/41/attachment/2.1", body: "abc",
			public: `"bytes_base64":"YWJj"`,
		},
	}
	input := map[string]string{
		"mail_list_accounts": "{}", "mail_list_mailboxes": `{"account_id":7}`,
		"mail_list_messages": `{"mailbox_id":9,"limit":1,"cursor":1770000001,"filter":"is:unread","view":"singleton"}`,
		"mail_get_message":   `{"message_id":41}`, "mail_get_thread": `{"message_id":41}`,
		"mail_download_attachment": `{"message_id":41,"attachment_id":"2.1"}`,
	}
	defs := Definitions()
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			idx := slices.IndexFunc(defs, func(def tool.Definition) bool { return def.Name == testCase.name })
			if idx < 0 {
				t.Fatal("tool unavailable")
			}
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if testCase.name == "mail_download_attachment" &&
					strings.Join(req.Segments, "/") == "index.php/apps/mail/api/messages/41/body" {
					return nextcloud.Response{Status: http.StatusOK, Body: []byte(
						`{"databaseId":41,"mailboxId":9,"body":"","attachments":[{"id":"2.1","size":3}]}`,
					)}, nil
				}
				if req.Method != http.MethodGet || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/"+testCase.path {
					t.Fatalf("unexpected route %s %v", req.Method, req.Segments)
				}
				for key, value := range testCase.query {
					if req.Query.Get(key) != value {
						t.Fatalf("wrong query %v", req.Query)
					}
				}
				return nextcloud.Response{
					Status: http.StatusOK, Body: []byte(testCase.body),
					Header: http.Header{"Content-Disposition": {`attachment; filename="fixture.txt"`}, "Content-Type": {"text/plain"}},
				}, nil
			}}
			out, err := defs[idx].Handle(t.Context(), s, json.RawMessage(input[testCase.name]))
			encoded, encodeErr := json.Marshal(out)
			if err != nil || encodeErr != nil || !strings.Contains(string(encoded), testCase.public) ||
				strings.Contains(string(encoded), "test-filter") || strings.Contains(string(encoded), "https://invalid.test") {
				t.Fatalf("unexpected mail result %s, %v, %v", encoded, err, encodeErr)
			}
		})
	}
}

func TestPlainDraftUsesResolvableIMAPContract(t *testing.T) {
	t.Parallel()
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodPost || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/accounts/7/draft" {
			t.Fatalf("unexpected draft route: %s %v", req.Method, req.Segments)
		}
		var payload map[string]any
		if err := json.Unmarshal(req.Body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["body"] != "fixture" || payload["isHtml"] != false || payload["to"] != "<fixture@example.test>" {
			t.Fatalf("unexpected draft payload: %v", payload)
		}
		for _, prohibited := range []string{"sendAt", "attachments", "requestMdn"} {
			if _, found := payload[prohibited]; found {
				t.Fatalf("unexpected field %s", prohibited)
			}
		}
		return nextcloud.Response{Status: http.StatusOK, Body: []byte(
			`{"id":12}`,
		)}, nil
	}}
	out, err := createDraft(t.Context(), s, draftInput{
		AccountID: 7, To: []address{{Email: "fixture@example.test"}}, Subject: "Example", Body: "fixture",
	})
	if err != nil || out.Ref.ID != 12 || out.Ref.Kind != "imap" || out.State != "draft" {
		t.Fatalf("draft fixture: %v, %v", out, err)
	}
}

func TestAttachmentMustBeDeclaredAndBounded(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		id   string
		want nextcloud.Error
	}{
		{id: "1", want: nextcloud.NotFound},
		{id: "2", want: nextcloud.SizeLimit},
	} {
		s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
			if !strings.HasSuffix(strings.Join(req.Segments, "/"), "/41/body") {
				t.Fatalf("unexpected attachment request: %v", req.Segments)
			}
			return nextcloud.Response{Status: http.StatusOK, Body: []byte(
				`{"databaseId":41,"mailboxId":9,"body":"","attachments":[{"id":"2","size":70000}]}`,
			)}, nil
		}}
		if _, err := downloadAttachment(t.Context(), s, attachmentInput{MessageID: 41, ID: testCase.id}); err != testCase.want {
			t.Fatalf("attachment %s: got %v, want %v", testCase.id, err, testCase.want)
		}
	}
}
