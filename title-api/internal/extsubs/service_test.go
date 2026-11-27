package extsubs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"
	_ "modernc.org/sqlite"

	"title-api/internal/opensubtitles"
)

// srt is a file of subtitles: a cue every step seconds up to end.
func srt(step, end float64) []byte {
	var out strings.Builder
	at := func(t float64) string {
		return fmt.Sprintf("%02d:%02d:%02d,%03d", int(t)/3600, int(t)/60%60, int(t)%60, int(t*1000)%1000)
	}
	n := 1
	for t := 0.0; t+1 <= end; t += step {
		fmt.Fprintf(&out, "%d\n%s --> %s\nLine %d\n\n", n, at(t), at(t+1), n)
		n++
	}
	return []byte(out.String())
}

func TestFit(t *testing.T) {
	t.Parallel()
	if scale, ok := fit(srt(30, 1300), 1320); !ok || scale != 1 {
		t.Fatalf("as they are: %v, %v", scale, ok)
	}
	if scale, ok := fit(srt(30, 1376), 1320); !ok || scale != palScale {
		t.Fatalf("PAL: %v, %v", scale, ok)
	}
	if _, ok := fit(srt(30, 1500), 1320); ok {
		t.Fatal("another cut taken")
	}
	if _, ok := fit(srt(400, 1300), 1320); ok {
		t.Fatal("too few cues taken")
	}
}

func TestToVTT(t *testing.T) {
	t.Parallel()
	in := "\xef\xbb\xbf1\r\n00:00:01,000 --> 00:00:02,500\r\n{\\an8}<i>Hello,</i>\r\n<font color=\"#fff\">world</font>\r\n\r\n2\r\n00:01:00,000 --> 00:01:02,000\r\nBye\r\n"
	want := "WEBVTT\n\n00:00:00.959 --> 00:00:02.398\n<i>Hello,</i>\nworld\n\n00:00:57.542 --> 00:00:59.460\nBye\n\n"
	if got := string(toVTT(utf8Text([]byte(in)), palScale)); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestUTF8Text(t *testing.T) {
	t.Parallel()
	encoded, _ := charmap.Windows1251.NewEncoder().String("Привет")
	if got := string(utf8Text([]byte(encoded))); got != "Привет" {
		t.Fatalf("1251: %q", got)
	}
	if got := string(utf8Text([]byte("Привет"))); got != "Привет" {
		t.Fatalf("utf-8: %q", got)
	}
}

type fakeSource struct {
	found     []opensubtitles.Candidate
	files     map[int64][]byte
	err       error
	searches  int
	downloads []int64
}

func (f *fakeSource) Episode(context.Context, uint64, int32, string) ([]opensubtitles.Candidate, error) {
	f.searches++
	return f.found, f.err
}

func (f *fakeSource) Download(_ context.Context, id int64) ([]byte, error) {
	f.downloads = append(f.downloads, id)
	return f.files[id], nil
}

func newTestService(t *testing.T, source Source, durations map[string]float64) (*Service, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE marking_subtitles (title TEXT, season INTEGER, episode TEXT, data BLOB, updated INTEGER);
		INSERT INTO marking_subtitles VALUES ('old', 1, '1', x'` + fmt.Sprintf("%x", srt(30, 1300)) + `', 0);`); err != nil {
		t.Fatal(err)
	}
	series := func(_ context.Context, title string) (uint64, bool) { return 2316, title != "movie" }
	duration := func(title string, season int32, episode string) float64 { return durations[episode] }
	s, err := New(context.Background(), db, source, series, duration)
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

// A language's file is found once and kept: the first that fits the video
// (one that doesn't is passed over), without fitting while its length isn't
// known and fit once it is; none found is kept too. The files marking kept
// are taken over.
func TestFile(t *testing.T) {
	t.Parallel()
	source := &fakeSource{
		found: []opensubtitles.Candidate{
			{FileID: 1, Language: "en"}, {FileID: 2, Language: "en"}, {FileID: 3, Language: "ru"},
		},
		files: map[int64][]byte{1: srt(30, 1600), 2: srt(30, 1376), 3: srt(30, 1300)},
	}
	durations := map[string]float64{"1": 1320}
	s, db := newTestService(t, source, durations)
	ctx := context.Background()

	data, scale, err := s.File(ctx, "t", 5, "1", "en", 0)
	if err != nil || scale != palScale || len(data) == 0 || fmt.Sprint(source.downloads) != "[1 2]" {
		t.Fatalf("en: %v, %v, downloads %v", scale, err, source.downloads)
	}
	if _, _, err := s.File(ctx, "t", 5, "1", "en", 0); err != nil || source.searches != 1 {
		t.Fatalf("again: %v, %d searches", err, source.searches)
	}
	cues, err := s.Cues(ctx, "t", 5, "1", "en", 1320)
	if err != nil || cues[len(cues)-1].End > 1320 {
		t.Fatalf("cues: %v", err)
	}
	vtt, err := s.VTT(ctx, "t", 5, "1", "en")
	if err != nil || !strings.HasPrefix(string(vtt), "WEBVTT\n\n00:00:00.000 --> 00:00:00.959\nLine 1\n") {
		t.Fatalf("vtt %q, %v", vtt[:min(len(vtt), 80)], err)
	}

	// Its length unknown: the first that parses, fit once it is known.
	if _, scale, err := s.File(ctx, "t", 5, "2", "en", 0); err != nil || scale != 1 || source.downloads[len(source.downloads)-1] != 1 {
		t.Fatalf("unfit: %v, %v, %v", scale, err, source.downloads)
	}
	durations["2"] = 1320
	if _, scale, err := s.File(ctx, "t", 5, "2", "en", 0); err != nil || scale != palScale || fmt.Sprint(source.downloads[len(source.downloads)-1:]) != "[2]" {
		t.Fatalf("fit later: %v, %v, %v", scale, err, source.downloads)
	}

	// None of the language: kept, not asked again; Missing tells it.
	source.found = []opensubtitles.Candidate{{FileID: 1, Language: "en"}}
	searches := source.searches
	if _, _, err := s.File(ctx, "t", 5, "3", "ru", 0); !errors.Is(err, ErrNone) {
		t.Fatalf("none: %v", err)
	}
	if _, _, err := s.File(ctx, "t", 5, "3", "ru", 0); !errors.Is(err, ErrNone) || source.searches != searches+1 {
		t.Fatalf("none again: %v, %d searches", err, source.searches-searches)
	}
	if !s.Missing(ctx, "t", 5, "3", "ru") || s.Missing(ctx, "t", 5, "1", "en") || s.Missing(ctx, "t", 5, "9", "en") {
		t.Fatal("Missing")
	}
	// Not a series of TMDB's: none, nothing asked.
	if _, _, err := s.File(ctx, "movie", 0, "1", "en", 0); !errors.Is(err, ErrNone) || s.Offered(ctx, "movie") {
		t.Fatalf("movie: %v", err)
	}
	// A failing source is no none.
	source.err = errors.New("401")
	if _, _, err := s.File(ctx, "t", 6, "1", "en", 0); !errors.Is(err, ErrSource) || s.Missing(ctx, "t", 6, "1", "en") {
		t.Fatalf("failing: %v", err)
	}

	if _, _, err := s.File(ctx, "old", 1, "1", "en", 0); err != nil {
		t.Fatalf("old: %v", err)
	}
	var tables int
	_ = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'marking_subtitles'`).Scan(&tables)
	if tables != 0 {
		t.Fatal("marking_subtitles kept")
	}
}
