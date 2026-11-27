package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// An episode no primary player plays is marked on the alternative
// player's video, as the primary player's are: the episode played and the
// two after it in the player's catalog. Marking prepares each (Prepare):
// the source the router plays of it, any dub, if it does within
// routerWait; else one of title-api's own, its playback asked for and
// resolved as the router would, and ended once marked. The segments and
// subtitles come through the relay: the segments kept on disk, else from
// the CDN as a seek preview's (no part of the playback the player's site
// is told of), the lowest quality.

// How long marking waits for the router to play the episode played, and
// how often it looks.
var (
	routerWait = 20 * time.Second
	routerPoll = 2 * time.Second
)

// alternativeEpisode is an episode of an alternative player's catalog.
type alternativeEpisode struct {
	season  int32
	episode string
}

// after are the episodes of the catalog after one, ahead at most, in the
// order of their seasons and numbers, those with a file alone.
func (catalog alternativeCatalog) after(season int32, episode string, ahead int) []alternativeEpisode {
	var all []alternativeEpisode
	for seasonKey, episodes := range catalog.episodes() {
		number, err := strconv.ParseInt(seasonKey, 10, 32)
		if err != nil {
			continue
		}
		for episodeKey, translations := range episodes {
			for _, file := range translations {
				if file.ID > 0 && strings.TrimSpace(episodeKey) != "" {
					all = append(all, alternativeEpisode{season: int32(number), episode: strings.TrimSpace(episodeKey)})
					break
				}
			}
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].season != all[j].season {
			return all[i].season < all[j].season
		}
		return episodeNumberLess(all[i].episode, all[j].episode)
	})
	for index, e := range all {
		if e.season == season && e.episode == strings.TrimSpace(episode) {
			return all[index+1 : min(len(all), index+1+ahead)]
		}
	}
	return nil
}

// alternativeUnmarkedEpisodes are the episode played, on the first
// alternative stream of streams, and the ones after it of the player's
// catalog, which have no source yet.
func (c *Client) alternativeUnmarkedEpisodes(title string, season int32, episode string, streams []MovieStream, player string, next []alternativeEpisode) []UnmarkedEpisode {
	e, ok := c.alternativeUnmarked(title, season, episode, streams)
	if !ok {
		return nil
	}
	e.Player = player
	result := []UnmarkedEpisode{e}
	for _, x := range next {
		result = append(result, UnmarkedEpisode{Title: title, Season: x.season, Episode: x.episode, Player: player})
	}
	return result
}

// Prepare makes an episode to mark ready: one of the alternative player's
// gets its source, the router's or title-api's own, resolved (see above);
// done ends title-api's own once marked, never the router's. One of a primary player's is
// ready as it is.
func (c *Client) Prepare(ctx context.Context, e UnmarkedEpisode) (UnmarkedEpisode, func(), error) {
	done := func() {}
	if e.Player == "" {
		return e, done, nil
	}
	// The router's source of it, if it plays one within routerWait. One it
	// doesn't is not title-api's to resolve and end: it may play it later.
	if id, ok := c.mediaID(e.Master); ok {
		if entry, err := c.masters.entry(id); err == nil && entry.source != nil {
			deadline := time.Now().Add(routerWait)
			for {
				if played, id := c.masters.played(entry.source.media); played != nil {
					e.Master = c.mediaBaseURL + "/v1/media/" + id + "/master.m3u8"
					return e, done, nil
				}
				if time.Now().After(deadline) {
					break
				}
				select {
				case <-ctx.Done():
					return e, done, ctx.Err()
				case <-time.After(routerPoll):
				}
			}
		}
	}
	// title-api's own: an episode ahead, one the router doesn't play, or
	// one whose source is gone (a restart).
	streams, err := c.alternativeStreams(ctx, e.Title, e.Player, e.Season, e.Episode)
	if err != nil {
		return e, done, err
	}
	prepared, ok := c.alternativeUnmarked(e.Title, e.Season, e.Episode, streams)
	if !ok {
		return e, done, ErrMasterNotFound
	}
	prepared.Player = e.Player
	e = prepared
	id, _ := c.mediaID(e.Master)
	entry, err := c.masters.entry(id)
	if err != nil {
		return e, done, err
	}
	if _, err := entry.playlist(ctx); err != nil {
		return e, done, err
	}
	return e, entry.source.end, nil
}

// The longest a video may differ from the one marked by title-api and
// still take its sections as they are (see alternativeSource.sections).
const markedSlack = 2.0

// alternativeUnmarked is the episode to mark on the first alternative
// stream of streams: its master and its subtitles, as relay links.
func (c *Client) alternativeUnmarked(title string, season int32, episode string, streams []MovieStream) (UnmarkedEpisode, bool) {
	for _, stream := range streams {
		id, ok := c.mediaID(stream.MasterPlaylistURL)
		if !ok {
			continue
		}
		if entry, err := c.masters.entry(id); err != nil || entry.source == nil {
			continue
		}
		subtitles := make([]SubtitleTrack, 0, len(stream.Subtitles))
		for _, track := range stream.Subtitles {
			if track.PlaylistURL == "" {
				continue
			}
			track.PlaylistURL = c.mediaBaseURL + "/v1/media/" + id + "/cdn?u=" + url.QueryEscape(track.PlaylistURL)
			subtitles = append(subtitles, track)
		}
		return UnmarkedEpisode{Title: title, Season: season, Episode: episode, Master: stream.MasterPlaylistURL, Subtitles: subtitles}, true
	}
	return UnmarkedEpisode{}, false
}

// mediaID is the media id of a master of title-api's own.
func (c *Client) mediaID(master string) (string, bool) {
	rest, ok := strings.CutPrefix(master, c.mediaBaseURL+"/v1/media/")
	if !ok {
		return "", false
	}
	id, ok := strings.CutSuffix(rest, "/master.m3u8")
	return id, ok && id != "" && !strings.Contains(id, "/")
}

// alternativeSegments are the segments of the lowest quality of an
// alternative source, as short links, the source resolved first if it is
// not yet.
func (c *Client) alternativeSegments(ctx context.Context, id string) ([]VideoSegment, error) {
	entry, err := c.masters.entry(id)
	if err != nil {
		return nil, err
	}
	if entry.source == nil {
		return nil, ErrMasterNotFound
	}
	if _, err := entry.playlist(ctx); err != nil {
		return nil, fmt.Errorf("master: %w", err)
	}
	source := entry.source
	quality := source.lowestQuality()
	if quality == "" {
		return nil, errors.New("no quality to mark on")
	}
	body, err := source.levelPlaylist(ctx, quality)
	if err != nil {
		return nil, fmt.Errorf("media playlist: %w", err)
	}
	playlistURL := c.mediaBaseURL + "/v1/media/" + id + "/quality/" + quality + "/playlist.m3u8"
	segments, err := parseMediaPlaylist(playlistURL, string(body))
	if err != nil {
		return nil, err
	}
	result := make([]VideoSegment, 0, len(segments))
	for _, segment := range segments {
		result = append(result, VideoSegment{URL: segment.url, Start: segment.start, Duration: segment.duration, Init: segment.init})
	}
	return result, nil
}

// resolved tells whether the master has been resolved: the router asked
// for it. One being resolved is not yet.
func (entry *storedMaster) resolved() bool {
	if !entry.mu.TryLock() {
		return false
	}
	defer entry.mu.Unlock()
	return entry.body != nil
}

// played is a source of media resolved, and its id; nil if none is.
func (store *masterStore) played(media *mediaState) (*storedMaster, string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.cleanup(time.Now())
	for id, entry := range store.entries {
		if entry.source != nil && entry.source.media == media && entry.resolved() {
			return entry, id
		}
	}
	return nil, ""
}

// lowestQuality is the source's lowest quality.
func (source *alternativeSource) lowestQuality() string {
	source.mu.Lock()
	defer source.mu.Unlock()
	lowest := 0
	for key, link := range source.qualities {
		if value, err := strconv.Atoi(key); err == nil && value > 0 && link != "" && (lowest == 0 || value < lowest) {
			lowest = value
		}
	}
	if lowest == 0 {
		return ""
	}
	return strconv.Itoa(lowest)
}

// relayLink is the media id and the CDN link of a relay link of
// title-api's own: a quality's short part or init link, or a /cdn link.
func (c *Client) relayLink(rawURL string) (string, string, bool, error) {
	rest, ok := strings.CutPrefix(rawURL, c.mediaBaseURL+"/v1/media/")
	if !ok {
		return "", "", false, nil
	}
	target, err := url.Parse(rawURL)
	if err != nil {
		return "", "", true, err
	}
	parts := strings.Split(strings.SplitN(rest, "?", 2)[0], "/")
	switch {
	case len(parts) == 2 && parts[1] == "cdn":
		link := target.Query().Get("u")
		if link == "" {
			return "", "", true, ErrMediaURL
		}
		return parts[0], link, true, nil
	case len(parts) == 6 && parts[1] == "quality" && (parts[3] == "part" || parts[3] == "init"):
		index, err := strconv.Atoi(parts[4])
		if err != nil {
			return "", "", true, ErrMediaURL
		}
		link, err := c.QualityPart(parts[0], parts[2], parts[3] == "init", index)
		return parts[0], link, true, err
	}
	return "", "", true, ErrMediaURL
}

// fetchRelayed is a CDN link of a media: the segment kept, if it is, else
// from the CDN as a preview's.
func (c *Client) fetchRelayed(ctx context.Context, id, link string) ([]byte, error) {
	entry, err := c.masters.entry(id)
	if err != nil {
		return nil, err
	}
	if c.segments != nil && entry.source != nil {
		target := link
		if mapped := entry.source.media.mapped(link); mapped != "" {
			target = mapped
		}
		if place, ok := entry.source.placeOf(target); ok {
			if response := c.segments.serve(ctx, place.key(entry.source)); response != nil {
				defer response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return io.ReadAll(response.Body)
				}
			}
		}
	}
	response, err := c.FetchMedia(ctx, id, link, true)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, &alternativeStatusError{status: response.Status, code: response.StatusCode, vd: response.Header.Get("X-VD")}
	}
	return io.ReadAll(io.LimitReader(response.Body, 64<<20))
}

// markedSections are the sections title-api marked of the source's
// episode, when its video is the one marked (or as long within
// markedSlack); none otherwise.
func (source *alternativeSource) markedSections() []Section {
	value, ok := source.client.videos.Load(source.id)
	if !ok {
		return nil
	}
	video := value.(Video)
	list, duration := source.client.marked(video.Title, video.Season, video.Episode)
	if len(list) == 0 {
		return nil
	}
	if own := source.duration(); own > 0 && duration > 0 && math.Abs(own-duration) > markedSlack {
		return nil
	}
	return list
}
