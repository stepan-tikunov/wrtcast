package provider

import (
	"context"
	"errors"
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

	// Not played: no socket is opened for it, and marking waits no more.
	wait, poll := notPlayedWait, notPlayedPoll
	notPlayedWait, notPlayedPoll = 30*time.Millisecond, 10*time.Millisecond
	_, err = client.VideoSegments(ctx, master)
	notPlayedWait, notPlayedPoll = wait, poll
	if !errors.Is(err, ErrNotPlayed) {
		t.Fatalf("unplayed: %v", err)
	}
	if _, playbacks, cdnRequests := fake.counts(); playbacks != 1 || cdnRequests != 0 {
		t.Fatalf("unplayed: %d playbacks, %d CDN requests", playbacks, cdnRequests)
	}

	if _, err := client.MasterPlaylist(ctx, id); err != nil {
		t.Fatal(err)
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
