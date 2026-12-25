package push

import (
	"net/http"
	"testing"
	"time"
	"unicode/utf8"
)

func FuzzCheck(f *testing.F) {
	f.Add("https://fcm.googleapis.com/fcm/send/a", "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4", "BTBZMqHH6r4Tts7J_aSIgg")
	f.Add("https://x.notify.windows.com/w/?token=a", "", "")
	f.Add("https://fcm.googleapis.com%2eevil.example/", "", "")
	f.Fuzz(func(t *testing.T, endpoint, p256dh, auth string) {
		sub, err := check(endpoint, p256dh, auth)
		if err != nil {
			return
		}
		// What the sender would actually connect to.
		req, err := http.NewRequest(http.MethodPost, sub.Endpoint, nil)
		if err != nil {
			return
		}
		if req.URL.Scheme != "https" || !knownPushService(req.URL.Hostname()) || (req.URL.Port() != "" && req.URL.Port() != "443") {
			t.Fatalf("accepted %q, which connects to %s", endpoint, req.URL.Host)
		}
	})
}

func FuzzCut(f *testing.F) {
	f.Add("ഇതൊരു പരീക്ഷണമാണ്. This is a test.", 20)
	f.Add("aaaa bbbb", 5)
	f.Fuzz(func(t *testing.T, s string, max int) {
		if max < 4 || max > 2000 || !utf8.ValidString(s) {
			t.Skip()
		}
		got := cut(s, max)
		if len(got) > max || !utf8.ValidString(got) || (len(s) <= max && got != s) {
			t.Fatalf("cut(%q, %d) = %q", s, max, got)
		}
	})
}

// Ghost allows 2,000 characters for titles, excerpts and image URLs.
func FuzzMessageFits(f *testing.F) {
	f.Add("<&>", "&\u2028\"", "https://images.example.com/?a=1&b=2")
	f.Add("\x01\x02", "\x00", "")
	f.Fuzz(func(t *testing.T, title, excerpt, image string) {
		if utf8.RuneCountInString(title) > 2000 || utf8.RuneCountInString(excerpt) > 2000 || len(image) > 2000 {
			t.Skip()
		}
		m := postMessage(post{ID: "6b2e13c1bc85e900011e713d", Title: title, CustomExcerpt: excerpt, FeatureImage: image, URL: "https://blog.example.org/" + "a-slug-of-ordinary-length/"})
		b, err := encode(m)
		if err != nil || len(b) > maxPayload {
			t.Fatalf("title %q, excerpt %q: %d bytes, %v", title, excerpt, len(b), err)
		}
	})
}

func FuzzPublished(f *testing.F) {
	f.Add([]byte(`{"post":{"current":{"id":"x","status":"published","visibility":"public","url":"https://blog.example.org/x/","published_at":"2026-12-25T06:57:05.000Z","tags":[{"slug":"hash-no-push"}]}}}`))
	f.Add([]byte(`{"post":{"current":{"published_at":"not a date"}}}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		s, _ := newTestService(t, 10)
		s.later = func(time.Duration, func()) {}
		s.Published(body)
	})
}
