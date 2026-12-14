package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"strconv"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type sendInput struct {
	AccountID int       `json:"account_id"`
	From      string    `json:"from_email" jsonschema:"Account address or an alias configured for this account"`
	To        []address `json:"to"`
	Cc        []address `json:"cc,omitempty"`
	Bcc       []address `json:"bcc,omitempty"`
	Subject   string    `json:"subject"`
	Body      string    `json:"body"`
	Format    string    `json:"body_format,omitempty" jsonschema:"plain (default) or html"`
	ReplyTo   int       `json:"reply_to_message_id,omitempty"`
	Files     []string  `json:"attachment_paths,omitempty" jsonschema:"Nextcloud Files paths for a verified non-delegated account; at most 3 files, each at most 1 MiB"`
}

const publicSendRecovery = "Check the sending account's Sent and the account owner's Outbox before further action; mail_list_outbox does not include delegated accounts. Do not resend."

type deliveryResult struct {
	Status            string     `json:"status" jsonschema:"sent, queued, retrying, prepared, failed, canceled, or unknown; queued does not mean sent"`
	Outbox            *outboxRef `json:"outbox_ref,omitempty"`
	OriginalDraft     *draftRef  `json:"original_draft_ref,omitempty"`
	OriginalState     string     `json:"original_state,omitempty" jsonschema:"retained, retired, converted, or unknown"`
	DeliveryConfirmed bool       `json:"smtp_handoff_confirmed" jsonschema:"SMTP handoff confirmed; does not establish recipient delivery"`
	SentCopyPending   bool       `json:"sent_copy_pending"`
	SendAt            string     `json:"send_at,omitempty"`
	RetryPermitted    bool       `json:"retry_permitted" jsonschema:"Always false: inspect outbox state instead of resubmitting a send"`
	Notice            string     `json:"notice,omitempty"`
}

func sendMail(ctx context.Context, s *nextcloud.Session, input sendInput) (deliveryResult, error) {
	if input.AccountID <= 0 || input.ReplyTo < 0 || len(input.Files) > 3 || (input.Format != "" && input.Format != "plain" && input.Format != "html") {
		return deliveryResult{}, nextcloud.InvalidArgument
	}
	groups, err := recipientGroups(input.To, input.Cc, input.Bcc, true)
	if err != nil {
		return deliveryResult{}, err
	}
	if _, err := recipientGroups([]address{{Email: input.From}}, nil, nil, true); err != nil {
		return deliveryResult{}, err
	}
	if _, err := payload(input.AccountID, draftContent{Subject: input.Subject, Body: draftBody{Text: input.Body}, To: input.To, Cc: input.Cc, Bcc: input.Bcc}, nil); err != nil {
		return deliveryResult{}, err
	}
	var references string
	if input.ReplyTo > 0 {
		var message messageResponse
		if err := getJSON(ctx, s, nil, &message, "messages", strconv.Itoa(input.ReplyTo)); err != nil {
			return deliveryResult{}, err
		}
		if message.DatabaseID != input.ReplyTo || formatMessageID(message.MessageID) == "" {
			return deliveryResult{}, nextcloud.Unsupported
		}
		references = message.MessageID
	}
	data := struct {
		AccountID  int          `json:"accountId"`
		From       string       `json:"fromEmail"`
		Subject    string       `json:"subject"`
		Body       string       `json:"body"`
		IsHTML     bool         `json:"isHtml"`
		To         []apiAddress `json:"to"`
		Cc         []apiAddress `json:"cc"`
		Bcc        []apiAddress `json:"bcc"`
		References string       `json:"references,omitempty"`
	}{input.AccountID, input.From, input.Subject, input.Body, input.Format == "html", groups[0], groups[1], groups[2], references}
	body, err := json.Marshal(data)
	if err != nil {
		return deliveryResult{}, nextcloud.InvalidArgument
	}
	contentType := "application/json"
	if len(input.Files) > 0 {
		// In Mail v5.13.6, the public route stores uploads for the acting user,
		// but links them under the sending account owner. A delegated send can
		// otherwise report success after silently omitting those attachments.
		// AccountsController.index always provides this boolean; missing or null
		// is an unknown contract, never evidence that the account is owned.
		account, err := settings(ctx, s, input.AccountID)
		if err != nil {
			return deliveryResult{}, err
		}
		if account.IsDelegated == nil || *account.IsDelegated {
			return deliveryResult{}, nextcloud.Unsupported
		}
		// Read and validate all files before starting any mail write.
		files := make([]mailFile, 0, len(input.Files))
		for _, path := range input.Files {
			file, err := readMailFile(ctx, s, path)
			if err != nil {
				return deliveryResult{}, err
			}
			files = append(files, file)
		}
		var buffer bytes.Buffer
		writer := multipart.NewWriter(&buffer)
		fields := map[string]string{"accountId": strconv.Itoa(input.AccountID), "fromEmail": input.From,
			"subject": input.Subject, "body": input.Body, "isHtml": strconv.FormatBool(input.Format == "html")}
		if references != "" {
			fields["references"] = references
		}
		for key, value := range fields {
			if writer.WriteField(key, value) != nil {
				return deliveryResult{}, nextcloud.InvalidArgument
			}
		}
		for index, group := range groups {
			name := []string{"to", "cc", "bcc"}[index]
			for i, recipient := range group {
				prefix := name + "[" + strconv.Itoa(i) + "]"
				if writer.WriteField(prefix+"[email]", recipient.Email) != nil || writer.WriteField(prefix+"[label]", recipient.Label) != nil {
					return deliveryResult{}, nextcloud.InvalidArgument
				}
			}
		}
		for _, file := range files {
			if addFilePart(writer, "attachments[]", file) != nil {
				return deliveryResult{}, nextcloud.InvalidArgument
			}
		}
		if writer.Close() != nil {
			return deliveryResult{}, nextcloud.InvalidArgument
		}
		body, contentType = buffer.Bytes(), writer.FormDataContentType()
	}
	resp, err := s.Request(ctx, nextcloud.Request{Method: http.MethodPost,
		Segments: []string{"ocs", "v2.php", "apps", "mail", "message", "send"},
		Header:   http.Header{"Content-Type": {contentType}, "Accept": {"application/json"}}, Body: body,
		Expected: []int{200, 202, 400, 403, 404, 429, 500}, MaxBytes: 64 << 10})
	if err != nil {
		return deliveryResult{Status: "unknown", Notice: "The send request did not produce a reliable result. It may have been accepted. " + publicSendRecovery}, nil
	}
	return classifySend(resp), nil
}

func classifySend(resp nextcloud.Response) deliveryResult {
	unknown := deliveryResult{Status: "unknown", Notice: "Mail returned an ambiguous send result. This public route returns no outbox ID. " + publicSendRecovery}
	var envelope struct {
		OCS struct {
			Meta struct {
				Status  string          `json:"status"`
				Code    json.RawMessage `json:"statuscode"`
				Message string          `json:"message"`
			} `json:"meta"`
			Data json.RawMessage `json:"data"`
		} `json:"ocs"`
	}
	if json.Unmarshal(resp.Body, &envelope) != nil || len(envelope.OCS.Meta.Code) == 0 {
		return unknown
	}
	var code int
	if json.Unmarshal(envelope.OCS.Meta.Code, &code) != nil {
		var value string
		if json.Unmarshal(envelope.OCS.Meta.Code, &value) != nil {
			return unknown
		}
		var err error
		code, err = strconv.Atoi(value)
		if err != nil {
			return unknown
		}
	}
	if code != resp.Status && code != 100 && code != 200 {
		return unknown
	}
	var text string
	dataIsString := json.Unmarshal(envelope.OCS.Data, &text) == nil
	emptySuccess := dataIsString && text == ""
	if text == "" {
		text = envelope.OCS.Meta.Message
	}
	switch {
	case resp.Status == 200 && (code == 100 || code == 200) && envelope.OCS.Meta.Status == "ok" && emptySuccess:
		return deliveryResult{Status: "sent", DeliveryConfirmed: true, Notice: "SMTP handoff completed. The public API returns no outgoing message ID."}
	case resp.Status == 202 && text == "Email was sent but could not be copied to sent mailbox. Copying will be retried. Please check the logs.":
		return deliveryResult{Status: "sent", DeliveryConfirmed: true, SentCopyPending: true, Notice: "SMTP handoff completed. Nextcloud will retry saving the Sent copy. Do not send the message again."}
	case resp.Status == 500 && text == "SMTP error: could not send message. Message sending will be retried. Please check the logs.":
		return deliveryResult{Status: "retrying", Notice: "Nextcloud retained the outgoing message and will retry SMTP. " + publicSendRecovery}
	case resp.Status == 403 && text == "Configuration error: Cannot send message without sent mailbox.":
		return deliveryResult{Status: "retrying", Notice: "No Sent mailbox is configured. The outgoing message may remain eligible for background delivery after configuration is corrected. " + publicSendRecovery}
	case resp.Status == 404 && text == "Account not found.":
		return deliveryResult{Status: "failed", Notice: "The sending account was not found. No SMTP attempt was made by this route."}
	case resp.Status == 400 && text == "Recipients cannot be empty.":
		return deliveryResult{Status: "failed", Notice: "No recipients were accepted. No SMTP attempt was made by this route."}
	default:
		return unknown
	}
}
