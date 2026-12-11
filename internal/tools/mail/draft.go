package mail

import (
	"context"
	"encoding/json"
	"net/http"
	"net/mail"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type draftInput struct {
	AccountID int       `json:"account_id" jsonschema:"Mail account database ID from mail_list_accounts"`
	To        []address `json:"to" jsonschema:"Recipient addresses"`
	Cc        []address `json:"cc,omitempty"`
	Bcc       []address `json:"bcc,omitempty"`
	Subject   string    `json:"subject"`
	Body      string    `json:"body_text" jsonschema:"Plain text body"`
	ReplyTo   int       `json:"reply_to_message_id,omitempty" jsonschema:"Message database ID to reply to"`
}

type draftResult struct {
	ID        int    `json:"draft_id"`
	AccountID int    `json:"account_id"`
	Subject   string `json:"subject"`
}

func createDraft(ctx context.Context, s *nextcloud.Session, input draftInput) (draftResult, error) {
	if input.AccountID <= 0 || input.ReplyTo < 0 || len(input.To) == 0 ||
		len(input.To)+len(input.Cc)+len(input.Bcc) > 30 ||
		len(input.Subject) > 998 || strings.ContainsAny(input.Subject, "\r\n\x00") ||
		len(input.Body) > 32<<10 || strings.ContainsRune(input.Body, 0) {
		return draftResult{}, nextcloud.InvalidArgument
	}
	recipients := make([][]apiAddress, 0, 3)
	for _, field := range [][]address{input.To, input.Cc, input.Bcc} {
		group := []apiAddress{}
		for _, addr := range field {
			parsed, err := mail.ParseAddress(addr.Email)
			if err != nil || parsed.Name != "" || parsed.Address != addr.Email || len(addr.Email) > 320 ||
				len(addr.Name) > 128 || strings.ContainsAny(addr.Name, "\r\n\x00") {
				return draftResult{}, nextcloud.InvalidArgument
			}
			group = append(group, apiAddress{Email: addr.Email, Label: addr.Name})
		}
		recipients = append(recipients, group)
	}
	var reply string
	if input.ReplyTo != 0 {
		var row messageResponse
		if err := getJSON(ctx, s, nil, &row, "messages", strconv.Itoa(input.ReplyTo)); err != nil {
			return draftResult{}, err
		}
		reply = formatMessageID(row.MessageID)
		if row.DatabaseID != input.ReplyTo || reply == "" {
			return draftResult{}, nextcloud.Unsupported
		}
	}

	request := struct {
		AccountID int          `json:"accountId"`
		Subject   string       `json:"subject"`
		BodyPlain string       `json:"bodyPlain"`
		BodyHTML  *string      `json:"bodyHtml"`
		Editor    *string      `json:"editorBody"`
		IsHTML    bool         `json:"isHtml"`
		Sign      bool         `json:"smimeSign"`
		Encrypt   bool         `json:"smimeEncrypt"`
		To        []apiAddress `json:"to"`
		Cc        []apiAddress `json:"cc"`
		Bcc       []apiAddress `json:"bcc"`
		ReplyTo   string       `json:"inReplyToMessageId,omitempty"`
	}{
		AccountID: input.AccountID, Subject: input.Subject, BodyPlain: input.Body,
		To: recipients[0], Cc: recipients[1], Bcc: recipients[2], ReplyTo: reply,
	}
	body, err := json.Marshal(request)
	if err != nil {
		return draftResult{}, nextcloud.InvalidArgument
	}
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: http.MethodPost, Segments: mailPath("drafts"),
		Header: http.Header{"Content-Type": {"application/json"}}, Body: body,
		Expected: []int{http.StatusCreated}, MaxBytes: 128 << 10,
	})
	if err != nil {
		return draftResult{}, err
	}
	var response struct {
		Status string `json:"status"`
		Data   struct {
			ID        int `json:"id"`
			AccountID int `json:"accountId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &response); err != nil || response.Status != "success" ||
		response.Data.ID <= 0 || response.Data.AccountID != input.AccountID {
		return draftResult{}, nextcloud.Unavailable
	}
	return draftResult{ID: response.Data.ID, AccountID: input.AccountID, Subject: input.Subject}, nil
}
