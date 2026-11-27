package grpcserver

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	_ "modernc.org/sqlite"

	"title-api/internal/extsubs"
	"title-api/internal/opensubtitles"
	"title-api/internal/provider"
)

type noneSource struct{}

func (noneSource) Episode(context.Context, uint64, int32, string) ([]opensubtitles.Candidate, error) {
	return nil, nil
}

func (noneSource) Download(context.Context, int64) ([]byte, error) { return nil, errors.New("none") }

// The streams of an episode none of whose players has subtitles offer
// those found elsewhere, of each language not known to have none, when
// its series is matched with TMDB.
func TestOfferSubtitles(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	ctx := context.Background()
	series := func(_ context.Context, title string) (uint64, bool) { return 1, title == "t" }
	subs, err := extsubs.New(ctx, db, noneSource{}, series, func(string, int32, string) float64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	s := New(nil).WithSubtitles(subs, "http://api")

	streams := []provider.MovieStream{{Name: "a"}, {Name: "b"}}
	s.offerSubtitles(ctx, "t", 5, "1", streams)
	if len(streams[1].Subtitles) != 2 || streams[1].Subtitles[1].PlaylistURL != "http://api/v1/subtitles/t/5/1/ru.vtt" ||
		streams[0].Subtitles[0].Language != "en" || streams[0].Subtitles[0].ID != "os-en" {
		t.Fatalf("offered %+v", streams)
	}
	// ru found none of: not offered.
	if _, _, err := subs.File(ctx, "t", 5, "2", "ru", 0); !errors.Is(err, extsubs.ErrNone) {
		t.Fatal(err)
	}
	streams = []provider.MovieStream{{Name: "a"}}
	s.offerSubtitles(ctx, "t", 5, "2", streams)
	if len(streams[0].Subtitles) != 1 || streams[0].Subtitles[0].Language != "en" {
		t.Fatalf("without ru %+v", streams)
	}
	own := []provider.MovieStream{{Name: "a"}, {Name: "b", Subtitles: []provider.SubtitleTrack{{ID: "1"}}}}
	s.offerSubtitles(ctx, "t", 5, "1", own)
	if len(own[0].Subtitles) != 0 || len(own[1].Subtitles) != 1 {
		t.Fatalf("a player's own %+v", own)
	}
	other := []provider.MovieStream{{Name: "a"}}
	s.offerSubtitles(ctx, "x", 1, "1", other)
	if len(other[0].Subtitles) != 0 {
		t.Fatalf("unmatched %+v", other)
	}
}
