package standardsite

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Every document record on the blog's PDS, as the kiosk Worker made them.
func TestKeyMatchesRecords(t *testing.T) {
	raw, err := os.ReadFile("testdata/records.json")
	if err != nil {
		t.Fatal(err)
	}
	var records []struct{ Path, PublishedAt, Key string }
	if err := json.Unmarshal(raw, &records); err != nil || len(records) == 0 {
		t.Fatalf("no records: %v", err)
	}
	for _, r := range records {
		published, err := time.Parse(time.RFC3339, r.PublishedAt)
		if err != nil {
			t.Fatal(err)
		}
		if got := Key(published, r.Path); got != r.Key {
			t.Errorf("Key(%s, %s) = %s, want %s", r.PublishedAt, r.Path, got, r.Key)
		}
	}
}

func TestKeyIgnoresTimeZone(t *testing.T) {
	ist, _ := time.Parse(time.RFC3339, "2026-12-26T15:40:46.000+05:30")
	if got := Key(ist, "/a-christmas-rebuild/"); got != "3n5kunquxg2bu" {
		t.Errorf("got %s", got)
	}
}

func TestWithLink(t *testing.T) {
	published, _ := time.Parse(time.RFC3339, "2026-12-26T10:10:46Z")
	link := `<link rel="site.standard.document" href="at://did:plc:2fftr5c2q5za7tbw5fmoowjt/site.standard.document/3n5kunquxg2bu">`
	base := post{URL: "https://blog.example.org/a-christmas-rebuild/", Status: "published", Visibility: "public", PublishedAt: published}
	with := func(change func(*post)) post { p := base; change(&p); return p }

	cases := []struct {
		name       string
		post       post
		head, skip string
	}{
		{"empty", base, link, ""},
		{"kept", with(func(p *post) { p.CodeinjectionHead = "<script src=\"x.js\"></script>\n\n" }), "<script src=\"x.js\"></script>\n" + link, ""},
		{"already", with(func(p *post) { p.CodeinjectionHead = link }), "", "it already has a document link"},
		{"members", with(func(p *post) { p.Visibility = "members" }), "", "it is for members only"},
		{"draft", with(func(p *post) { p.Status = "draft" }), "", "its status is draft"},
		{"undated", with(func(p *post) { p.PublishedAt = time.Time{} }), "", "it has no publish date"},
	}
	for _, c := range cases {
		head, skip := withLink(c.post)
		if head != c.head || skip != c.skip {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, head, skip, c.head, c.skip)
		}
	}
}

func TestNewRejectsBadKeys(t *testing.T) {
	site, _ := url.Parse("https://blog.example.org")
	for _, key := range []string{"", "abc", "abc:", ":abcd", "6b2f:not-hex", "not-hex:abcd"} {
		if _, err := New(key, site, site); err == nil {
			t.Errorf("New(%q) accepted it", key)
		} else if key != "" && strings.Contains(err.Error(), key) {
			t.Errorf("the error shows the key: %v", err)
		}
	}
}

const (
	keyID  = "6b2fda3a393f42000140bc9d"
	secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// fakeGhost serves the parts of the Admin API the writer uses, and checks how it is called.
type fakeGhost struct {
	t         *testing.T
	mu        sync.Mutex
	posts     []post
	puts      []string
	conflicts int
}

func (g *fakeGhost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Host != "blog.example.org" || r.Header.Get("X-Forwarded-Proto") != "https" {
		g.t.Errorf("called as %s, proto %q", r.Host, r.Header.Get("X-Forwarded-Proto"))
	}
	if !validToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Ghost ")) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/ghost/api/admin/posts/"), "/")
	switch {
	case r.Method == http.MethodGet && id == "":
		var page []post
		for _, p := range g.posts {
			if p.Status == "published" && (!strings.Contains(r.URL.Query().Get("filter"), "slug:") || strings.Contains(r.URL.Query().Get("filter"), p.Slug)) {
				page = append(page, p)
			}
		}
		next := 0
		if r.URL.Query().Get("page") == "1" && len(page) > 1 {
			page, next = page[:1], 2
		} else if r.URL.Query().Get("page") == "2" {
			page = page[1:]
		}
		json.NewEncoder(w).Encode(map[string]any{"posts": page, "meta": map[string]any{"pagination": map[string]any{"next": next}}})
	case r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"posts": []post{*g.find(id)}})
	case r.Method == http.MethodPut:
		var body struct {
			Posts []map[string]string `json:"posts"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		p := g.find(id)
		if g.conflicts > 0 {
			g.conflicts--
			p.UpdatedAt = "2026-12-26T10:11:00.000Z"
		}
		if len(body.Posts) != 1 || len(body.Posts[0]) != 2 || body.Posts[0]["updated_at"] != p.UpdatedAt {
			w.WriteHeader(http.StatusConflict)
			return
		}
		p.CodeinjectionHead = body.Posts[0]["codeinjection_head"]
		p.UpdatedAt = "2026-12-26T10:12:00.000Z"
		g.puts = append(g.puts, p.Slug)
		io.WriteString(w, `{"posts":[{}]}`)
	}
}

func (g *fakeGhost) find(id string) *post {
	for i := range g.posts {
		if g.posts[i].ID == id {
			return &g.posts[i]
		}
	}
	g.t.Fatalf("no post %s", id)
	return nil
}

func validToken(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	key, _ := hex.DecodeString(secret)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) != parts[2] {
		return false
	}
	var header struct{ Alg, Kid string }
	var claims struct {
		Aud      string
		Iat, Exp int64
	}
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	json.Unmarshal(h, &header)
	json.Unmarshal(c, &claims)
	now := time.Now().Unix()
	return header.Alg == "HS256" && header.Kid == keyID && claims.Aud == "/admin/" && claims.Iat <= now && claims.Exp > now && claims.Exp-claims.Iat <= 300
}

func newFake(t *testing.T) (*fakeGhost, *Writer) {
	published, _ := time.Parse(time.RFC3339, "2026-12-26T10:10:46Z")
	ghost := &fakeGhost{t: t, posts: []post{
		{ID: "a1", Slug: "a-christmas-rebuild", URL: "https://blog.example.org/a-christmas-rebuild/", Status: "published", Visibility: "public", PublishedAt: published, UpdatedAt: "2026-12-26T10:10:46.000Z", CodeinjectionHead: "<script></script>"},
		{ID: "b2", Slug: "members-only", URL: "https://blog.example.org/members-only/", Status: "published", Visibility: "members", PublishedAt: published, UpdatedAt: "2026-12-26T10:10:46.000Z"},
		{ID: "c3", Slug: "older", URL: "https://blog.example.org/older/", Status: "published", Visibility: "public", PublishedAt: published.Add(-time.Hour), UpdatedAt: "2026-12-26T09:10:46.000Z"},
	}}
	server := httptest.NewServer(ghost)
	t.Cleanup(server.Close)
	internal, _ := url.Parse(server.URL)
	site, _ := url.Parse("https://blog.example.org")
	w, err := New(keyID+":"+secret, internal, site)
	if err != nil {
		t.Fatal(err)
	}
	w.retryDelays = []time.Duration{time.Millisecond}
	w.pause = 0
	return ghost, w
}

func TestPublished(t *testing.T) {
	ghost, w := newFake(t)
	ghost.conflicts = 1
	w.Published([]byte(`{"event":"post.published","post":{"current":{"id":"a1"}}}`))
	want := "<script></script>\n" + Link(ghost.posts[0].PublishedAt, "/a-christmas-rebuild/")
	if ghost.posts[0].CodeinjectionHead != want || len(ghost.puts) != 1 {
		t.Fatalf("head %q after %d writes", ghost.posts[0].CodeinjectionHead, len(ghost.puts))
	}
	w.Published([]byte(`{"event":"post.published","post":{"current":{"id":"a1"}}}`))
	w.Published([]byte(`{"event":"post.published","post":{"current":{"id":"b2"}}}`))
	w.Published([]byte(`{}`))
	if len(ghost.puts) != 1 {
		t.Errorf("wrote again: %v", ghost.puts)
	}
}

func TestBackfill(t *testing.T) {
	ghost, w := newFake(t)
	var out strings.Builder
	if err := w.Backfill(&out, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(ghost.puts) != 0 || !strings.Contains(out.String(), "2 to add, 1 skipped") || !strings.Contains(out.String(), "members-only: skipped, it is for members only") {
		t.Fatalf("dry run: %d writes\n%s", len(ghost.puts), out.String())
	}

	out.Reset()
	if err := w.Backfill(&out, true, []string{"older"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ghost.puts, ",") != "older" {
		t.Fatalf("one slug: wrote %v\n%s", ghost.puts, out.String())
	}

	out.Reset()
	if err := w.Backfill(&out, true, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ghost.puts, ",") != "older,a-christmas-rebuild" || !strings.Contains(out.String(), "1 added, 2 skipped") {
		t.Fatalf("all: wrote %v\n%s", ghost.puts, out.String())
	}
}

func TestRefusesRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://blog.example.org"+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer server.Close()
	internal, _ := url.Parse(server.URL)
	w, _ := New(keyID+":"+secret, internal, internal)
	if _, err := w.add("a1"); err == nil || !strings.Contains(err.Error(), "redirected to https://blog.example.org") {
		t.Errorf("got %v", err)
	}
}
