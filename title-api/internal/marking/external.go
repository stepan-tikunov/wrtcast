package marking

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"title-api/internal/marker"
	"title-api/internal/provider"
)

// ExternalSubtitles find an episode's subtitles elsewhere (OpenSubtitles)
// when its player has none: the files found, the best first, each fetched
// when called (a download of the day's).
type ExternalSubtitles interface {
	Find(ctx context.Context, title string, season int32, episode string) ([]func(context.Context) ([]byte, error), error)
}

// errExternal: the source of subtitles failed (a refusal, a limit, the
// network), no fault of the episode's.
var errExternal = errors.New("subtitles elsewhere")

const (
	// The files tried at most of an episode.
	externalTries = 3
	// A video's frame rate as subtitles of a PAL release (25) run against
	// one of 23.976: the subtitles end too late by 25/23.976.
	palScale = 23.976 / 25
	// How far past a video's end the last cue may end.
	cueSlack = 3.0
)

const externalSchema = `
	CREATE TABLE IF NOT EXISTS marking_subtitles (
		title TEXT NOT NULL, season INTEGER NOT NULL, episode TEXT NOT NULL,
		data BLOB NOT NULL, updated INTEGER NOT NULL,
		PRIMARY KEY (title, season, episode)
	);`

// UseSubtitles has the episodes without subtitles of their players' marked
// by those ext finds. Those kept as having none are tried again, once.
func (s *Service) UseSubtitles(ctx context.Context, ext ExternalSubtitles) error {
	if _, err := s.store.db.ExecContext(ctx, externalSchema); err != nil {
		return fmt.Errorf("initialize marking subtitles: %w", err)
	}
	done, err := s.store.setting(ctx, "external_subtitles")
	if err != nil {
		return err
	}
	if done == "" {
		if _, err := s.store.db.ExecContext(ctx, "DELETE FROM marking_episodes WHERE state = ?", stateNoSubtitles); err != nil {
			return err
		}
		if err := s.store.setSetting(ctx, "external_subtitles", "1"); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.external = ext
	s.mu.Unlock()
	return nil
}

// externalCues are the cues of an episode's subtitles found elsewhere, kept
// once fetched, fit to a video of duration seconds; errNoSubtitles if none
// fits.
func (s *Service) externalCues(ctx context.Context, e provider.UnmarkedEpisode, duration float64) ([]marker.Cue, error) {
	s.mu.Lock()
	ext := s.external
	s.mu.Unlock()
	if ext == nil {
		return nil, errNoSubtitles
	}
	name := label(e.Title, e.Season, e.Episode)
	var kept []byte
	err := s.store.db.QueryRowContext(ctx, "SELECT data FROM marking_subtitles WHERE title = ? AND season = ? AND episode = ?",
		e.Title, e.Season, e.Episode).Scan(&kept)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if kept != nil {
		if cues, ok := fitCues(kept, duration); ok {
			return cues, nil
		}
	}
	files, err := ext.Find(ctx, e.Title, e.Season, e.Episode)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errExternal, err)
	}
	for index, fetch := range files[:min(len(files), externalTries)] {
		data, err := fetch(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errExternal, err)
		}
		cues, ok := fitCues(data, duration)
		if !ok {
			log.Printf("marking %s: subtitles found elsewhere (%d of %d) don't fit the video", name, index+1, len(files))
			continue
		}
		if _, err := s.store.db.ExecContext(ctx, `
			INSERT INTO marking_subtitles (title, season, episode, data, updated) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (title, season, episode) DO UPDATE SET data = excluded.data, updated = excluded.updated`,
			e.Title, e.Season, e.Episode, data, time.Now().Unix()); err != nil {
			log.Printf("marking %s: %v", name, err)
		}
		log.Printf("marking %s: subtitles found elsewhere (%d of %d), %d cues", name, index+1, len(files), len(cues))
		return cues, nil
	}
	return nil, errNoSubtitles
}

// fitCues are the cues of a subtitles file fit to a video of duration
// seconds: as they are, or run at 23.976/25 when they end past it (a PAL
// release's); false when they don't fit or aren't full.
func fitCues(data []byte, duration float64) ([]marker.Cue, bool) {
	cues, err := marker.ParseVTT(data)
	if err != nil || len(cues) == 0 || duration <= 0 {
		return nil, false
	}
	if last := cues[len(cues)-1].End; last > duration+cueSlack {
		if last*palScale > duration+cueSlack {
			return nil, false
		}
		for index := range cues {
			cues[index].Start *= palScale
			cues[index].End *= palScale
		}
	}
	return cues, marker.Full(cues, duration)
}
