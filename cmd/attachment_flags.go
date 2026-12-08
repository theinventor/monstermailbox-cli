package cmd

import (
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/theinventor/monstermailbox-cli/internal/exitcode"
)

const (
	maxAttachments          = 10
	maxOutboundMessageBytes = 10_000_000
	maxOutboundBodyBytes    = 5_000_000
)

var blockedAttachmentExtensions = map[string]struct{}{
	".app": {}, ".bat": {}, ".bin": {}, ".cmd": {}, ".com": {}, ".cpl": {},
	".dll": {}, ".dmg": {}, ".exe": {}, ".hta": {}, ".iso": {}, ".jar": {},
	".js": {}, ".jse": {}, ".lnk": {}, ".msi": {}, ".ps1": {}, ".scr": {},
	".sh": {}, ".vbe": {}, ".vbs": {}, ".wsf": {},
}

var archiveAttachmentExtensions = map[string]struct{}{
	".7z": {}, ".bz2": {}, ".gz": {}, ".rar": {}, ".tar": {}, ".tgz": {},
	".xz": {}, ".zip": {},
}

// attachmentFlags is shared by outbound send commands. The server contract is:
// attachments: [{ filename, content_type, size, content_base64 }].
//
// Dry-runs must not print attachment bytes, so callers should use the
// metadata-only dry-run payload instead of the live payload.
type attachmentFlags struct {
	Paths []string
}

type outboundAttachment struct {
	Filename      string `json:"filename"`
	ContentType   string `json:"content_type"`
	Size          int64  `json:"size"`
	ContentBase64 string `json:"content_base64"`
}

type attachmentSummary struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

func bindAttachmentFlags(c *cobra.Command, af *attachmentFlags) {
	c.Flags().StringArrayVar(&af.Paths, "attach", nil, "attach a local file (max 10 files; body and Base64 attachments must fit within 10 MB)")
	c.Flags().StringArrayVar(&af.Paths, "attachment", nil, "alias for --attach")
}

func (af attachmentFlags) resolve(text, html string) ([]outboundAttachment, error) {
	if err := validateOutboundSize(text, html, nil); err != nil {
		return nil, err
	}
	if len(af.Paths) > maxAttachments {
		return nil, exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachments exceed count limit of %d", maxAttachments))
	}

	attachments := make([]outboundAttachment, 0, len(af.Paths))
	remaining := int64(maxOutboundMessageBytes - len(text) - len(html))
	for _, path := range af.Paths {
		// Base64 uses four bytes for each group of three raw bytes,
		// including a final padded group. Check the file before encoding.
		attachment, err := readAttachment(path, remaining/4*3)
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(attachment.ContentBase64))
		attachments = append(attachments, attachment)
	}
	return attachments, nil
}

func validateOutboundSize(text, html string, attachments []outboundAttachment) error {
	total := len(text) + len(html)
	for _, attachment := range attachments {
		total += len(attachment.ContentBase64)
	}
	if total > maxOutboundMessageBytes {
		return exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("message exceeds the 10 MB size limit after attachment encoding and would be rejected; shorten the message or shrink or remove attachments"))
	}
	if len(text) > maxOutboundBodyBytes || len(html) > maxOutboundBodyBytes {
		return exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("message body exceeds the 5 MB size limit and would be rejected; shorten the plain-text or HTML body"))
	}
	return nil
}

func readAttachment(path string, maxBytes int64) (outboundAttachment, error) {
	filename := filepath.Base(path)
	if err := validateAttachmentFilename(filename); err != nil {
		return outboundAttachment{}, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return outboundAttachment{}, exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("read attachment %s: %w", filename, err))
	}
	if info.IsDir() {
		return outboundAttachment{}, exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachment %s is a directory; pass a file path", filename))
	}
	if !info.Mode().IsRegular() {
		return outboundAttachment{}, exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachment %s must be a regular file", filename))
	}
	sizeError := func() error {
		return exitcode.Wrap(exitcode.Usage, fmt.Errorf("attachment %q is too large for this email; the server would reject messages over 10 MB after encoding. Shrink or remove the attachment and try again", filename))
	}
	if info.Size() > maxBytes {
		return outboundAttachment{}, sizeError()
	}

	file, err := os.Open(path)
	if err != nil {
		return outboundAttachment{}, exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("read attachment %s: %w", filename, err))
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return outboundAttachment{}, exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("read attachment %s: %w", filename, err))
	}
	if int64(len(raw)) > maxBytes {
		return outboundAttachment{}, sizeError()
	}

	return outboundAttachment{
		Filename:      filename,
		ContentType:   detectAttachmentContentType(filename, raw),
		Size:          int64(len(raw)),
		ContentBase64: base64.StdEncoding.EncodeToString(raw),
	}, nil
}

func validateAttachmentFilename(filename string) error {
	if filename == "" || filename == "." || filename == string(filepath.Separator) {
		return exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachment filename is empty; pass a normal file path"))
	}
	if filename != filepath.Base(filename) || strings.ContainsAny(filename, `/\`) {
		return exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachment filename %q is unsafe; pass a local file with no path separators in its name", filename))
	}
	for _, r := range filename {
		if unicode.IsControl(r) {
			return exitcode.Wrap(exitcode.Usage,
				fmt.Errorf("attachment filename %q contains control characters", filename))
		}
	}

	exts := attachmentExtensions(filename)
	if len(exts) == 0 {
		return nil
	}
	last := exts[len(exts)-1]
	if _, blocked := blockedAttachmentExtensions[last]; blocked {
		return exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachment %s has blocked file extension %s", filename, last))
	}
	if hasNestedArchiveExtensions(exts) {
		return exitcode.Wrap(exitcode.Usage,
			fmt.Errorf("attachment %s looks like an archive inside an archive; send a single archive file instead", filename))
	}
	for _, ext := range exts[:len(exts)-1] {
		if _, blocked := blockedAttachmentExtensions[ext]; blocked {
			return exitcode.Wrap(exitcode.Usage,
				fmt.Errorf("attachment %s has unsafe double extension %s", filename, ext))
		}
	}
	return nil
}

func attachmentExtensions(filename string) []string {
	parts := strings.Split(filename, ".")
	if len(parts) < 2 {
		return nil
	}
	exts := make([]string, 0, len(parts)-1)
	for _, part := range parts[1:] {
		if part == "" {
			continue
		}
		exts = append(exts, "."+strings.ToLower(part))
	}
	return exts
}

func hasNestedArchiveExtensions(exts []string) bool {
	if len(exts) == 2 && exts[0] == ".tar" {
		switch exts[1] {
		case ".bz2", ".gz", ".xz":
			return false
		}
	}
	archives := 0
	for _, ext := range exts {
		if _, ok := archiveAttachmentExtensions[ext]; ok {
			archives++
		}
	}
	return archives > 1
}

func detectAttachmentContentType(filename string, raw []byte) string {
	if extType := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))); extType != "" {
		return normalizeAttachmentContentType(extType)
	}
	if len(raw) == 0 {
		return "application/octet-stream"
	}
	return normalizeAttachmentContentType(http.DetectContentType(raw))
}

func normalizeAttachmentContentType(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err == nil && mediaType != "" {
		return canonicalAttachmentContentType(mediaType)
	}
	if beforeParam, _, ok := strings.Cut(contentType, ";"); ok {
		contentType = beforeParam
	}
	contentType = strings.TrimSpace(contentType)
	if contentType == "" {
		return "application/octet-stream"
	}
	return canonicalAttachmentContentType(contentType)
}

func canonicalAttachmentContentType(contentType string) string {
	switch strings.ToLower(contentType) {
	case "application/x-zip-compressed":
		return "application/zip"
	default:
		return strings.ToLower(contentType)
	}
}

func attachPayload(payload map[string]any, attachments []outboundAttachment) {
	if len(attachments) > 0 {
		payload["attachments"] = attachments
	}
}

func attachDryRunPayload(payload map[string]any, attachments []outboundAttachment) {
	if len(attachments) == 0 {
		return
	}
	summaries := make([]attachmentSummary, 0, len(attachments))
	for _, a := range attachments {
		summaries = append(summaries, attachmentSummary{
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
		})
	}
	payload["attachments"] = summaries
}
