// Package lyrics requests Apple Music TTML lyrics and parses line- and
// word-synced timing information for playback overlays.
package lyrics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/InkCitrus/apple-music-native-core/catalog"
)

var (
	ErrSignIn      = errors.New("signIn")
	ErrInvalid     = errors.New("invalid")
	ErrUnsupported = errors.New("unsupported")
	ErrUnavailable = errors.New("unavailable")
	errNoLyrics    = errors.New("lyrics not found")
)

const (
	ampAPIBase           = "https://amp-api.music.apple.com/v1"
	appleMusicUserAgent  = "Music/5.7 Android/10 model/Pixel6GR1YH build/1234 (dt:66)"
	maxLyricsResponse    = 3 << 20
	defaultLyricsTimeout = 30 * time.Second
)

var (
	trackIDPattern  = regexp.MustCompile(`^[0-9]{1,24}$`)
	regionPattern   = regexp.MustCompile(`^[a-z]{2}$`)
	languagePattern = regexp.MustCompile(`^[A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$`)
)

// Request mirrors the catalog lyric request fields used by the Apple Music
// clients. TrackID (or its alias AdamID) is the numeric catalog song ID. Region
// defaults to the signed-in account's storefront, language defaults to "en",
// and Type may be empty/"syllable" (word-synced, with static fallback) or
// "static"/"lyrics".
type Request struct {
	TrackID                 string `json:"trackId,omitempty"`
	AdamID                  string `json:"adamId,omitempty"`
	Region                  string `json:"region,omitempty"`
	Language                string `json:"language,omitempty"`
	Type                    string `json:"type,omitempty"`
	ExtendTTMLLocalizations bool   `json:"extendTtmlLocalizations,omitempty"`
}

type Word struct {
	Start int64  `json:"start"`
	End   int64  `json:"end"`
	Text  string `json:"text"`
	Role  string `json:"role,omitempty"`
}

type Line struct {
	Start           int64  `json:"start"`
	End             int64  `json:"end,omitempty"`
	Text            string `json:"text,omitempty"`
	Translation     string `json:"translation,omitempty"`
	Transliteration string `json:"transliteration,omitempty"`
	Words           []Word `json:"words,omitempty"`
}

// Lyrics is a parsed timeline. Lines are sorted by Start and all times are
// milliseconds from the beginning of the track.
type Lyrics struct {
	Lines []Line `json:"lines"`
}

// Response contains the parsed timeline along with metadata and the raw TTML
// returned by the selected Apple Music catalog endpoint.
type Response struct {
	TrackID  string `json:"trackId"`
	Region   string `json:"region,omitempty"`
	Language string `json:"language,omitempty"`
	Source   string `json:"source,omitempty"`
	LyricsID string `json:"lyricsId,omitempty"`
	TTML     string `json:"ttml,omitempty"`
	Lyrics
}

// LineAt returns the line active at positionMs. Lines without an explicit end
// extend to the next line's start. Position is in playback milliseconds.
func (l Lyrics) LineAt(positionMs int64) *Line {
	if positionMs < 0 {
		return nil
	}
	for i := range l.Lines {
		line := &l.Lines[i]
		if positionMs < line.Start {
			continue
		}
		end := line.End
		if end <= line.Start {
			end = math.MaxInt64
			for j := range l.Lines {
				if l.Lines[j].Start > line.Start && l.Lines[j].Start < end {
					end = l.Lines[j].Start
				}
			}
		}
		if positionMs >= line.Start && positionMs < end {
			return line
		}
	}
	return nil
}

// WordAt returns the word/syllable active at positionMs within a line. Words
// without an explicit end extend to the next word or the line end.
func (line Line) WordAt(positionMs int64) *Word {
	if positionMs < 0 {
		return nil
	}
	for i := range line.Words {
		word := &line.Words[i]
		if positionMs < word.Start {
			continue
		}
		end := word.End
		if end <= word.Start {
			end = math.MaxInt64
			for j := range line.Words {
				if line.Words[j].Start > word.Start && line.Words[j].Start < end {
					end = line.Words[j].Start
				}
			}
			if line.End > word.Start && line.End < end {
				end = line.End
			}
		}
		if positionMs >= word.Start && positionMs < end {
			return word
		}
	}
	return nil
}

// At returns the active line and, when available, its active word.
func (l Lyrics) At(positionMs int64) (*Line, *Word) {
	line := l.LineAt(positionMs)
	if line == nil {
		return nil, nil
	}
	return line, line.WordAt(positionMs)
}

type apiPayload struct {
	LyricsID string            `json:"lyricsId"`
	Status   string            `json:"status"`
	Data     []json.RawMessage `json:"data"`
	Errors   []json.RawMessage `json:"errors"`
}

type apiItem struct {
	ID         string `json:"id"`
	Attributes struct {
		TTML              string `json:"ttml"`
		TTMLLocalizations string `json:"ttmlLocalizations"`
		LyricsID          string `json:"lyricsId"`
		Status            string `json:"status"`
	} `json:"attributes"`
}

// Client performs authenticated amp-api catalog lyric requests. HTTP may be
// replaced with a custom transport; requests still validate HTTPS amp-api URLs.
type Client struct {
	HTTP   *http.Client
	Tokens catalog.Tokens
}

func New(tokens catalog.Tokens) *Client {
	return &Client{HTTP: &http.Client{Timeout: defaultLyricsTimeout}, Tokens: tokens}
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: defaultLyricsTimeout}
}

func normalizeType(raw string) (staticOnly bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "syllable", "syllable-lyrics", "ttml", "word":
		return false, true
	case "static", "static-lyrics", "lyrics", "line", "lines":
		return true, true
	default:
		return false, false
	}
}

func lyricsQuery(language string, extend bool) string {
	query := "l[lyrics]=" + url.QueryEscape(language)
	if extend {
		query += "&extend=ttmlLocalizations"
	}
	query += "&l[script]=en-Latn"
	return query
}

func (c *Client) fetchEndpoint(ctx context.Context, region, trackID, kind, language string, extend bool) (ttml, lyricsID string, err error) {
	endpoint := ampAPIBase + "/catalog/" + region + "/songs/" + trackID + "/" + kind + "?" + lyricsQuery(language, extend)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", ErrUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+c.Tokens.Developer)
	request.Header.Set("Music-User-Token", c.Tokens.User)
	request.Header.Set("Origin", "https://music.apple.com")
	request.Header.Set("Referer", "https://music.apple.com/")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", appleMusicUserAgent)

	httpClient := *c.httpClient()
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("redirect limit")
		}
		if req.URL.Scheme != "https" || req.URL.Hostname() != "amp-api.music.apple.com" {
			return errors.New("invalid redirect")
		}
		return nil
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return "", "", ErrUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", "", ErrSignIn
	case http.StatusNotFound, http.StatusGone:
		return "", "", errNoLyrics
	case http.StatusBadRequest:
		return "", "", ErrInvalid
	case http.StatusOK:
	default:
		return "", "", ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxLyricsResponse+1))
	if err != nil || len(body) > maxLyricsResponse {
		return "", "", ErrUnavailable
	}
	var payload apiPayload
	if json.Unmarshal(body, &payload) != nil {
		return "", "", ErrUnavailable
	}
	for _, rawItem := range payload.Data {
		var item apiItem
		if json.Unmarshal(rawItem, &item) != nil {
			continue
		}
		ttml = item.Attributes.TTMLLocalizations
		if strings.TrimSpace(ttml) == "" {
			ttml = item.Attributes.TTML
		}
		if strings.TrimSpace(ttml) == "" {
			continue
		}
		lyricsID = payload.LyricsID
		if lyricsID == "" {
			lyricsID = item.Attributes.LyricsID
		}
		return ttml, lyricsID, nil
	}
	if len(payload.Errors) > 0 || len(payload.Data) == 0 {
		return "", "", errNoLyrics
	}
	return "", "", errNoLyrics
}

// Fetch requests and parses lyrics for a catalog song. It tries the
// word-synced syllable-lyrics endpoint first and falls back to the line-synced
// lyrics endpoint when the first response has no usable TTML. Errors use only
// the sanitized categories ErrSignIn, ErrInvalid, ErrUnsupported and
// ErrUnavailable.
func (c *Client) Fetch(ctx context.Context, req Request) (Response, error) {
	var out Response
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return out, ErrUnavailable
	}
	trackID := strings.TrimSpace(req.TrackID)
	if trackID == "" {
		trackID = strings.TrimSpace(req.AdamID)
	}
	if trackID == "" {
		return out, ErrInvalid
	}
	if !trackIDPattern.MatchString(trackID) {
		return out, ErrUnsupported
	}
	language := strings.TrimSpace(req.Language)
	if language == "" {
		language = "en"
	}
	language = strings.ReplaceAll(language, "_", "-")
	if !languagePattern.MatchString(language) {
		return out, ErrInvalid
	}
	staticOnly, ok := normalizeType(req.Type)
	if !ok {
		return out, ErrUnsupported
	}
	if strings.TrimSpace(c.Tokens.Developer) == "" || strings.TrimSpace(c.Tokens.User) == "" {
		return out, ErrSignIn
	}
	region := strings.ToLower(strings.TrimSpace(req.Region))
	if region == "" {
		catalogClient := catalog.Client{HTTP: c.httpClient(), Tokens: c.Tokens}
		var err error
		region, err = catalogClient.Storefront(ctx)
		if err != nil {
			if err.Error() == "signIn" {
				return out, ErrSignIn
			}
			return out, ErrUnavailable
		}
	} else if !regionPattern.MatchString(region) {
		return out, ErrInvalid
	}

	kinds := []string{"syllable-lyrics", "lyrics"}
	if staticOnly {
		kinds = []string{"lyrics"}
	}
	sawUnavailable := false
	sawInvalid := false
	for _, kind := range kinds {
		ttml, lyricsID, err := c.fetchEndpoint(ctx, region, trackID, kind, language, req.ExtendTTMLLocalizations)
		if err == nil {
			parsed, parseErr := ParseTTML(ttml)
			if parseErr == nil && len(parsed.Lines) > 0 {
				return Response{
					TrackID:  trackID,
					Region:   region,
					Language: language,
					Source:   kind,
					LyricsID: lyricsID,
					TTML:     ttml,
					Lyrics:   parsed,
				}, nil
			}
			if parseErr != nil {
				sawUnavailable = true
			}
			continue
		}
		if errors.Is(err, ErrSignIn) {
			return out, ErrSignIn
		}
		if errors.Is(err, ErrInvalid) {
			sawInvalid = true
			continue
		}
		if errors.Is(err, ErrUnavailable) {
			sawUnavailable = true
			continue
		}
		if ctx.Err() != nil {
			return out, ErrUnavailable
		}
	}
	if ctx.Err() != nil || sawUnavailable {
		return out, ErrUnavailable
	}
	if sawInvalid {
		return out, ErrInvalid
	}
	return out, ErrUnsupported
}
