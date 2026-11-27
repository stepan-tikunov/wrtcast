package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"

	"title-api/internal/extsubs"
	"title-api/internal/marking"
	"title-api/internal/tmdb"
)

// seriesOf is the TMDB ID of a title matched with a series of TMDB's.
func seriesOf(matches *tmdb.Service) func(context.Context, string) (uint64, bool) {
	return func(ctx context.Context, title string) (uint64, bool) {
		match, ok := matches.Match(ctx, title)
		return match.ID, ok && match.Kind == tmdb.KindTV
	}
}

// durationOf is the length of an episode's video marked by title-api.
func durationOf(marks *marking.Service) func(string, int32, string) float64 {
	return func(title string, season int32, episode string) float64 {
		_, duration := marks.Sections(title, season, episode)
		return duration
	}
}

// directClient asks OpenSubtitles directly, not through the proxy the
// provider is reached by.
func directClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

// subtitlesHandler serves GET /v1/subtitles/{title}/{season}/{episode}/{file},
// file "en.vtt" or "ru.vtt": an episode's subtitles found on OpenSubtitles
// as WebVTT, found on first request.
func subtitlesHandler(subs *extsubs.Service) runtime.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request, pathParams map[string]string) {
		if subs == nil {
			http.Error(response, "no subtitles elsewhere", http.StatusNotFound)
			return
		}
		season, err := strconv.ParseInt(pathParams["season"], 10, 32)
		language, ok := strings.CutSuffix(pathParams["file"], ".vtt")
		if err != nil || !ok || !known(language) {
			http.Error(response, "invalid subtitles", http.StatusBadRequest)
			return
		}
		data, err := subs.VTT(request.Context(), pathParams["title"], int32(season), pathParams["episode"], language)
		switch {
		case errors.Is(err, extsubs.ErrNone):
			http.Error(response, err.Error(), http.StatusNotFound)
			return
		case err != nil:
			http.Error(response, err.Error(), http.StatusBadGateway)
			return
		}
		response.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		response.Header().Set("Access-Control-Allow-Origin", "*")
		_, _ = response.Write(data)
	}
}

func known(language string) bool {
	for _, x := range extsubs.Languages {
		if x == language {
			return true
		}
	}
	return false
}

// forgetMarkingHandler serves DELETE (or POST) /v1/marking/{title}/{season}/{episode}:
// the episode's marking forgotten, to be marked again when played.
func forgetMarkingHandler(marks *marking.Service) runtime.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request, pathParams map[string]string) {
		season, err := strconv.ParseInt(pathParams["season"], 10, 32)
		if err != nil || pathParams["title"] == "" || pathParams["episode"] == "" {
			http.Error(response, "invalid episode", http.StatusBadRequest)
			return
		}
		forgotten, err := marks.Forget(request.Context(), pathParams["title"], int32(season), pathParams["episode"])
		if err != nil {
			http.Error(response, err.Error(), http.StatusInternalServerError)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(response, "{\"forgotten\":%t}\n", forgotten)
	}
}
