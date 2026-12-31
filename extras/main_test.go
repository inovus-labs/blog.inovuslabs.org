package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"inovus-blogs/extras/push"
	"inovus-blogs/extras/standardsite"
)

var secret = []byte("s3cret")

func sign(body, ts string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body + ts))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil)) + ", t=" + ts
}

func TestValidSignature(t *testing.T) {
	body := `{"event":"site.changed"}`
	cases := map[string]bool{
		sign(body, "1700000000000"): true,
		strings.Replace(sign(body, "1700000000000"), "t=1700000000000", "t=1", 1): false,
		sign(body+" ", "1700000000000"):                                           false,
		"":                                                                        false,
		"sha256=, t=":                                                             false,
		"garbage":                                                                 false,
	}
	for header, want := range cases {
		if got := validSignature(secret, []byte(body), header); got != want {
			t.Errorf("validSignature(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestGhostWebhook(t *testing.T) {
	var events, bodies []string
	handler := ghostWebhook(secret, func(event string, body []byte) {
		events = append(events, event)
		bodies = append(bodies, string(body))
	})
	post := func(body, signature string) int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/site-changed", strings.NewReader(body))
		if signature != "" {
			req.Header.Set("X-Ghost-Signature", signature)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	body := `{"event":"site.changed"}`
	if code := post(body, ""); code != http.StatusUnauthorized {
		t.Errorf("unsigned: got %d, want 401", code)
	}
	if code := post(body, sign(body, "1")); code != http.StatusAccepted {
		t.Errorf("signed: got %d, want 202", code)
	}
	if code := post("{}", sign("{}", "1")); code != http.StatusAccepted {
		t.Errorf("no event name: got %d, want 202", code)
	}
	big := strings.Repeat("x", maxBody+1)
	if code := post(big, sign(big, "1")); code != http.StatusBadRequest {
		t.Errorf("oversized: got %d, want 400", code)
	}
	if want := []string{"site.changed", "unknown event"}; strings.Join(events, ",") != strings.Join(want, ",") {
		t.Errorf("events = %q, want %q", events, want)
	}
	if want := []string{body, "{}"}; strings.Join(bodies, "|") != strings.Join(want, "|") {
		t.Errorf("bodies = %q, want %q", bodies, want)
	}
}

func TestRoutes(t *testing.T) {
	fixture, err := os.ReadFile("push/testdata/post-published.json")
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	json.Unmarshal(fixture, &payload)
	current := payload["post"].(map[string]any)["current"].(map[string]any)
	current["tags"] = []any{}
	current["published_at"] = time.Now().UTC().Format(time.RFC3339)
	published, _ := json.Marshal(payload)
	payload["event"] = "post.published.edited"
	edited, _ := json.Marshal(payload)

	call := func(mux http.Handler, method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("X-Ghost-Signature", sign(body, "1"))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	purges := 0
	off := routes(secret, func() { purges++ }, nil, nil)
	if code := call(off, "GET", "/health", ""); code != http.StatusOK {
		t.Errorf("health: %d", code)
	}
	if code := call(off, "POST", "/hooks/site-changed", `{"event":"site.changed"}`); code != http.StatusAccepted || purges != 1 {
		t.Errorf("site-changed: %d, %d purges", code, purges)
	}
	if code := call(off, "POST", "/hooks/post-published", string(published)); code != http.StatusAccepted {
		t.Errorf("post-published with push off: %d", code)
	}
	if code := call(off, "GET", "/push/key", ""); code != http.StatusNotFound {
		t.Errorf("the webhook port serves /push/key: %d", code)
	}

	private, _, _ := push.NewKey()
	site, _ := url.Parse("https://blog.example.org")
	t.Setenv("MYSQL_EXTRAS_PASSWORD", "x")
	db, err := openDatabase()
	if err != nil {
		t.Fatal(err)
	}
	pusher, err := push.New(private, site, db)
	if err != nil {
		t.Fatal(err)
	}
	on := routes(secret, func() { purges++ }, pusher, nil)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	if code := call(on, "POST", "/hooks/post-published", string(edited)); code != http.StatusAccepted || strings.Contains(logged.String(), "sending") {
		t.Errorf("another event was handled: %d %s", code, &logged)
	}
	if code := call(on, "POST", "/hooks/post-published", string(published)); code != http.StatusAccepted || !strings.Contains(logged.String(), "post 6b2e13c1bc85e900011e713d: sending") {
		t.Errorf("post.published was not handled: %d %s", code, &logged)
	}
	if purges != 1 {
		t.Errorf("post-published purged the cache")
	}
}

// The link is written even while push is off, and only for post.published.
func TestRoutesDocumentLinks(t *testing.T) {
	writes := make(chan string, 2)
	ghost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			writes <- string(body)
			io.WriteString(w, `{"posts":[{}]}`)
			return
		}
		io.WriteString(w, `{"posts":[{"id":"6b2e13c1bc85e900011e713d","slug":"hello","url":"https://blog.example.org/hello/","status":"published","visibility":"public","published_at":"2026-12-26T10:10:46.000Z","updated_at":"2026-12-26T10:10:46.000Z","codeinjection_head":null}]}`)
	}))
	defer ghost.Close()
	internal, _ := url.Parse(ghost.URL)
	site, _ := url.Parse("https://blog.example.org")
	documents, err := standardsite.New("6b2fda3a393f42000140bc9d:0123456789abcdef", internal, site)
	if err != nil {
		t.Fatal(err)
	}
	mux := routes(secret, func() {}, nil, documents)
	call := func(body string) {
		req := httptest.NewRequest(http.MethodPost, "/hooks/post-published", strings.NewReader(body))
		req.Header.Set("X-Ghost-Signature", sign(body, "1"))
		mux.ServeHTTP(httptest.NewRecorder(), req)
	}

	call(`{"event":"post.published.edited","post":{"current":{"id":"6b2e13c1bc85e900011e713d"}}}`)
	call(`{"event":"post.published","post":{"current":{"id":"6b2e13c1bc85e900011e713d"}}}`)
	select {
	case body := <-writes:
		if !strings.Contains(body, `site.standard.document/`) || !strings.Contains(body, `"updated_at":"2026-12-26T10:10:46.000Z"`) {
			t.Errorf("wrote %s", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no link was written")
	}
	select {
	case body := <-writes:
		t.Errorf("post.published.edited wrote %s", body)
	case <-time.After(100 * time.Millisecond):
	}
}
