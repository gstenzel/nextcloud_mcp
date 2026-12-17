package mail

import (
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	stdmail "net/mail"
	"net/textproto"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type imapDraft struct {
	content draftContent
	specs   []attachmentSpec
	account accountSettings
}

type composeMetadata struct {
	DatabaseID  int                  `json:"databaseId"`
	AccountID   int                  `json:"accountId"`
	MailboxID   int                  `json:"mailboxId"`
	UID         int                  `json:"uid"`
	Attachments []upstreamAttachment `json:"attachments"`
	Inline      []upstreamAttachment `json:"inlineAttachments"`
	PGP         bool                 `json:"isPgpMimeEncrypted"`
	SMIME       struct {
		Encrypted bool `json:"isEncrypted"`
		Signed    bool `json:"isSigned"`
	} `json:"smime"`
}

func readIMAPDraft(ctx context.Context, s *nextcloud.Session, ref draftRef) (imapDraft, error) {
	if !validRef(ref) || ref.Kind != "imap" {
		return imapDraft{}, nextcloud.InvalidArgument
	}
	var envelope messageResponse
	if err := getJSON(ctx, s, nil, &envelope, "messages", strconv.Itoa(ref.ID)); err != nil {
		return imapDraft{}, err
	}
	if envelope.DatabaseID != ref.ID || envelope.MailboxID <= 0 || !envelope.Flags["draft"] {
		return imapDraft{}, nextcloud.Conflict
	}
	account, err := settings(ctx, s, ref.AccountID)
	if err != nil {
		return imapDraft{}, err
	}
	if account.Drafts <= 0 || envelope.MailboxID != account.Drafts {
		return imapDraft{}, nextcloud.Conflict
	}
	var metadata composeMetadata
	if err := getJSON(ctx, s, nil, &metadata, "messages", strconv.Itoa(ref.ID), "body"); err != nil {
		return imapDraft{}, err
	}
	if metadata.DatabaseID != ref.ID || metadata.AccountID != ref.AccountID || metadata.MailboxID != account.Drafts || metadata.UID <= 0 {
		return imapDraft{}, nextcloud.Conflict
	}
	if metadata.PGP || metadata.SMIME.Encrypted || metadata.SMIME.Signed {
		return imapDraft{}, nextcloud.Unsupported
	}
	var source struct {
		Source *string `json:"source"`
	}
	if err := getJSON(ctx, s, nil, &source, "messages", strconv.Itoa(ref.ID), "source"); err != nil {
		return imapDraft{}, err
	}
	if source.Source == nil || len(*source.Source) > 1<<20 {
		return imapDraft{}, nextcloud.SizeLimit
	}
	content, attachmentCount, err := parseDraftMIME(*source.Source, account.Email)
	if err != nil {
		return imapDraft{}, err
	}
	if len(metadata.Attachments)+len(metadata.Inline) != attachmentCount || attachmentCount > 20 {
		return imapDraft{}, nextcloud.Unsupported
	}
	state := imapDraft{content: content, account: account, specs: []attachmentSpec{}}
	seen := map[string]bool{}
	for index, group := range [][]upstreamAttachment{metadata.Attachments, metadata.Inline} {
		for _, attachment := range group {
			id := mailID(attachment.ID)
			if id == "" || id == "0" || seen[id] {
				return imapDraft{}, nextcloud.Unsupported
			}
			seen[id] = true
			kind := "message-attachment"
			if index == 1 {
				kind = "message-attachment-inline"
			}
			state.specs = append(state.specs, attachmentSpec{Type: kind, ID: id, MailboxID: metadata.MailboxID, UID: metadata.UID})
			state.content.Attachments = append(state.content.Attachments, draftAttachment{Kind: "imap", ID: id, Name: clip(attachment.Name, 256)})
		}
	}
	if _, err := payload(ref.AccountID, state.content, state.specs); err != nil {
		return imapDraft{}, nextcloud.Unsupported
	}
	return state, nil
}

// Rendered /body content converts links, removes signatures and rewrites HTML.
// Mutations therefore use bounded raw MIME, never the reader's text preview.
// Unsupported MIME is rejected rather than silently flattened or decrypted.
func parseDraftMIME(raw, accountEmail string) (draftContent, int, error) {
	message, err := stdmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		return draftContent{}, 0, nextcloud.Unsupported
	}
	if message.Header.Get("Disposition-Notification-To") != "" || message.Header.Get("Resent-From") != "" {
		return draftContent{}, 0, nextcloud.Unsupported
	}
	// Neither draft-writing route accepts an explicit Reply-To header. Even a
	// subject-only edit would silently remove it when rebuilding the message.
	if _, explicitReplyTo := message.Header["Reply-To"]; explicitReplyTo {
		return draftContent{}, 0, nextcloud.Unsupported
	}
	from, err := message.Header.AddressList("From")
	if err != nil || len(from) != 1 || !strings.EqualFold(from[0].Address, accountEmail) {
		// Sending with a different alias or other origin needs an explicit alias
		// contract. Do not silently substitute the account's primary address.
		return draftContent{}, 0, nextcloud.Unsupported
	}
	content := draftContent{To: []address{}, Cc: []address{}, Bcc: []address{}, Attachments: []draftAttachment{}}
	content.Subject, err = new(mime.WordDecoder).DecodeHeader(message.Header.Get("Subject"))
	if err != nil {
		return draftContent{}, 0, nextcloud.Unsupported
	}
	for _, target := range []struct {
		header string
		dest   *[]address
	}{{"To", &content.To}, {"Cc", &content.Cc}, {"Bcc", &content.Bcc}} {
		if message.Header.Get(target.header) == "" {
			continue
		}
		values, err := message.Header.AddressList(target.header)
		if err != nil {
			return draftContent{}, 0, nextcloud.Unsupported
		}
		for _, value := range values {
			*target.dest = append(*target.dest, address{Email: value.Address, Name: value.Name})
		}
	}
	content.InReplyTo = strings.TrimSpace(message.Header.Get("In-Reply-To"))
	content.Security.AIGenerated = message.Header.Get("X-AI-Generated") == "1"
	if content.InReplyTo != "" && formatMessageID(content.InReplyTo) == "" {
		return draftContent{}, 0, nextcloud.Unsupported
	}
	// The native composer only accepts one inReplyTo string and regenerates
	// References from it. Reject multi-message chains that cannot be preserved.
	references := strings.TrimSpace(message.Header.Get("References"))
	if references != "" && references != content.InReplyTo {
		return draftContent{}, 0, nextcloud.Unsupported
	}
	parsed := parsedMIME{}
	if err := parsed.part(textproto.MIMEHeader(message.Header), message.Body, 0); err != nil {
		return draftContent{}, 0, err
	}
	content.Body = draftBody{Text: parsed.text, HTML: parsed.html}
	return content, parsed.attachments, nil
}

type parsedMIME struct {
	text        string
	html        *string
	hasText     bool
	attachments int
	parts       int
}

func (parsed *parsedMIME) part(header textproto.MIMEHeader, reader io.Reader, depth int) error {
	parsed.parts++
	if depth > 10 || parsed.parts > 60 {
		return nextcloud.Unsupported
	}
	contentType := header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain"
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nextcloud.Unsupported
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType == "text/plain" {
		format := strings.ToLower(params["format"])
		_, hasDelSp := params["delsp"]
		// Recreating flowed text as fixed text changes soft-line-break and
		// whitespace semantics. Native composition has no field to retain them.
		if (format != "" && format != "fixed") || hasDelSp {
			return nextcloud.Unsupported
		}
	}
	disposition, dispParams, err := mime.ParseMediaType(header.Get("Content-Disposition"))
	if err != nil && header.Get("Content-Disposition") != "" {
		return nextcloud.Unsupported
	}
	if disposition == "attachment" || dispParams["filename"] != "" || params["name"] != "" {
		parsed.attachments++
		return nil
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		if mediaType != "multipart/mixed" && mediaType != "multipart/alternative" && mediaType != "multipart/related" {
			return nextcloud.Unsupported
		}
		if params["boundary"] == "" {
			return nextcloud.Unsupported
		}
		parts := multipart.NewReader(reader, params["boundary"])
		for {
			part, err := parts.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return nextcloud.Unsupported
			}
			if err := parsed.part(part.Header, part, depth+1); err != nil {
				return err
			}
		}
	}
	if mediaType == "application/pkcs7-mime" || mediaType == "application/x-pkcs7-mime" || mediaType == "application/pgp-encrypted" {
		return nextcloud.Unsupported
	}
	if mediaType != "text/plain" && mediaType != "text/html" {
		parsed.attachments++
		return nil
	}
	charset := strings.ToLower(params["charset"])
	if charset != "" && charset != "us-ascii" && charset != "utf-8" {
		return nextcloud.Unsupported
	}
	switch strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding"))) {
	case "", "7bit", "8bit", "binary":
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, reader)
	case "quoted-printable":
		reader = quotedprintable.NewReader(reader)
	default:
		return nextcloud.Unsupported
	}
	body, err := io.ReadAll(io.LimitReader(reader, maxComposeBytes+1))
	if err != nil || !utf8.Valid(body) {
		return nextcloud.Unsupported
	}
	if len(body) > maxComposeBytes {
		return nextcloud.SizeLimit
	}
	value := string(body)
	if mediaType == "text/plain" {
		if parsed.hasText {
			return nextcloud.Unsupported
		}
		parsed.hasText, parsed.text = true, value
	} else {
		if parsed.html != nil {
			return nextcloud.Unsupported
		}
		parsed.html = &value
	}
	return nil
}
