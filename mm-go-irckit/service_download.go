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

func downloadCommandContext(u *User) (context.Context, context.CancelFunc) {
	base := u.sessionContext()
	if base == nil {
		base = context.Background()
	}

	return context.WithTimeout(base, downloadCommandTimeout)
}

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

func isDownloadSessionClosed(u *User, br bridge.Bridger, ctx context.Context) bool {
	return u.currentBridge() != br || errors.Is(ctx.Err(), context.Canceled)
}

func downloadSelectedAttachmentsCmd(
	u *User,
	toUser *User,
	br bridge.Bridger,
	dl bridge.AttachmentDownloader,
	postID, rawID, selector string,
) {
	dlCtx, cancel := downloadCommandContext(u)
	defer cancel()

	infos, err := dl.ListAttachments(dlCtx, postID)
	if err != nil {
		if isDownloadSessionClosed(u, br, dlCtx) {
			return
		}

		u.MsgUser(toUser, formatAttachmentError(err))

		return
	}

	if isDownloadSessionClosed(u, br, dlCtx) {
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

	var mediaCfg *config.MediaConfig
	if u.cfg != nil {
		mediaCfg = u.cfg.Media()
	}

	if mediaCfg == nil || strings.TrimSpace(mediaCfg.Dir) == "" {
		reportNoMediaDir(u, toUser, br, infos, indices)

		return
	}

	saveSelectedAttachments(dlCtx, u, toUser, br, dl, mediaCfg, postID, infos, indices)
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

	dlCtx, cancel := downloadCommandContext(u)
	defer cancel()

	infos, err := dl.ListAttachments(dlCtx, postID)
	if err != nil {
		if isDownloadSessionClosed(u, br, dlCtx) {
			return
		}

		u.MsgUser(toUser, formatAttachmentError(err))

		return
	}

	if isDownloadSessionClosed(u, br, dlCtx) {
		return
	}

	if len(infos) == 0 {
		u.MsgUser(toUser, "no attachments found for message")

		return
	}

	fc := br.FormatterConfig()
	for pos, info := range infos {
		u.MsgUser(toUser, formatAttachmentListLine(pos, info, fc))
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

		for pos, info := range infos {
			u.MsgUser(toUser, formatAttachmentListLine(pos, info, fc))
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
	missingURL := 0

	for _, idx := range indices {
		info := infos[idx]
		if info.URL != "" {
			u.MsgUser(toUser, formatAttachmentListLine(idx, info, fc))

			shownURL = true
		} else {
			missingURL++
		}
	}

	switch {
	case shownURL && missingURL > 0:
		u.MsgUser(toUser, fmt.Sprintf("media.Dir is not configured; %d selected attachment(s) have no HTTP URL — set [media] Dir in matterircd.toml to save files to disk", missingURL))
	case shownURL:
		u.MsgUser(toUser, "media.Dir is not configured; set [media] Dir in matterircd.toml to save files to disk")
	default:
		u.MsgUser(toUser, "media.Dir is not configured; set [media] Dir in matterircd.toml (or enable [media] HTTP server)")
	}
}

func saveSelectedAttachments(
	ctx context.Context,
	u *User,
	toUser *User,
	br bridge.Bridger,
	dl bridge.AttachmentDownloader,
	mediaCfg *config.MediaConfig,
	postID string,
	infos []bridge.AttachmentInfo,
	indices []int,
) {
	for _, idx := range indices {
		if u.currentBridge() != br {
			return
		}

		ctxErr := ctx.Err()
		if ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(ctxErr)))
			}

			return
		}

		if !saveSingleAttachment(ctx, u, toUser, br, dl, mediaCfg, postID, infos[idx], idx) {
			return
		}
	}
}

func saveSingleAttachment(
	ctx context.Context,
	u *User,
	toUser *User,
	br bridge.Bridger,
	dl bridge.AttachmentDownloader,
	mediaCfg *config.MediaConfig,
	postID string,
	listed bridge.AttachmentInfo,
	idx int,
) bool {
	if mediaCfg.MaxSize > 0 && listed.Size > mediaCfg.MaxSize {
		u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(bridge.ErrAttachmentTooLarge)))

		return true
	}

	info, data, err := dl.DownloadAttachment(ctx, postID, idx)
	if err != nil {
		if isDownloadSessionClosed(u, br, ctx) {
			return false
		}

		u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(err)))

		return ctx.Err() == nil
	}

	if isDownloadSessionClosed(u, br, ctx) {
		return false
	}

	ctxErr := ctx.Err()
	if ctxErr != nil {
		u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(ctxErr)))

		return false
	}

	if mediaCfg.MaxSize > 0 && int64(len(data)) > mediaCfg.MaxSize {
		u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: %s", idx+1, formatAttachmentError(bridge.ErrAttachmentTooLarge)))

		return true
	}

	writeAttachmentToDisk(u, toUser, mediaCfg, listed, info, data, idx)

	return true
}

func writeAttachmentToDisk(
	u *User,
	toUser *User,
	mediaCfg *config.MediaConfig,
	listed, info bridge.AttachmentInfo,
	data []byte,
	idx int,
) {
	filename := info.Filename
	if filename == "" {
		filename = listed.Filename
	}

	contentType := info.ContentType
	if contentType == "" {
		contentType = listed.ContentType
	}

	savedPath, err := media.SaveFile(mediaCfg.Dir, filename, contentType, data)
	if err != nil {
		u.MsgUser(toUser, fmt.Sprintf("attachment [%d]: failed to save file: %s", idx+1, err.Error()))

		return
	}

	meta := formatSavedMeta(contentType, int64(len(data)))
	u.MsgUser(toUser, fmt.Sprintf("Saved attachment [%d] to %s (%s)", idx+1, savedPath, meta))

	url := info.URL
	if url == "" {
		url = listed.URL
	}

	if url != "" {
		u.MsgUser(toUser, "URL: "+url)
	}
}

func formatAttachmentListLine(pos int, info bridge.AttachmentInfo, fc *config.FormatterConfig) string {
	idxPrefix := fmt.Sprintf("[%d] ", pos+1)

	if info.URL != "" {
		f := &bridge.File{
			Name:     info.Filename,
			Size:     info.Size,
			URL:      info.URL,
			MimeType: info.ContentType,
			Width:    info.Width,
			Height:   info.Height,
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

	label := utils.FormatFileLabelWithDimensions("attachment", "📎", info.Filename, info.ContentType, info.Width, info.Height, info.Size, useUnicode)

	return idxPrefix + utils.FormatLink(label, "", linkText, "")
}

func formatSavedMeta(mimeType string, size int64) string {
	var sizeStr string
	if size <= 0 {
		sizeStr = "0 Bytes"
	} else {
		sizeStr = fmt.Sprintf("%d KBytes", max(int64(1), size/1024))
	}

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
