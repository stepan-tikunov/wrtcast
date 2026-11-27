package marking

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"title-api/internal/extsubs"
	"title-api/internal/marker"
	"title-api/internal/provider"
)

type fakeExternal struct {
	cues  map[string][]marker.Cue
	err   error
	asked []string
}

func (f *fakeExternal) Cues(_ context.Context, _ string, _ int32, _ string, language string, _ float64) ([]marker.Cue, error) {
	f.asked = append(f.asked, language)
	if f.err != nil {
		return nil, f.err
	}
	cues, ok := f.cues[language]
	if !ok {
		return nil, extsubs.ErrNone
	}
	return cues, nil
}

func cuesOf(step, end float64) []marker.Cue {
	var cues []marker.Cue
	for t := 0.0; t+1 <= end; t += step {
		cues = append(cues, marker.Cue{Start: t, End: t + 1, Text: "x"})
	}
	return cues
}

// The cues of the first language with full ones are taken, each language
// asked for (to be kept for watching); a source that fails is no fault of
// the episode; the episodes kept as having no subtitles are tried again,
// once.
func TestExternalCues(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ctx := context.Background()
	e := provider.UnmarkedEpisode{Title: "t", Season: 5, Episode: "1"}
	if _, err := s.externalCues(ctx, e, 1320); !errors.Is(err, errNoSubtitles) {
		t.Fatalf("without a source: %v", err)
	}
	if err := s.store.tried(ctx, e, stateNoSubtitles, errNoSubtitles, time.Time{}); err != nil {
		t.Fatal(err)
	}
	ext := &fakeExternal{cues: map[string][]marker.Cue{"en": cuesOf(400, 1300), "ru": cuesOf(20, 1300)}}
	if err := s.UseSubtitles(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.episode(ctx, "t", 5, "1"); ok {
		t.Fatal("no_subtitles kept")
	}
	cues, err := s.externalCues(ctx, e, 1320)
	if err != nil || len(cues) != 65 || strings.Join(ext.asked, ",") != "en,ru" {
		t.Fatalf("%d cues, %v, asked %v", len(cues), err, ext.asked)
	}
	ext.cues = map[string][]marker.Cue{}
	if _, err := s.externalCues(ctx, e, 1320); !errors.Is(err, errNoSubtitles) {
		t.Fatalf("none: %v", err)
	}
	ext.err = errors.New("401")
	if _, err := s.externalCues(ctx, e, 1320); !errors.Is(err, errExternal) {
		t.Fatalf("failed source: %v", err)
	}
	// Once only: later ones are kept.
	if err := s.store.tried(ctx, provider.UnmarkedEpisode{Title: "t", Season: 5, Episode: "2"}, stateNoSubtitles, errNoSubtitles, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := s.UseSubtitles(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.episode(ctx, "t", 5, "2"); !ok {
		t.Fatal("no_subtitles forgotten twice")
	}
}

// The episodes marked whose intro's end wasn't found are forgotten once.
func TestRetryIntroEnds(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ctx := context.Background()
	for _, x := range []struct {
		episode string
		result  map[string]any
	}{
		{"1", map[string]any{"errors": map[string]string{"intro_end": "frame 0 of 54"}}},
		{"2", map[string]any{"errors": map[string]string{}}},
	} {
		if err := s.store.done(ctx, provider.UnmarkedEpisode{Title: "t", Season: 1, Episode: x.episode}, nil, 1300, "m", 0, x.result); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.setSetting(ctx, "retry_intro_ends", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.retryIntroEnds(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.episode(ctx, "t", 1, "1"); ok {
		t.Fatal("kept the one without its intro's end")
	}
	if _, ok, _ := s.store.episode(ctx, "t", 1, "2"); !ok {
		t.Fatal("forgot one marked whole")
	}
	if err := s.store.done(ctx, provider.UnmarkedEpisode{Title: "t", Season: 1, Episode: "3"}, nil, 1300, "m", 0,
		map[string]any{"errors": map[string]string{"intro_end": "frame 0 of 9"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.retryIntroEnds(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.episode(ctx, "t", 1, "3"); !ok {
		t.Fatal("forgot twice")
	}
}

func TestForget(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ctx := context.Background()
	if err := s.store.done(ctx, provider.UnmarkedEpisode{Title: "t", Season: 5, Episode: "1"}, nil, 1300, "m", 0, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Forget(ctx, "t", 5, " 1 "); err != nil || !ok {
		t.Fatalf("forget: %v, %v", ok, err)
	}
	if _, ok, _ := s.store.episode(ctx, "t", 5, "1"); ok {
		t.Fatal("kept")
	}
	if ok, err := s.Forget(ctx, "t", 5, "1"); err != nil || ok {
		t.Fatalf("forget none: %v, %v", ok, err)
	}
}
