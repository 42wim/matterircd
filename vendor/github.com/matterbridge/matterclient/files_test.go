package matterclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
)

func TestGetFilesInfoPopulatesMimeType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/files/f1/link":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"link": "https://files.example/public/f1"})
		case "/api/v4/files/f1/info":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&model.FileInfo{
				Id:       "f1",
				Name:     "photo.png",
				Size:     43 * 1024,
				MimeType: "image/png",
				Width:    1536,
				Height:   2040,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mc := New(testUsername, "pass", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.NoTLS = true
	mc.Client = model.NewAPIv4Client(srv.URL)

	files := mc.GetFilesInfo(t.Context(), []string{"f1"})
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(files))
	}

	if files[0].Name != "photo.png" || files[0].Size != 43*1024 || files[0].MimeType != "image/png" || files[0].Width != 1536 || files[0].Height != 2040 || files[0].URL != "https://files.example/public/f1" {
		t.Fatalf("unexpected FileInfo from GetFilesInfo: %+v", files[0])
	}
}

func TestGetFilesInfoFromPostPopulatesMimeType(t *testing.T) {
	mc := New(testUsername, "pass", "team", "chat.example.com", "")

	post := &model.Post{
		FileIds: model.StringArray{"f1", "f2"},
		Metadata: &model.PostMetadata{
			Files: []*model.FileInfo{
				{Id: "f1", Name: "shot.png", Size: 43 * 1024, MimeType: "image/png", Width: 1920, Height: 1080},
				{Id: "f2", Name: "doc.pdf", Size: 12 * 1024, MimeType: "application/pdf"},
			},
		},
	}

	files := mc.GetFilesInfoFromPost(t.Context(), post)
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	if files[0].Name != "shot.png" || files[0].Size != 43*1024 || files[0].MimeType != "image/png" || files[0].Width != 1920 || files[0].Height != 1080 || files[0].URL != "https://chat.example.com/api/v4/files/f1" {
		t.Fatalf("unexpected files[0]: %+v", files[0])
	}

	if files[1].Name != "doc.pdf" || files[1].Size != 12*1024 || files[1].MimeType != "application/pdf" || files[1].Width != 0 || files[1].Height != 0 || files[1].URL != "https://chat.example.com/api/v4/files/f2" {
		t.Fatalf("unexpected files[1]: %+v", files[1])
	}
}
