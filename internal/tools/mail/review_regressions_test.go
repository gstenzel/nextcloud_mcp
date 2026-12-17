package mail

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestUnrepresentableIMAPHeaderAndFlowedBodyRejectBeforeMutation(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"reply_to":           strings.Replace(plainDraftSource, "Subject:", "Reply-To: Support <support@example.test>\r\nSubject:", 1),
		"lowercase_reply_to": strings.Replace(plainDraftSource, "Subject:", "reply-to: support@example.test\r\nSubject:", 1),
		"empty_reply_to":     strings.Replace(plainDraftSource, "Subject:", "Reply-To: \r\nSubject:", 1),
		"flowed":             strings.Replace(plainDraftSource, "charset=utf-8", "charset=utf-8; format=flowed", 1),
		"flowed_delsp":       strings.Replace(plainDraftSource, "charset=utf-8", "charset=utf-8; format=FLOWED; delsp=yes", 1),
		"delsp":              strings.Replace(plainDraftSource, "charset=utf-8", "charset=utf-8; delsp=yes", 1),
	} {
		t.Run(name, func(t *testing.T) {
			writes := 0
			session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if resp, ok := draftReads(t, req, raw); ok {
					return resp, nil
				}
				writes++
				return nextcloud.Response{}, nextcloud.Unavailable
			}}
			subject := "Change only the subject"
			_, err := updateDraft(t.Context(), session, updateDraftInput{Ref: draftRef{Kind: "imap", ID: 41, AccountID: 7}, Changes: &draftChanges{Subject: &subject}})
			if err != nextcloud.Unsupported || writes != 0 {
				t.Fatalf("unrepresentable semantics changed: writes=%d error=%v", writes, err)
			}
		})
	}
	// An explicitly fixed body is representable without changing its semantics.
	fixed := strings.Replace(plainDraftSource, "charset=utf-8", "charset=utf-8; format=fixed", 1)
	if _, _, err := parseDraftMIME(fixed, "owner@example.test"); err != nil {
		t.Fatalf("fixed text rejected: %v", err)
	}
}

func TestStableIMAPReplacementPartialStatesRetainRecoveryRefs(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"create_timeout", "missing_id", "original_id", "verify_error", "verify_mismatch", "retire_timeout"} {
		t.Run(failure, func(t *testing.T) {
			creates, retires := 0, 0
			subject := "Verified new subject"
			replacementSource := strings.Replace(plainDraftSource, "Subject: Original subject", "Subject: "+subject, 1)
			if failure == "verify_mismatch" {
				replacementSource = plainDraftSource
			}
			session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if resp, ok := draftReads(t, req, plainDraftSource); ok {
					return resp, nil
				}
				path := strings.Join(req.Segments, "/")
				if failure == "verify_error" && req.Method == http.MethodGet && path == "index.php/apps/mail/api/messages/42" {
					return nextcloud.Response{}, nextcloud.Unavailable
				}
				if resp, ok := replacementDraftReads(t, req, replacementSource); ok {
					return resp, nil
				}
				switch path {
				case "index.php/apps/mail/api/accounts/7/draft":
					if req.Method != http.MethodPost {
						t.Fatal("incorrect create method")
					}
					creates++
					var data map[string]any
					if json.Unmarshal(req.Body, &data) != nil || data["draftId"] != nil {
						t.Fatal("legacy replacement may expunge unrelated drafts")
					}
					switch failure {
					case "create_timeout":
						return nextcloud.Response{}, nextcloud.Unavailable
					case "missing_id":
						return nextcloud.Response{Status: 200, Body: []byte(`{"id":0}`)}, nil
					case "original_id":
						return nextcloud.Response{Status: 200, Body: []byte(`{"id":41}`)}, nil
					default:
						return nextcloud.Response{Status: 200, Body: []byte(`{"id":42}`)}, nil
					}
				case "index.php/apps/mail/api/messages/41/move":
					if req.Method != http.MethodPost || failure != "retire_timeout" || string(req.Body) != `{"destFolderId":10}` {
						t.Fatal("original retired without matching verified copy")
					}
					retires++
					return nextcloud.Response{}, nextcloud.Unavailable
				default:
					t.Fatalf("unexpected operation: %s %s", req.Method, path)
				}
				return nextcloud.Response{}, nil
			}}
			out, err := updateDraft(t.Context(), session, updateDraftInput{Ref: draftRef{Kind: "imap", ID: 41, AccountID: 7}, Changes: &draftChanges{Subject: &subject}})
			if err != nil || creates != 1 || out.PreviousRef == nil || out.PreviousRef.ID != 41 {
				t.Fatalf("original recovery ref lost: %#v %v", out, err)
			}
			if failure == "create_timeout" || failure == "missing_id" || failure == "original_id" {
				if out.State != "unknown" || out.OriginalState != "retained" || out.Ref != nil || out.Content != nil || retires != 0 {
					t.Fatalf("creation uncertainty misreported: %#v", out)
				}
			} else {
				if out.State != "partial" || out.Ref == nil || out.Ref.Kind != "imap" || out.Ref.ID != 42 {
					t.Fatalf("replacement ref lost: %#v", out)
				}
				if failure == "retire_timeout" {
					if retires != 1 || out.OriginalState != "unknown" || out.Content == nil || out.Content.Subject != subject {
						t.Fatalf("retirement uncertainty misreported: %#v", out)
					}
				} else if retires != 0 || out.OriginalState != "retained" {
					t.Fatalf("unverified original retired: %#v", out)
				}
				if failure == "verify_error" && out.Content != nil {
					t.Fatal("unread replacement claimed a current snapshot")
				}
				if failure == "verify_mismatch" && (out.Content == nil || out.Content.Subject != "Original subject") {
					t.Fatal("requested content substituted for actual server content")
				}
			}
			assertMailOutputSchema(t, "mail_update_draft", out)
		})
	}
}

func TestAttachmentUploadRecoveryIsSeparateFromUnconfirmedLink(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"link_error", "link_mismatch", "invalid_response"} {
		t.Run(failure, func(t *testing.T) {
			snapshot := draftContent{Subject: "Existing", Body: draftBody{Text: "Existing body"}, To: []address{}, Cc: []address{}, Bcc: []address{},
				Attachments: []draftAttachment{{Kind: "local", ID: "501", Name: "existing.bin"}}}
			session := &nextcloud.Session{UserID: "owner", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch strings.Join(req.Segments, "/") {
				case "remote.php/dav/files/owner/note.txt":
					return nextcloud.Response{Status: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte("new file")}, nil
				case "index.php/apps/mail/api/attachments":
					return nextcloud.Response{Status: 201, Body: []byte(`{"id":801,"fileName":"note.txt"}`)}, nil
				case "index.php/apps/mail/api/drafts/70":
					switch failure {
					case "link_error":
						return nextcloud.Response{}, nextcloud.Unavailable
					case "invalid_response":
						return nextcloud.Response{Status: 202, Body: []byte(`{"status":"unexpected"}`)}, nil
					default:
						row := rowFromPayload(t, req, 70, 1)
						row.Attachments = []localAttachment{{ID: 501, Name: "existing.bin"}}
						return localResponse(t, 202, row), nil
					}
				default:
					t.Fatalf("unexpected operation: %s %v", req.Method, req.Segments)
				}
				return nextcloud.Response{}, nil
			}}
			out, err := attachFile(t.Context(), session, attachFileInput{Ref: draftRef{Kind: "local", ID: 70, AccountID: 7}, FilePath: "/note.txt", Snapshot: &snapshot})
			if err != nil || out.State != "partial" || out.UploadedAttachment == nil || out.UploadedAttachment.ID != 801 || out.UploadedAttachment.AccountID != 7 {
				t.Fatalf("known upload lost after unconfirmed link: %#v %v", out, err)
			}
			if failure == "link_mismatch" {
				if out.Content == nil || len(out.Content.Attachments) != 1 || out.Content.Attachments[0].ID != "501" {
					t.Fatal("server attachment snapshot was falsified")
				}
			} else if out.Content != nil {
				t.Fatal("uncertain update claimed a current draft snapshot")
			}
			assertMailOutputSchema(t, "mail_attach_file", out)
		})
	}
}

func assertMailOutputSchema(t *testing.T, name string, output any) {
	t.Helper()
	encoded, err := json.Marshal(output)
	if err != nil || len(encoded) > 256<<10 {
		t.Fatalf("invalid or oversized output: %v", err)
	}
	var structured any
	if err := json.Unmarshal(encoded, &structured); err != nil {
		t.Fatal(err)
	}
	for _, def := range Definitions() {
		if def.Name != name {
			continue
		}
		schema, err := def.OutputSchema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(structured); err != nil {
			t.Fatalf("runtime would reject recovery output %s: %v", encoded, err)
		}
		return
	}
	t.Fatalf("missing tool %s", name)
}
