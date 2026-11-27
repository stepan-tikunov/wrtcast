// Package opensubtitles finds the subtitles of an episode on
// OpenSubtitles (api.opensubtitles.com), by its series' TMDB ID, for
// marking the episodes whose players have none.
//
// The API takes a consumer's key; one "under dev" downloads 100 files a
// day without a user's sign-in. It answers a query whose parameters are
// not in alphabetical order with a redirect, so they are sent sorted.
package opensubtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBaseURL = "https://api.opensubtitles.com/api/v1"
	userAgent      = "title-api v1.0"
)

// The languages asked for, preferred first.
var languages = []string{"en", "ru"}

// Client asks OpenSubtitles' API.
type Client struct {
	key     string
	baseURL string
	http    *http.Client
}

// New is a client with a consumer's key; httpClient nil is a default one.
func New(key string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{key: key, baseURL: defaultBaseURL, http: httpClient}
}

// Candidate is a file of subtitles found.
type Candidate struct {
	FileID    int64
	Language  string
	Release   string
	FPS       float64
	Downloads int
	Trusted   bool
	// Made by a machine: an AI's or a machine's translation.
	Machine bool
}

// Episode are the subtitles of a series' episode, by the series' TMDB ID,
// the best first: of the languages preferred first, those not made by a
// machine first, then of trusted uploaders, then the most downloaded.
func (c *Client) Episode(ctx context.Context, tmdbID uint64, season int32, episode string) ([]Candidate, error) {
	query := url.Values{}
	query.Set("episode_number", strings.TrimSpace(episode))
	query.Set("languages", strings.Join(languages, ","))
	query.Set("parent_tmdb_id", strconv.FormatUint(tmdbID, 10))
	query.Set("season_number", strconv.Itoa(int(season)))
	var reply struct {
		Data []struct {
			Attributes struct {
				Language     string  `json:"language"`
				Release      string  `json:"release"`
				FPS          float64 `json:"fps"`
				Downloads    int     `json:"download_count"`
				Trusted      bool    `json:"from_trusted"`
				AITranslated bool    `json:"ai_translated"`
				Machine      bool    `json:"machine_translated"`
				Files        []struct {
					FileID int64 `json:"file_id"`
				} `json:"files"`
			} `json:"attributes"`
		} `json:"data"`
	}
	// url.Values.Encode sorts the keys, as the API wants them.
	if err := c.do(ctx, http.MethodGet, "/subtitles?"+query.Encode(), nil, &reply); err != nil {
		return nil, err
	}
	var result []Candidate
	for _, x := range reply.Data {
		a := x.Attributes
		if len(a.Files) == 0 || a.Files[0].FileID == 0 {
			continue
		}
		result = append(result, Candidate{
			FileID: a.Files[0].FileID, Language: a.Language, Release: a.Release, FPS: a.FPS,
			Downloads: a.Downloads, Trusted: a.Trusted, Machine: a.AITranslated || a.Machine,
		})
	}
	sort.SliceStable(result, func(i, j int) bool { return better(result[i], result[j]) })
	return result, nil
}

func better(a, b Candidate) bool {
	if ra, rb := rank(a.Language), rank(b.Language); ra != rb {
		return ra < rb
	}
	if a.Machine != b.Machine {
		return !a.Machine
	}
	if a.Trusted != b.Trusted {
		return a.Trusted
	}
	return a.Downloads > b.Downloads
}

func rank(language string) int {
	for index, preferred := range languages {
		if strings.EqualFold(language, preferred) {
			return index
		}
	}
	return len(languages)
}

// Download is the file of a candidate (SRT, as a rule), one of the day's
// downloads.
func (c *Client) Download(ctx context.Context, fileID int64) ([]byte, error) {
	if fileID <= 0 {
		return nil, fmt.Errorf("download: no file %d", fileID)
	}
	var reply struct {
		Link    string `json:"link"`
		Message string `json:"message"`
	}
	body, _ := json.Marshal(map[string]int64{"file_id": fileID})
	if err := c.do(ctx, http.MethodPost, "/download", body, &reply); err != nil {
		return nil, err
	}
	if reply.Link == "" {
		return nil, fmt.Errorf("download %d: no link: %s", fileID, reply.Message)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, reply.Link, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %d: %s", fileID, response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, 4<<20))
}

// ErrStatus is an answer of the API other than 200.
var ErrStatus = errors.New("OpenSubtitles answered")

func (c *Client) do(ctx context.Context, method, path string, body []byte, reply any) error {
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Api-Key", c.key)
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	// A redirect would drop the key; one is an error.
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if response.StatusCode != http.StatusOK {
		text := strings.TrimSpace(string(data))
		if len(text) > 200 {
			text = text[:200]
		}
		return fmt.Errorf("%w %s on %s %s: %s", ErrStatus, response.Status, method, strings.SplitN(path, "?", 2)[0], text)
	}
	return json.Unmarshal(data, reply)
}
