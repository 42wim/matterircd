package irckit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/media"
	"github.com/42wim/matterircd/utils"
)

const downloadCommandTimeout = 60 * time.Second

func showDownloadUsage(u *User, toUser *User) {
	u.MsgUser(toUser, "usage: DOWNLOAD <msgID> [index|all] | DOWNLOAD LIST <msgID>")
	u.MsgUser(toUser, "e.g. DOWNLOAD @@g5vvo")
	u.MsgUser(toUser, "e.g. DOWNLOAD @@g5vvo 1")
	u.MsgUser(toUser, "e.g. DOWNLOAD @@g5vvo all")
	u.MsgUser(toUser, "e.g. DOWNLOAD LIST @@g5vvo")
}

func downloadAttachmentCmd(u *User, toUser *User, args []string, service string) {
	br := u.currentBridge()
	if br == nil {
		return
	}

	dl, ok := br.(bridge.AttachmentDownloader)
	if !ok {
		u.MsgUser(toUser, "attachment download is not supported by this service")

		return
	}

	if len(args) == 0 || strings.EqualFold(args[0], helpArg) {
		showDownloadUsage(u, toUser)

		return
	}

	if strings.EqualFold(args[0], "list") {
		if len(args) < 2 {
			showDownloadUsage(u, toUser)

			return
		}

		downloadListCmd(u, toUser, br, dl, args[1], service)

		return
	}

	postID, _, ambErr := resolveServicePostID(u, service, args[0])
	if ambErr != nil {
		u.MsgUser(toUser, ambErr.Error())

		return
	}

	if postID == "" {
		showDownloadUsage(u, toUser)

		return
	}

	selector := ""
	if len(args) > 1 {
		selector = args[1]
	}

	downloadSelectedAttachmentsCmd(u, toUser, br, dl, postID, args[0], selector)
}

func downloadSelectedAttachmentsCmd(
	u *User,
	toUser *User,
	br bridge.Bridger,
	dl bridge.AttachmentDownloader,
	postID, rawID, selector string,
) {
	dlCtx, cancel := context.WithTimeout(u.ctx, downloadCommandTimeout)
	defer cancel()

	infos, err := dl.ListAttachments(dlCtx, postID)
	if err != nil {
		u.MsgUser(toUser, formatAttachmentError(err))

		return
	}

	if len(infos) == 0 {
		u.MsgUser(toUser, "no attachments found for message")

		return
	}

	indices, ok := resolveAttachmentIndices(u, toUser, br, infos, rawID, selector)
	if !ok {
		return
	}

	mediaCfg := u.cfg.Media()
	if strings.TrimSpace(mediaCfg.Dir) == "" {
		reportNoMediaDir(u, toUser, br, infos, indices)

		return
	}

	saveSelectedAttachments(dlCtx, u, toUser, dl, mediaCfg, postID, indices)
}

func downloadListCmd(u *User, toUser *User, br bridge.Bridger, dl bridge.AttachmentDownloader, rawID, service string) {
	postID, _, ambErr := resolveServicePostID(u, service, rawID)
	if ambErr != nil {
		u.MsgUser(toUser, ambErr.Error())

		return
	}

	if postID == "" {
		showDownloadUsage(u, toUser)

		return
	}

	dlCtx, cancel := context.WithTimeout(u.ctx, downloadCommandTimeout)
	defer cancel()

	infos, err := dl.ListAttachments(dlCtx, postID)
	if err != nil {
		u.MsgUser(toUser, formatAttachmentError(err))

		return
	}

	if len(infos) == 0 {
		u.MsgUser(toUser, "no attachments found for message")

		return
	}

	fc := br.FormatterConfig()
	for _, info := range infos {
		u.MsgUser(toUser, formatAttachmentListLine(info, fc))
	}
}

func resolveAttachmentIndices(
	u *User,
	toUser *User,
	br bridge.Bridger,
	infos []bridge.AttachmentInfo,
	rawID, selector string,
) ([]int, bool) {
	if selector == "" {
		if len(infos) == 1 {
			return []int{0}, true
		}

		fc := br.FormatterConfig()

		u.MsgUser(toUser, fmt.Sprintf("Message has %d attachments; specify an index (1-%d) or \"all\" (e.g. DOWNLOAD %s 1):", len(infos), len(infos), rawID))

		for _, info := range infos {
			u.MsgUser(toUser, formatAttachmentListLine(info, fc))
		}

		return nil, false
	}

	if strings.EqualFold(selector, "all") {
		indices := make([]int, len(infos))
		for i := range infos {
			indices[i] = i
		}

		return indices, true
	}

	n, err := strconv.Atoi(selector)
	if err != nil || n < 1 || n > len(infos) {
		u.MsgUser(toUser, fmt.Sprintf("invalid attachment index %q (expected 1-%d or \"all\")", selector, len(infos)))

		return nil, false
	}

	return []int{n - 1}, true
}

func reportNoMediaDir(u *User, toUser *User, br bridge.Bridger, infos []bridge.AttachmentInfo, indices []int) {
	fc := br.FormatterConfig()
	shownURL := false

	for _, idx := range indices {
		info := infos[idx]
		if info.URL != "" {
			u.MsgUser(toUser, formatAttachmentListLine(info, fc))

			shownURL = true
		}
	}

	if shownURL {
		u.MsgUser(toUser, "media.Dir is not configured; set [media] Dir in matterircd.toml to save files to disk")

		return
	}

	u.MsgUser(toUser, "media.Dir is not configured; set [media] Dir in matterircd.toml (or enable [media] HTTP server)")
}

func saveSelectedAttachments(
	ctx context.Context,
	u *User,
	toUser *User,
	dl bridge.AttachmentDownloader,
	mediaCfg *config.MediaConfig,
	postID string,
	indices []int,
) {
	for _, idx := range indices {
		info, data, err := dl.DownloadAttachment(ctx, postID, idx)
		if err != nil {
			u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(err)))

			continue
		}

		if mediaCfg.MaxSize > 0 && int64(len(data)) > mediaCfg.MaxSize {
			u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(bridge.ErrAttachmentTooLarge)))

			continue
		}

		savedPath, err := media.SaveFile(mediaCfg.Dir, info.Filename, info.ContentType, data)
		if err != nil {
			u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: failed to save file: %s", idx+1, err.Error()))

			continue
		}

		meta := formatSavedMeta(info.ContentType, int64(len(data)))
		u.MsgUser(toUser, fmt.Sprintf("Saved attachment [%d] to %s (%s)", idx+1, savedPath, meta))

		if info.URL != "" {
			u.MsgUser(toUser, "URL: "+info.URL)
		}
	}
}

func formatAttachmentListLine(info bridge.AttachmentInfo, fc *config.FormatterConfig) string {
	idxPrefix := fmt.Sprintf("[%d] ", info.Index+1)
	if info.URL != "" {
		f := &bridge.File{
			Name:     info.Filename,
			Size:     info.Size,
			URL:      info.URL,
			MimeType: info.ContentType,
		}

		return idxPrefix + formatFileDownloadMessage(f, fc)
	}

	var (
		useUnicode bool
		linkText   string
	)

	if fc != nil {
		useUnicode = fc.Unicode
		linkText = fc.MarkdownLinkText
	}

	label := utils.FormatFileLabel("attachment", "📎", info.Filename, info.ContentType, info.Size, useUnicode)

	return idxPrefix + utils.FormatLink(label, "", linkText, "")
}

func formatSavedMeta(mimeType string, size int64) string {
	kb := max(int64(1), size/1024)
	sizeStr := fmt.Sprintf("%d KBytes", kb)

	if mt := utils.NormalizeMimeType(mimeType); mt != "" {
		return mt + ", " + sizeStr
	}

	return sizeStr
}

func formatAttachmentError(err error) string {
	switch {
	case errors.Is(err, bridge.ErrAttachmentNotFound):
		return "no downloadable attachment found for that message ID"
	case errors.Is(err, bridge.ErrAttachmentExpired):
		return "attachment has expired and is no longer available"
	case errors.Is(err, bridge.ErrAttachmentNotAvailable):
		return "attachment cannot be downloaded (no media handle available)"
	case errors.Is(err, bridge.ErrAttachmentTooLarge):
		return "attachment exceeds configured media.MaxSize limit"
	default:
		return "download failed: " + err.Error()
	}
}
