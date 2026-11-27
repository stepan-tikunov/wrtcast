package marking

import (
	"context"
	"errors"
	"fmt"
	"log"

	"title-api/internal/extsubs"
	"title-api/internal/marker"
	"title-api/internal/provider"
)

// ExternalSubtitles are an episode's subtitles found elsewhere
// (OpenSubtitles, see extsubs) when its player has none: its cues in a
// language fit to a video of duration seconds; extsubs.ErrNone if none.
type ExternalSubtitles interface {
	Cues(ctx context.Context, title string, season int32, episode, language string, duration float64) ([]marker.Cue, error)
}

// errExternal: the source of subtitles failed (a refusal, a limit, the
// network), no fault of the episode's.
var errExternal = errors.New("subtitles elsewhere")

// UseSubtitles has the episodes without subtitles of their players' marked
// by those ext finds. Those kept as having none are tried again, once.
func (s *Service) UseSubtitles(ctx context.Context, ext ExternalSubtitles) error {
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

// externalCues are the cues of an episode's subtitles found elsewhere, of
// the first language that has full ones; each language is found and kept,
// to be watched with too. errNoSubtitles if none.
func (s *Service) externalCues(ctx context.Context, e provider.UnmarkedEpisode, duration float64) ([]marker.Cue, error) {
	s.mu.Lock()
	ext := s.external
	s.mu.Unlock()
	if ext == nil {
		return nil, errNoSubtitles
	}
	var chosen []marker.Cue
	for _, language := range extsubs.Languages {
		cues, err := ext.Cues(ctx, e.Title, e.Season, e.Episode, language, duration)
		if errors.Is(err, extsubs.ErrNone) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errExternal, err)
		}
		if chosen == nil && marker.Full(cues, duration) {
			log.Printf("marking %s: by subtitles found elsewhere (%s), %d cues", label(e.Title, e.Season, e.Episode), language, len(cues))
			chosen = cues
		}
	}
	if chosen == nil {
		return nil, errNoSubtitles
	}
	return chosen, nil
}
