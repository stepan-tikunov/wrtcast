package provider

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"
)

// An episode no primary player plays is marked on the alternative
// player's video once the router plays it: the lowest quality's segments
// by title-api's short links, fetched through the relay, and its
// subtitles by /cdn links; what title-api marked comes with the source's
// headers, on a video as long as the one marked.
func TestAlternativeMarking(t *testing.T) {
	fake := newFakeAlternativePlayer(t, true, 1, "")
	client, err := NewClient(Config{BaseURL: "https://example.com", MediaBaseURL: "https://api.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	client.telemetryTiming.adBlock = 10 * time.Millisecond
	t.Cleanup(client.Close)
	id := alternativeMasterID(t, client, fake)
	master := "https://api.example.com/v1/media/" + id + "/master.m3u8"
	ctx := context.Background()

	if got, ok := client.mediaID(master); !ok || got != id {
		t.Fatalf("mediaID = %q, %v", got, ok)
	}
	for _, other := range []string{"https://cdn.example.com/master.m3u8", "https://api.example.com/v1/media/" + id + "/quality/480/playlist.m3u8"} {
		if _, ok := client.mediaID(other); ok {
			t.Fatalf("mediaID(%q) took it", other)
		}
	}

	// The router doesn't play it: title-api asks for a source of its own,
	// resolves it and ends it once marked; the router's is left be.
	wait, poll := routerWait, routerPoll
	routerWait, routerPoll = 30*time.Millisecond, 10*time.Millisecond
	defer func() { routerWait, routerPoll = wait, poll }()
	_, playbacks, _ := fake.counts()
	own, done, err := client.Prepare(ctx, UnmarkedEpisode{Title: "title", Master: master, Player: fake.url()})
	ownID, _ := client.mediaID(own.Master)
	if _, after, _ := fake.counts(); err != nil || own.Master == master || ownID == "" || after != playbacks+1 {
		t.Fatalf("prepared %+v, %v", own, err)
	}
	if entry, _ := client.masters.entry(id); entry.resolved() {
		t.Fatal("the router's source resolved")
	}
	if entry, _ := client.masters.entry(ownID); !entry.resolved() {
		t.Fatal("its own not resolved")
	}
	done()

	// Played by the router: its source is taken as it is, and not ended.
	if _, err := client.MasterPlaylist(ctx, id); err != nil {
		t.Fatal(err)
	}
	if again, done, err := client.Prepare(ctx, UnmarkedEpisode{Title: "title", Master: master, Player: fake.url()}); err != nil || again.Master != master {
		t.Fatalf("again %+v, %v", again, err)
	} else {
		done()
	}
	segments, err := client.VideoSegments(ctx, master)
	short := "https://api.example.com/v1/media/" + id + "/quality/480/part/0/seg-0.ts"
	if err != nil || len(segments) != 2 || segments[0].URL != short || segments[1].Start != 10 || segments[1].Duration != 10 {
		t.Fatalf("segments %+v, %v", segments, err)
	}
	data, err := client.Fetch(ctx, short)
	if err != nil || len(data) != 50000 {
		t.Fatalf("fragment: %d bytes, %v", len(data), err)
	}
	entry, _ := client.masters.entry(id)
	if _, _, loads := entry.source.media.stats(); loads != 0 {
		t.Fatalf("marking's fragment fed the player's estimate: %d loads", loads)
	}
	if _, err := client.Fetch(ctx, "https://api.example.com/v1/media/"+id+"/quality/480/part/9/seg-9.ts"); !errors.Is(err, ErrMasterNotFound) {
		t.Fatalf("part 9: %v", err)
	}

	// An episode ahead has no source yet: its playback is asked for.
	_, playbacks, _ = fake.counts()
	ahead, done, err := client.Prepare(ctx, UnmarkedEpisode{Title: "title", Player: fake.url()})
	if _, after, _ := fake.counts(); err != nil || after != playbacks+1 || ahead.Master == "" || ahead.Master == master {
		t.Fatalf("ahead %+v, %v, %d playbacks", ahead, err, after-playbacks)
	}
	if aheadID, ok := client.mediaID(ahead.Master); !ok {
		t.Fatalf("ahead master %q", ahead.Master)
	} else if entry, _ := client.masters.entry(aheadID); !entry.resolved() {
		t.Fatal("ahead not resolved")
	}
	done()

	// A primary player's episode is ready as it is.
	if primary, _, err := client.Prepare(ctx, UnmarkedEpisode{Master: "https://cdn.example.com/master.m3u8"}); err != nil || primary.Master != "https://cdn.example.com/master.m3u8" {
		t.Fatalf("primary %+v, %v", primary, err)
	}

	cdn := fake.cdn.URL + "/sub.vtt?t=1"
	streams := []MovieStream{
		{MasterPlaylistURL: "https://cdn.example.com/master.m3u8"},
		{MasterPlaylistURL: master, Subtitles: []SubtitleTrack{{ID: "1", Language: "en", PlaylistURL: cdn}, {ID: "2"}}},
	}
	e, ok := client.alternativeUnmarked("title", 1, "2", streams)
	link := "https://api.example.com/v1/media/" + id + "/cdn?u=" + url.QueryEscape(cdn)
	if !ok || e.Master != master || e.Season != 1 || e.Episode != "2" || len(e.Subtitles) != 1 || e.Subtitles[0].PlaylistURL != link {
		t.Fatalf("unmarked %+v, %v", e, ok)
	}
	if gotID, gotLink, relayed, err := client.relayLink(link); !relayed || err != nil || gotID != id || gotLink != cdn {
		t.Fatalf("relayLink = %q, %q, %v, %v", gotID, gotLink, relayed, err)
	}
	if _, _, relayed, _ := client.relayLink(cdn); relayed {
		t.Fatal("a CDN link taken for a relay link")
	}

	marks := &durationMarks{sections: []Section{{Kind: SectionIntro, Start: 1, End: 8, Skippable: true}}, duration: 20}
	client.marks = marks
	if list, _ := entry.source.sections(); len(list) != 1 || list[0].End != 8 {
		t.Fatalf("sections %+v", list)
	}
	marks.duration = 40
	if list, _ := entry.source.sections(); list != nil {
		t.Fatalf("sections of another video %+v", list)
	}
}

// durationMarks marks every episode alike, on a video of duration.
type durationMarks struct {
	sections []Section
	duration float64
}

func (m *durationMarks) Sections(string, int32, string) ([]Section, float64) {
	return m.sections, m.duration
}

func (m *durationMarks) Unmarked([]UnmarkedEpisode) {}

// The episodes after one in the alternative player's catalog: by season,
// then number, those with a file alone.
func TestAlternativeCatalogAfter(t *testing.T) {
	t.Parallel()
	catalog := alternativeCatalog{Type: "serial", All: []byte(`{
		"1":{"1":{"t":{"id":11}},"2":{"t":{"id":12}},"10":{"t":{"id":110}},"3":{"t":{"id":0}}},
		"2":{"1":{"a":{"id":0},"b":{"id":21}}},"x":{"1":{"t":{"id":9}}}}`)}
	got := fmt.Sprint(catalog.after(1, "2", 2))
	if got != "[{1 10} {2 1}]" {
		t.Fatalf("after 1:2 = %s", got)
	}
	if got := catalog.after(2, "1", 2); len(got) != 0 {
		t.Fatalf("after the last = %v", got)
	}
	if got := catalog.after(5, "1", 2); got != nil {
		t.Fatalf("after one not there = %v", got)
	}
}
