package lyrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/InkCitrus/apple-music-native-core/catalog"
)

const sampleTTML = `
<tt xmlns="http://www.w3.org/ns/ttml" xmlns:itunes="http://music.apple.com/lyric-ttml-internal" xmlns:ttm="http://www.w3.org/ns/ttml#metadata">
  <head>
    <metadata>
      <itunes:translations>
        <translation type="subtitle" xml:lang="zh-Hans-CN">
          <text for="L1">残酷的夏天</text>
        </translation>
      </itunes:translations>
    </metadata>
  </head>
  <body>
    <div>
      <p begin="00:12.500" end="00:15.200" itunes:key="L1">
        <span begin="00:12.500" end="00:13.400">Cruel</span> <span begin="00:13.400" end="00:15.200">Summer</span>
      </p>
      <p begin="00:16.000" end="00:18.000">
        <span begin="00:16.000" end="00:17.000">春</span><span begin="00:17.000" end="00:18.000">日影</span>
        <span ttm:role="x-translation">Haruhikage</span>
      </p>
    </div>
  </body>
</tt>`

func TestParseAppleTTMLSample(t *testing.T) {
	parsed, err := ParseTTML(sampleTTML)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Lines) != 2 {
		t.Fatalf("got %d lines, want 2: %#v", len(parsed.Lines), parsed.Lines)
	}
	first := parsed.Lines[0]
	if first.Start != 12500 || first.End != 15200 || first.Translation != "残酷的夏天" {
		t.Fatalf("unexpected first line: %#v", first)
	}
	if len(first.Words) != 2 || first.Words[0].Text != "Cruel " || first.Words[1].Text != "Summer" {
		t.Fatalf("unexpected first words: %#v", first.Words)
	}
	if first.Words[0].Start != 12500 || first.Words[0].End != 13400 || first.Words[1].Start != 13400 || first.Words[1].End != 15200 {
		t.Fatalf("unexpected word timing: %#v", first.Words)
	}
	second := parsed.Lines[1]
	if second.Translation != "Haruhikage" {
		t.Fatalf("unexpected inline translation: %#v", second)
	}
	var joined strings.Builder
	for _, word := range second.Words {
		joined.WriteString(word.Text)
	}
	if joined.String() != "春日影" {
		t.Fatalf("unexpected joined words: %q", joined.String())
	}
	if second.Text != "春日影" {
		t.Fatalf("unexpected second line text: %q", second.Text)
	}
}

func TestParseTTMLEdgeCases(t *testing.T) {
	ttml := `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata" xmlns:itunes="http://music.apple.com/lyric-ttml-internal">
<body><div>
  <p begin="1s" dur="2.5s">Plain &amp; simple</p>
  <p begin="4s"><span begin="4s" end="5s" ttm:role="x-bg"><span begin="4s" end="4.5s">(ooh)</span></span><span begin="5s" dur="1s">tail</span><span ttm:role="x-transliteration">roman</span></p>
  <p begin="7s"></p>
</div></body></tt>`
	parsed, err := ParseTTML(ttml)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(parsed.Lines))
	}
	if parsed.Lines[0].Start != 1000 || parsed.Lines[0].End != 3500 || parsed.Lines[0].Text != "Plain & simple" {
		t.Fatalf("unexpected plain line: %#v", parsed.Lines[0])
	}
	second := parsed.Lines[1]
	if second.Transliteration != "roman" || len(second.Words) != 2 {
		t.Fatalf("unexpected second line: %#v", second)
	}
	if second.Words[0].Role != "background" || second.Words[1].Start != 5000 || second.Words[1].End != 6000 {
		t.Fatalf("unexpected words: %#v", second.Words)
	}
}

func TestParseTimestamp(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"12500ms", 12500},
		{"12.5s", 12500},
		{"00:12.500", 12500},
		{"01:02:03.250", 3723250},
		{"12.5", 12500},
		{"2m", 120000},
	} {
		got, ok := ParseTimestamp(tc.raw)
		if !ok || got != tc.want {
			t.Fatalf("ParseTimestamp(%q) = %d, %v; want %d", tc.raw, got, ok, tc.want)
		}
	}
	for _, raw := range []string{"", "abc", "-1s", "00:xx.000"} {
		if _, ok := ParseTimestamp(raw); ok {
			t.Fatalf("ParseTimestamp(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestMalformedTTMLAndTimelineHelpers(t *testing.T) {
	if _, err := ParseTTML("<tt><body><p>"); err == nil {
		t.Fatal("malformed TTML accepted")
	}
	parsed, err := ParseTTML(sampleTTML)
	if err != nil {
		t.Fatal(err)
	}
	if line, word := parsed.At(12499); line != nil || word != nil {
		t.Fatal("selected lyric before start")
	}
	line, word := parsed.At(13000)
	if line == nil || line.Start != 12500 || word == nil || word.Text != "Cruel " {
		t.Fatalf("unexpected active lyric: %#v %#v", line, word)
	}
	line, word = parsed.At(14000)
	if line == nil || word == nil || word.Text != "Summer" {
		t.Fatalf("unexpected active word: %#v %#v", line, word)
	}
	if parsed.LineAt(15500) != nil {
		t.Fatal("selected line during gap")
	}
	if parsed.LineAt(16000) == nil {
		t.Fatal("did not select next line")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestFetchSyllableLyricsRequestAndParse(t *testing.T) {
	var got *http.Request
	client := &Client{
		Tokens: catalog.Tokens{Developer: "DEV_SECRET", User: "USER_SECRET"},
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			got = r
			return jsonResponse(200, `{"lyricsId":"lyrics-1","data":[{"id":"123","attributes":{"ttmlLocalizations":`+quoteJSON(sampleTTML)+`}}]}`), nil
		})},
	}
	result, err := client.Fetch(context.Background(), Request{
		TrackID:                 "123",
		Region:                  "US",
		Language:                "zh_Hans-CN",
		ExtendTTMLLocalizations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Method != http.MethodGet || got.URL.Hostname() != "amp-api.music.apple.com" || got.URL.Path != "/v1/catalog/us/songs/123/syllable-lyrics" {
		t.Fatalf("unexpected request: %#v", got)
	}
	query := got.URL.Query()
	if query.Get("l[lyrics]") != "zh-Hans-CN" || query.Get("extend") != "ttmlLocalizations" || query.Get("l[script]") != "en-Latn" {
		t.Fatalf("unexpected query: %s", got.URL.RawQuery)
	}
	if got.Header.Get("Authorization") != "Bearer DEV_SECRET" || got.Header.Get("Music-User-Token") != "USER_SECRET" || got.Header.Get("Origin") != "https://music.apple.com" {
		t.Fatalf("unexpected headers: %#v", got.Header)
	}
	if result.TrackID != "123" || result.Region != "us" || result.Language != "zh-Hans-CN" || result.Source != "syllable-lyrics" || result.LyricsID != "lyrics-1" || len(result.Lines) != 2 || result.TTML != sampleTTML {
		t.Fatalf("unexpected response: %#v", result)
	}
}

func TestFetchFallbackStaticAndStorefront(t *testing.T) {
	var paths []string
	client := &Client{
		Tokens: catalog.Tokens{Developer: "D", User: "U"},
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			paths = append(paths, r.URL.Path)
			switch r.URL.Path {
			case "/v1/me/storefront":
				return jsonResponse(200, `{"data":[{"id":"jp"}]}`), nil
			case "/v1/catalog/jp/songs/456/syllable-lyrics":
				return jsonResponse(404, `{"errors":[{"status":"404"}]}`), nil
			case "/v1/catalog/jp/songs/456/lyrics":
				return jsonResponse(200, `{"data":[{"id":"456","attributes":{"ttml":"<tt><body><p begin=\"1s\" end=\"2s\">Hello</p></body></tt>"}}]}`), nil
			default:
				return jsonResponse(500, `{}`), nil
			}
		})},
	}
	result, err := client.Fetch(context.Background(), Request{TrackID: "456", Language: "ja"})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 || paths[0] != "/v1/me/storefront" || paths[1] != "/v1/catalog/jp/songs/456/syllable-lyrics" || paths[2] != "/v1/catalog/jp/songs/456/lyrics" {
		t.Fatalf("unexpected path sequence: %#v", paths)
	}
	if result.Region != "jp" || result.Source != "lyrics" || len(result.Lines) != 1 || result.Lines[0].Text != "Hello" {
		t.Fatalf("unexpected fallback result: %#v", result)
	}
}

func TestFetchErrorsAreSanitized(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"unauthorized", 401, ErrSignIn},
		{"forbidden", 403, ErrSignIn},
		{"missing", 404, ErrUnsupported},
		{"server", 500, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{
				Tokens: catalog.Tokens{Developer: "SECRET_DEVELOPER", User: "SECRET_USER"},
				HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(tc.status, `{"errors":[{"detail":"SECRET_APPLE_ERROR"}]}`), nil
				})},
			}
			_, err := client.Fetch(context.Background(), Request{TrackID: "123", Region: "us"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "amp-api") {
				t.Fatalf("sensitive error leaked: %v", err)
			}
		})
	}
}

func TestFetchValidationAndStaticOnly(t *testing.T) {
	calls := 0
	client := &Client{
		Tokens: catalog.Tokens{Developer: "D", User: "U"},
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != "/v1/catalog/us/songs/1/lyrics" {
				return jsonResponse(404, `{}`), nil
			}
			return jsonResponse(200, `{"data":[{"attributes":{"ttml":"<tt><body><p begin=\"0s\" end=\"1s\">A</p></body></tt>"}}]}`), nil
		})},
	}
	if _, err := client.Fetch(context.Background(), Request{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty track error = %v", err)
	}
	if _, err := client.Fetch(context.Background(), Request{TrackID: "i.not-catalog"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("non-catalog ID error = %v", err)
	}
	if _, err := client.Fetch(context.Background(), Request{TrackID: "1", Region: "us", Language: "bad locale!"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad language error = %v", err)
	}
	if _, err := client.Fetch(context.Background(), Request{TrackID: "1", Region: "us", Type: "karaoke"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("bad type error = %v", err)
	}
	if calls != 0 {
		t.Fatal("validation failure made a request")
	}
	result, err := client.Fetch(context.Background(), Request{TrackID: "1", Region: "us", Type: "static"})
	if err != nil || result.Source != "lyrics" || calls != 1 {
		t.Fatalf("static request: result=%#v err=%v calls=%d", result, err, calls)
	}
}

func quoteJSON(value string) string {
	// Keep test fixtures compact without importing encoding/json.
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + replacer.Replace(value) + `"`
}
