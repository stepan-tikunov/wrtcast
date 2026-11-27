package opensubtitles

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// An episode's subtitles are asked for with the parameters sorted and
// the key, the best first; a download takes its link and fetches it.
func TestEpisodeAndDownload(t *testing.T) {
	t.Parallel()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Api-Key") != "k" && r.URL.Path != "/file.srt" {
			t.Errorf("%s: key %q", r.URL.Path, r.Header.Get("Api-Key"))
		}
		switch r.URL.Path {
		case "/subtitles":
			if want := "episode_number=1&languages=en%2Cru&parent_tmdb_id=2316&season_number=5"; r.URL.RawQuery != want {
				t.Errorf("query %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"data":[
				{"attributes":{"language":"ru","download_count":900,"from_trusted":true,"files":[{"file_id":1}]}},
				{"attributes":{"language":"en","download_count":50,"machine_translated":true,"files":[{"file_id":2}]}},
				{"attributes":{"language":"en","download_count":10,"from_trusted":true,"files":[{"file_id":3}]}},
				{"attributes":{"language":"en","download_count":500,"files":[{"file_id":4}]}},
				{"attributes":{"language":"en","download_count":999,"files":[]}}]}`)
		case "/download":
			var body map[string]int64
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["file_id"] != 3 {
				t.Errorf("download %v", body)
			}
			_, _ = io.WriteString(w, `{"link":"`+server.URL+`/file.srt","remaining":99}`)
		case "/file.srt":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
		default:
			w.WriteHeader(http.StatusMovedPermanently)
		}
	}))
	defer server.Close()
	client := New("k", nil)
	client.baseURL = server.URL
	ctx := context.Background()
	found, err := client.Episode(ctx, 2316, 5, "1")
	if err != nil || len(found) != 4 {
		t.Fatalf("found %+v, %v", found, err)
	}
	var order []int64
	for _, c := range found {
		order = append(order, c.FileID)
	}
	if want := []int64{3, 4, 2, 1}; !equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	data, err := client.Download(ctx, 3)
	if err != nil || string(data) != "1\n00:00:01,000 --> 00:00:02,000\nHi\n" {
		t.Fatalf("download %q, %v", data, err)
	}
	if _, err := client.Download(ctx, 0); err == nil {
		t.Fatal("download of none")
	}
}

func equal(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
