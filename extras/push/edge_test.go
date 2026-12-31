package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckEdgeCases(t *testing.T) {
	br := newBrowser(t, "")
	p256dh := b64.EncodeToString(br.key.PublicKey().Bytes())
	auth := b64.EncodeToString(br.auth)
	accepted := []string{
		"https://FCM.googleapis.com/fcm/send/a",
		"https://fcm.googleapis.com:443/fcm/send/a",
		"https://db5p.notify.windows.com/w/?token=a%2Bb",
	}
	for _, endpoint := range accepted {
		if _, err := check(endpoint, p256dh, auth); err != nil {
			t.Errorf("%s refused: %v", endpoint, err)
		}
	}
	refused := []string{
		"",
		"fcm.googleapis.com/fcm/send/a",
		"https://fcm.googleapis.com./fcm/send/a",
		"https://notify.windows.com/w/",
		"https://evilnotify.windows.com/w/",
		"https://notify.windows.com.example.net/w/",
		"https://[2001:4860:4802:38::37]/fcm/send/a",
		"https://172.17.0.1/",
		"ftp://fcm.googleapis.com/a",
	}
	for _, endpoint := range refused {
		if _, err := check(endpoint, p256dh, auth); err == nil {
			t.Errorf("%q accepted", endpoint)
		}
	}

	padded, err := check(accepted[0], p256dh+"=", auth+"==")
	if err != nil || padded.P256dh != p256dh || padded.Auth != auth {
		t.Errorf("padded keys: %v %+v", err, padded)
	}
	compressed := b64.EncodeToString(append([]byte{2}, br.key.PublicKey().Bytes()[1:33]...))
	for name, keys := range map[string][2]string{
		"standard base64":  {strings.ReplaceAll(strings.ReplaceAll(p256dh, "-", "+"), "_", "/") + "+/", auth},
		"compressed point": {compressed, auth},
		"empty keys":       {"", ""},
		"17-byte auth":     {p256dh, b64.EncodeToString(make([]byte, 17))},
	} {
		if _, err := check(accepted[0], keys[0], keys[1]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestHandlerMethods(t *testing.T) {
	s, _ := newTestService(t, 10)
	cases := []struct {
		method, path string
		want         int
	}{
		{"GET", "/push/subscribe", http.StatusMethodNotAllowed},
		{"POST", "/push/key", http.StatusMethodNotAllowed},
		{"HEAD", "/push/key", http.StatusOK},
		{"GET", "/push/", http.StatusMethodNotAllowed},
		{"GET", "/", http.StatusNotFound},
		{"GET", "/health", http.StatusNotFound},
	}
	for _, c := range cases {
		if rec := call(s, c.method, c.path, origin, ""); rec.Code != c.want {
			t.Errorf("%s %s: got %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

func TestPayloadAlwaysFits(t *testing.T) {
	s, fake := newTestService(t, 10)
	br := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	s.store.add(t.Context(), br.subscription(), "")
	s.Published(webhook(t, func(p map[string]any) {
		withoutNoPush(p)
		p["title"] = strings.Repeat("<&>", 400)
		p["custom_excerpt"] = strings.Repeat("&\u2028\"", 400)
		p["url"] = "https://blog.example.org/" + strings.Repeat("a", 191) + "/"
		p["feature_image"] = "https://images.example.com/photo?" + strings.Repeat("w=1&", 150)
	}))
	reqs := fake.to("/fcm/send/a")
	if len(reqs) != 1 {
		t.Fatalf("%d messages, want 1", len(reqs))
	}
	m := br.read(t, reqs[0])
	if !strings.HasPrefix(m.Title, "<&><&>") || m.URL == "" {
		t.Errorf("message %+v", m)
	}
}

func TestPublishedEdgeCases(t *testing.T) {
	s, fake := newTestService(t, 10)
	br := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	s.store.add(t.Context(), br.subscription(), "")
	now := s.now()
	send := func(name string, change func(map[string]any)) *message {
		t.Helper()
		before := fake.count()
		s.Published(webhook(t, func(p map[string]any) { withoutNoPush(p); p["id"] = name; change(p) }))
		reqs := fake.to("/fcm/send/a")
		if fake.count() == before {
			return nil
		}
		m := br.read(t, reqs[len(reqs)-1])
		return &m
	}

	if m := send("exactly-a-day", func(p map[string]any) { p["published_at"] = now.Add(-maxAge).Format(time.RFC3339) }); m == nil {
		t.Error("a post published exactly a day ago was skipped")
	}
	if m := send("a-day-and-a-second", func(p map[string]any) { p["published_at"] = now.Add(-maxAge - time.Second).Format(time.RFC3339) }); m != nil {
		t.Error("a post older than a day was sent")
	}
	if m := send("clock-skew", func(p map[string]any) { p["published_at"] = now.Add(time.Minute).Format(time.RFC3339) }); m == nil {
		t.Error("a post dated a minute ahead was skipped")
	}
	for _, v := range []string{"paid", "tiers", "members"} {
		if m := send("vis-"+v, func(p map[string]any) { p["visibility"] = v }); m != nil {
			t.Errorf("a %s post was sent", v)
		}
	}
	if m := send("null-date", func(p map[string]any) { p["published_at"] = nil }); m != nil {
		t.Error("a post without a date was sent")
	}
	m := send("bare", func(p map[string]any) {
		p["title"] = "Line one\nline two\t "
		p["custom_excerpt"] = nil
		p["excerpt"] = "  spread\n\nover   lines  "
		p["feature_image"] = nil
	})
	if m == nil || m.Title != "Line one line two" || m.Body != "spread over lines" || m.Image != "" {
		t.Errorf("message %+v", m)
	}
	if m := send("no-excerpt", func(p map[string]any) { p["custom_excerpt"] = ""; p["excerpt"] = "" }); m == nil || m.Body != "" {
		t.Errorf("no excerpt: %+v", m)
	}

	before := fake.count()
	s.Published([]byte(`{"post":`))
	s.Published([]byte(`[]`))
	s.Published(nil)
	if fake.count() != before {
		t.Error("an unreadable payload was sent")
	}
}

func TestTopicHeader(t *testing.T) {
	s, fake := newTestService(t, 10)
	br := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	s.store.add(t.Context(), br.subscription(), "")
	for id, want := range map[string]string{
		"6b2e13c1bc85e900011e713d": "6b2e13c1bc85e900011e713d",
		strings.Repeat("a", 33):    "",
		"has space":                "",
		"ഒരു":                      "",
		strings.Repeat("b", 32):    strings.Repeat("b", 32),
		"with/slash":               "",
	} {
		s.broadcast(id, message{Title: "t", URL: site, Tag: id}, stored(t, s.store))
		reqs := fake.to("/fcm/send/a")
		if got := reqs[len(reqs)-1].header.Get("Topic"); got != want {
			t.Errorf("id %q: Topic %q, want %q", id, got, want)
		}
	}
}

func TestWelcomeFailures(t *testing.T) {
	s, fake := newTestService(t, 10)
	fake.statuses["/bad"] = []int{http.StatusForbidden}
	bad := newBrowser(t, "https://web.push.apple.com/bad")
	if rec := call(s, "POST", "/push/subscribe", origin, bad.json("", true)); rec.Code != http.StatusCreated {
		t.Fatalf("got %d", rec.Code)
	}
	if len(stored(t, s.store)) != 1 {
		t.Error("a subscription whose welcome got 403 was dropped; 403 means our key, not the reader")
	}
}

func TestRefusalReason(t *testing.T) {
	s, fake := newTestService(t, 10)
	br := newBrowser(t, "https://web.push.apple.com/r")
	for _, c := range []struct {
		code      int
		reply     string
		want      string
		retryable bool
	}{
		{403, `{"reason":"BadJwtToken"}`, "403 from web.push.apple.com: BadJwtToken", false},
		{429, `{"reason":"TooManyRequests"}`, "429 from web.push.apple.com: TooManyRequests", true},
		{400, `{"reason":"Bad\nInjected line"}`, "400 from web.push.apple.com", false},
		{400, `{"reason":"` + strings.Repeat("A", 33) + `"}`, "400 from web.push.apple.com", false},
		{413, `<html>Payload Too Large</html>`, "413 from web.push.apple.com", false},
		{403, ``, "403 from web.push.apple.com", false},
		{403, `{"reason":42}`, "403 from web.push.apple.com", false},
	} {
		fake.setFront(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.code)
			io.WriteString(w, c.reply)
		}))
		r := s.send(br.subscription(), []byte(`{}`), time.Minute, "")
		if r.problem != c.want || (r.outcome == retryable) != c.retryable {
			t.Errorf("%d %s: got %q (outcome %d), want %q", c.code, c.reply, r.problem, r.outcome, c.want)
		}
	}
}

func TestBroadcastEdgeCases(t *testing.T) {
	s, fake := newTestService(t, 100)
	s.broadcast("none", message{Title: "t", URL: site, Tag: "none"}, stored(t, s.store))
	if fake.count() != 0 {
		t.Error("sent with no subscribers")
	}

	s.store.add(t.Context(), Subscription{Endpoint: "https://fcm.googleapis.com/broken", P256dh: "!!", Auth: "??"}, "")
	s.store.add(t.Context(), Subscription{Endpoint: "https://fcm.googleapis.com/badkey", P256dh: b64.EncodeToString(make([]byte, 65)), Auth: b64.EncodeToString(make([]byte, 16))}, "")
	ok := newBrowser(t, "https://fcm.googleapis.com/ok")
	s.store.add(t.Context(), ok.subscription(), "")
	s.broadcast("p", message{Title: "t", URL: site, Tag: "p"}, stored(t, s.store))
	if len(fake.to("/ok")) != 1 || len(fake.to("/broken")) != 0 || len(fake.to("/badkey")) != 0 {
		t.Errorf("requests: ok %d, broken %d, badkey %d", len(fake.to("/ok")), len(fake.to("/broken")), len(fake.to("/badkey")))
	}
	if len(stored(t, s.store)) != 3 {
		t.Error("unreadable subscriptions were dropped without being reported gone")
	}
}

func TestBroadcastConcurrency(t *testing.T) {
	s, fake := newTestService(t, 100)
	var inFlight, peak atomic.Int32
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		fake.ServeHTTP(w, r)
	})
	fake.setFront(slow)
	for i := range 40 {
		s.store.add(t.Context(), newBrowser(t, fmt.Sprintf("https://fcm.googleapis.com/c/%d", i)).subscription(), "")
	}
	s.broadcast("p", message{Title: "t", URL: site, Tag: "p"}, stored(t, s.store))
	if fake.count() != 40 || peak.Load() > workers || peak.Load() < 2 {
		t.Errorf("sent %d, peak %d in flight (limit %d)", fake.count(), peak.Load(), workers)
	}
}

func TestBroadcastTimeoutsAndRetryAfter(t *testing.T) {
	s, fake := newTestService(t, 10)
	s.client.Timeout = 100 * time.Millisecond
	var calls atomic.Int32
	fake.setFront(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			time.Sleep(300 * time.Millisecond)
		case "/busy":
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
		}
		fake.ServeHTTP(w, r)
	}))
	s.store.add(t.Context(), newBrowser(t, "https://fcm.googleapis.com/slow").subscription(), "")
	s.store.add(t.Context(), newBrowser(t, "https://fcm.googleapis.com/busy").subscription(), "")
	start := time.Now()
	s.broadcast("p", message{Title: "t", URL: site, Tag: "p"}, stored(t, s.store))
	if took := time.Since(start); took < time.Second {
		t.Errorf("Retry-After: 1 not honoured, took %v", took)
	}
	if calls.Load() != 2 || len(fake.to("/busy")) != 1 {
		t.Errorf("busy: %d calls, %d delivered", calls.Load(), len(fake.to("/busy")))
	}
	if len(stored(t, s.store)) != 2 {
		t.Error("a subscription that timed out was dropped")
	}
}

func TestDatabaseDown(t *testing.T) {
	s, fake := newTestService(t, 10)
	st := s.store.(*memStore)
	br := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	st.add(t.Context(), br.subscription(), "")
	st.fail(errNotReady)

	other := newBrowser(t, "https://fcm.googleapis.com/fcm/send/b")
	if rec := call(s, "POST", "/push/subscribe", origin, other.json("", true)); rec.Code != http.StatusInternalServerError {
		t.Errorf("subscribe: got %d, want 500", rec.Code)
	}
	if rec := call(s, "POST", "/push/unsubscribe", origin, `{"endpoint":"`+br.endpoint+`"}`); rec.Code != http.StatusInternalServerError {
		t.Errorf("unsubscribe: got %d, want 500", rec.Code)
	}
	if rec := call(s, "GET", "/push/key", "", ""); rec.Code != http.StatusOK {
		t.Errorf("key: got %d, want 200", rec.Code)
	}
	s.Published(webhook(t, withoutNoPush))
	if fake.count() != 0 {
		t.Error("sent a post that could not be recorded, so it could be sent twice")
	}

	// Back within the retries.
	s.retryDelays = []time.Duration{200 * time.Millisecond}
	time.AfterFunc(50*time.Millisecond, func() { st.fail(nil) })
	s.Published(webhook(t, withoutNoPush))
	if fake.count() != 1 {
		t.Errorf("%d messages once the database was back, want 1", fake.count())
	}
}

// lostReply records the post, but its first answer never arrives.
type lostReply struct {
	store
	lost bool
}

func (l *lostReply) markSent(ctx context.Context, id string, claim []byte) (bool, error) {
	first, err := l.store.markSent(ctx, id, claim)
	if !l.lost {
		l.lost = true
		return false, errors.New("i/o timeout")
	}
	return first, err
}

func TestLostReply(t *testing.T) {
	s, fake := newTestService(t, 10)
	s.store = &lostReply{store: s.store}
	s.store.add(t.Context(), newBrowser(t, "https://fcm.googleapis.com/fcm/send/a").subscription(), "")
	s.Published(webhook(t, withoutNoPush))
	if fake.count() != 1 {
		t.Errorf("%d messages after a lost reply, want 1", fake.count())
	}
	s.Published(webhook(t, withoutNoPush))
	if fake.count() != 1 {
		t.Errorf("%d messages after a repeated webhook, want 1", fake.count())
	}
}

func TestSubscribeDuringBroadcast(t *testing.T) {
	s, fake := newTestService(t, 100)
	fake.statuses["/gone"] = []int{http.StatusGone}
	s.store.add(t.Context(), newBrowser(t, "https://fcm.googleapis.com/gone").subscription(), "")
	started := make(chan struct{})
	fake.setFront(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			close(started)
			time.Sleep(50 * time.Millisecond)
		}
		fake.ServeHTTP(w, r)
	}))
	done := make(chan struct{})
	before := stored(t, s.store)
	go func() { s.broadcast("p", message{Title: "t", URL: site, Tag: "p"}, before); close(done) }()
	<-started
	late := newBrowser(t, "https://fcm.googleapis.com/late")
	call(s, "POST", "/push/subscribe", origin, late.json("", false))
	<-done
	if got := endpoints(stored(t, s.store)); len(got) != 1 || got[0] != late.endpoint {
		t.Errorf("after the broadcast: %v, want only the late subscription", got)
	}
}

func TestCutEdgeCases(t *testing.T) {
	exact := strings.Repeat("a", 180)
	if cut(exact, 180) != exact {
		t.Error("a string of exactly max bytes was cut")
	}
	cases := map[string]string{
		strings.Repeat("a", 181):                                  strings.Repeat("a", 177) + "…",
		"word, " + strings.Repeat("b", 200):                       "word, " + strings.Repeat("b", 171) + "…",
		strings.Repeat("ab ", 59) + "cdefg":                       strings.TrimSuffix(strings.Repeat("ab ", 59), " ") + "…",
		strings.Repeat("x", 170) + ". " + strings.Repeat("y", 20): strings.Repeat("x", 170) + "…",
	}
	for in, want := range cases {
		if got := cut(in, 180); got != want {
			t.Errorf("cut(%.30q…)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestEncodeFallback(t *testing.T) {
	m := message{Title: "t", Body: strings.Repeat("b", maxPayload), URL: site, Image: "https://example.com/i.png", Tag: "x"}
	b, err := encode(m)
	var got message
	if err != nil || json.Unmarshal(b, &got) != nil || got.Body != "" || got.Image != "" || got.Title != "t" || got.URL != site {
		t.Errorf("oversized body: %v %s", err, b)
	}
	if b, err := encode(message{Title: strings.Repeat("t", maxPayload), URL: site}); err == nil {
		t.Errorf("an oversized title was encoded into %d bytes", len(b))
	}
	if b, _ := encode(message{Title: "<&>", URL: site}); !strings.Contains(string(b), "<&>") || strings.HasSuffix(string(b), "\n") {
		t.Errorf("encoded %q", b)
	}
}
