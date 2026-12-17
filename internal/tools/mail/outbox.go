package mail

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type sendDraftInput struct {
	Ref    draftRef `json:"ref"`
	SendAt string   `json:"send_at,omitempty" jsonschema:"RFC3339 timestamp with timezone; omitted queues delivery now. Nextcloud background jobs perform delivery."`
}

type outboxInput struct {
	Ref outboxRef `json:"ref"`
}

type rescheduleInput struct {
	Ref    outboxRef `json:"ref"`
	SendAt string    `json:"send_at" jsonschema:"Future RFC3339 timestamp with timezone; only never-attempted messages more than one minute from delivery can be changed"`
}

type outboxListInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"Default 20, maximum 100"`
}

type outboxItem struct {
	Delivery deliveryResult `json:"delivery"`
	Subject  string         `json:"subject"`
	To       []address      `json:"to"`
}

type outboxDetail struct {
	Delivery deliveryResult `json:"delivery"`
	Content  draftContent   `json:"content"`
}

func parseSendAt(value string, required bool) (int64, error) {
	now := time.Now().Unix()
	if value == "" {
		if required {
			return 0, nextcloud.InvalidArgument
		}
		return now, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil || parsed.Unix() <= now || parsed.Unix() > now+366*24*60*60 {
		return 0, nextcloud.InvalidArgument
	}
	return parsed.Unix(), nil
}

func readOutbox(ctx context.Context, s *nextcloud.Session, ref outboxRef) (localMessage, error) {
	if ref.ID <= 0 || ref.AccountID <= 0 {
		return localMessage{}, nextcloud.InvalidArgument
	}
	resp, err := s.Request(ctx, nextcloud.Request{Method: http.MethodGet, Segments: mailPath("outbox", strconv.Itoa(ref.ID)),
		Header: http.Header{"Accept": {"application/json"}}, Expected: []int{http.StatusOK}, MaxBytes: 2 << 20})
	if err != nil {
		return localMessage{}, err
	}
	return decodeLocal(resp, ref.AccountID, ref.ID, 0)
}

func outboxDelivery(row localMessage) deliveryResult {
	result := deliveryResult{Outbox: &outboxRef{ID: row.ID, AccountID: row.AccountID}, Status: "unknown"}
	if row.SendAt != nil && *row.SendAt > 0 && *row.SendAt < 253402300800 {
		result.SendAt = time.Unix(*row.SendAt, 0).UTC().Format(time.RFC3339)
	}
	status := 0
	if row.Status != nil {
		status = *row.Status
	}
	switch {
	case status == 12:
		result.Status, result.DeliveryConfirmed = "sent", true
	case status == 11:
		result.Status, result.DeliveryConfirmed, result.SentCopyPending = "sent", true, true
		result.Notice = "SMTP handoff completed; saving the Sent copy is pending. Never send this outgoing message again."
	case status == 13:
		result.Notice = "Nextcloud recorded an indeterminate SMTP outcome and will not automatically retry. Check Sent and the mail server before any new message."
	case row.Failed:
		result.Status, result.Notice = "failed", "Nextcloud stopped retrying this outgoing message. This tool does not reset its status."
	case status == 0 && row.SendAt == nil:
		result.Status, result.Notice = "prepared", "Outgoing message is paused without a send time; no background delivery is scheduled."
	case status == 0:
		result.Status, result.Notice = "queued", "Queued for Nextcloud background delivery; this is not confirmation of SMTP handoff."
	case status >= 1 && status <= 10:
		result.Status, result.Notice = "retrying", "Nextcloud retains this message for background retries. Do not submit another send."
	}
	return result
}

func listOutbox(ctx context.Context, s *nextcloud.Session, input outboxListInput) (list[outboxItem], error) {
	if input.Limit < 0 || input.Limit > maxList {
		return list[outboxItem]{}, nextcloud.InvalidArgument
	}
	limit := limitOrDefault(input.Limit, 20)
	var envelope struct {
		Status string `json:"status"`
		Data   struct {
			Messages []localMessage `json:"messages"`
		} `json:"data"`
	}
	if err := getJSON(ctx, s, nil, &envelope, "outbox"); err != nil {
		return list[outboxItem]{}, err
	}
	if envelope.Status != "success" || envelope.Data.Messages == nil {
		return list[outboxItem]{}, nextcloud.Unavailable
	}
	out := list[outboxItem]{Items: []outboxItem{}, Truncated: len(envelope.Data.Messages) > limit}
	for _, row := range envelope.Data.Messages[:min(len(envelope.Data.Messages), limit)] {
		if row.ID <= 0 || row.AccountID <= 0 || row.Type != 0 {
			return list[outboxItem]{}, nextcloud.Unavailable
		}
		out.Items = append(out.Items, outboxItem{Delivery: outboxDelivery(row), Subject: clip(row.Subject, 1024), To: addresses(row.To)})
	}
	return out, nil
}

func getOutbox(ctx context.Context, s *nextcloud.Session, input outboxInput) (outboxDetail, error) {
	row, err := readOutbox(ctx, s, input.Ref)
	if err != nil {
		return outboxDetail{}, err
	}
	if (row.BodyPlain != nil && len(*row.BodyPlain) > maxComposeBytes) || (row.BodyHTML != nil && len(*row.BodyHTML) > maxComposeBytes) {
		return outboxDetail{}, nextcloud.SizeLimit
	}
	content := row.content()
	if !compositionFits(content) {
		return outboxDetail{}, nextcloud.SizeLimit
	}
	return outboxDetail{Delivery: outboxDelivery(row), Content: content}, nil
}

func sendDraft(ctx context.Context, s *nextcloud.Session, input sendDraftInput) (deliveryResult, error) {
	if !validRef(input.Ref) {
		return deliveryResult{}, nextcloud.InvalidArgument
	}
	sendAt, err := parseSendAt(input.SendAt, false)
	if err != nil {
		return deliveryResult{}, err
	}
	if input.Ref.Kind == "local" {
		resp, err := writeJSON(ctx, s, http.MethodPost, struct {
			SendAt int64 `json:"sendAt"`
		}{sendAt},
			[]int{http.StatusCreated}, "outbox", "from-draft", strconv.Itoa(input.Ref.ID))
		if err != nil {
			// The conversion retains the database ID. A read can recover a lost
			// response without repeating the mutation or guessing a new message.
			row, readErr := readOutbox(ctx, s, outboxRef{ID: input.Ref.ID, AccountID: input.Ref.AccountID})
			if readErr == nil {
				result := outboxDelivery(row)
				result.OriginalDraft = &input.Ref
				result.OriginalState = "converted"
				return result, nil
			}
			return deliveryResult{Status: "unknown", Outbox: &outboxRef{ID: input.Ref.ID, AccountID: input.Ref.AccountID}, OriginalDraft: &input.Ref,
				Notice: "Draft conversion failed or its response was lost. This ID may now refer to an outgoing message, or the local draft may have migrated to IMAP. Do not repeat the send; inspect Outbox and Drafts."}, nil
		}
		row, err := decodeLocal(resp, input.Ref.AccountID, input.Ref.ID, 0)
		if err != nil {
			return deliveryResult{Status: "unknown", Outbox: &outboxRef{ID: input.Ref.ID, AccountID: input.Ref.AccountID}, OriginalDraft: &input.Ref, Notice: "Unexpected conversion response. Inspect Outbox; do not repeat the send."}, nil
		}
		result := outboxDelivery(row)
		result.OriginalDraft = &input.Ref
		result.OriginalState = "converted"
		return result, nil
	}
	state, err := readIMAPDraft(ctx, s, input.Ref)
	if err != nil {
		return deliveryResult{}, err
	}
	if state.account.Trash <= 0 || state.account.Trash == state.account.Drafts {
		return deliveryResult{}, nextcloud.Unsupported
	}
	if len(state.content.To)+len(state.content.Cc)+len(state.content.Bcc) == 0 {
		return deliveryResult{}, nextcloud.InvalidArgument
	}
	p, err := payload(input.Ref.AccountID, state.content, state.specs)
	if err != nil {
		return deliveryResult{}, err
	}
	// Null sendAt excludes this message from findDue. Copy and verify before
	// retiring the IMAP original, and only then arm background delivery.
	resp, err := writeJSON(ctx, s, http.MethodPost, p, []int{http.StatusCreated}, "outbox")
	if err != nil {
		return deliveryResult{Status: "unknown", OriginalDraft: &input.Ref, OriginalState: "retained",
			Notice: "Preparing a paused outbox message failed or its response was lost. The original draft was not removed. Inspect Outbox for a paused copy before continuing."}, nil
	}
	row, err := decodeLocal(resp, input.Ref.AccountID, 0, 0)
	if err != nil {
		return deliveryResult{Status: "unknown", OriginalDraft: &input.Ref, OriginalState: "retained", Notice: "Outbox preparation returned an unexpected response. No original draft was removed; inspect Outbox."}, nil
	}
	result := outboxDelivery(row)
	result.OriginalDraft, result.OriginalState = &input.Ref, "retained"
	if row.SendAt != nil || !compositionMatches(row, p) {
		result.Status, result.Notice = "unknown", "Prepared outgoing message did not match the requested paused content. Original draft retained. Inspect the returned outbox ID; no delivery was explicitly scheduled by this tool."
		return result, nil
	}
	if _, err := moveMessageRequest(ctx, s, moveInput{MessageID: input.Ref.ID, MailboxID: state.account.Trash}); err != nil {
		result.OriginalState = "unknown"
		result.Status, result.Notice = "prepared", "Paused outgoing message exists, but retiring the original draft failed or is uncertain. Inspect both before scheduling; no delivery is scheduled."
		return result, nil
	}
	result.OriginalState = "retired"
	p = row.compose()
	p.SendAt = &sendAt
	resp, err = writeJSON(ctx, s, http.MethodPut, p, []int{http.StatusAccepted}, "outbox", strconv.Itoa(row.ID))
	if err != nil {
		result.Status, result.Notice = "unknown", "Original draft retired. Scheduling the prepared message failed or is uncertain; inspect the returned outbox ID. Do not resubmit the original draft."
		return result, nil
	}
	scheduled, err := decodeLocal(resp, row.AccountID, row.ID, 0)
	if err != nil {
		result.Status, result.Notice = "unknown", "Scheduling returned an unexpected result. Inspect the returned outbox ID; do not resubmit the draft."
		return result, nil
	}
	result = outboxDelivery(scheduled)
	result.OriginalDraft = &input.Ref
	result.OriginalState = "retired"
	if scheduled.SendAt == nil || *scheduled.SendAt != sendAt || !compositionMatches(scheduled, p) {
		result.Status, result.Notice = "unknown", "Scheduling returned a different composition or send time. Inspect the returned outbox ID immediately; do not submit another send."
	}
	return result, nil
}

func mutableOutbox(row localMessage) bool {
	// PUT resets upstream status to RAW, including dangerous uncertain/sent
	// outcomes. Restrict changes to untouched, paused or safely future messages.
	return !row.Failed && (row.Status == nil || *row.Status == 0) && (row.SendAt == nil || *row.SendAt > time.Now().Unix()+60)
}

func rescheduleOutbox(ctx context.Context, s *nextcloud.Session, input rescheduleInput) (deliveryResult, error) {
	sendAt, err := parseSendAt(input.SendAt, true)
	if err != nil {
		return deliveryResult{}, err
	}
	row, err := readOutbox(ctx, s, input.Ref)
	if err != nil {
		return deliveryResult{}, err
	}
	if !mutableOutbox(row) {
		return deliveryResult{}, nextcloud.Conflict
	}
	p := row.compose()
	p.SendAt = &sendAt
	resp, err := writeJSON(ctx, s, http.MethodPut, p, []int{http.StatusAccepted}, "outbox", strconv.Itoa(row.ID))
	if err != nil {
		result := outboxDelivery(row)
		result.Status, result.Notice = "unknown", "Rescheduling failed or is uncertain. Inspect this outbox ID before further action."
		return result, nil
	}
	updated, err := decodeLocal(resp, row.AccountID, row.ID, 0)
	if err != nil {
		return deliveryResult{Status: "unknown", Outbox: &input.Ref, Notice: "Unexpected rescheduling response. Inspect Outbox."}, nil
	}
	result := outboxDelivery(updated)
	if updated.SendAt == nil || *updated.SendAt != sendAt || !compositionMatches(updated, p) {
		result.Status, result.Notice = "unknown", "Rescheduling returned a different composition or time. Inspect this outbox ID; do not resubmit."
	}
	return result, nil
}

func cancelOutbox(ctx context.Context, s *nextcloud.Session, input outboxInput) (deliveryResult, error) {
	row, err := readOutbox(ctx, s, input.Ref)
	if err != nil {
		return deliveryResult{}, err
	}
	if !mutableOutbox(row) {
		return deliveryResult{}, nextcloud.Conflict
	}
	resp, err := writeJSON(ctx, s, http.MethodDelete, nil, []int{http.StatusAccepted}, "outbox", strconv.Itoa(row.ID))
	if err != nil || !successEnvelope(resp) {
		return deliveryResult{Status: "unknown", Outbox: &input.Ref, Notice: "Cancellation failed or is uncertain. Inspect Outbox; this is not a delivery recall."}, nil
	}
	return deliveryResult{Status: "canceled", Outbox: &input.Ref, Notice: "Pending outbox message and local attachments deleted. No delivery recall is possible; the upstream API has no atomic cancellation condition."}, nil
}
