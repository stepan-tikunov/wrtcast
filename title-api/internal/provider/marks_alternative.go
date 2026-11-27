package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// An episode no primary player plays is marked on the alternative
// player's video: the episode played alone, as the ones after it have no
// source until they are asked for, and only once the router plays it, so
// that a page's streams asked for ahead open no playback socket. Its
// segments and subtitles come through the relay: the segments kept on
// disk, else from the CDN as a seek preview's (no part of the playback
// the player's site is told of), the lightest quality.

// ErrNotPlayed: the alternative source of an episode to mark was not
// played within notPlayedWait, so it is not resolved; no fault of the
// episode's, it is marked when played.
var ErrNotPlayed = errors.New("the alternative source was not played")

// How long marking waits for the router to play an alternative source,
// looking every notPlayedPoll.
var (
	notPlayedWait = 90 * time.Second
	notPlayedPoll = 3 * time.Second
)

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

// alternativeSegments are the segments of the lightest quality of an
// alternative source, as short links, once the router has played it.
func (c *Client) alternativeSegments(ctx context.Context, id string) ([]VideoSegment, error) {
	entry, err := c.masters.entry(id)
	if err != nil {
		return nil, err
	}
	if entry.source == nil {
		return nil, ErrMasterNotFound
	}
	// The router plays the dub it prefers: any dub of the file will do,
	// they share the page's media state.
	deadline := time.Now().Add(notPlayedWait)
	for {
		if played, playedID := c.masters.played(entry.source.media); played != nil {
			entry, id = played, playedID
			break
		}
		if time.Now().After(deadline) {
			return nil, ErrNotPlayed
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(notPlayedPoll):
		}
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
