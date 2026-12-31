package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/InkCitrus/apple-music-native-core/native"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cancelledPrompt struct{}

func (cancelledPrompt) Credentials(context.Context) (string, string, error) {
	return "", "", errors.New("SENSITIVE_ERROR_MUST_NOT_LEAVE_PROMPT")
}
func (cancelledPrompt) Code(context.Context) (string, error) { panic("unexpected code prompt") }
func TestJSONLContractAndSanitizedFailure(t *testing.T) {
	s := New(Config{Native: native.Config{Profile: t.TempDir()}, Prompt: cancelledPrompt{}})
	input := `{"id":1,"method":"hello"}
{"id":2,"method":"volume","params":{"percent":0}}
{"id":3,"method":"state"}
{"id":4,"method":"auth"}
{"id":5,"method":"no-such-method"}
`
	var out bytes.Buffer
	if e := s.Serve(context.Background(), strings.NewReader(input), &out); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(out.String(), "SENSITIVE") {
		t.Fatal("prompt error leaked")
	}
	seen := map[int64]response{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r response
		if e := json.Unmarshal([]byte(line), &r); e != nil {
			t.Fatal(e)
		}
		seen[r.ID] = r
	}
	if len(seen) != 5 || !seen[1].OK || !seen[2].OK || seen[4].Error.Code != "signIn" || seen[5].Error.Code != "unsupported" {
		t.Fatal(out.String())
	}
}
func TestLogoutRefusesRoot(t *testing.T) {
	s := New(Config{Native: native.Config{Profile: "/"}})
	defer s.player.Close()
	if _, e := s.Call(context.Background(), Request{Method: "logout"}); e == nil {
		t.Fatal("root profile accepted")
	}
}

type serviceRoundTrip func(*http.Request) (*http.Response, error)

func (f serviceRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func serviceJSON(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestLyricsMethodParsedAndSanitized(t *testing.T) {
	profile := t.TempDir()
	if err := os.WriteFile(filepath.Join(profile, "DEVELOPER_TOKEN"), []byte("SERVICE_DEV_SECRET"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "MUSIC_TOKEN"), []byte("SERVICE_USER_SECRET"), 0600); err != nil {
		t.Fatal(err)
	}
	ttml := `<tt><body><p begin="1s" end="2s" itunes:key="L1"><span begin="1s" end="1.5s">Hel</span><span begin="1.5s" end="2s">lo</span><span ttm:role="x-translation">你好</span></p></body></tt>`
	body := `{"data":[{"attributes":{"ttmlLocalizations":` + serviceQuote(ttml) + `}}]}`
	var lyricRequest *http.Request
	httpClient := &http.Client{Transport: serviceRoundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/catalog/us/songs/123/syllable-lyrics":
			lyricRequest = r
			return serviceJSON(200, body), nil
		case "/v1/catalog/us/songs/401/syllable-lyrics", "/v1/catalog/us/songs/401/lyrics":
			return serviceJSON(401, `{"errors":[{"detail":"SERVICE_APPLE_SECRET"}]}`), nil
		case "/v1/catalog/us/songs/404/syllable-lyrics", "/v1/catalog/us/songs/404/lyrics":
			return serviceJSON(404, `{"errors":[{"detail":"SERVICE_APPLE_SECRET"}]}`), nil
		default:
			return serviceJSON(500, `{}`), nil
		}
	})}
	s := New(Config{Native: native.Config{Profile: profile}, Prompt: cancelledPrompt{}, HTTP: httpClient})
	input := `{"id":1,"method":"hello"}
{"id":2,"method":"lyrics","params":{"trackId":"123","region":"us","language":"en","extendTtmlLocalizations":true}}
{"id":3,"method":"lyrics","params":{"trackId":"401","region":"us"}}
{"id":4,"method":"lyrics","params":{}}
{"id":5,"method":"lyrics","params":{"trackId":"404","region":"us"}}
`
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- s.Serve(context.Background(), inR, outW)
		outW.Close()
	}()
	go func() {
		_, _ = io.WriteString(inW, input)
	}()
	seen := map[int64]response{}
	raw := map[int64]string{}
	scanner := bufio.NewScanner(outR)
	var text strings.Builder
	for len(seen) < 5 && scanner.Scan() {
		line := scanner.Text()
		text.WriteString(line)
		text.WriteByte('\n')
		var r response
		if e := json.Unmarshal([]byte(line), &r); e != nil {
			t.Fatal(e)
		}
		seen[r.ID] = r
		raw[r.ID] = line
	}
	inW.Close()
	for scanner.Scan() {
		text.WriteString(scanner.Text())
		text.WriteByte('\n')
	}
	if e := <-serveDone; e != nil {
		t.Fatal(e)
	}
	textValue := text.String()
	for _, secret := range []string{"SERVICE_DEV_SECRET", "SERVICE_USER_SECRET", "SERVICE_APPLE_SECRET", "amp-api"} {
		if strings.Contains(textValue, secret) {
			t.Fatalf("sensitive value %q leaked in %s", secret, textValue)
		}
	}
	if len(seen) != 5 || !seen[1].OK || !strings.Contains(raw[1], `"lyrics":true`) {
		t.Fatalf("unexpected hello reply: %s", raw[1])
	}
	if !seen[2].OK || !strings.Contains(raw[2], `"lines"`) || !strings.Contains(raw[2], `"translation":"你好"`) || !strings.Contains(raw[2], `"words"`) {
		t.Fatalf("unexpected lyrics reply: %s", raw[2])
	}
	if seen[3].Error == nil || seen[3].Error.Code != "signIn" || seen[4].Error == nil || seen[4].Error.Code != "invalid" || seen[5].Error == nil || seen[5].Error.Code != "unsupported" {
		t.Fatalf("unexpected error replies: %s", textValue)
	}
	if lyricRequest == nil {
		t.Fatal("lyrics request was not sent")
	}
	if lyricRequest.Header.Get("Authorization") != "Bearer SERVICE_DEV_SECRET" || lyricRequest.Header.Get("Music-User-Token") != "SERVICE_USER_SECRET" {
		t.Fatal("lyrics request missing auth headers")
	}
	if lyricRequest.URL.Query().Get("extend") != "ttmlLocalizations" || lyricRequest.URL.Query().Get("l[lyrics]") != "en" {
		t.Fatalf("unexpected lyrics query: %s", lyricRequest.URL.RawQuery)
	}
}

func serviceQuote(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + replacer.Replace(value) + `"`
}
