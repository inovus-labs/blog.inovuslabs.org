package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const site = "https://blog.example.org/"

// The test client dials it whatever the host.
type fakePushService struct {
	mu       sync.Mutex
	statuses map[string][]int
	requests []*fakeRequest
	front    http.Handler
}

func (f *fakePushService) setFront(h http.Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.front = h
}

type fakeRequest struct {
	host, path string
	header     http.Header
	body       []byte
}

func (f *fakePushService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, &fakeRequest{host: r.Host, path: r.URL.Path, header: r.Header, body: body})
	code := http.StatusCreated
	if queue := f.statuses[r.URL.Path]; len(queue) > 0 {
		code, f.statuses[r.URL.Path] = queue[0], queue[1:]
	}
	if code == http.StatusMovedPermanently {
		w.Header().Set("Location", "/elsewhere")
	}
	w.WriteHeader(code)
}

func (f *fakePushService) to(path string) []*fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fakeRequest
	for _, r := range f.requests {
		if r.path == path {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakePushService) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func newTestService(t testing.TB, maxSubs int) (*Service, *fakePushService) {
	t.Helper()
	fake := &fakePushService{statuses: map[string][]int{}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		front := fake.front
		fake.mu.Unlock()
		if front != nil {
			front.ServeHTTP(w, r)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	private, _, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(site)
	s, err := New(private, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.store = &memStore{max: maxSubs}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	s.client.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
		// httptest's certificate is for example.com.
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"},
	}
	s.retryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	published, _ := time.Parse(time.RFC3339, "2026-12-25T06:57:05Z")
	s.now = func() time.Time { return published.Add(time.Minute) }
	s.later = func(_ time.Duration, f func()) { f() }
	return s, fake
}

type browser struct {
	key      *ecdh.PrivateKey
	auth     []byte
	endpoint string
}

func newBrowser(t testing.TB, endpoint string) browser {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	return browser{key: key, auth: auth, endpoint: endpoint}
}

func (b browser) json(replaces string, welcome bool) string {
	body, _ := json.Marshal(map[string]any{
		"endpoint":       b.endpoint,
		"expirationTime": nil,
		"keys":           map[string]string{"p256dh": b64.EncodeToString(b.key.PublicKey().Bytes()), "auth": b64.EncodeToString(b.auth)},
		"replaces":       replaces,
		"welcome":        welcome,
	})
	return string(body)
}

func (b browser) subscription() Subscription {
	return Subscription{Endpoint: b.endpoint, P256dh: b64.EncodeToString(b.key.PublicKey().Bytes()), Auth: b64.EncodeToString(b.auth)}
}

func (b browser) read(t *testing.T, r *fakeRequest) message {
	t.Helper()
	var m message
	if err := json.Unmarshal(decryptForTest(t, r.body, b.key, b.auth), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func call(s *Service, method, path, origin, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

const origin = "https://blog.example.org"

func TestSubscribeRefuses(t *testing.T) {
	s, fake := newTestService(t, 10)
	good := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	keys := func(endpoint, p256dh, auth string) string {
		body, _ := json.Marshal(map[string]any{"endpoint": endpoint, "keys": map[string]string{"p256dh": p256dh, "auth": auth}})
		return string(body)
	}
	p256dh := b64.EncodeToString(good.key.PublicKey().Bytes())
	auth := b64.EncodeToString(good.auth)
	cases := map[string]string{
		"plain http":           keys("http://fcm.googleapis.com/fcm/send/a", p256dh, auth),
		"another container":    keys("https://ghost:2368/ghost/api/admin/", p256dh, auth),
		"lookalike host":       keys("https://fcm.googleapis.com.example.net/x", p256dh, auth),
		"another port":         keys("https://fcm.googleapis.com:8443/x", p256dh, auth),
		"credentials in URL":   keys("https://user:pass@fcm.googleapis.com/x", p256dh, auth),
		"key not on the curve": keys(good.endpoint, b64.EncodeToString(append([]byte{4}, make([]byte, 64)...)), auth),
		"short key":            keys(good.endpoint, p256dh[:20], auth),
		"short auth":           keys(good.endpoint, p256dh, auth[:10]),
		"long endpoint":        keys("https://fcm.googleapis.com/"+strings.Repeat("a", maxEndpoint), p256dh, auth),
		"not JSON":             "endpoint=x",
		"oversized":            keys("https://fcm.googleapis.com/"+strings.Repeat("a", maxBody), p256dh, auth),
	}
	for name, body := range cases {
		if rec := call(s, "POST", "/push/subscribe", origin, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, rec.Code)
		}
	}
	if rec := call(s, "POST", "/push/subscribe", "", good.json("", true)); rec.Code != http.StatusForbidden {
		t.Errorf("no origin: got %d, want 403", rec.Code)
	}
	if rec := call(s, "POST", "/push/subscribe", "https://elsewhere.example", good.json("", true)); rec.Code != http.StatusForbidden {
		t.Errorf("another origin: got %d, want 403", rec.Code)
	}
	if n := len(stored(t, s.store)); n != 0 || fake.count() != 0 {
		t.Errorf("saved %d, sent %d", n, fake.count())
	}
}

func TestSubscribe(t *testing.T) {
	s, fake := newTestService(t, 10)
	a := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	if rec := call(s, "POST", "/push/subscribe", origin, a.json("", true)); rec.Code != http.StatusCreated {
		t.Fatalf("got %d, want 201", rec.Code)
	}
	welcome := fake.to("/fcm/send/a")
	if len(welcome) != 1 {
		t.Fatalf("%d welcome messages, want 1", len(welcome))
	}
	r := welcome[0]
	if r.host != "fcm.googleapis.com" || r.header.Get("TTL") != "3600" || r.header.Get("Topic") != "" ||
		r.header.Get("Content-Encoding") != "aes128gcm" || !strings.HasPrefix(r.header.Get("Authorization"), "vapid t=") {
		t.Errorf("welcome request: host %s, headers %v", r.host, r.header)
	}
	if m := a.read(t, r); m.Title != "Notifications are on" || m.URL != site {
		t.Errorf("welcome message %+v", m)
	}

	if rec := call(s, "POST", "/push/subscribe", origin, a.json("", false)); rec.Code != http.StatusNoContent || fake.count() != 1 {
		t.Errorf("again: got %d and %d messages, want 204 and 1", rec.Code, fake.count())
	}

	edge := newBrowser(t, "https://wns2-par02p.notify.windows.com/w/?token=abc")
	if rec := call(s, "POST", "/push/subscribe", origin, edge.json(a.endpoint, false)); rec.Code != http.StatusCreated || fake.count() != 1 {
		t.Errorf("replacing: got %d and %d messages, want 201 and 1", rec.Code, fake.count())
	}
	if got := endpoints(stored(t, s.store)); len(got) != 1 || got[0] != edge.endpoint {
		t.Errorf("subscriptions %v, want only the replacement", got)
	}

	s.store.remove(t.Context(), edge.endpoint)
	if rec := call(s, "POST", "/push/subscribe", origin, edge.json("", false)); rec.Code != http.StatusCreated || fake.count() != 1 {
		t.Errorf("re-send into an empty store: got %d and %d messages, want 201 and 1", rec.Code, fake.count())
	}

	if rec := call(s, "POST", "/push/unsubscribe", origin, `{"endpoint":"`+edge.endpoint+`"}`); rec.Code != http.StatusNoContent || len(stored(t, s.store)) != 0 {
		t.Errorf("unsubscribe: got %d, left %d", rec.Code, len(stored(t, s.store)))
	}
	if rec := call(s, "POST", "/push/unsubscribe", "https://elsewhere.example", `{"endpoint":"x"}`); rec.Code != http.StatusForbidden {
		t.Errorf("unsubscribe from another origin: got %d, want 403", rec.Code)
	}
}

func TestSubscribeLimitAndExpiredWelcome(t *testing.T) {
	s, fake := newTestService(t, 1)
	fake.statuses["/gone"] = []int{http.StatusGone}
	gone := newBrowser(t, "https://updates.push.services.mozilla.com/gone")
	if rec := call(s, "POST", "/push/subscribe", origin, gone.json("", true)); rec.Code != http.StatusCreated {
		t.Fatalf("got %d, want 201", rec.Code)
	}
	if n := len(stored(t, s.store)); n != 0 {
		t.Fatalf("a subscription whose welcome got 410 was kept")
	}
	a := newBrowser(t, "https://web.push.apple.com/a")
	b := newBrowser(t, "https://web.push.apple.com/b")
	call(s, "POST", "/push/subscribe", origin, a.json("", true))
	if rec := call(s, "POST", "/push/subscribe", origin, b.json("", true)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("past the limit: got %d, want 503", rec.Code)
	}
}

func TestKeyAndCORS(t *testing.T) {
	s, _ := newTestService(t, 10)
	rec := call(s, "GET", "/push/key", "", "")
	if rec.Code != http.StatusOK || rec.Body.String() != s.vapid.public || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("key: %d %q %v", rec.Code, rec.Body, rec.Header())
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS header without an Origin")
	}
	if rec := call(s, "GET", "/push/key", origin, ""); rec.Header().Get("Access-Control-Allow-Origin") != origin {
		t.Error("no CORS header for the blog's origin")
	}
	if rec := call(s, "OPTIONS", "/push/subscribe", origin, ""); rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Headers") != "Content-Type" {
		t.Errorf("preflight: %d %v", rec.Code, rec.Header())
	}
	if rec := call(s, "OPTIONS", "/push/subscribe", "https://elsewhere.example", ""); rec.Code != http.StatusForbidden || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight from another origin: %d %v", rec.Code, rec.Header())
	}
	if rec := call(s, "GET", "/hooks/site-changed", "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("webhook path on the public handler: got %d, want 404", rec.Code)
	}
}

func webhook(t *testing.T, change func(map[string]any)) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/post-published.json")
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	json.Unmarshal(b, &payload)
	change(payload["post"].(map[string]any)["current"].(map[string]any))
	out, _ := json.Marshal(payload)
	return out
}

func withoutNoPush(p map[string]any) {
	p["tags"] = p["tags"].([]any)[:1]
}

func TestPublished(t *testing.T) {
	s, fake := newTestService(t, 10)
	a := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	b := newBrowser(t, "https://updates.push.services.mozilla.com/wpush/v2/b")
	s.store.add(t.Context(), a.subscription(), "")
	s.store.add(t.Context(), b.subscription(), "")

	s.Published(webhook(t, func(map[string]any) {}))
	if fake.count() != 0 {
		t.Fatalf("a #no-push post was sent")
	}

	s.Published(webhook(t, withoutNoPush))
	for _, br := range []browser{a, b} {
		u, _ := url.Parse(br.endpoint)
		reqs := fake.to(u.Path)
		if len(reqs) != 1 {
			t.Fatalf("%s got %d messages, want 1", br.endpoint, len(reqs))
		}
		r := reqs[0]
		if r.header.Get("Topic") != "6b2e13c1bc85e900011e713d" || r.header.Get("TTL") != "172800" || r.header.Get("Urgency") != "normal" {
			t.Errorf("headers %v", r.header)
		}
		m := br.read(t, r)
		want := message{
			Title: "ഒരു പരീക്ഷണം: draft then publish",
			Body:  "A custom excerpt, with Malayalam: ഇതൊരു പരീക്ഷണമാണ്.",
			URL:   "https://blog.example.org/oru-priikssnnn-draft-then-publish/",
			Image: "https://blog-assets.inovuslabs.org/2026/12/example.png",
			Tag:   "6b2e13c1bc85e900011e713d",
		}
		if m != want {
			t.Errorf("message %+v\nwant %+v", m, want)
		}
	}

	s.Published(webhook(t, withoutNoPush))
	if fake.count() != 2 {
		t.Errorf("sent again: %d messages", fake.count())
	}

	skipped := map[string]func(map[string]any){
		"members only":  func(p map[string]any) { withoutNoPush(p); p["id"] = "m"; p["visibility"] = "members" },
		"not published": func(p map[string]any) { withoutNoPush(p); p["id"] = "d"; p["status"] = "draft" },
		"backdated": func(p map[string]any) {
			withoutNoPush(p)
			p["id"] = "o"
			p["published_at"] = "2026-12-23T06:00:00.000Z"
		},
		"no post": func(p map[string]any) { clear(p) },
	}
	for name, change := range skipped {
		s.Published(webhook(t, change))
		if fake.count() != 2 {
			t.Errorf("%s: sent", name)
		}
	}
}

func TestBroadcastOutcomes(t *testing.T) {
	s, fake := newTestService(t, 10)
	fake.statuses["/gone"] = []int{http.StatusGone}
	fake.statuses["/flaky"] = []int{http.StatusInternalServerError}
	fake.statuses["/down"] = []int{503, 503, 503}
	fake.statuses["/bad"] = []int{http.StatusForbidden}
	fake.statuses["/moved"] = []int{http.StatusMovedPermanently}
	for _, path := range []string{"/ok", "/gone", "/flaky", "/down", "/bad", "/moved"} {
		s.store.add(t.Context(), newBrowser(t, "https://fcm.googleapis.com"+path).subscription(), "")
	}
	s.broadcast("p1", message{Title: "t", URL: site, Tag: "p1"}, stored(t, s.store))

	want := map[string]int{"/ok": 1, "/gone": 1, "/flaky": 2, "/down": 3, "/bad": 1, "/moved": 1, "/elsewhere": 0}
	for path, n := range want {
		if got := len(fake.to(path)); got != n {
			t.Errorf("%s: %d requests, want %d", path, got, n)
		}
	}
	kept := strings.Join(endpoints(stored(t, s.store)), " ")
	if strings.Contains(kept, "/gone") || !strings.Contains(kept, "/down") || !strings.Contains(kept, "/bad") {
		t.Errorf("kept %s", kept)
	}
}

func TestCut(t *testing.T) {
	ml := strings.Repeat("ഇതൊരു പരീക്ഷണമാണ് ", 20)
	en := strings.Repeat("words and more words ", 20)
	for _, s := range []string{ml, en, strings.Repeat("ഇ", 100), strings.Repeat("x", 300)} {
		got := cut(s, 180)
		if len(got) > 180 || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
			t.Errorf("cut(%.20q…) = %q (%d bytes)", s, got, len(got))
		}
	}
	if got := cut(en, 180); strings.HasSuffix(got, "wor…") || strings.Contains(got, " …") {
		t.Errorf("cut mid-word or before a space: %q", got)
	}
	if got := cut("short", 180); got != "short" {
		t.Errorf("cut a short string: %q", got)
	}
}
