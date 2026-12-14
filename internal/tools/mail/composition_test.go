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
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestReplyAndForwardUseVerifiedThreadAndMessageReferences(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"reply", "forward"} {
		t.Run(operation, func(t *testing.T) {
			posts := 0
			source := strings.Replace(plainDraftSource, "From: Owner <owner@example.test>\r\n", "From: Sender <sender@example.test>\r\nReply-To: Replies <reply@example.test>\r\n", 1)
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if resp, ok := draftReads(t, req, source); ok {
					return resp, nil
				}
				posts++
				if req.Method != http.MethodPost || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/drafts" {
					t.Fatalf("composition performed unexpected write: %#v", req)
				}
				var p composePayload
				if json.Unmarshal(req.Body, &p) != nil {
					t.Fatal("invalid payload")
				}
				if p.SendAt != nil || p.BodyPlain == nil || *p.BodyPlain != "New content only" {
					t.Fatal("composition sent or silently quoted mail")
				}
				if operation == "reply" {
					if p.InReplyTo == nil || *p.InReplyTo != "<source@example.test>" || len(p.To) != 1 || p.To[0].Email != "reply@example.test" || len(p.Cc) != 2 || len(p.Bcc) != 0 || p.Subject != "Re: Original subject" {
						t.Fatalf("bad reply/thread contract: %#v", p)
					}
				} else {
					if len(p.Attachments) != 1 || p.Attachments[0].Type != "message" || p.Attachments[0].ID != float64(41) || p.Attachments[0].FileName != "forwarded-message.eml" || p.InReplyTo != nil {
						t.Fatalf("forward used an IMAP UID or lost original MIME: %#v", p)
					}
				}
				return localResponse(t, 201, rowFromPayload(t, req, 70, 1)), nil
			}}
			var out draftResult
			var err error
			if operation == "reply" {
				out, err = replyDraft(t.Context(), s, replyInput{MessageID: 41, Body: "New content only", ReplyAll: true})
			} else {
				out, err = forwardDraft(t.Context(), s, forwardInput{MessageID: 41, AccountID: 7, To: []address{{Email: "recipient@example.test"}}, Body: "New content only"})
			}
			if err != nil || posts != 1 || out.State != "draft" || out.Ref == nil || out.Ref.Kind != "local" {
				t.Fatalf("unexpected result %#v %v", out, err)
			}
		})
	}
}

func TestAttachAndRemoveFilePreserveExistingLocalDraft(t *testing.T) {
	t.Parallel()
	content := draftContent{Subject: "Existing", Body: draftBody{Text: "Keep body and signature"}, To: []address{{Email: "recipient@example.test"}},
		Cc: []address{}, Bcc: []address{}, InReplyTo: "<parent@example.test>", Attachments: []draftAttachment{{Kind: "local", ID: "501", Name: "existing.bin"}}}
	ref := draftRef{Kind: "local", ID: 70, AccountID: 7}
	puts, uploads := 0, 0
	s := &nextcloud.Session{UserID: "fixture-user", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		path := strings.Join(req.Segments, "/")
		switch path {
		case "remote.php/dav/files/fixture-user/new.txt":
			if req.Method != http.MethodGet {
				t.Fatal("file was modified")
			}
			return nextcloud.Response{Status: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte("new file")}, nil
		case "index.php/apps/mail/api/attachments":
			uploads++
			if req.Method != http.MethodPost {
				t.Fatal("wrong upload method")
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
				bytes, _ := io.ReadAll(part)
				fields[part.FormName()] = string(bytes)
			}
			if fields["attachment"] != "new file" || fields["accountId"] != "7" {
				t.Fatalf("wrong local upload contract: %#v", fields)
			}
			return responseJSON(t, 201, localAttachment{ID: 777, Name: "new.txt", MIME: "text/plain"}), nil
		case "index.php/apps/mail/api/drafts/70":
			puts++
			if req.Method != http.MethodPut {
				t.Fatal("wrong draft mutation")
			}
			row := rowFromPayload(t, req, 70, 1)
			if row.BodyPlain == nil || *row.BodyPlain != content.Body.Text || row.InReplyTo == nil || *row.InReplyTo != content.InReplyTo || row.To[0].Email != content.To[0].Email {
				t.Fatal("attachment edit lost composition")
			}
			if puts == 1 && (len(row.Attachments) != 2 || row.Attachments[0].ID != 501 || row.Attachments[1].ID != 777) {
				t.Fatal("adding file lost existing attachment")
			}
			if puts == 2 && (len(row.Attachments) != 1 || row.Attachments[0].ID != 501) {
				t.Fatal("removing one attachment affected another")
			}
			return localResponse(t, 202, row), nil
		default:
			t.Fatalf("unexpected request %s", path)
		}
		return nextcloud.Response{}, nil
	}}
	out, err := attachFile(t.Context(), s, attachFileInput{Ref: ref, FilePath: "/new.txt", Snapshot: &content})
	if err != nil || out.State != "draft" || len(out.Content.Attachments) != 2 {
		t.Fatalf("unexpected attach result %#v %v", out, err)
	}
	removed, err := removeAttachment(t.Context(), s, removeAttachmentInput{Ref: ref, AttachmentID: "777", Snapshot: out.Content})
	if err != nil || removed.State != "draft" || uploads != 1 || puts != 2 || len(removed.Content.Attachments) != 1 {
		t.Fatalf("unexpected remove result %#v %v", removed, err)
	}
}

func TestSaveAttachmentRequiresDeclaredPartAndReturnsNoInventedFilename(t *testing.T) {
	t.Parallel()
	posts := 0
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if resp, ok := draftReads(t, req, complexDraftSource); ok {
			return resp, nil
		}
		posts++
		if req.Method != http.MethodPost || strings.Join(req.Segments, "/") != "index.php/apps/mail/api/messages/41/attachment/3" || string(req.Body) != `{"targetPath":"/Destination"}` {
			t.Fatalf("wrong save contract %#v", req)
		}
		return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
	}}
	out, err := saveAttachment(t.Context(), s, saveAttachmentInput{MessageID: 41, AttachmentID: "3", Directory: "/Destination"})
	if err != nil || posts != 1 || out.State != "saved" || !strings.Contains(out.Notice, "does not return the final path") {
		t.Fatalf("unexpected result %#v %v", out, err)
	}
	if _, err := saveAttachment(t.Context(), s, saveAttachmentInput{MessageID: 41, AttachmentID: "0", Directory: "/Destination"}); err != nextcloud.InvalidArgument {
		t.Fatal("bulk attachment sentinel accepted")
	}
	if _, err := saveAttachment(t.Context(), s, saveAttachmentInput{MessageID: 41, AttachmentID: "missing", Directory: "/Destination"}); err != nextcloud.NotFound || posts != 1 {
		t.Fatal("undeclared attachment saved")
	}
	if _, err := fileSegments("/a/../secret", false); err != nextcloud.InvalidArgument {
		t.Fatal("parent traversal accepted")
	}
}

func TestPendingCancelAndLocalDraftDeleteContracts(t *testing.T) {
	t.Parallel()
	future := time.Now().Add(time.Hour).Unix()
	deletes := []string{}
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		path := strings.Join(req.Segments, "/")
		if req.Method == http.MethodGet {
			if path != "index.php/apps/mail/api/outbox/90" {
				t.Fatal("wrong outbox read")
			}
			return localResponse(t, 200, localMessage{ID: 90, AccountID: 7, Type: 0, SendAt: &future}), nil
		}
		if req.Method != http.MethodDelete {
			t.Fatal("cancellation attempted delivery")
		}
		deletes = append(deletes, path)
		return nextcloud.Response{Status: 202, Body: []byte(`{"status":"success","data":"Message deleted"}`)}, nil
	}}
	out, err := cancelOutbox(t.Context(), s, outboxInput{Ref: outboxRef{ID: 90, AccountID: 7}})
	if err != nil || out.Status != "canceled" || out.DeliveryConfirmed {
		t.Fatalf("bad cancel outcome %#v %v", out, err)
	}
	draft, err := deleteDraft(t.Context(), s, draftRefInput{Ref: draftRef{Kind: "local", ID: 70, AccountID: 7}})
	if err != nil || draft.State != "deleted" || len(deletes) != 2 || deletes[0] != "index.php/apps/mail/api/outbox/90" || deletes[1] != "index.php/apps/mail/api/drafts/70" {
		t.Fatalf("wrong delete namespaces %#v %v %v", draft, deletes, err)
	}
}

func TestMessageMoveArchiveAndPermanentDeleteContracts(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"move", "archive", "delete"} {
		t.Run(operation, func(t *testing.T) {
			writes := 0
			s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				path := strings.Join(req.Segments, "/")
				if req.Method != http.MethodGet {
					writes++
					if operation == "delete" {
						if req.Method != http.MethodDelete || path != "index.php/apps/mail/api/messages/41" {
							t.Fatal("not a Trash expunge")
						}
					} else if req.Method != http.MethodPost || path != "index.php/apps/mail/api/messages/41/move" || string(req.Body) != `{"destFolderId":11}` {
						t.Fatal("wrong configured Archive/destination")
					}
					return nextcloud.Response{Status: 200, Body: []byte(`[]`)}, nil
				}
				switch path {
				case "index.php/apps/mail/api/messages/41":
					box := 9
					if operation == "delete" {
						box = 10
					}
					return responseJSON(t, 200, map[string]int{"databaseId": 41, "mailboxId": box}), nil
				case "index.php/apps/mail/api/accounts":
					return nextcloud.Response{Status: 200, Body: []byte(`[{"id":7,"archiveMailboxId":11,"trashMailboxId":10}]`)}, nil
				case "index.php/apps/mail/api/mailboxes":
					return nextcloud.Response{Status: 200, Body: []byte(`{"mailboxes":[{"databaseId":9,"accountId":7},{"databaseId":10,"accountId":7}]}`)}, nil
				}
				t.Fatalf("unexpected request %s", path)
				return nextcloud.Response{}, nil
			}}
			var out mutationResult
			var err error
			switch operation {
			case "move":
				out, err = moveMessage(t.Context(), s, moveInput{MessageID: 41, MailboxID: 11})
			case "archive":
				out, err = archiveMessage(t.Context(), s, messageTarget{MessageID: 41, AccountID: 7})
			case "delete":
				out, err = deleteMessage(t.Context(), s, messageTarget{MessageID: 41, AccountID: 7})
			}
			if err != nil || writes != 1 || out.Message != 0 {
				t.Fatalf("wrong outcome or reused stale ID %#v %v", out, err)
			}
		})
	}
}

func TestOutboxReadKeepsAmbiguousStatusAndOmitsRawMIME(t *testing.T) {
	t.Parallel()
	unknown := 13
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatal("outbox read mutated mail")
		}
		return localResponse(t, 200, localMessage{ID: 90, AccountID: 7, Type: 0, Subject: "Original", Status: &unknown}), nil
	}}
	out, err := getOutbox(t.Context(), s, outboxInput{Ref: outboxRef{ID: 90, AccountID: 7}})
	if err != nil || out.Delivery.Status != "unknown" || out.Delivery.RetryPermitted {
		t.Fatalf("wrong outbox read %#v %v", out, err)
	}
	encoded, _ := json.Marshal(out)
	if strings.Contains(string(encoded), `"raw"`) {
		t.Fatal("raw cached MIME exposed")
	}
}

func TestMailToolSchemasValidateRealHandlerOutputs(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, input, response string
		status                int
	}{
		{"mail_create_draft", `{"account_id":7,"to":[{"email":"recipient@example.test"}],"subject":"Review","body_text":"Body"}`, `{"id":42}`, 200},
		{"mail_send", `{"account_id":7,"from_email":"owner@example.test","to":[{"email":"recipient@example.test"}],"subject":"Review","body":"Body"}`, `{"ocs":{"meta":{"status":"failure","statuscode":500},"data":"SMTP error: could not send message. Message sending will be retried. Please check the logs."}}`, 500},
		{"mail_get_outbox", `{"ref":{"outbox_id":90,"account_id":7}}`, `{"status":"success","data":{"id":90,"type":0,"accountId":7,"subject":"Review","status":13,"bodyPlain":"Body","bodyHtml":null,"attachments":[],"to":[],"cc":[],"bcc":[]}}`, 200},
		{"mail_create_draft", `{"account_id":7,"to":[],"subject":"Review","body_text":"Body"}`, `{"id":0}`, 200},
	} {
		t.Run(test.name+test.response, func(t *testing.T) {
			for _, def := range Definitions() {
				if def.Name != test.name {
					continue
				}
				inputSchema, err := def.InputSchema.Resolve(nil)
				if err != nil {
					t.Fatal(err)
				}
				var input any
				if json.Unmarshal([]byte(test.input), &input) != nil {
					t.Fatal("invalid fixture input")
				}
				if err := inputSchema.Validate(input); err != nil {
					t.Fatalf("public input rejected: %v", err)
				}
				session := &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
					return nextcloud.Response{Status: test.status, Body: []byte(test.response)}, nil
				}}
				out, err := def.Handle(t.Context(), session, json.RawMessage(test.input))
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := json.Marshal(out)
				if err != nil {
					t.Fatal(err)
				}
				var structured any
				if err := json.Unmarshal(encoded, &structured); err != nil {
					t.Fatal(err)
				}
				outputSchema, err := def.OutputSchema.Resolve(nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := outputSchema.Validate(structured); err != nil {
					t.Fatalf("runtime would reject output %s: %v", encoded, err)
				}
				return
			}
			t.Fatal("tool missing")
		})
	}
}

func TestEncodedCompositionLimitPreservesMutationRecoveryRefs(t *testing.T) {
	t.Parallel()
	// JSON escapes '<' as six bytes. A character-count-only bound would accept
	// this and the runtime would discard the result after the draft was written.
	body := strings.Repeat("<", 40<<10)
	s := &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		t.Fatal("oversized snapshot was written")
		return nextcloud.Response{}, nil
	}}
	if _, err := createDraft(t.Context(), s, draftInput{AccountID: 7, To: []address{}, Subject: "Review", Body: body}); err != nextcloud.SizeLimit {
		t.Fatalf("got %v", err)
	}
	result := localDraftResult(localMessage{ID: 70, AccountID: 7, Type: 1, BodyPlain: &body})
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) >= 256<<10 || result.Ref == nil || result.Ref.ID != 70 || result.State != "partial" || result.Content != nil {
		t.Fatalf("lost usable ref under output cap: %#v %v", result, err)
	}
}
