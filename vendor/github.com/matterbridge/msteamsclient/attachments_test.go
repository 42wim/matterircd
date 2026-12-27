package msteamsclient

import "testing"

func TestParseRawFilesMetadataAndDimensions(t *testing.T) {
	raw := `[
		{
			"id": "file-1",
			"title": "diagram.png",
			"fileType": "png",
			"objectUrl": "https://tenant.sharepoint.com/sites/eng/diagram.png",
			"fileSize": 44032,
			"filePreview": {"previewWidth": 1536, "previewHeight": 2040}
		},
		{
			"id": "file-2",
			"fileName": "photo.jpg",
			"fileType": "jpg",
			"fileInfo": {"fileUrl": "https://tenant.sharepoint.com/sites/eng/photo.jpg", "fileSize": 81920},
			"filePreview": {"width": 1920, "height": 1080}
		},
		{
			"id": "file-3",
			"title": "notes.pdf",
			"fileType": "pdf",
			"objectUrl": "https://tenant.sharepoint.com/sites/eng/notes.pdf",
			"width": 800,
			"height": -1
		},
		{
			"id": "file-4",
			"title": "fallback-pair.jpg",
			"fileType": "jpg",
			"objectUrl": "https://my.microsoftpersonalcontent.com/personal/abc/fallback-pair.jpg",
			"width": 1920,
			"filePreview": {"previewWidth": 1204, "previewHeight": 1600}
		}
	]`

	atts := parseRawFiles(raw)
	if len(atts) != 4 {
		t.Fatalf("expected 4 attachments, got %d", len(atts))
	}

	want0 := Attachment{
		ID:          "file-1",
		Name:        "diagram.png",
		ContentType: "png",
		URL:         "https://tenant.sharepoint.com/sites/eng/diagram.png",
		Size:        44032,
		Width:       1536,
		Height:      2040,
	}
	if atts[0] != want0 {
		t.Fatalf("unexpected atts[0]: got %+v, want %+v", atts[0], want0)
	}

	want1 := Attachment{
		ID:          "file-2",
		Name:        "photo.jpg",
		ContentType: "jpg",
		URL:         "https://tenant.sharepoint.com/sites/eng/photo.jpg",
		Size:        81920,
		Width:       1920,
		Height:      1080,
	}
	if atts[1] != want1 {
		t.Fatalf("unexpected atts[1]: got %+v, want %+v", atts[1], want1)
	}

	if atts[2].Width != 0 || atts[2].Height != 0 {
		t.Fatalf("expected partial/negative dimensions to be omitted, got %+v", atts[2])
	}

	if atts[3].Width != 1204 || atts[3].Height != 1600 {
		t.Fatalf("expected matched filePreview pair 1204x1600 instead of mismatched top-level width, got %+v", atts[3])
	}
}

func TestExtractHTMLImageAttachmentsAndMerge(t *testing.T) {
	c := New(Credentials{})

	t.Run("inline AMSImage with fractional and CSS dimensions", func(t *testing.T) {
		msg := c.parseRawChatMessage(&rawChatMessage{
			ID:             "m1",
			ConversationID: "19:conv@thread.v2",
			MessageType:    msgTypeRichTextHTML,
			Content: `<p>` +
				`<img itemscope="png" itemtype="http://schema.skype.com/AMSImage" src="https://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo" width="444.4" height="250px" alt="image" itemid="0-cus-d1-abc">` +
				`<img itemtype="http://schema.skype.com/AMSImage" src="https://us-api.asm.skype.com/v1/objects/0-cus-d1-def/views/imgo" style="width: 1536px; height: 2040px;" title="chart.png" id="x_0-cus-d1-def">` +
				`<img itemtype="http://schema.skype.com/AMSImage" src="https://us-api.asm.skype.com/v1/objects/0-cus-d1-orig/views/imgo" original-width="3024" original-height="4032" width="300" height="400" itemscope="jpeg" itemid="0-cus-d1-orig">` +
				`</p>`,
		}, "")
		if msg == nil {
			t.Fatal("expected parsed message")
		}

		if len(msg.Attachments) != 3 {
			t.Fatalf("expected 3 inline image attachments, got %d: %+v", len(msg.Attachments), msg.Attachments)
		}

		want0 := Attachment{
			ID:          "0-cus-d1-abc",
			ContentType: "image/png",
			URL:         "https://us-api.asm.skype.com/v1/objects/0-cus-d1-abc/views/imgo",
			Width:       444,
			Height:      250,
		}
		if msg.Attachments[0] != want0 {
			t.Fatalf("unexpected attachment[0]: got %+v, want %+v", msg.Attachments[0], want0)
		}

		want1 := Attachment{
			ID:     "0-cus-d1-def",
			Name:   "chart.png",
			URL:    "https://us-api.asm.skype.com/v1/objects/0-cus-d1-def/views/imgo",
			Width:  1536,
			Height: 2040,
		}
		if msg.Attachments[1] != want1 {
			t.Fatalf("unexpected attachment[1]: got %+v, want %+v", msg.Attachments[1], want1)
		}

		want2 := Attachment{
			ID:          "0-cus-d1-orig",
			ContentType: "image/jpeg",
			URL:         "https://us-api.asm.skype.com/v1/objects/0-cus-d1-orig/views/imgo",
			Width:       3024,
			Height:      4032,
		}
		if msg.Attachments[2] != want2 {
			t.Fatalf("unexpected attachment[2]: got %+v, want %+v", msg.Attachments[2], want2)
		}
	})

	t.Run("skips emoji, reply quotes, non-media images, and data URIs", func(t *testing.T) {
		rawHTML := `<blockquote itemtype="http://schema.skype.com/Reply" itemid="parent-1">` +
			`<img itemtype="http://schema.skype.com/AMSImage" src="https://us-api.asm.skype.com/v1/objects/quoted/views/imgo" width="800" height="600">` +
			`</blockquote>` +
			`<emoji alt="😊"><img itemtype="http://schema.skype.com/AMSImage" src="https://us-api.asm.skype.com/v1/objects/emo/views/imgo" width="20" height="20"></emoji>` +
			`<span itemtype="http://schema.skype.com/Emoji"><img src="https://us-api.asm.skype.com/v1/objects/emo2/views/imgo" width="20" height="20"></span>` +
			`<img itemtype="http://schema.skype.com/Emoji" src="https://statics.teams.cdn.office.net/smile.png" width="20" height="20">` +
			`<img src="https://example.com/pixel.png" width="1" height="1">` +
			`<img src="https://evil.example/v1/objects/spoof/views/imgo" width="800" height="600">` +
			`<img itemtype="http://schema.skype.com/AMSImage" src="data:image/png;base64,AAAA" width="100" height="100">`

		if atts := extractHTMLImageAttachments(rawHTML); len(atts) != 0 {
			t.Fatalf("expected 0 attachments, got %+v", atts)
		}
	})
}

func TestMergeHTMLImageAndRawFileAttachments(t *testing.T) {
	c := New(Credentials{})

	t.Run("matched dimension pairs, mixed-case Img, Teams host without itemtype, and URL-only merge", func(t *testing.T) {
		msg := c.parseRawChatMessage(&rawChatMessage{
			ID:             "m3",
			ConversationID: "19:conv@thread.v2",
			MessageType:    msgTypeRichTextHTML,
			Content: `<p>` +
				`<Img src="https://us-api.asm.skype.com/v1/objects/0-cus-d1-pair/views/imgo" original-width="3024" width="300" height="400">` +
				`<img itemtype="http://schema.skype.com/AMSImage" src="https://tenant.sharepoint.com/same.png" width="738" height="384">` +
				`</p>`,
			Properties: rawMsgProps{
				Files: `[{"id":"file-url-match","title":"same.png","objectUrl":"https://tenant.sharepoint.com/same.png"}]`,
			},
		}, "")
		if msg == nil {
			t.Fatal("expected parsed message")
		}

		if len(msg.Attachments) != 2 {
			t.Fatalf("expected 2 attachments, got %d: %+v", len(msg.Attachments), msg.Attachments)
		}

		if msg.Attachments[0].ID != "file-url-match" || msg.Attachments[0].Width != 738 || msg.Attachments[0].Height != 384 {
			t.Fatalf("expected URL-matched merge with 738x384, got %+v", msg.Attachments[0])
		}

		if msg.Attachments[1].Width != 300 || msg.Attachments[1].Height != 400 {
			t.Fatalf("expected matched width/height pair 300x400 (ignoring single original-width), got %+v", msg.Attachments[1])
		}
	})

	t.Run("merges inline image dimensions into matching properties.files entry", func(t *testing.T) {
		msg := c.parseRawChatMessage(&rawChatMessage{
			ID:             "m2",
			ConversationID: "19:conv@thread.v2",
			MessageType:    msgTypeRichTextHTML,
			Content:        `<p><img itemscope="png" itemtype="http://schema.skype.com/AMSImage" src="https://us-api.asm.skype.com/v1/objects/0-cus-d1-same/views/imgo" width="1280" height="720" itemid="0-cus-d1-same"></p>`,
			Properties: rawMsgProps{
				Files: `[{"id":"0-cus-d1-same","title":"screenshot.png","objectUrl":"https://tenant.sharepoint.com/screenshot.png","fileSize":65536}]`,
			},
		}, "")
		if msg == nil {
			t.Fatal("expected parsed message")
		}

		if len(msg.Attachments) != 1 {
			t.Fatalf("expected merged single attachment, got %d: %+v", len(msg.Attachments), msg.Attachments)
		}

		want := Attachment{
			ID:          "0-cus-d1-same",
			Name:        "screenshot.png",
			ContentType: "image/png",
			URL:         "https://tenant.sharepoint.com/screenshot.png",
			Size:        65536,
			Width:       1280,
			Height:      720,
		}
		if msg.Attachments[0] != want {
			t.Fatalf("unexpected merged attachment: got %+v, want %+v", msg.Attachments[0], want)
		}
	})
}
