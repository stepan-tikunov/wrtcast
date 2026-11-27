package marking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"title-api/internal/provider"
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

// Subtitles found elsewhere are taken as they are, or run at 23.976/25
// when a PAL release's end past the video; ones that end further past it,
// or aren't full, are not.
func TestFitCues(t *testing.T) {
	t.Parallel()
	if cues, ok := fitCues(srt(30, 1300), 1320); !ok || cues[len(cues)-1].End > 1320 {
		t.Fatalf("as they are: %v", ok)
	}
	cues, ok := fitCues(srt(30, 1376), 1320)
	if last := cues[len(cues)-1].End; !ok || last > 1320 || last < 1290 {
		t.Fatalf("PAL: %v, ends at %.1f", ok, last)
	}
	if _, ok := fitCues(srt(30, 1500), 1320); ok {
		t.Fatal("another cut taken")
	}
	if _, ok := fitCues(srt(400, 1300), 1320); ok {
		t.Fatal("too few cues taken")
	}
}

type fakeExternal struct {
	files [][]byte
	finds int
}

func (f *fakeExternal) Find(context.Context, string, int32, string) ([]func(context.Context) ([]byte, error), error) {
	f.finds++
	var result []func(context.Context) ([]byte, error)
	for _, data := range f.files {
		result = append(result, func(context.Context) ([]byte, error) { return data, nil })
	}
	return result, nil
}

// The first file found that fits is taken and kept; the episodes kept as
// having no subtitles are tried again, once.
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
	ext := &fakeExternal{files: [][]byte{srt(30, 1600), srt(20, 1300)}}
	if err := s.UseSubtitles(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.episode(ctx, "t", 5, "1"); ok {
		t.Fatal("no_subtitles kept")
	}
	cues, err := s.externalCues(ctx, e, 1320)
	if err != nil || len(cues) != 65 {
		t.Fatalf("%d cues, %v", len(cues), err)
	}
	if cues, err := s.externalCues(ctx, e, 1320); err != nil || len(cues) != 65 || ext.finds != 1 {
		t.Fatalf("again: %d cues, %v, %d finds", len(cues), err, ext.finds)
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
	other := provider.UnmarkedEpisode{Title: "t", Season: 5, Episode: "3"}
	ext.files = [][]byte{srt(30, 1600)}
	if _, err := s.externalCues(ctx, other, 1320); !errors.Is(err, errNoSubtitles) {
		t.Fatalf("none fits: %v", err)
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
