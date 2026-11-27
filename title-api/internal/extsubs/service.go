// Package extsubs keeps the subtitles of episodes found on OpenSubtitles,
// for the episodes whose players have none: marking reads them, and the
// streams offer them to be watched with (English and Russian). A file of a
// language is found on first need, by the series' TMDB ID, and kept; one
// that runs past the video when its length is known is run at 23.976/25
// (a PAL release's), or passed over for the next.
package extsubs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"title-api/internal/marker"
	"title-api/internal/opensubtitles"
)

// Languages are those offered, in the order they are.
var Languages = []string{"en", "ru"}

// ErrNone: no file of the language fits the episode.
var ErrNone = errors.New("no subtitles found")

// ErrSource: OpenSubtitles failed (a refusal, a limit, the network).
var ErrSource = errors.New("OpenSubtitles failed")

const (
	// The files of a language tried at most.
	tries = 3
	// How long it is kept that none was found.
	noneFor = 7 * 24 * time.Hour
	// Subtitles of a PAL release (25 fps) against a video of 23.976.
	palScale = 23.976 / 25
	// How far past a video's end the last cue may end.
	cueSlack = 3.0
)

const schema = `
	CREATE TABLE IF NOT EXISTS external_subtitles (
		title TEXT NOT NULL, season INTEGER NOT NULL, episode TEXT NOT NULL, language TEXT NOT NULL,
		data BLOB, scale REAL NOT NULL DEFAULT 1, fitted REAL NOT NULL DEFAULT 0,
		file_id INTEGER, release TEXT, updated INTEGER NOT NULL,
		PRIMARY KEY (title, season, episode, language)
	);`

// Source finds and downloads files of subtitles.
type Source interface {
	Episode(ctx context.Context, tmdbID uint64, season int32, episode string) ([]opensubtitles.Candidate, error)
	Download(ctx context.Context, fileID int64) ([]byte, error)
}

// Service finds and keeps the subtitles.
type Service struct {
	db     *sql.DB
	source Source
	// The series' TMDB ID of a title, once matched.
	series func(ctx context.Context, title string) (uint64, bool)
	// The length of an episode's video, if known.
	duration func(title string, season int32, episode string) float64

	mu      sync.Mutex
	pending map[string]*sync.Mutex
}

func New(ctx context.Context, db *sql.DB, source Source, series func(context.Context, string) (uint64, bool), duration func(string, int32, string) float64) (*Service, error) {
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return nil, fmt.Errorf("initialize external subtitles: %w", err)
	}
	s := &Service{db: db, source: source, series: series, duration: duration, pending: map[string]*sync.Mutex{}}
	if err := s.adopt(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Offered tells whether a title's episodes are offered subtitles: it is a
// series matched with TMDB.
func (s *Service) Offered(ctx context.Context, title string) bool {
	_, ok := s.series(ctx, title)
	return ok
}

// file is a file kept.
type file struct {
	data   []byte
	scale  float64
	fitted float64
	fileID int64
	at     time.Time
}

// File is an episode's file of subtitles in a language, as kept or found
// now, fit to a video of duration seconds when it is known (else to the
// length kept of it), and the scale it runs at.
func (s *Service) File(ctx context.Context, title string, season int32, episode, language string, duration float64) ([]byte, float64, error) {
	key := fmt.Sprintf("%s|%d|%s|%s", title, season, episode, language)
	s.mu.Lock()
	lock := s.pending[key]
	if lock == nil {
		lock = &sync.Mutex{}
		s.pending[key] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()

	if duration <= 0 && s.duration != nil {
		duration = s.duration(title, season, episode)
	}
	kept, ok, err := s.kept(ctx, title, season, episode, language)
	if err != nil {
		return nil, 0, err
	}
	var passed int64
	if ok {
		switch {
		case kept.data == nil && time.Since(kept.at) < noneFor:
			return nil, 0, ErrNone
		case kept.data == nil:
		case duration <= 0 || math.Abs(kept.fitted-duration) < 1:
			return kept.data, kept.scale, nil
		default:
			if scale, fits := fit(kept.data, duration); fits {
				_, err := s.db.ExecContext(ctx, `UPDATE external_subtitles SET scale = ?, fitted = ? WHERE title = ? AND season = ? AND episode = ? AND language = ?`,
					scale, duration, title, season, episode, language)
				return kept.data, scale, err
			}
			passed = kept.fileID
		}
	}
	return s.find(ctx, title, season, episode, language, duration, passed)
}

// find looks for a file on OpenSubtitles and keeps it, or that there is
// none; passed is a file that didn't fit.
func (s *Service) find(ctx context.Context, title string, season int32, episode, language string, duration float64, passed int64) ([]byte, float64, error) {
	tmdbID, ok := s.series(ctx, title)
	if !ok {
		return nil, 0, ErrNone
	}
	found, err := s.source.Episode(ctx, tmdbID, season, episode)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", ErrSource, err)
	}
	name := fmt.Sprintf("%s s%de%s %s", title, season, episode, language)
	tried := 0
	for _, candidate := range found {
		if !strings.EqualFold(candidate.Language, language) || candidate.FileID == passed {
			continue
		}
		if tried == tries {
			break
		}
		tried++
		data, err := s.source.Download(ctx, candidate.FileID)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: %w", ErrSource, err)
		}
		data = utf8Text(data)
		scale, fits := 1.0, true
		if duration > 0 {
			scale, fits = fit(data, duration)
		} else if cues, err := marker.ParseVTT(data); err != nil || len(cues) == 0 {
			fits = false
		}
		if !fits {
			log.Printf("subtitles %s: %q doesn't fit the video", name, candidate.Release)
			continue
		}
		log.Printf("subtitles %s: %q, at %.4f", name, candidate.Release, scale)
		return data, scale, s.keep(ctx, title, season, episode, language, data, scale, duration, candidate.FileID, candidate.Release)
	}
	log.Printf("subtitles %s: none of %d found fits", name, tried)
	if err := s.keep(ctx, title, season, episode, language, nil, 1, duration, 0, ""); err != nil {
		return nil, 0, err
	}
	return nil, 0, ErrNone
}

func (s *Service) kept(ctx context.Context, title string, season int32, episode, language string) (file, bool, error) {
	var result file
	var fileID sql.NullInt64
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT data, scale, fitted, file_id, updated FROM external_subtitles
		WHERE title = ? AND season = ? AND episode = ? AND language = ?`, title, season, episode, language,
	).Scan(&result.data, &result.scale, &result.fitted, &fileID, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	result.fileID, result.at = fileID.Int64, time.Unix(updated, 0)
	return result, err == nil, err
}

func (s *Service) keep(ctx context.Context, title string, season int32, episode, language string, data []byte, scale, fitted float64, fileID int64, release string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO external_subtitles (title, season, episode, language, data, scale, fitted, file_id, release, updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (title, season, episode, language) DO UPDATE SET data = excluded.data, scale = excluded.scale,
			fitted = excluded.fitted, file_id = excluded.file_id, release = excluded.release, updated = excluded.updated`,
		title, season, episode, language, data, scale, fitted, fileID, release, time.Now().Unix())
	return err
}

// Cues are an episode's cues in a language, fit to a video of duration
// seconds and run at the scale they need.
func (s *Service) Cues(ctx context.Context, title string, season int32, episode, language string, duration float64) ([]marker.Cue, error) {
	data, scale, err := s.File(ctx, title, season, episode, language, duration)
	if err != nil {
		return nil, err
	}
	cues, err := marker.ParseVTT(data)
	if err != nil {
		return nil, err
	}
	for index := range cues {
		cues[index].Start *= scale
		cues[index].End *= scale
	}
	return cues, nil
}

// VTT is an episode's subtitles in a language as WebVTT, their lines and
// italics kept, run at the scale they need.
func (s *Service) VTT(ctx context.Context, title string, season int32, episode, language string) ([]byte, error) {
	data, scale, err := s.File(ctx, title, season, episode, language, 0)
	if err != nil {
		return nil, err
	}
	return toVTT(data, scale), nil
}

// fit is the scale subtitles run at on a video of duration seconds: 1, or
// 23.976/25 when they end past it; false when they don't fit or aren't
// full.
func fit(data []byte, duration float64) (float64, bool) {
	cues, err := marker.ParseVTT(data)
	if err != nil || len(cues) == 0 {
		return 0, false
	}
	scale := 1.0
	if last := cues[len(cues)-1].End; last > duration+cueSlack {
		if last*palScale > duration+cueSlack {
			return 0, false
		}
		scale = palScale
		for index := range cues {
			cues[index].Start *= scale
			cues[index].End *= scale
		}
	}
	return scale, marker.Full(cues, duration)
}

// utf8Text is a file as UTF-8: one that isn't is taken for Windows-1251,
// as Russian subtitles often are.
func utf8Text(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if utf8.Valid(data) {
		return data
	}
	decoded, err := charmap.Windows1251.NewDecoder().Bytes(data)
	if err != nil {
		return data
	}
	return decoded
}

// adopt takes the files marking kept before (marking_subtitles), once.
func (s *Service) adopt(ctx context.Context) error {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'marking_subtitles'`).Scan(&exists); err != nil || exists == 0 {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT title, season, episode, data FROM marking_subtitles`)
	if err != nil {
		return err
	}
	type old struct {
		title, episode string
		season         int32
		data           []byte
	}
	var olds []old
	for rows.Next() {
		var x old
		if err := rows.Scan(&x.title, &x.season, &x.episode, &x.data); err != nil {
			rows.Close()
			return err
		}
		olds = append(olds, x)
	}
	rows.Close()
	for _, x := range olds {
		language := "en"
		if bytes.ContainsFunc(x.data, func(r rune) bool { return r >= 'А' && r <= 'я' }) {
			language = "ru"
		}
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO external_subtitles (title, season, episode, language, data, updated)
			VALUES (?, ?, ?, ?, ?, ?)`, x.title, x.season, x.episode, language, utf8Text(x.data), time.Now().Unix()); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, `DROP TABLE marking_subtitles`)
	return err
}

// Missing tells whether a language is known to have no file of an
// episode's (lately).
func (s *Service) Missing(ctx context.Context, title string, season int32, episode, language string) bool {
	kept, ok, err := s.kept(ctx, title, season, episode, language)
	return err == nil && ok && kept.data == nil && time.Since(kept.at) < noneFor
}
