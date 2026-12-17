package mail

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestPublicAttachmentSendRequiresExplicitOwnedAccount(t *testing.T) {
	t.Parallel()
	for name, field := range map[string]string{
		"delegated": `,"isDelegated":true`,
		"missing":   ``,
		"null":      `,"isDelegated":null`,
	} {
		t.Run(name, func(t *testing.T) {
			gets, posts := 0, 0
			session := &nextcloud.Session{UserID: "delegate", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method == http.MethodPost {
					posts++
					t.Fatal("an unsupported attachment send reached the public POST")
				}
				gets++
				if req.Method != http.MethodGet || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/accounts" {
					t.Fatal("file bytes were read before account ownership was established")
				}
				// Another owned account must not qualify this target account.
				return nextcloud.Response{Status: http.StatusOK, Body: []byte(`[{"id":2,"isDelegated":false},{"id":7,"emailAddress":"owner@example.test"` + field + `}]`)}, nil
			}}
			out, err := sendMail(t.Context(), session, sendInput{
				AccountID: 7, From: "owner@example.test", To: []address{{Email: "recipient@example.test"}},
				Subject: "Required attachment", Body: "See attached", Files: []string{"/report.txt"},
			})
			if err != nextcloud.Unsupported || gets != 1 || posts != 0 || out.DeliveryConfirmed {
				t.Fatalf("unsafe delegated/unknown attachment send: %#v err=%v reads=%d writes=%d", out, err, gets, posts)
			}
		})
	}
}

func TestPublicAttachmentSendOwnedAccountPreservesMultipartFile(t *testing.T) {
	t.Parallel()
	var calls []string
	session := &nextcloud.Session{UserID: "owner", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		path := strings.Join(req.Segments, "/")
		calls = append(calls, req.Method+" "+path)
		switch path {
		case "index.php/apps/mail/api/accounts":
			if req.Method != http.MethodGet {
				t.Fatal("account preflight mutated settings")
			}
			return nextcloud.Response{Status: http.StatusOK, Body: []byte(`[{"id":7,"emailAddress":"owner@example.test","isDelegated":false}]`)}, nil
		case "remote.php/dav/files/owner/report.txt":
			if req.Method != http.MethodGet || len(calls) != 2 {
				t.Fatal("file fetched before ownership check")
			}
			return nextcloud.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte("required file contents")}, nil
		case "ocs/v2.php/apps/mail/message/send":
			if req.Method != http.MethodPost || len(calls) != 3 {
				t.Fatal("invalid send ordering or duplicate POST")
			}
			_, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			reader := multipart.NewReader(strings.NewReader(string(req.Body)), params["boundary"])
			fields := map[string]string{}
			for {
				part, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				content, err := io.ReadAll(part)
				if err != nil {
					t.Fatal(err)
				}
				fields[part.FormName()] = string(content)
				if part.FormName() == "attachments[]" && part.FileName() != "report.txt" {
					t.Fatal("file name was lost")
				}
			}
			if fields["attachments[]"] != "required file contents" || fields["accountId"] != "7" || fields["to[0][email]"] != "recipient@example.test" {
				t.Fatalf("owned-account send omitted attachment or routing: %#v", fields)
			}
			return nextcloud.Response{Status: http.StatusOK, Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":""}}`)}, nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, path)
			return nextcloud.Response{}, nil
		}
	}}
	out, err := sendMail(t.Context(), session, sendInput{
		AccountID: 7, From: "owner@example.test", To: []address{{Email: "recipient@example.test"}},
		Subject: "Required attachment", Body: "See attached", Files: []string{"/report.txt"},
	})
	if err != nil || len(calls) != 3 || out.Status != "sent" || !out.DeliveryConfirmed || out.RetryPermitted {
		t.Fatalf("owned send failed: %#v err=%v calls=%v", out, err, calls)
	}
}

func TestPlainDelegatedPublicSendDoesNotRequireOwnershipPreflight(t *testing.T) {
	t.Parallel()
	posts := 0
	session := &nextcloud.Session{UserID: "delegate", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodPost || strings.Join(req.Segments, "/") != "ocs/v2.php/apps/mail/message/send" {
			t.Fatal("a plain delegated send was subjected to attachment-only preflight")
		}
		posts++
		var data struct {
			AccountID int    `json:"accountId"`
			From      string `json:"fromEmail"`
			Body      string `json:"body"`
		}
		if json.Unmarshal(req.Body, &data) != nil || data.AccountID != 7 || data.From != "owner@example.test" || data.Body != "No attachments" {
			t.Fatal("plain delegated send changed sender or content")
		}
		return nextcloud.Response{Status: http.StatusOK, Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":""}}`)}, nil
	}}
	out, err := sendMail(t.Context(), session, sendInput{
		AccountID: 7, From: "owner@example.test", To: []address{{Email: "recipient@example.test"}},
		Subject: "Plain delegated send", Body: "No attachments",
	})
	if err != nil || posts != 1 || out.Status != "sent" || !out.DeliveryConfirmed {
		t.Fatalf("plain delegated send changed: %#v %v", out, err)
	}
}

func TestPublicSendRecoveryDoesNotPromiseDelegatedOutboxVisibility(t *testing.T) {
	t.Parallel()
	for _, fixture := range []struct {
		status int
		body   string
	}{
		{http.StatusBadGateway, `not a reliable response`},
		{http.StatusInternalServerError, `{"ocs":{"meta":{"status":"failure","statuscode":500},"data":"SMTP error: could not send message. Message sending will be retried. Please check the logs."}}`},
		{http.StatusForbidden, `{"ocs":{"meta":{"status":"failure","statuscode":403},"data":"Configuration error: Cannot send message without sent mailbox."}}`},
	} {
		out := classifySend(nextcloud.Response{Status: fixture.status, Body: []byte(fixture.body)})
		if out.RetryPermitted || !strings.Contains(out.Notice, "account owner's Outbox") || !strings.Contains(out.Notice, "mail_list_outbox does not include delegated accounts") || !strings.Contains(out.Notice, "Do not resend") {
			t.Fatalf("misleading recovery guidance: %#v", out)
		}
	}
}
