package mail

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

// These are synthetic contract fixtures from nextcloud/mail v5.13.6, not
// recordings of user mail. Controller routes, JSON envelopes and MIME cases
// are documented in docs/mail-api.md.
const plainDraftSource = "From: Owner <owner@example.test>\r\nTo: Recipient <recipient@example.test>\r\nCc: Copy <copy@example.test>\r\nBcc: Hidden <hidden@example.test>\r\nSubject: Original subject\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nOriginal body\r\n-- \r\nKeep this signature\r\n"

const complexDraftSource = "From: Owner <owner@example.test>\r\nTo: Recipient <recipient@example.test>\r\nSubject: Complex draft\r\nIn-Reply-To: <parent@example.test>\r\nReferences: <parent@example.test>\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n" +
	"--outer\r\nContent-Type: multipart/alternative; boundary=alternative\r\n\r\n" +
	"--alternative\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nOriginal =C3=A4 body\r\n--=20\r\nKeep signature\r\n" +
	"--alternative\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Original &amp; HTML</p><img src=\"cid:logo\">\r\n--alternative--\r\n" +
	"--outer\r\nContent-Type: image/png\r\nContent-ID: <logo>\r\nContent-Disposition: inline; filename=logo.png\r\nContent-Transfer-Encoding: base64\r\n\r\nYWJj\r\n" +
	"--outer\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=report.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nZGVm\r\n--outer--\r\n"

func responseJSON(t *testing.T, status int, value any) nextcloud.Response {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return nextcloud.Response{Status: status, Body: body}
}

func localResponse(t *testing.T, status int, row localMessage) nextcloud.Response {
	t.Helper()
	return responseJSON(t, status, struct {
		Status string       `json:"status"`
		Data   localMessage `json:"data"`
	}{"success", row})
}

func rowFromPayload(t *testing.T, req nextcloud.Request, id, kind int) localMessage {
	t.Helper()
	var p composePayload
	if err := json.Unmarshal(req.Body, &p); err != nil {
		t.Fatal(err)
	}
	row := localMessage{ID: id, Type: kind, AccountID: p.AccountID, Subject: p.Subject,
		BodyPlain: p.BodyPlain, BodyHTML: p.BodyHTML, EditorBody: p.EditorBody, IsHTML: p.IsHTML,
		To: p.To, Cc: p.Cc, Bcc: p.Bcc, InReplyTo: p.InReplyTo, SendAt: p.SendAt, AliasID: p.AliasID,
		Certificate: p.Certificate, Sign: p.Sign, Encrypt: p.Encrypt, PGPMIME: p.PGPMIME, RequestMDN: p.RequestMDN, AIGenerated: p.AIGenerated,
		Attachments: []localAttachment{}}
	for i, a := range p.Attachments {
		id := 500 + i
		if a.Type == "local" {
			id = int(a.ID.(float64))
		}
		row.Attachments = append(row.Attachments, localAttachment{ID: id, Name: "fixture.bin", MIME: "application/octet-stream"})
	}
	return row
}

func draftReads(t *testing.T, req nextcloud.Request, raw string) (nextcloud.Response, bool) {
	t.Helper()
	if req.Method != http.MethodGet {
		return nextcloud.Response{}, false
	}
	path := strings.Join(req.Segments, "/")
	switch path {
	case "index.php/apps/mail/api/accounts":
		return nextcloud.Response{Status: 200, Body: []byte(`[{"id":7,"emailAddress":"owner@example.test","draftsMailboxId":9,"trashMailboxId":10,"archiveMailboxId":11}]`)}, true
	case "index.php/apps/mail/api/messages/41":
		return nextcloud.Response{Status: 200, Body: []byte(`{"databaseId":41,"uid":88,"mailboxId":9,"subject":"Original subject","messageId":"<source@example.test>","flags":{"draft":true}}`)}, true
	case "index.php/apps/mail/api/messages/41/body":
		attachments, inline := `[]`, `[]`
		if raw == complexDraftSource {
			attachments = `[{"id":"3","fileName":"report.pdf","mime":"application/pdf","size":3}]`
			inline = `[{"id":"2","fileName":"logo.png","mime":"image/png","size":3}]`
		}
		return nextcloud.Response{Status: 200, Body: []byte(`{"databaseId":41,"uid":88,"mailboxId":9,"accountId":7,"body":"RENDERED AND TRUNCATED PREVIEW MUST NEVER BE WRITTEN","attachments":` + attachments + `,"inlineAttachments":` + inline + `}`)}, true
	case "index.php/apps/mail/api/messages/41/source":
		return responseJSON(t, 200, map[string]string{"source": raw}), true
	}
	return nextcloud.Response{}, false
}

func replacementDraftReads(t *testing.T, req nextcloud.Request, source string) (nextcloud.Response, bool) {
	t.Helper()
	if req.Method != http.MethodGet {
		return nextcloud.Response{}, false
	}
	switch strings.Join(req.Segments, "/") {
	case "index.php/apps/mail/api/messages/42":
		return nextcloud.Response{Status: 200, Body: []byte(`{"databaseId":42,"uid":89,"mailboxId":9,"messageId":"<replacement@example.test>","flags":{"draft":true}}`)}, true
	case "index.php/apps/mail/api/messages/42/body":
		return nextcloud.Response{Status: 200, Body: []byte(`{"databaseId":42,"uid":89,"mailboxId":9,"accountId":7,"body":"RENDERED PREVIEW IS NOT VERIFICATION","attachments":[],"inlineAttachments":[]}`)}, true
	case "index.php/apps/mail/api/messages/42/source":
		return responseJSON(t, 200, map[string]string{"source": source}), true
	default:
		return nextcloud.Response{}, false
	}
}

func TestIMAPUpdateCreatesVerifiesAndMovesOnlyOriginal(t *testing.T) {
	t.Parallel()
	writes := 0
	verifiedReads := 0
	subject := "New subject"
	replacementSource := strings.Replace(plainDraftSource, "Subject: Original subject", "Subject: "+subject, 1)
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if resp, ok := draftReads(t, req, plainDraftSource); ok {
			return resp, nil
		}
		if resp, ok := replacementDraftReads(t, req, replacementSource); ok {
			if writes != 1 {
				t.Fatal("replacement verified before create or after retiring original")
			}
			verifiedReads++
			return resp, nil
		}
		writes++
		path := strings.Join(req.Segments, "/")
		if req.Method != http.MethodPost {
			t.Fatalf("wrong replacement route: %s %v", req.Method, req.Segments)
		}
		if path == "index.php/apps/mail/api/messages/41/move" {
			if writes != 2 || verifiedReads != 3 || string(req.Body) != `{"destFolderId":10}` {
				t.Fatal("retired wrong message or before independent verification")
			}
			return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
		}
		if path != "index.php/apps/mail/api/accounts/7/draft" {
			t.Fatalf("unexpected replacement request: %s", path)
		}
		var data map[string]any
		if json.Unmarshal(req.Body, &data) != nil {
			t.Fatal("invalid JSON")
		}
		if value, exists := data["draftId"]; !exists || value != nil {
			t.Fatalf("legacy replacement would expunge Drafts: %#v", data)
		}
		if data["body"] != "Original body\r\n-- \r\nKeep this signature\r\n" || data["bcc"] != `"Hidden" <hidden@example.test>` || data["subject"] != subject {
			t.Fatalf("lossy new draft composition: %#v", data)
		}
		return nextcloud.Response{Status: 200, Body: []byte(`{"id":42}`)}, nil
	}}
	out, err := updateDraft(t.Context(), s, updateDraftInput{Ref: draftRef{Kind: "imap", ID: 41, AccountID: 7}, Changes: &draftChanges{Subject: &subject}})
	if err != nil || writes != 2 || out.Ref == nil || out.Ref.ID != 42 || out.Ref.Kind != "imap" || out.PreviousRef.ID != 41 || out.State != "draft" || out.OriginalState != "retired" {
		t.Fatalf("unexpected result %#v %v", out, err)
	}
}

func TestComplexDraftCopiesAttachmentsBeforeRetiringOriginal(t *testing.T) {
	t.Parallel()
	for _, missingAttachment := range []bool{false, true} {
		t.Run(strconv.FormatBool(missingAttachment), func(t *testing.T) {
			var writes []string
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if resp, ok := draftReads(t, req, complexDraftSource); ok {
					return resp, nil
				}
				path := strings.Join(req.Segments, "/")
				writes = append(writes, req.Method+" "+path)
				switch path {
				case "index.php/apps/mail/api/drafts":
					var p composePayload
					if json.Unmarshal(req.Body, &p) != nil {
						t.Fatal("invalid payload")
					}
					if p.BodyPlain == nil || !strings.Contains(*p.BodyPlain, "Original ä body\r\n-- \r\nKeep signature") || p.BodyHTML == nil || !strings.Contains(*p.BodyHTML, `src="cid:logo"`) || p.InReplyTo == nil || *p.InReplyTo != "<parent@example.test>" {
						t.Fatalf("bodies or thread headers changed: %#v", p)
					}
					if len(p.Attachments) != 2 || p.Attachments[0].ID != "3" || p.Attachments[0].MailboxID != 9 || p.Attachments[0].UID != 88 || p.Attachments[1].Type != "message-attachment-inline" {
						t.Fatalf("bad attachment refs: %#v", p.Attachments)
					}
					var fields map[string]json.RawMessage
					_ = json.Unmarshal(req.Body, &fields)
					if _, present := fields["draftId"]; present {
						t.Fatal("would invoke the folder-wide expunge listener after saving the local copy")
					}
					row := rowFromPayload(t, req, 70, 1)
					if missingAttachment {
						row.Attachments = row.Attachments[:1]
					}
					return localResponse(t, 201, row), nil
				case "index.php/apps/mail/api/messages/41/move":
					if req.Method != http.MethodPost || len(writes) != 2 || string(req.Body) != `{"destFolderId":10}` {
						t.Fatal("retired source before verified copy")
					}
					return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
				default:
					t.Fatalf("unexpected request %s", path)
				}
				return nextcloud.Response{}, nil
			}}
			subject := "Updated complex draft"
			out, err := updateDraft(t.Context(), s, updateDraftInput{Ref: draftRef{Kind: "imap", ID: 41, AccountID: 7}, Changes: &draftChanges{Subject: &subject}})
			if err != nil || out.Ref == nil || out.Ref.Kind != "local" || out.Ref.ID != 70 {
				t.Fatalf("unexpected result %#v %v", out, err)
			}
			if missingAttachment && (out.State != "partial" || out.OriginalState != "retained" || len(writes) != 1) {
				t.Fatalf("silently lost attachment: %#v %v", out, writes)
			}
			if !missingAttachment && (out.State != "draft" || out.OriginalState != "retired" || len(writes) != 2) {
				t.Fatalf("incomplete replacement: %#v %v", out, writes)
			}
		})
	}
}

func TestDraftMIMERejectsLossyCases(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"encrypted":       strings.Replace(plainDraftSource, "text/plain; charset=utf-8", "application/pkcs7-mime", 1),
		"signed":          strings.Replace(complexDraftSource, "multipart/mixed", "multipart/signed", 1),
		"unknown charset": strings.Replace(plainDraftSource, "utf-8", "windows-1252", 1),
		"alias":           strings.Replace(plainDraftSource, "owner@example.test", "alias@example.test", 1),
		"thread chain":    strings.Replace(complexDraftSource, "References: <parent@example.test>", "References: <older@example.test> <parent@example.test>", 1),
		"read receipt":    strings.Replace(plainDraftSource, "Subject:", "Disposition-Notification-To: owner@example.test\r\nSubject:", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseDraftMIME(raw, "owner@example.test"); err != nextcloud.Unsupported {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestLocalDraftReadAndPatchNeverInventRoutes(t *testing.T) {
	t.Parallel()
	s := &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		t.Fatal("invented a local draft GET")
		return nextcloud.Response{}, nil
	}}
	ref := draftRef{Kind: "local", ID: 70, AccountID: 7}
	if _, err := getDraft(t.Context(), s, draftRefInput{Ref: ref}); err != nextcloud.Unsupported {
		t.Fatal(err)
	}
	subject := "change"
	if _, err := updateDraft(t.Context(), s, updateDraftInput{Ref: ref, Changes: &draftChanges{Subject: &subject}}); err != nextcloud.Unsupported {
		t.Fatal(err)
	}
}

func TestLocalReplacementKeepsAllRecipientsAndReferences(t *testing.T) {
	t.Parallel()
	content := draftContent{Subject: "Complete replacement", Body: draftBody{Text: "unchanged"}, InReplyTo: "<parent@example.test>",
		Attachments: []draftAttachment{{Kind: "local", ID: "501"}}, To: []address{}, Cc: []address{}, Bcc: []address{}}
	for i := 0; i < 25; i++ {
		content.To = append(content.To, address{Email: "recipient" + strconv.Itoa(i) + "@example.test"})
	}
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodPut || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/drafts/70" {
			t.Fatal("wrong local replacement route")
		}
		row := rowFromPayload(t, req, 70, 1)
		if len(row.To) != 25 || len(row.Attachments) != 1 || row.Attachments[0].ID != 501 || row.InReplyTo == nil {
			t.Fatal("incomplete replacement")
		}
		return localResponse(t, 202, row), nil
	}}
	out, err := updateDraft(t.Context(), s, updateDraftInput{Ref: draftRef{Kind: "local", ID: 70, AccountID: 7}, Replacement: &content})
	if err != nil || out.State != "draft" || len(out.Content.To) != 25 {
		t.Fatalf("truncated local snapshot: %#v %v", out, err)
	}
	content.Security.Encrypt = true
	if _, err := updateDraft(t.Context(), s, updateDraftInput{Ref: draftRef{Kind: "local", ID: 70, AccountID: 7}, Replacement: &content}); err != nextcloud.Unsupported {
		t.Fatal("encrypted replacement was silently weakened")
	}
}

func TestDraftSendPreservesReferenceAcrossLostConversionResponse(t *testing.T) {
	t.Parallel()
	for _, recoverable := range []bool{false, true} {
		t.Run(strconv.FormatBool(recoverable), func(t *testing.T) {
			posts, gets := 0, 0
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				path := strings.Join(req.Segments, "/")
				if req.Method == http.MethodPost {
					posts++
					if path != "index.php/apps/mail/api/outbox/from-draft/70" {
						t.Fatal("wrong local ID namespace")
					}
					return nextcloud.Response{}, nextcloud.Unavailable
				}
				gets++
				if req.Method != http.MethodGet || path != "index.php/apps/mail/api/outbox/70" {
					t.Fatal("retried a send")
				}
				if !recoverable {
					return nextcloud.Response{}, nextcloud.NotFound
				}
				sendAt := time.Now().Unix()
				return localResponse(t, 200, localMessage{ID: 70, AccountID: 7, Type: 0, SendAt: &sendAt}), nil
			}}
			out, err := sendDraft(t.Context(), s, sendDraftInput{Ref: draftRef{Kind: "local", ID: 70, AccountID: 7}})
			if err != nil || posts != 1 || gets != 1 || out.Outbox == nil || out.Outbox.ID != 70 || out.DeliveryConfirmed || out.RetryPermitted {
				t.Fatalf("unsafe recovery: %#v %v", out, err)
			}
			if recoverable && out.Status != "queued" || !recoverable && out.Status != "unknown" {
				t.Fatalf("wrong outcome %#v", out)
			}
		})
	}
}

func TestIMAPEnqueuePartialOutcomesRetainOutboxID(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"none", "attachment", "retire", "schedule"} {
		t.Run(failure, func(t *testing.T) {
			var writes []string
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if resp, ok := draftReads(t, req, complexDraftSource); ok {
					return resp, nil
				}
				path := strings.Join(req.Segments, "/")
				writes = append(writes, req.Method+" "+path)
				switch path {
				case "index.php/apps/mail/api/outbox":
					if req.Method != http.MethodPost {
						t.Fatal("not a prepare request")
					}
					row := rowFromPayload(t, req, 90, 0)
					if row.SendAt != nil || len(row.Attachments) != 2 {
						t.Fatal("copy was not paused or lost attachments")
					}
					if failure == "attachment" {
						row.Attachments = row.Attachments[:1]
					}
					return localResponse(t, 201, row), nil
				case "index.php/apps/mail/api/messages/41/move":
					if req.Method != http.MethodPost || len(writes) != 2 || string(req.Body) != `{"destFolderId":10}` {
						t.Fatal("wrong transition ordering")
					}
					if failure == "retire" {
						return nextcloud.Response{}, nextcloud.Unavailable
					}
					return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
				case "index.php/apps/mail/api/outbox/90":
					if req.Method != http.MethodPut || len(writes) != 3 {
						t.Fatal("duplicate send or premature scheduling")
					}
					if failure == "schedule" {
						return nextcloud.Response{}, nextcloud.Unavailable
					}
					row := rowFromPayload(t, req, 90, 0)
					if row.SendAt == nil || row.Attachments[0].ID != 500 || row.Attachments[1].ID != 501 {
						t.Fatal("lost prepared local attachment IDs")
					}
					return localResponse(t, 202, row), nil
				default:
					t.Fatalf("unexpected send request %s", path)
				}
				return nextcloud.Response{}, nil
			}}
			out, err := sendDraft(t.Context(), s, sendDraftInput{Ref: draftRef{Kind: "imap", ID: 41, AccountID: 7}})
			if err != nil || out.Outbox == nil || out.Outbox.ID != 90 || out.RetryPermitted || out.DeliveryConfirmed {
				t.Fatalf("lost recovery reference %#v %v", out, err)
			}
			switch failure {
			case "none":
				if out.Status != "queued" || out.OriginalState != "retired" || len(writes) != 3 {
					t.Fatal(out)
				}
			case "attachment":
				if out.Status != "unknown" || out.OriginalState != "retained" || len(writes) != 1 {
					t.Fatal(out)
				}
			case "retire":
				if out.Status != "prepared" || out.OriginalState != "unknown" || len(writes) != 2 {
					t.Fatal(out)
				}
			case "schedule":
				if out.Status != "unknown" || out.OriginalState != "retired" || len(writes) != 3 {
					t.Fatal(out)
				}
			}
		})
	}
}

func TestPublicSendOutcomeClassifier(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		status     int
		text, want string
		sent, copy bool
	}{
		{200, "", "sent", true, false},
		{202, "Email was sent but could not be copied to sent mailbox. Copying will be retried. Please check the logs.", "sent", true, true},
		{500, "SMTP error: could not send message. Message sending will be retried. Please check the logs.", "retrying", false, false},
		{403, "Configuration error: Cannot send message without sent mailbox.", "retrying", false, false},
		{500, "Fatal SMTP error: could not send message, and no resending is possible. Please check the mail server logs.", "unknown", false, false},
		{400, "Processing error: could not send message. Please check the logs", "unknown", false, false},
		{404, "Account not found.", "failed", false, false},
		{200, "Unexpected proxy content", "unknown", false, false},
	} {
		t.Run(test.want+strconv.Itoa(test.status), func(t *testing.T) {
			resp := responseJSON(t, test.status, map[string]any{"ocs": map[string]any{"meta": map[string]any{"status": "ok", "statuscode": test.status}, "data": test.text}})
			out := classifySend(resp)
			if out.Status != test.want || out.DeliveryConfirmed != test.sent || out.SentCopyPending != test.copy || out.RetryPermitted || out.Outbox != nil {
				t.Fatalf("wrong send interpretation %#v", out)
			}
		})
	}
	if out := classifySend(nextcloud.Response{Status: 200, Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":999},"data":""}}`)}); out.Status != "unknown" {
		t.Fatal("accepted incoherent envelope")
	}
}

func TestPublicSendMultipartAndNoBlindRetry(t *testing.T) {
	t.Parallel()
	posts := 0
	s := &nextcloud.Session{UserID: "fixture-user", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		path := strings.Join(req.Segments, "/")
		if req.Method == http.MethodGet {
			if path == "index.php/apps/mail/api/accounts" {
				return nextcloud.Response{Status: 200, Body: []byte(`[{"id":7,"emailAddress":"owner@example.test","isDelegated":false}]`)}, nil
			}
			if path != "remote.php/dav/files/fixture-user/Folder/fixture.txt" || req.MaxBytes != 1<<20 {
				t.Fatalf("wrong file read: %#v", req)
			}
			return nextcloud.Response{Status: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte("attachment bytes")}, nil
		}
		posts++
		if path != "ocs/v2.php/apps/mail/message/send" || req.Method != http.MethodPost {
			t.Fatalf("wrong public route: %#v", req)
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
			body, _ := io.ReadAll(part)
			fields[part.FormName()] = string(body)
		}
		if fields["attachments[]"] != "attachment bytes" || fields["to[0][email]"] != "recipient@example.test" || fields["fromEmail"] != "owner@example.test" || fields["isHtml"] != "false" || fields["body"] != "Original body" {
			t.Fatalf("wrong multipart contract %#v", fields)
		}
		return nextcloud.Response{}, nextcloud.Unavailable
	}}
	out, err := sendMail(t.Context(), s, sendInput{AccountID: 7, From: "owner@example.test", To: []address{{Email: "recipient@example.test"}}, Subject: "Subject", Body: "Original body", Files: []string{"/Folder/fixture.txt"}})
	if err != nil || posts != 1 || out.Status != "unknown" || out.RetryPermitted {
		t.Fatalf("unsafe send retry %#v %v", out, err)
	}
}

func TestOutboxChangesRejectAttemptedAndDueMessages(t *testing.T) {
	t.Parallel()
	for _, status := range []int{10, 11, 12, 13, 99} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			future := time.Now().Add(time.Hour).Unix()
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatal("reset or deleted a possibly delivered message")
				}
				return localResponse(t, 200, localMessage{ID: 90, AccountID: 7, Type: 0, Status: &status, SendAt: &future}), nil
			}}
			if _, err := rescheduleOutbox(t.Context(), s, rescheduleInput{Ref: outboxRef{ID: 90, AccountID: 7}, SendAt: time.Now().Add(2 * time.Hour).Format(time.RFC3339)}); err != nextcloud.Conflict {
				t.Fatal(err)
			}
			if _, err := cancelOutbox(t.Context(), s, outboxInput{Ref: outboxRef{ID: 90, AccountID: 7}}); err != nextcloud.Conflict {
				t.Fatal(err)
			}
		})
	}
	due := time.Now().Unix()
	if mutableOutbox(localMessage{SendAt: &due}) {
		t.Fatal("due message considered safely mutable")
	}
}

func TestReschedulePreservesCompositionAndLocalAttachmentIDs(t *testing.T) {
	t.Parallel()
	future := time.Now().Add(time.Hour).Unix()
	plain, html, reply := "Plain body", "<p>HTML</p>", "<parent@example.test>"
	alias, certificate := 2, 4
	row := localMessage{ID: 90, AccountID: 7, Type: 0, SendAt: &future, Subject: "Unchanged", BodyPlain: &plain, BodyHTML: &html, IsHTML: true, InReplyTo: &reply,
		To: []apiAddress{{Email: "recipient@example.test", Label: "Recipient"}}, Cc: []apiAddress{}, Bcc: []apiAddress{{Email: "hidden@example.test"}},
		Attachments: []localAttachment{{ID: 501, ContentID: "logo", Disposition: "inline"}}, AliasID: &alias, Certificate: &certificate, Sign: true, RequestMDN: true, AIGenerated: true}
	writes := 0
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method == http.MethodGet {
			return localResponse(t, 200, row), nil
		}
		writes++
		if req.Method != http.MethodPut || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/outbox/90" {
			t.Fatal("wrong reschedule route")
		}
		updated := rowFromPayload(t, req, 90, 0)
		p := row.compose()
		p.SendAt = updated.SendAt
		if !compositionMatches(updated, p) || updated.SendAt == nil || *updated.SendAt <= future {
			t.Fatal("reschedule lost original content or options")
		}
		return localResponse(t, 202, updated), nil
	}}
	out, err := rescheduleOutbox(t.Context(), s, rescheduleInput{Ref: outboxRef{ID: 90, AccountID: 7}, SendAt: time.Now().Add(2 * time.Hour).Format(time.RFC3339)})
	if err != nil || writes != 1 || out.Status != "queued" {
		t.Fatalf("unexpected %#v %v", out, err)
	}
}

func TestFlagAssignmentsAndTrashNeverExpunge(t *testing.T) {
	t.Parallel()
	seen := false
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodPut || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/messages/41/flags" || string(req.Body) != `{"flags":{"seen":false}}` {
			t.Fatalf("not explicit assignment %#v %s", req, req.Body)
		}
		return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
	}}
	if _, err := setFlags(t.Context(), s, flagInput{MessageID: 41, Flags: flagChanges{Seen: &seen}}); err != nil {
		t.Fatal(err)
	}
	for _, current := range []int{9, 10} {
		writes := 0
		s.Request = func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
			path := strings.Join(req.Segments, "/")
			if req.Method != http.MethodGet {
				writes++
				if req.Method != http.MethodPost || !strings.HasSuffix(path, "/41/move") || string(req.Body) != `{"destFolderId":10}` {
					t.Fatal("trash tool can permanently delete")
				}
				return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
			}
			switch path {
			case "index.php/apps/mail/api/messages/41":
				return responseJSON(t, 200, map[string]int{"databaseId": 41, "mailboxId": current}), nil
			case "index.php/apps/mail/api/accounts":
				return nextcloud.Response{Status: 200, Body: []byte(`[{"id":7,"trashMailboxId":10}]`)}, nil
			case "index.php/apps/mail/api/mailboxes":
				return nextcloud.Response{Status: 200, Body: []byte(`{"mailboxes":[{"databaseId":9,"accountId":7},{"databaseId":10,"accountId":7}]}`)}, nil
			}
			t.Fatalf("unknown route %s", path)
			return nextcloud.Response{}, nil
		}
		out, err := trashMessage(t.Context(), s, messageTarget{MessageID: 41, AccountID: 7})
		if err != nil || current == 10 && (writes != 0 || out.State != "unchanged") || current == 9 && (writes != 1 || out.State != "trashed") {
			t.Fatalf("unexpected trash result %#v %v", out, err)
		}
		if current == 9 {
			if _, err := deleteMessage(t.Context(), s, messageTarget{MessageID: 41, AccountID: 7}); err != nextcloud.Conflict {
				t.Fatal("permanent delete outside Trash accepted")
			}
		}
	}
}

func TestMailDefinitionsExposeIndividualEffects(t *testing.T) {
	t.Parallel()
	defs := Definitions()
	if len(defs) != 27 {
		t.Fatalf("unexpected inventory: %d", len(defs))
	}
	for _, def := range defs {
		if def.NeedsWriteVerification {
			t.Fatalf("verified mail tool still disabled: %s", def.Name)
		}
		if def.InputSchema == nil || def.OutputSchema == nil {
			t.Fatal("missing schema")
		}
		encoded, _ := json.Marshal(def.InputSchema)
		if strings.Contains(string(encoded), "human_has_given_approval") || strings.Contains(string(encoded), `"action"`) {
			t.Fatalf("untyped dispatcher/approval bypass in %s", def.Name)
		}
		if slices.Contains([]string{"mail_send", "mail_send_draft", "mail_reply_draft"}, def.Name) && (def.ReadOnly || def.Idempotent) {
			t.Fatalf("false effect hints for %s", def.Name)
		}
	}
	if reflect.TypeOf(flagChanges{}.Seen).Kind() != reflect.Pointer {
		t.Fatal("cannot distinguish omitted flags from false")
	}
}
