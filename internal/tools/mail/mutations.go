package mail

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type flagChanges struct {
	Seen     *bool `json:"seen,omitempty"`
	Flagged  *bool `json:"flagged,omitempty"`
	Answered *bool `json:"answered,omitempty"`
}

type flagInput struct {
	MessageID int         `json:"message_id"`
	Flags     flagChanges `json:"flags" jsonschema:"Explicit assignments; omitted flags are preserved"`
}

type moveInput struct {
	MessageID int `json:"message_id"`
	MailboxID int `json:"destination_mailbox_id"`
}

type messageTarget struct {
	MessageID int `json:"message_id"`
	AccountID int `json:"account_id"`
}

func setFlags(ctx context.Context, s *nextcloud.Session, input flagInput) (mutationResult, error) {
	if input.MessageID <= 0 || (input.Flags.Seen == nil && input.Flags.Flagged == nil && input.Flags.Answered == nil) {
		return mutationResult{}, nextcloud.InvalidArgument
	}
	resp, err := writeJSON(ctx, s, http.MethodPut, struct {
		Flags flagChanges `json:"flags"`
	}{input.Flags}, []int{http.StatusOK},
		"messages", strconv.Itoa(input.MessageID), "flags")
	if err != nil {
		return mutationResult{}, err
	}
	if !emptyJSONResponse(resp) {
		return mutationResult{}, nextcloud.Unavailable
	}
	return mutationResult{State: "updated", Message: input.MessageID}, nil
}

func moveMessage(ctx context.Context, s *nextcloud.Session, input moveInput) (mutationResult, error) {
	if input.MessageID <= 0 || input.MailboxID <= 0 {
		return mutationResult{}, nextcloud.InvalidArgument
	}
	var row messageResponse
	if err := getJSON(ctx, s, nil, &row, "messages", strconv.Itoa(input.MessageID)); err != nil {
		return mutationResult{}, err
	}
	if row.DatabaseID != input.MessageID || row.MailboxID <= 0 {
		return mutationResult{}, nextcloud.Unavailable
	}
	if row.MailboxID == input.MailboxID {
		return mutationResult{State: "unchanged", Message: input.MessageID, Mailbox: input.MailboxID}, nil
	}
	return moveMessageRequest(ctx, s, input)
}

func moveMessageRequest(ctx context.Context, s *nextcloud.Session, input moveInput) (mutationResult, error) {
	resp, err := writeJSON(ctx, s, http.MethodPost, struct {
		Destination int `json:"destFolderId"`
	}{input.MailboxID},
		[]int{http.StatusOK}, "messages", strconv.Itoa(input.MessageID), "move")
	if err != nil {
		return mutationResult{}, err
	}
	if !emptyJSONResponse(resp) {
		return mutationResult{}, nextcloud.Unavailable
	}
	return mutationResult{State: "moved", Mailbox: input.MailboxID,
		Notice: "Message moved. The upstream API returns no new database ID. List or synchronize the destination mailbox before addressing the moved message; do not reuse the old ID."}, nil
}

func messageLocation(ctx context.Context, s *nextcloud.Session, input messageTarget) (messageResponse, accountSettings, error) {
	if input.MessageID <= 0 || input.AccountID <= 0 {
		return messageResponse{}, accountSettings{}, nextcloud.InvalidArgument
	}
	var row messageResponse
	if err := getJSON(ctx, s, nil, &row, "messages", strconv.Itoa(input.MessageID)); err != nil {
		return row, accountSettings{}, err
	}
	if row.DatabaseID != input.MessageID || row.MailboxID <= 0 {
		return row, accountSettings{}, nextcloud.Unavailable
	}
	account, err := settings(ctx, s, input.AccountID)
	if err != nil {
		return row, account, err
	}
	var boxes struct {
		Mailboxes []struct {
			ID        int `json:"databaseId"`
			AccountID int `json:"accountId"`
		} `json:"mailboxes"`
	}
	if err := getJSON(ctx, s, url.Values{"accountId": {strconv.Itoa(input.AccountID)}}, &boxes, "mailboxes"); err != nil {
		return row, account, err
	}
	for _, box := range boxes.Mailboxes {
		if box.ID == row.MailboxID && box.AccountID == input.AccountID {
			return row, account, nil
		}
	}
	return row, account, nextcloud.Conflict
}

func archiveMessage(ctx context.Context, s *nextcloud.Session, input messageTarget) (mutationResult, error) {
	row, account, err := messageLocation(ctx, s, input)
	if err != nil {
		return mutationResult{}, err
	}
	if account.Archive <= 0 {
		return mutationResult{}, nextcloud.Unsupported
	}
	if row.MailboxID == account.Archive {
		return mutationResult{State: "unchanged", Message: input.MessageID, Mailbox: account.Archive}, nil
	}
	return moveMessageRequest(ctx, s, moveInput{MessageID: input.MessageID, MailboxID: account.Archive})
}

func trashMessage(ctx context.Context, s *nextcloud.Session, input messageTarget) (mutationResult, error) {
	row, account, err := messageLocation(ctx, s, input)
	if err != nil {
		return mutationResult{}, err
	}
	if account.Trash <= 0 {
		return mutationResult{}, nextcloud.Unsupported
	}
	// DELETE toggles from Trash to permanent deletion upstream. Explicit MOVE
	// guarantees this tool never expunges an already trashed message.
	if row.MailboxID == account.Trash {
		return mutationResult{State: "unchanged", Message: input.MessageID, Mailbox: account.Trash}, nil
	}
	result, err := moveMessageRequest(ctx, s, moveInput{MessageID: input.MessageID, MailboxID: account.Trash})
	if err == nil {
		result.State = "trashed"
	}
	return result, err
}

func deleteMessage(ctx context.Context, s *nextcloud.Session, input messageTarget) (mutationResult, error) {
	row, account, err := messageLocation(ctx, s, input)
	if err != nil {
		return mutationResult{}, err
	}
	if account.Trash <= 0 || row.MailboxID != account.Trash {
		return mutationResult{}, nextcloud.Conflict
	}
	if err := deleteMessageRequest(ctx, s, input.MessageID); err != nil {
		return mutationResult{}, err
	}
	return mutationResult{State: "deleted", Notice: "Message permanently removed from Trash."}, nil
}

func deleteMessageRequest(ctx context.Context, s *nextcloud.Session, id int) error {
	resp, err := writeJSON(ctx, s, http.MethodDelete, nil, []int{http.StatusOK}, "messages", strconv.Itoa(id))
	if err != nil {
		return err
	}
	if !emptyJSONResponse(resp) {
		return nextcloud.Unavailable
	}
	return nil
}
