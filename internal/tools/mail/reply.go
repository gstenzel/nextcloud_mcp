package mail

import (
	"context"
	stdmail "net/mail"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type replyInput struct {
	MessageID int    `json:"message_id"`
	Body      string `json:"body_text" jsonschema:"New reply text; no original text is silently quoted"`
	ReplyAll  bool   `json:"reply_all,omitempty"`
}

type forwardInput struct {
	MessageID int       `json:"message_id"`
	AccountID int       `json:"account_id" jsonschema:"Must be the original message's account"`
	To        []address `json:"to"`
	Cc        []address `json:"cc,omitempty"`
	Bcc       []address `json:"bcc,omitempty"`
	Body      string    `json:"body_text" jsonschema:"Introduction; the complete original message is attached as EML"`
}

func replyDraft(ctx context.Context, s *nextcloud.Session, input replyInput) (draftResult, error) {
	if input.MessageID <= 0 || !validComposeBody(input.Body) {
		return draftResult{}, nextcloud.InvalidArgument
	}
	var envelope messageResponse
	if err := getJSON(ctx, s, nil, &envelope, "messages", strconv.Itoa(input.MessageID)); err != nil {
		return draftResult{}, err
	}
	if envelope.DatabaseID != input.MessageID || formatMessageID(envelope.MessageID) == "" {
		return draftResult{}, nextcloud.Unsupported
	}
	var metadata composeMetadata
	if err := getJSON(ctx, s, nil, &metadata, "messages", strconv.Itoa(input.MessageID), "body"); err != nil {
		return draftResult{}, err
	}
	if metadata.DatabaseID != input.MessageID || metadata.AccountID <= 0 {
		return draftResult{}, nextcloud.Unavailable
	}
	account, err := settings(ctx, s, metadata.AccountID)
	if err != nil {
		return draftResult{}, err
	}
	var source struct {
		Source string `json:"source"`
	}
	if err := getJSON(ctx, s, nil, &source, "messages", strconv.Itoa(input.MessageID), "source"); err != nil {
		return draftResult{}, err
	}
	message, err := stdmail.ReadMessage(strings.NewReader(source.Source))
	if err != nil {
		return draftResult{}, nextcloud.Unsupported
	}
	header := "Reply-To"
	if message.Header.Get(header) == "" {
		header = "From"
	}
	recipients, err := message.Header.AddressList(header)
	if err != nil {
		return draftResult{}, nextcloud.Unsupported
	}
	content := draftContent{Subject: envelope.Subject, Body: draftBody{Text: input.Body}, To: []address{}, Cc: []address{}, Bcc: []address{}, InReplyTo: envelope.MessageID, Attachments: []draftAttachment{}}
	if !strings.HasPrefix(strings.ToLower(content.Subject), "re:") {
		content.Subject = "Re: " + content.Subject
	}
	seen := map[string]bool{strings.ToLower(account.Email): true}
	appendRecipients := func(target *[]address, values []*stdmail.Address) {
		for _, value := range values {
			key := strings.ToLower(value.Address)
			if !seen[key] {
				*target = append(*target, address{Email: value.Address, Name: value.Name})
				seen[key] = true
			}
		}
	}
	appendRecipients(&content.To, recipients)
	if input.ReplyAll {
		for _, header := range []string{"To", "Cc"} {
			if message.Header.Get(header) == "" {
				continue
			}
			values, err := message.Header.AddressList(header)
			if err != nil {
				return draftResult{}, nextcloud.Unsupported
			}
			appendRecipients(&content.Cc, values)
		}
	}
	if len(content.To)+len(content.Cc) == 0 {
		return draftResult{}, nextcloud.Unsupported
	}
	p, err := payload(account.ID, content, nil)
	if err != nil {
		return draftResult{}, err
	}
	return createLocalDraft(ctx, s, p)
}

func forwardDraft(ctx context.Context, s *nextcloud.Session, input forwardInput) (draftResult, error) {
	if input.MessageID <= 0 || input.AccountID <= 0 {
		return draftResult{}, nextcloud.InvalidArgument
	}
	var row messageResponse
	if err := getJSON(ctx, s, nil, &row, "messages", strconv.Itoa(input.MessageID)); err != nil {
		return draftResult{}, err
	}
	var metadata composeMetadata
	if err := getJSON(ctx, s, nil, &metadata, "messages", strconv.Itoa(input.MessageID), "body"); err != nil {
		return draftResult{}, err
	}
	if row.DatabaseID != input.MessageID || metadata.DatabaseID != input.MessageID || metadata.AccountID != input.AccountID {
		// AttachmentService uses the destination account's IMAP connection.
		return draftResult{}, nextcloud.Unsupported
	}
	subject := row.Subject
	if !strings.HasPrefix(strings.ToLower(subject), "fwd:") {
		subject = "Fwd: " + subject
	}
	content := draftContent{Subject: subject, Body: draftBody{Text: input.Body}, To: input.To, Cc: input.Cc, Bcc: input.Bcc, Attachments: []draftAttachment{}}
	p, err := payload(input.AccountID, content, []attachmentSpec{{Type: "message", ID: input.MessageID, FileName: "forwarded-message.eml"}})
	if err != nil {
		return draftResult{}, err
	}
	return createLocalDraft(ctx, s, p)
}
