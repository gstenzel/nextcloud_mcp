package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type attachFileInput struct {
	Ref      draftRef      `json:"ref"`
	FilePath string        `json:"file_path" jsonschema:"Nextcloud Files path; maximum 1 MiB per attachment"`
	Snapshot *draftContent `json:"local_snapshot,omitempty" jsonschema:"Complete current content required for local drafts; rejected for IMAP refs"`
}

type removeAttachmentInput struct {
	Ref          draftRef      `json:"ref"`
	AttachmentID string        `json:"attachment_id" jsonschema:"Exact local attachment ID or IMAP part ID returned with this draft"`
	Snapshot     *draftContent `json:"local_snapshot,omitempty" jsonschema:"Complete current content required for local drafts; rejected for IMAP refs"`
}

type saveAttachmentInput struct {
	MessageID    int    `json:"message_id"`
	AttachmentID string `json:"attachment_id" jsonschema:"One declared attachment ID; not the upstream bulk sentinel 0"`
	Directory    string `json:"directory" jsonschema:"Existing Nextcloud Files directory; root is /"`
}

type mailFile struct {
	name, mime string
	bytes      []byte
}

func fileSegments(value string, allowRoot bool) ([]string, error) {
	if len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n\\") {
		return nil, nextcloud.InvalidArgument
	}
	value = strings.TrimPrefix(value, "/")
	if value == "" {
		if allowRoot {
			return []string{}, nil
		}
		return nil, nextcloud.InvalidArgument
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if !nextcloud.SegmentOK(part) {
			return nil, nextcloud.InvalidArgument
		}
	}
	return parts, nil
}

func readMailFile(ctx context.Context, s *nextcloud.Session, path string) (mailFile, error) {
	parts, err := fileSegments(path, false)
	if err != nil {
		return mailFile{}, err
	}
	if !nextcloud.SegmentOK(s.UserID) {
		return mailFile{}, nextcloud.InvalidArgument
	}
	resp, err := s.Request(ctx, nextcloud.Request{Method: http.MethodGet,
		Segments: append([]string{"remote.php", "dav", "files", s.UserID}, parts...), Expected: []int{http.StatusOK}, MaxBytes: 1 << 20})
	if err != nil {
		return mailFile{}, err
	}
	if len(resp.Body) > 1<<20 {
		return mailFile{}, nextcloud.SizeLimit
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType == "" {
		mediaType = "application/octet-stream"
	}
	return mailFile{name: parts[len(parts)-1], mime: mediaType, bytes: resp.Body}, nil
}

func addFilePart(writer *multipart.Writer, field string, file mailFile) error {
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": field, "filename": file.name}))
	header.Set("Content-Type", file.mime)
	part, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	_, err = part.Write(file.bytes)
	return err
}

func uploadAttachment(ctx context.Context, s *nextcloud.Session, accountID int, file mailFile) (localAttachment, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if writer.WriteField("accountId", strconv.Itoa(accountID)) != nil || addFilePart(writer, "attachment", file) != nil || writer.Close() != nil {
		return localAttachment{}, nextcloud.InvalidArgument
	}
	resp, err := s.Request(ctx, nextcloud.Request{Method: http.MethodPost, Segments: mailPath("attachments"),
		Header: http.Header{"Content-Type": {writer.FormDataContentType()}, "Accept": {"application/json"}}, Body: body.Bytes(),
		Expected: []int{http.StatusCreated}, MaxBytes: 64 << 10})
	if err != nil {
		return localAttachment{}, err
	}
	var attachment localAttachment
	if json.Unmarshal(resp.Body, &attachment) != nil || attachment.ID <= 0 || attachment.Name != file.name {
		return localAttachment{}, nextcloud.Unavailable
	}
	return attachment, nil
}

func attachmentDraft(ctx context.Context, s *nextcloud.Session, ref draftRef, snapshot *draftContent) (imapDraft, error) {
	if !validRef(ref) {
		return imapDraft{}, nextcloud.InvalidArgument
	}
	if ref.Kind == "imap" {
		if snapshot != nil {
			return imapDraft{}, nextcloud.InvalidArgument
		}
		state, err := readIMAPDraft(ctx, s, ref)
		if err == nil && state.account.Trash <= 0 {
			err = nextcloud.Unsupported
		}
		return state, err
	}
	if snapshot == nil {
		return imapDraft{}, nextcloud.Unsupported
	}
	specs, err := localSpecs(snapshot.Attachments)
	if err != nil {
		return imapDraft{}, err
	}
	if _, err := payload(ref.AccountID, *snapshot, specs); err != nil {
		return imapDraft{}, err
	}
	return imapDraft{content: *snapshot, specs: specs}, nil
}

func attachFile(ctx context.Context, s *nextcloud.Session, input attachFileInput) (draftResult, error) {
	state, err := attachmentDraft(ctx, s, input.Ref, input.Snapshot)
	if err != nil {
		return draftResult{}, err
	}
	if len(state.specs) >= 20 {
		return draftResult{}, nextcloud.SizeLimit
	}
	file, err := readMailFile(ctx, s, input.FilePath)
	if err != nil {
		return draftResult{}, err
	}
	attachment, err := uploadAttachment(ctx, s, input.Ref.AccountID, file)
	if err != nil {
		return draftResult{}, err
	}
	state.specs = append(state.specs, attachmentSpec{Type: "local", ID: attachment.ID})
	state.content.Attachments = append(state.content.Attachments, draftAttachment{Kind: "local", ID: strconv.Itoa(attachment.ID), Name: attachment.Name})
	var result draftResult
	if input.Ref.Kind == "local" {
		result, err = updateDraft(ctx, s, updateDraftInput{Ref: input.Ref, Replacement: &state.content})
	} else {
		result, err = replaceIMAPWithLocal(ctx, s, input.Ref, state)
	}
	if err != nil {
		result = draftResult{Ref: &input.Ref, State: "partial", OriginalState: "unknown",
			Notice: "File was uploaded as a local attachment, but linking it to the draft failed or is uncertain. No current draft snapshot is asserted."}
	}
	if result.State != "draft" {
		// Upload and linking are independent. Retain the successful upload even
		// when linking returned 2xx but verification found it missing. Never add
		// it to the server's returned attachment list merely to retain its ID.
		result.UploadedAttachment = &uploadedAttachmentRef{ID: attachment.ID, AccountID: input.Ref.AccountID, Name: clip(attachment.Name, 256)}
		result.Notice += " The uploaded_attachment reference is available for recovery; it does not confirm linkage to this draft."
	}
	return result, nil
}

func removeAttachment(ctx context.Context, s *nextcloud.Session, input removeAttachmentInput) (draftResult, error) {
	state, err := attachmentDraft(ctx, s, input.Ref, input.Snapshot)
	if err != nil {
		return draftResult{}, err
	}
	index := -1
	for i, attachment := range state.content.Attachments {
		if attachment.ID == input.AttachmentID {
			index = i
			break
		}
	}
	if index < 0 {
		return draftResult{}, nextcloud.NotFound
	}
	state.content.Attachments = append(state.content.Attachments[:index:index], state.content.Attachments[index+1:]...)
	state.specs = append(state.specs[:index:index], state.specs[index+1:]...)
	if input.Ref.Kind == "local" {
		return updateDraft(ctx, s, updateDraftInput{Ref: input.Ref, Replacement: &state.content})
	}
	return replaceIMAPWithLocal(ctx, s, input.Ref, state)
}

func saveAttachment(ctx context.Context, s *nextcloud.Session, input saveAttachmentInput) (mutationResult, error) {
	if input.MessageID <= 0 || input.AttachmentID == "0" || !nextcloud.SegmentOK(input.AttachmentID) {
		return mutationResult{}, nextcloud.InvalidArgument
	}
	parts, err := fileSegments(input.Directory, true)
	if err != nil {
		return mutationResult{}, err
	}
	var metadata composeMetadata
	if err := getJSON(ctx, s, nil, &metadata, "messages", strconv.Itoa(input.MessageID), "body"); err != nil {
		return mutationResult{}, err
	}
	if metadata.DatabaseID != input.MessageID {
		return mutationResult{}, nextcloud.Unavailable
	}
	found := false
	for _, attachment := range append(metadata.Attachments, metadata.Inline...) {
		if mailID(attachment.ID) == input.AttachmentID {
			found = true
			break
		}
	}
	if !found {
		return mutationResult{}, nextcloud.NotFound
	}
	directory := "/" + strings.Join(parts, "/")
	resp, err := writeJSON(ctx, s, http.MethodPost, struct {
		Path string `json:"targetPath"`
	}{directory}, []int{http.StatusOK},
		"messages", strconv.Itoa(input.MessageID), "attachment", input.AttachmentID)
	if err != nil {
		return mutationResult{}, err
	}
	if !emptyJSONResponse(resp) {
		return mutationResult{}, nextcloud.Unavailable
	}
	return mutationResult{State: "saved", Notice: "Attachment saved in " + directory + ". Nextcloud chooses an unused filename; this route does not return the final path. List the directory to discover it."}, nil
}
