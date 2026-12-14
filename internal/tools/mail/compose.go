package mail

import (
	"context"
	"encoding/json"
	"net/http"
	stdmail "net/mail"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const maxComposeBytes = 128 << 10
const maxComposeJSON = 192 << 10 // Reserve room below the runtime's 256 KiB output cap for refs and outcome details.

// Draft, IMAP cache and outbox IDs are different namespaces. Local drafts can
// migrate to IMAP without a correlation ID. Never guess a replacement ID.
type draftRef struct {
	Kind      string `json:"kind" jsonschema:"imap or local; never substitute an IMAP UID for a database ID"`
	ID        int    `json:"id" jsonschema:"Database ID in the indicated namespace"`
	AccountID int    `json:"account_id"`
}

type outboxRef struct {
	ID        int `json:"outbox_id"`
	AccountID int `json:"account_id"`
}

type draftBody struct {
	Text string  `json:"text" jsonschema:"Complete plain text body; empty is allowed"`
	HTML *string `json:"html,omitempty" jsonschema:"Complete HTML body; both alternatives are preserved"`
}

type draftAttachment struct {
	Kind string `json:"kind" jsonschema:"local or imap; use the reference returned with this draft"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PUT /drafts replaces every field. There is no GET for local drafts to merge.
type draftContent struct {
	Subject     string            `json:"subject"`
	Body        draftBody         `json:"body"`
	EditorBody  *string           `json:"editor_body" jsonschema:"Original local editor state or null; preserve it in complete local replacements"`
	To          []address         `json:"to"`
	Cc          []address         `json:"cc"`
	Bcc         []address         `json:"bcc"`
	InReplyTo   string            `json:"in_reply_to_message_id,omitempty" jsonschema:"RFC Message-ID, not a database ID"`
	Attachments []draftAttachment `json:"attachments" jsonschema:"Complete list; empty removes all attachments"`
	AliasID     *int              `json:"alias_id" jsonschema:"Configured sending alias ID or null for the primary account address"`
	Security    draftSecurity     `json:"security" jsonschema:"Complete composition options; required in local replacement snapshots"`
}

type draftSecurity struct {
	Sign          bool `json:"smime_sign"`
	Encrypt       bool `json:"smime_encrypt"`
	CertificateID *int `json:"smime_certificate_id"`
	PGPMIME       bool `json:"pgp_mime"`
	RequestMDN    bool `json:"request_read_receipt"`
	AIGenerated   bool `json:"ai_generated"`
}

type draftResult struct {
	Ref                *draftRef              `json:"ref,omitempty"`
	Content            *draftContent          `json:"content,omitempty"`
	State              string                 `json:"state" jsonschema:"draft, partial, or unknown"`
	PreviousRef        *draftRef              `json:"previous_ref,omitempty"`
	OriginalState      string                 `json:"original_state,omitempty" jsonschema:"retained, retired, or unknown, when replacing another draft"`
	UploadedAttachment *uploadedAttachmentRef `json:"uploaded_attachment,omitempty" jsonschema:"Confirmed local upload available for recovery; this does not assert that it is linked to the draft"`
	Notice             string                 `json:"notice,omitempty"`
}

type uploadedAttachmentRef struct {
	ID        int    `json:"attachment_id"`
	AccountID int    `json:"account_id"`
	Name      string `json:"name"`
}

type attachmentSpec struct {
	Type      string `json:"type"`
	ID        any    `json:"id"`
	MailboxID int    `json:"mailboxId,omitempty"`
	UID       int    `json:"uid,omitempty"`
	FileName  string `json:"fileName,omitempty"`
}

type composePayload struct {
	AccountID   int              `json:"accountId"`
	Subject     string           `json:"subject"`
	BodyPlain   *string          `json:"bodyPlain"`
	BodyHTML    *string          `json:"bodyHtml"`
	EditorBody  *string          `json:"editorBody"`
	IsHTML      bool             `json:"isHtml"`
	Sign        bool             `json:"smimeSign"`
	Encrypt     bool             `json:"smimeEncrypt"`
	To          []apiAddress     `json:"to"`
	Cc          []apiAddress     `json:"cc"`
	Bcc         []apiAddress     `json:"bcc"`
	Attachments []attachmentSpec `json:"attachments"`
	InReplyTo   *string          `json:"inReplyToMessageId"`
	SendAt      *int64           `json:"sendAt"`
	AliasID     *int             `json:"aliasId"`
	Certificate *int             `json:"smimeCertificateId"`
	RequestMDN  bool             `json:"requestMdn"`
	PGPMIME     bool             `json:"isPgpMime"`
	AIGenerated bool             `json:"isAiGenerated"`
}

type localAttachment struct {
	ID          int    `json:"id"`
	Name        string `json:"fileName"`
	MIME        string `json:"mimeType"`
	ContentID   string `json:"contentId"`
	Disposition string `json:"disposition"`
}

type localMessage struct {
	ID          int               `json:"id"`
	Type        int               `json:"type"`
	AccountID   int               `json:"accountId"`
	Subject     string            `json:"subject"`
	BodyPlain   *string           `json:"bodyPlain"`
	BodyHTML    *string           `json:"bodyHtml"`
	EditorBody  *string           `json:"editorBody"`
	IsHTML      bool              `json:"isHtml"`
	To          []apiAddress      `json:"to"`
	Cc          []apiAddress      `json:"cc"`
	Bcc         []apiAddress      `json:"bcc"`
	Attachments []localAttachment `json:"attachments"`
	InReplyTo   *string           `json:"inReplyToMessageId"`
	SendAt      *int64            `json:"sendAt"`
	Status      *int              `json:"status"`
	Failed      bool              `json:"failed"`
	AliasID     *int              `json:"aliasId"`
	Certificate *int              `json:"smimeCertificateId"`
	Sign        bool              `json:"smimeSign"`
	Encrypt     bool              `json:"smimeEncrypt"`
	RequestMDN  bool              `json:"requestMdn"`
	PGPMIME     bool              `json:"isPgpMime"`
	AIGenerated bool              `json:"isAiGenerated"`
}

type accountSettings struct {
	ID          int    `json:"id"`
	Email       string `json:"emailAddress"`
	Drafts      int    `json:"draftsMailboxId"`
	Trash       int    `json:"trashMailboxId"`
	Archive     int    `json:"archiveMailboxId"`
	IsDelegated *bool  `json:"isDelegated"`
}

func settings(ctx context.Context, s *nextcloud.Session, id int) (accountSettings, error) {
	if id <= 0 {
		return accountSettings{}, nextcloud.InvalidArgument
	}
	var rows []accountSettings
	if err := getJSON(ctx, s, nil, &rows, "accounts"); err != nil {
		return accountSettings{}, err
	}
	for _, row := range rows {
		if row.ID == id {
			return row, nil
		}
	}
	return accountSettings{}, nextcloud.NotFound
}

func validRef(ref draftRef) bool {
	return ref.ID > 0 && ref.AccountID > 0 && (ref.Kind == "local" || ref.Kind == "imap")
}

func recipientGroups(to, cc, bcc []address, requireTo bool) ([][]apiAddress, error) {
	if (requireTo && len(to) == 0) || len(to)+len(cc)+len(bcc) > 30 {
		return nil, nextcloud.InvalidArgument
	}
	groups := make([][]apiAddress, 0, 3)
	for _, field := range [][]address{to, cc, bcc} {
		group := []apiAddress{}
		for _, addr := range field {
			parsed, err := stdmail.ParseAddress(addr.Email)
			if err != nil || parsed.Name != "" || parsed.Address != addr.Email || len(addr.Email) > 320 ||
				len(addr.Name) > 128 || strings.ContainsAny(addr.Name, "\r\n\x00") || !utf8.ValidString(addr.Name) {
				return nil, nextcloud.InvalidArgument
			}
			group = append(group, apiAddress{Email: addr.Email, Label: addr.Name})
		}
		groups = append(groups, group)
	}
	return groups, nil
}

func payload(accountID int, content draftContent, specs []attachmentSpec) (composePayload, error) {
	if !compositionFits(content) {
		return composePayload{}, nextcloud.SizeLimit
	}
	if accountID <= 0 || len(content.Subject) > 998 || strings.ContainsAny(content.Subject, "\r\n\x00") ||
		!utf8.ValidString(content.Subject) || !validComposeBody(content.Body.Text) ||
		(content.Body.HTML != nil && !validComposeBody(*content.Body.HTML)) ||
		(content.EditorBody != nil && !validComposeBody(*content.EditorBody)) || len(specs) > 20 {
		return composePayload{}, nextcloud.InvalidArgument
	}
	groups, err := recipientGroups(content.To, content.Cc, content.Bcc, false)
	if err != nil {
		return composePayload{}, err
	}
	var reply *string
	if content.InReplyTo != "" {
		if formatMessageID(content.InReplyTo) == "" {
			return composePayload{}, nextcloud.InvalidArgument
		}
		reply = &content.InReplyTo
	}
	if specs == nil {
		specs = []attachmentSpec{}
	}
	if (content.AliasID != nil && *content.AliasID <= 0) || (content.Security.CertificateID != nil && *content.Security.CertificateID <= 0) {
		return composePayload{}, nextcloud.InvalidArgument
	}
	// This adapter does not generate signed/encrypted MIME or choose signing
	// certificates. Explicitly reject those requests instead of disabling them.
	if content.Security.Sign || content.Security.Encrypt || content.Security.PGPMIME || content.Security.CertificateID != nil {
		return composePayload{}, nextcloud.Unsupported
	}
	return composePayload{AccountID: accountID, Subject: content.Subject, BodyPlain: &content.Body.Text,
		BodyHTML: content.Body.HTML, EditorBody: content.EditorBody, IsHTML: content.Body.HTML != nil,
		To: groups[0], Cc: groups[1], Bcc: groups[2], Attachments: specs, InReplyTo: reply,
		AliasID: content.AliasID, RequestMDN: content.Security.RequestMDN, AIGenerated: content.Security.AIGenerated}, nil
}

func validComposeBody(value string) bool {
	return len(value) <= maxComposeBytes && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func localSpecs(attachments []draftAttachment) ([]attachmentSpec, error) {
	if len(attachments) > 20 {
		return nil, nextcloud.InvalidArgument
	}
	specs := []attachmentSpec{}
	seen := map[int]bool{}
	for _, attachment := range attachments {
		id, err := strconv.Atoi(attachment.ID)
		if attachment.Kind != "local" || err != nil || id <= 0 || seen[id] {
			return nil, nextcloud.InvalidArgument
		}
		seen[id] = true
		specs = append(specs, attachmentSpec{Type: "local", ID: id})
	}
	return specs, nil
}

func writeJSON(ctx context.Context, s *nextcloud.Session, method string, data any, expected []int, path ...string) (nextcloud.Response, error) {
	body, err := json.Marshal(data)
	if err != nil {
		return nextcloud.Response{}, nextcloud.InvalidArgument
	}
	return s.Request(ctx, nextcloud.Request{Method: method, Segments: mailPath(path...),
		Header: http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}},
		Body:   body, Expected: expected, MaxBytes: 2 << 20})
}

func emptyJSONResponse(resp nextcloud.Response) bool {
	var value any
	if json.Unmarshal(resp.Body, &value) != nil {
		return false
	}
	switch item := value.(type) {
	case []any:
		return len(item) == 0
	case map[string]any:
		return len(item) == 0
	default:
		return false
	}
}

func decodeLocal(resp nextcloud.Response, accountID, id, kind int) (localMessage, error) {
	var envelope struct {
		Status string       `json:"status"`
		Data   localMessage `json:"data"`
	}
	if json.Unmarshal(resp.Body, &envelope) != nil || envelope.Status != "success" ||
		envelope.Data.ID <= 0 || envelope.Data.AccountID != accountID || envelope.Data.Type != kind ||
		(id != 0 && envelope.Data.ID != id) {
		return localMessage{}, nextcloud.Unavailable
	}
	return envelope.Data, nil
}

func (row localMessage) content() draftContent {
	content := draftContent{Subject: row.Subject, Body: draftBody{HTML: row.BodyHTML}, EditorBody: row.EditorBody,
		To: composeAddresses(row.To), Cc: composeAddresses(row.Cc), Bcc: composeAddresses(row.Bcc), Attachments: []draftAttachment{}, AliasID: row.AliasID,
		Security: draftSecurity{Sign: row.Sign, Encrypt: row.Encrypt, CertificateID: row.Certificate, PGPMIME: row.PGPMIME, RequestMDN: row.RequestMDN, AIGenerated: row.AIGenerated}}
	if row.BodyPlain != nil {
		content.Body.Text = *row.BodyPlain
	}
	if row.InReplyTo != nil {
		content.InReplyTo = *row.InReplyTo
	}
	for _, attachment := range row.Attachments {
		content.Attachments = append(content.Attachments, draftAttachment{Kind: "local", ID: strconv.Itoa(attachment.ID), Name: clip(attachment.Name, 256)})
	}
	return content
}

func (row localMessage) compose() composePayload {
	specs := []attachmentSpec{}
	for _, attachment := range row.Attachments {
		specs = append(specs, attachmentSpec{Type: "local", ID: attachment.ID})
	}
	return composePayload{AccountID: row.AccountID, Subject: row.Subject,
		BodyPlain: row.BodyPlain, BodyHTML: row.BodyHTML, EditorBody: row.EditorBody, IsHTML: row.IsHTML,
		To: row.To, Cc: row.Cc, Bcc: row.Bcc, Attachments: specs, InReplyTo: row.InReplyTo,
		SendAt: row.SendAt, AliasID: row.AliasID, Certificate: row.Certificate,
		Sign: row.Sign, Encrypt: row.Encrypt, RequestMDN: row.RequestMDN, PGPMIME: row.PGPMIME, AIGenerated: row.AIGenerated}
}

func localDraftResult(row localMessage) draftResult {
	content := row.content()
	result := draftResult{Ref: &draftRef{Kind: "local", ID: row.ID, AccountID: row.AccountID}, Content: &content, State: "draft",
		Notice: "Local draft snapshot. Mail may move an idle local draft to IMAP after about five minutes, invalidating this ID; rediscover it in Drafts. This API has no local draft GET or migration mapping. That synchronization uses the primary account address and omits the selected sending alias, reply headers, and requested read receipt."}
	if !compositionFits(content) {
		result.Content, result.State, result.Notice = nil, "partial", "Draft exists, but its returned composition exceeds the output limit. Content is omitted so the recovery ref remains available. Inspect this draft in Nextcloud Mail before continuing."
	}
	return result
}

func compositionFits(content draftContent) bool {
	encoded, err := json.Marshal(content)
	return err == nil && len(encoded) <= maxComposeJSON
}

func composeAddresses(values []apiAddress) []address {
	out := make([]address, 0, len(values))
	for _, value := range values {
		out = append(out, address{Email: value.Email, Name: value.Label})
	}
	return out
}

func createLocalDraft(ctx context.Context, s *nextcloud.Session, p composePayload) (draftResult, error) {
	resp, err := writeJSON(ctx, s, http.MethodPost, p, []int{http.StatusCreated}, "drafts")
	if err != nil {
		return draftResult{}, err
	}
	row, err := decodeLocal(resp, p.AccountID, 0, 1)
	if err != nil {
		return draftResult{}, err
	}
	result := localDraftResult(row)
	if !compositionMatches(row, p) {
		result.State, result.Notice = "partial", "Nextcloud did not retain the complete requested composition. Draft was created; inspect or delete it before sending."
	}
	return result, nil
}

func compositionMatches(row localMessage, p composePayload) bool {
	stringEqual := func(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
	intEqual := func(a, b *int) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
	return row.AccountID == p.AccountID && row.Subject == p.Subject &&
		stringEqual(row.BodyPlain, p.BodyPlain) && stringEqual(row.BodyHTML, p.BodyHTML) &&
		stringEqual(row.EditorBody, p.EditorBody) &&
		stringEqual(row.InReplyTo, p.InReplyTo) && row.IsHTML == p.IsHTML &&
		slices.Equal(row.To, p.To) && slices.Equal(row.Cc, p.Cc) && slices.Equal(row.Bcc, p.Bcc) &&
		intEqual(row.AliasID, p.AliasID) && intEqual(row.Certificate, p.Certificate) &&
		row.Sign == p.Sign && row.Encrypt == p.Encrypt && row.PGPMIME == p.PGPMIME &&
		row.RequestMDN == p.RequestMDN && row.AIGenerated == p.AIGenerated && attachmentsMatch(row.Attachments, p.Attachments)
}

func attachmentsMatch(actual []localAttachment, wanted []attachmentSpec) bool {
	if len(actual) != len(wanted) {
		return false
	}
	ids := map[int]bool{}
	for _, attachment := range actual {
		if attachment.ID <= 0 || ids[attachment.ID] {
			return false
		}
		ids[attachment.ID] = true
	}
	for _, attachment := range wanted {
		if attachment.Type == "local" {
			id, ok := attachment.ID.(int)
			if !ok || !ids[id] {
				return false
			}
		}
	}
	return true
}
