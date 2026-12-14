package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	stdmail "net/mail"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type draftInput struct {
	AccountID int       `json:"account_id"`
	To        []address `json:"to"`
	Cc        []address `json:"cc,omitempty"`
	Bcc       []address `json:"bcc,omitempty"`
	Subject   string    `json:"subject"`
	Body      string    `json:"body_text"`
	HTML      *string   `json:"body_html,omitempty"`
	ReplyTo   int       `json:"reply_to_message_id,omitempty" jsonschema:"Existing message database ID; reply headers require a local draft"`
}

type draftRefInput struct {
	Ref draftRef `json:"ref"`
}

type draftListInput struct {
	AccountID int   `json:"account_id"`
	Limit     int   `json:"limit,omitempty"`
	Cursor    int64 `json:"cursor,omitempty"`
}

type draftSummary struct {
	Ref     draftRef  `json:"ref"`
	Subject string    `json:"subject"`
	To      []address `json:"to"`
}

func listDrafts(ctx context.Context, s *nextcloud.Session, input draftListInput) (list[draftSummary], error) {
	account, err := settings(ctx, s, input.AccountID)
	if err != nil {
		return list[draftSummary]{}, err
	}
	if account.Drafts <= 0 {
		return list[draftSummary]{}, nextcloud.Unsupported
	}
	rows, err := listMessages(ctx, s, listInput{MailboxID: account.Drafts, Limit: input.Limit, Cursor: input.Cursor, View: "singleton"})
	if err != nil {
		return list[draftSummary]{}, err
	}
	out := list[draftSummary]{Items: []draftSummary{}, NextCursor: rows.NextCursor, Truncated: rows.Truncated}
	for _, row := range rows.Items {
		if row.Flags["draft"] {
			out.Items = append(out.Items, draftSummary{Ref: draftRef{Kind: "imap", ID: row.ID, AccountID: input.AccountID}, Subject: row.Subject, To: row.To})
		}
	}
	return out, nil
}

type draftChanges struct {
	Subject *string    `json:"subject,omitempty"`
	Body    *draftBody `json:"body,omitempty" jsonschema:"Replaces both body alternatives when supplied"`
	To      *[]address `json:"to,omitempty"`
	Cc      *[]address `json:"cc,omitempty"`
	Bcc     *[]address `json:"bcc,omitempty"`
}

type updateDraftInput struct {
	Ref         draftRef      `json:"ref"`
	Changes     *draftChanges `json:"changes,omitempty" jsonschema:"Typed changes for an IMAP draft; omitted fields are preserved"`
	Replacement *draftContent `json:"replacement,omitempty" jsonschema:"Complete replacement required for a local draft, including every recipient, body alternative, reply header and attachment ID. Local drafts cannot be read or merged by this API."`
}

type mutationResult struct {
	State   string `json:"state"`
	Notice  string `json:"notice,omitempty"`
	Message int    `json:"message_id,omitempty"`
	Mailbox int    `json:"destination_mailbox_id,omitempty"`
}

func createDraft(ctx context.Context, s *nextcloud.Session, input draftInput) (draftResult, error) {
	if input.ReplyTo < 0 {
		return draftResult{}, nextcloud.InvalidArgument
	}
	content := draftContent{Subject: input.Subject, Body: draftBody{Text: input.Body, HTML: input.HTML},
		To: input.To, Cc: input.Cc, Bcc: input.Bcc, Attachments: []draftAttachment{}}
	p, err := payload(input.AccountID, content, nil)
	if err != nil {
		return draftResult{}, err
	}
	if input.ReplyTo != 0 {
		var row messageResponse
		if err := getJSON(ctx, s, nil, &row, "messages", strconv.Itoa(input.ReplyTo)); err != nil {
			return draftResult{}, err
		}
		if row.DatabaseID != input.ReplyTo || formatMessageID(row.MessageID) == "" {
			return draftResult{}, nextcloud.Unsupported
		}
		p.InReplyTo = &row.MessageID
	}
	if p.InReplyTo != nil || p.BodyHTML != nil {
		return createLocalDraft(ctx, s, p)
	}
	return saveIMAPDraft(ctx, s, input.AccountID, content)
}

func saveIMAPDraft(ctx context.Context, s *nextcloud.Session, accountID int, content draftContent) (draftResult, error) {
	// This route returns a cache database ID after sync. It cannot preserve
	// attachments, reply headers, aliases or MIME alternatives. Never supply
	// draftId: the legacy replacement listener expunges the whole Drafts mailbox.
	if len(content.Attachments) != 0 || content.InReplyTo != "" || content.AliasID != nil || content.Security != (draftSecurity{}) || (content.Body.HTML != nil && content.Body.Text != "") {
		return draftResult{}, nextcloud.Unsupported
	}
	if _, err := payload(accountID, content, nil); err != nil {
		return draftResult{}, err
	}
	data := struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
		To      string `json:"to"`
		Cc      string `json:"cc"`
		Bcc     string `json:"bcc"`
		IsHTML  bool   `json:"isHtml"`
		DraftID *int   `json:"draftId"`
	}{Subject: content.Subject, Body: content.Body.Text, To: addressHeader(content.To), Cc: addressHeader(content.Cc), Bcc: addressHeader(content.Bcc), IsHTML: content.Body.HTML != nil}
	if content.Body.HTML != nil {
		data.Body = *content.Body.HTML
	}
	resp, err := writeJSON(ctx, s, http.MethodPost, data, []int{http.StatusOK}, "accounts", strconv.Itoa(accountID), "draft")
	if err != nil {
		return draftResult{}, err
	}
	var result struct {
		ID int `json:"id"`
	}
	if json.Unmarshal(resp.Body, &result) != nil || result.ID <= 0 {
		return draftResult{State: "unknown", Content: &content, Notice: "Draft save returned no usable ID. Inspect Drafts before repeating the operation."}, nil
	}
	if content.To == nil {
		content.To = []address{}
	}
	if content.Cc == nil {
		content.Cc = []address{}
	}
	if content.Bcc == nil {
		content.Bcc = []address{}
	}
	return draftResult{Ref: &draftRef{Kind: "imap", ID: result.ID, AccountID: accountID}, Content: &content, State: "draft"}, nil
}

func addressHeader(values []address) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, (&stdmail.Address{Name: value.Name, Address: value.Email}).String())
	}
	return strings.Join(parts, ", ")
}

func getDraft(ctx context.Context, s *nextcloud.Session, input draftRefInput) (draftResult, error) {
	if !validRef(input.Ref) {
		return draftResult{}, nextcloud.InvalidArgument
	}
	if input.Ref.Kind == "local" {
		return draftResult{}, nextcloud.Unsupported
	}
	state, err := readIMAPDraft(ctx, s, input.Ref)
	if err != nil {
		return draftResult{}, err
	}
	return draftResult{Ref: &input.Ref, Content: &state.content, State: "draft"}, nil
}

func updateDraft(ctx context.Context, s *nextcloud.Session, input updateDraftInput) (draftResult, error) {
	if !validRef(input.Ref) {
		return draftResult{}, nextcloud.InvalidArgument
	}
	if input.Ref.Kind == "local" {
		if input.Changes != nil || input.Replacement == nil {
			return draftResult{}, nextcloud.Unsupported
		}
		specs, err := localSpecs(input.Replacement.Attachments)
		if err != nil {
			return draftResult{}, err
		}
		p, err := payload(input.Ref.AccountID, *input.Replacement, specs)
		if err != nil {
			return draftResult{}, err
		}
		resp, err := writeJSON(ctx, s, http.MethodPut, p, []int{http.StatusAccepted}, "drafts", strconv.Itoa(input.Ref.ID))
		if err != nil {
			return draftResult{}, err
		}
		row, err := decodeLocal(resp, input.Ref.AccountID, input.Ref.ID, 1)
		if err != nil {
			return draftResult{}, err
		}
		result := localDraftResult(row)
		if !compositionMatches(row, p) {
			result.State, result.Notice = "partial", "Composition preservation failed. Inspect the returned draft; do not send it."
		}
		return result, nil
	}
	if input.Replacement != nil || input.Changes == nil {
		return draftResult{}, nextcloud.InvalidArgument
	}
	state, err := readIMAPDraft(ctx, s, input.Ref)
	if err != nil {
		return draftResult{}, err
	}
	changes := input.Changes
	if changes.Subject == nil && changes.Body == nil && changes.To == nil && changes.Cc == nil && changes.Bcc == nil {
		return draftResult{}, nextcloud.InvalidArgument
	}
	if changes.Subject != nil {
		state.content.Subject = *changes.Subject
	}
	if changes.Body != nil {
		state.content.Body = *changes.Body
	}
	if changes.To != nil {
		state.content.To = *changes.To
	}
	if changes.Cc != nil {
		state.content.Cc = *changes.Cc
	}
	if changes.Bcc != nil {
		state.content.Bcc = *changes.Bcc
	}
	if len(state.specs) == 0 && state.content.InReplyTo == "" && state.content.AliasID == nil && state.content.Security == (draftSecurity{}) && (state.content.Body.HTML == nil || state.content.Body.Text == "") {
		return replaceIMAPDraft(ctx, s, input.Ref, state)
	}
	return replaceIMAPWithLocal(ctx, s, input.Ref, state)
}

func replaceIMAPDraft(ctx context.Context, s *nextcloud.Session, ref draftRef, state imapDraft) (draftResult, error) {
	if state.account.Trash <= 0 || state.account.Trash == state.account.Drafts {
		return draftResult{}, nextcloud.Unsupported
	}
	if _, err := payload(ref.AccountID, state.content, state.specs); err != nil {
		return draftResult{}, err
	}
	// Create separately with draftId:null. The legacy DraftSavedEvent listener
	// is inactive for a null previous draft; no folder-wide expunge is triggered.
	result, err := saveIMAPDraft(ctx, s, ref.AccountID, state.content)
	if err != nil {
		return draftResult{State: "unknown", PreviousRef: &ref, OriginalState: "retained",
			Notice: "Creating a replacement IMAP draft failed or its response was lost. The original was not retired; inspect Drafts for a possible new copy before repeating the update."}, nil
	}
	result.PreviousRef, result.OriginalState = &ref, "retained"
	// The creation response reports only an ID, not an authoritative snapshot.
	// Preserve that recovery ref but do not claim its content before rereading it.
	result.Content = nil
	if result.Ref == nil || result.State != "draft" {
		result.Notice = "Creating a replacement IMAP draft returned no usable ref. The original was not retired; inspect Drafts before repeating the update."
		return result, nil
	}
	if result.Ref.ID == ref.ID {
		result.Ref, result.State, result.Notice = nil, "unknown", "Draft creation returned the original ID instead of a distinct replacement. The original was not retired; inspect Drafts before continuing."
		return result, nil
	}
	verified, err := readIMAPDraft(ctx, s, *result.Ref)
	if err != nil {
		result.State, result.Notice = "partial", "The replacement IMAP draft has a returned ref, but its stored composition could not be verified. The original was retained; inspect both before continuing."
		return result, nil
	}
	result.Content = &verified.content
	if !draftContentsEqual(verified.content, state.content) {
		result.State, result.Notice = "partial", "The stored replacement IMAP draft differs from the requested composition. The original was retained; inspect both drafts."
		return result, nil
	}
	if verified.account.Trash != state.account.Trash {
		result.State, result.Notice = "partial", "The replacement was verified, but the configured Trash changed during the operation. The original was retained; inspect both drafts."
		return result, nil
	}
	if _, err := moveMessageRequest(ctx, s, moveInput{MessageID: ref.ID, MailboxID: state.account.Trash}); err != nil {
		result.OriginalState = "unknown"
		result.State, result.Notice = "partial", "The verified replacement IMAP draft exists, but moving the original to Trash failed or is uncertain. Inspect both using the returned refs before continuing."
		return result, nil
	}
	result.OriginalState = "retired"
	return result, nil
}

func draftContentsEqual(actual, expected draftContent) bool {
	// Nil and empty address/attachment lists describe the same composition.
	for _, content := range []*draftContent{&actual, &expected} {
		if content.To == nil {
			content.To = []address{}
		}
		if content.Cc == nil {
			content.Cc = []address{}
		}
		if content.Bcc == nil {
			content.Bcc = []address{}
		}
		if content.Attachments == nil {
			content.Attachments = []draftAttachment{}
		}
	}
	a, errA := json.Marshal(actual)
	b, errB := json.Marshal(expected)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func replaceIMAPWithLocal(ctx context.Context, s *nextcloud.Session, ref draftRef, state imapDraft) (draftResult, error) {
	if state.account.Trash <= 0 || state.account.Trash == state.account.Drafts {
		return draftResult{}, nextcloud.Unsupported
	}
	p, err := payload(ref.AccountID, state.content, state.specs)
	if err != nil {
		return draftResult{}, err
	}
	result, err := createLocalDraft(ctx, s, p)
	if err != nil {
		return draftResult{}, err
	}
	result.PreviousRef, result.OriginalState = &ref, "retained"
	if result.State != "draft" {
		return result, nil
	}
	// DraftsController copies before handleDraft, whereas OutboxController
	// handles draftId first. Both invoke the folder-wide expunge listener for a
	// nonnull draftId. Omit it, verify the copy, then explicitly MOVE just this ID.
	if _, err := moveMessageRequest(ctx, s, moveInput{MessageID: ref.ID, MailboxID: state.account.Trash}); err != nil {
		result.OriginalState = "unknown"
		result.State, result.Notice = "partial", "New local draft exists, but retiring the original IMAP draft failed or is uncertain. Inspect both before continuing."
		return result, nil
	}
	result.OriginalState = "retired"
	return result, nil
}

func deleteDraft(ctx context.Context, s *nextcloud.Session, input draftRefInput) (mutationResult, error) {
	if !validRef(input.Ref) {
		return mutationResult{}, nextcloud.InvalidArgument
	}
	if input.Ref.Kind == "local" {
		resp, err := writeJSON(ctx, s, http.MethodDelete, nil, []int{http.StatusAccepted}, "drafts", strconv.Itoa(input.Ref.ID))
		if err != nil {
			return mutationResult{}, err
		}
		if !successEnvelope(resp) {
			return mutationResult{}, nextcloud.Unavailable
		}
		return mutationResult{State: "deleted"}, nil
	}
	state, err := readIMAPDraft(ctx, s, input.Ref)
	if err != nil {
		return mutationResult{}, err
	}
	if state.account.Trash <= 0 {
		return mutationResult{}, nextcloud.Unsupported
	}
	if err := deleteMessageRequest(ctx, s, input.Ref.ID); err != nil {
		return mutationResult{}, err
	}
	return mutationResult{State: "trashed", Mailbox: state.account.Trash, Notice: "The IMAP draft was moved to the account's Trash. Its old database ID must not be reused."}, nil
}

func successEnvelope(resp nextcloud.Response) bool {
	var result struct {
		Status string `json:"status"`
	}
	return json.Unmarshal(resp.Body, &result) == nil && result.Status == "success"
}
