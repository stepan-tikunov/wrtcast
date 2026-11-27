package main

import (
	"context"
	"net/http"
	"time"

	"title-api/internal/opensubtitles"
	"title-api/internal/tmdb"
)

// externalSubtitles find an episode's subtitles on OpenSubtitles by its
// series' TMDB ID, once the series is matched with TMDB.
type externalSubtitles struct {
	matches *tmdb.Service
	client  *opensubtitles.Client
}

func (x externalSubtitles) Find(ctx context.Context, title string, season int32, episode string) ([]func(context.Context) ([]byte, error), error) {
	match, ok := x.matches.Match(ctx, title)
	if !ok || match.Kind != tmdb.KindTV {
		return nil, nil
	}
	found, err := x.client.Episode(ctx, match.ID, season, episode)
	if err != nil {
		return nil, err
	}
	files := make([]func(context.Context) ([]byte, error), 0, len(found))
	for _, candidate := range found {
		files = append(files, func(ctx context.Context) ([]byte, error) { return x.client.Download(ctx, candidate.FileID) })
	}
	return files, nil
}

// directClient asks OpenSubtitles directly, not through the proxy the
// provider is reached by.
func directClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}
