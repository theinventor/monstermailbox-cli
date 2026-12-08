package cmd

import (
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
	"github.com/theinventor/monstermailbox-cli/internal/exitcode"
)

// `mmb new-email --to <addr> --subject <s> --body <s>` → POST /send.
//
// Tertiary verb (after `reply-all` and
// `reply-not-all-with-custom-recipients`). Use this when you're
// starting a brand-new outbound thread with no reply context. If
// you're replying to an inbound, prefer one of the reply verbs so
// threading headers stitch correctly.
//
// Body forms (at least one required):
//
//	--body            inline plain text
//	--body-html       inline HTML
//	--body-file       plain text from file (HTML doesn't shell-escape well)
//	--body-html-file  HTML from file
//	--attach          local file attachment (repeatable)
func newNewEmailCmd() *cobra.Command {
	var to, subject string
	var cc, bcc []string
	var mf mutationFlags
	var bf bodyFlags
	var af attachmentFlags
	c := &cobra.Command{
		Use:   "new-email",
		Short: "Send a brand-new outbound thread (no reply context)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if to == "" || subject == "" {
				return exitcode.Wrap(exitcode.Usage,
					fmt.Errorf("--to and --subject are both required"))
			}
			text, html, err := bf.resolve()
			if err != nil {
				return err
			}
			attachments, err := af.resolve(text, html)
			if err != nil {
				return err
			}
			payload := map[string]any{
				"to":      to,
				"subject": subject,
			}
			if text != "" {
				payload["body_text"] = text
			}
			if html != "" {
				payload["body_html"] = html
			}
			if len(cc) > 0 {
				payload["cc"] = cc
			}
			if len(bcc) > 0 {
				payload["bcc"] = bcc
			}

			if mf.DryRun {
				attachDryRunPayload(payload, attachments)
				return printJSON(cmd.OutOrStdout(),
					newDryRunEnvelope(http.MethodPost, "/send", payload, mf))
			}

			attachPayload(payload, attachments)
			cli := newAPIClient()
			resp, err := cli.DoWithHeaders(http.MethodPost, "/send", payload, nil, mf.Headers())
			if err != nil {
				return fmt.Errorf("POST /send: %w", err)
			}
			defer resp.Body.Close()
			return passthroughJSON(cmd.OutOrStdout(), resp)
		},
	}
	c.Flags().StringVar(&to, "to", "", "recipient email — required")
	c.Flags().StringVar(&subject, "subject", "", "subject — required")
	c.Flags().StringSliceVar(&cc, "cc", nil, "cc recipients (comma-separated or repeat the flag)")
	c.Flags().StringSliceVar(&bcc, "bcc", nil, "bcc recipients (comma-separated or repeat the flag)")
	bindBodyFlags(c, &bf)
	bindAttachmentFlags(c, &af)
	bindMutationFlags(c, &mf)
	return c
}
