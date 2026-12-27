package googlechatclient

import (
	"math"
	"strings"
	"testing"
)

func encodeTestUploadAnnotation(token, name, mime string, dimBytes []byte) []byte {
	var um []byte

	if token != "" {
		um = appendStringField(um, 1, token)
	}

	if name != "" {
		um = appendStringField(um, 3, name)
	}

	if mime != "" {
		um = appendStringField(um, 4, mime)
	}

	if len(dimBytes) > 0 {
		um = appendBytesField(um, 5, dimBytes)
	}

	return appendBytesField(nil, 10, um)
}

func encodeTestDimension(width, height uint64) []byte {
	var d []byte

	if width != 0 {
		d = appendVarintField(d, 1, width)
	}

	if height != 0 {
		d = appendVarintField(d, 2, height)
	}

	return d
}

func TestUploadMetadataDimensionsDecoding(t *testing.T) {
	c := New(Credentials{})

	cases := []struct {
		name       string
		annBytes   []byte
		wantName   string
		wantMIME   string
		wantWidth  int
		wantHeight int
	}{
		{
			name:       "image with original_dimension",
			annBytes:   encodeTestUploadAnnotation("tok-img", "photo.jpg", "image/jpeg", encodeTestDimension(1536, 2040)),
			wantName:   "photo.jpg",
			wantMIME:   "image/jpeg",
			wantWidth:  1536,
			wantHeight: 2040,
		},
		{
			name:       "document without original_dimension",
			annBytes:   encodeTestUploadAnnotation("tok-pdf", "report.pdf", "application/pdf", nil),
			wantName:   "report.pdf",
			wantMIME:   "application/pdf",
			wantWidth:  0,
			wantHeight: 0,
		},
		{
			name:       "partial dimension omitted",
			annBytes:   encodeTestUploadAnnotation("tok-partial", "odd.png", "image/png", encodeTestDimension(800, 0)),
			wantName:   "odd.png",
			wantMIME:   "image/png",
			wantWidth:  0,
			wantHeight: 0,
		},
		{
			name:       "negative sign-extended int32 dimension omitted",
			annBytes:   encodeTestUploadAnnotation("tok-neg", "bad.png", "image/png", encodeTestDimension(^uint64(0), 600)),
			wantName:   "bad.png",
			wantMIME:   "image/png",
			wantWidth:  0,
			wantHeight: 0,
		},
		{
			name:       "overflow int32 dimension omitted",
			annBytes:   encodeTestUploadAnnotation("tok-ovf", "huge.png", "image/png", encodeTestDimension(math.MaxInt32+1, 600)),
			wantName:   "huge.png",
			wantMIME:   "image/png",
			wantWidth:  0,
			wantHeight: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ann := decodeAnnotation(tc.annBytes)
			_, atts, _ := c.extractMentionsAndAttachments(&protoMessage{
				Annotations: []protoAnnotation{ann},
			})

			if len(atts) != 1 {
				t.Fatalf("expected 1 attachment, got %d", len(atts))
			}

			got := atts[0]
			if got.Name != tc.wantName || got.ContentType != tc.wantMIME || got.Width != tc.wantWidth || got.Height != tc.wantHeight {
				t.Fatalf("unexpected attachment: got %+v, want name=%q mime=%q width=%d height=%d",
					got, tc.wantName, tc.wantMIME, tc.wantWidth, tc.wantHeight)
			}

			if !strings.Contains(got.URL, "attachment_token=") {
				t.Fatalf("expected attachment URL, got %q", got.URL)
			}
		})
	}
}
