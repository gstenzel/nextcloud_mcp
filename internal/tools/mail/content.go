package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type attachment struct {
	ID       string `json:"attachment_id"`
	Name     string `json:"name"`
	MIMEType string `json:"mime_type,omitempty"`
	Size     int64  `json:"size_bytes,omitempty"`
}

type bodyResult struct {
	Message     message      `json:"message"`
	Body        string       `json:"body_text"`
	Attachments []attachment `json:"attachments"`
	Truncated   bool         `json:"truncated"`
}

type attachmentInput struct {
	MessageID int    `json:"message_id" jsonschema:"Message database ID"`
	ID        string `json:"attachment_id" jsonschema:"Attachment ID from mail_get_message"`
	MaxBytes  int64  `json:"max_bytes,omitempty" jsonschema:"Maximum attachment bytes (maximum 65536)"`
}

type attachmentResult struct {
	Name     string `json:"name"`
	MIMEType string `json:"mime_type"`
	Size     int    `json:"size_bytes"`
	Bytes    string `json:"bytes_base64"`
}

type upstreamAttachment struct {
	ID       json.RawMessage `json:"id"`
	Name     string          `json:"fileName"`
	MIMEType string          `json:"mime"`
	Size     int64           `json:"size"`
}

type messageBody struct {
	messageResponse
	Body        *string              `json:"body"`
	Attachments []upstreamAttachment `json:"attachments"`
}

func readMessageBody(ctx context.Context, s *nextcloud.Session, id int) (messageBody, error) {
	var data messageBody
	if err := getJSON(ctx, s, nil, &data, "messages", strconv.Itoa(id), "body"); err != nil {
		return data, err
	}
	if data.DatabaseID != id || data.MailboxID <= 0 || data.Body == nil {
		return data, nextcloud.Unavailable
	}
	return data, nil
}

func getMessage(ctx context.Context, s *nextcloud.Session, input messageInput) (bodyResult, error) {
	out := bodyResult{Attachments: []attachment{}}
	if input.ID <= 0 || !validChars(input.MaxChars) {
		return out, nextcloud.InvalidArgument
	}
	data, err := readMessageBody(ctx, s, input.ID)
	if err != nil {
		return out, err
	}
	out.Message = data.public()
	// The Mail app can return linkified HTML even for a plaintext message.
	text, err := textOnly(*data.Body)
	if err != nil {
		return out, err
	}
	out.Body = clip(text, limitOrDefault(input.MaxChars, 8000))
	out.Truncated = out.Body != text || len(data.Attachments) > 100
	for _, raw := range data.Attachments[:min(len(data.Attachments), 100)] {
		if id := mailID(raw.ID); id != "" {
			out.Attachments = append(out.Attachments, attachment{
				ID: id, Name: clip(raw.Name, 512), MIMEType: clip(raw.MIMEType, 100), Size: max(0, raw.Size),
			})
		}
	}
	out.Message.HasAttachments = out.Message.HasAttachments || len(out.Attachments) > 0
	return out, nil
}

func textOnly(value string) (string, error) {
	tokenizer := html.NewTokenizer(strings.NewReader(value))
	tokenizer.SetMaxBuf(2 << 20)
	var out strings.Builder
	var hidden string
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			if !errors.Is(tokenizer.Err(), io.EOF) {
				return "", nextcloud.Unavailable
			}
			return strings.TrimSpace(out.String()), nil
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			switch string(name) {
			case "script", "style", "title":
				if hidden == "" {
					hidden = string(name)
				}
			case "br", "p", "li", "tr", "div":
				if hidden == "" {
					out.WriteByte('\n')
				}
			}
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			if string(name) == hidden {
				hidden = ""
			}
		case html.TextToken:
			if hidden == "" {
				out.Write(tokenizer.Text())
			}
		}
	}
}

func downloadAttachment(ctx context.Context, s *nextcloud.Session, input attachmentInput) (attachmentResult, error) {
	if input.MessageID <= 0 || len(input.ID) > 64 || !nextcloud.SegmentOK(input.ID) ||
		input.MaxBytes < 0 || input.MaxBytes > 64<<10 {
		return attachmentResult{}, nextcloud.InvalidArgument
	}
	limit := input.MaxBytes
	if limit == 0 {
		limit = 64 << 10
	}
	metadata, err := readMessageBody(ctx, s, input.MessageID)
	if err != nil {
		return attachmentResult{}, err
	}
	attachmentFound := false
	for _, attachment := range metadata.Attachments {
		if mailID(attachment.ID) == input.ID {
			if attachment.Size > limit {
				return attachmentResult{}, nextcloud.SizeLimit
			}
			attachmentFound = true
			break
		}
	}
	if !attachmentFound {
		return attachmentResult{}, nextcloud.NotFound
	}
	resp, err := s.Request(ctx, nextcloud.Request{
		Method:   http.MethodGet,
		Segments: mailPath("messages", strconv.Itoa(input.MessageID), "attachment", input.ID),
		Expected: []int{http.StatusOK}, MaxBytes: limit,
	})
	if err != nil {
		return attachmentResult{}, err
	}
	disposition, fields, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	if err != nil || disposition != "attachment" {
		return attachmentResult{}, nextcloud.Unavailable
	}
	mimeType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		mimeType = "application/octet-stream"
	}
	return attachmentResult{
		Name: clip(fields["filename"], 512), MIMEType: clip(mimeType, 100),
		Size: len(resp.Body), Bytes: base64.StdEncoding.EncodeToString(resp.Body),
	}, nil
}
