// Package push sends browser notifications for new posts.
package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxBody          = 4 << 10
	maxSubscriptions = 5000
	// Windows endpoints, the longest, may be this long.
	maxEndpoint = 1024
	workers     = 8
	postTTL     = 48 * time.Hour
	welcomeTTL  = time.Hour
	// Older posts are backdated or imported.
	maxAge = 24 * time.Hour
	// Lets the cache purge finish first.
	sendDelay    = 30 * time.Second
	prepareDelay = 5 * time.Second
	noPushTag    = "hash-no-push"
)

type Service struct {
	vapid       *vapid
	store       store
	site        string
	origin      string
	client      *http.Client
	retryDelays []time.Duration
	now         func() time.Time
	later       func(time.Duration, func())
}

func New(privateKey string, site *url.URL, db *sql.DB) (*Service, error) {
	// Push services want an https: subject, even for a local http:// Ghost.
	subject := "https://" + site.Host
	v, err := newVAPID(privateKey, subject)
	if err != nil {
		return nil, err
	}
	store, err := newStore(db, maxSubscriptions)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = workers
	return &Service{
		vapid:  v,
		store:  store,
		site:   site.String(),
		origin: site.Scheme + "://" + site.Host,
		client: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		retryDelays: []time.Duration{time.Minute, 5 * time.Minute},
		now:         time.Now,
		later:       func(d time.Duration, f func()) { time.AfterFunc(d, f) },
	}, nil
}

// Prepare sets up the tables and moves in oldFile, if there is one. It keeps trying until MySQL answers,
// because after a reboot extras can start first.
func (s *Service) Prepare(oldFile string) {
	var last string
	for {
		err := s.store.prepare(oldFile)
		if err == nil {
			break
		}
		if err.Error() != last {
			last = err.Error()
			log.Printf("push: waiting for the database: %v", err)
		}
		time.Sleep(prepareDelay)
	}
	subs, err := s.store.all(context.Background())
	if err != nil {
		log.Printf("push: could not count the subscriptions: %v", err)
		return
	}
	log.Printf("push: the database is ready, subscriptions: %d", len(subs))
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /push/key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, s.vapid.public)
	})
	mux.HandleFunc("POST /push/subscribe", s.subscribe)
	mux.HandleFunc("POST /push/unsubscribe", s.unsubscribe)
	mux.HandleFunc("OPTIONS /push/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != s.origin {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", "POST")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// Only local development is cross-origin.
		w.Header().Set("Vary", "Origin")
		if r.Header.Get("Origin") == s.origin {
			w.Header().Set("Access-Control-Allow-Origin", s.origin)
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) subscribe(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != s.origin {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var body struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
		Replaces string `json:"replaces"`
		// Only on the reader's click, never on re-sends.
		Welcome bool `json:"welcome"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	sub, err := check(body.Endpoint, body.Keys.P256dh, body.Keys.Auth)
	if err != nil {
		log.Printf("push: refused a subscription: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	sub.Added = s.now().UTC()
	added, err := s.store.add(r.Context(), sub, body.Replaces)
	switch {
	case errors.Is(err, errFull):
		log.Printf("push: refused a subscription: %v", err)
		w.WriteHeader(http.StatusServiceUnavailable)
	case err != nil:
		log.Printf("push: could not save a subscription: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
	case added:
		if body.Welcome {
			s.later(0, func() { s.welcome(sub) })
		}
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Service) unsubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != s.origin {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var body struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil || body.Endpoint == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := s.store.remove(r.Context(), body.Endpoint); err != nil {
		log.Printf("push: could not remove a subscription: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Errors name the host at most: anyone with the endpoint can send to that browser.
func check(endpoint, p256dh, auth string) (Subscription, error) {
	if len(endpoint) > maxEndpoint {
		return Subscription{}, errors.New("the endpoint is too long")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return Subscription{}, errors.New("the endpoint is not an https URL")
	}
	if !knownPushService(u.Hostname()) {
		return Subscription{}, fmt.Errorf("%q is not a known push service", u.Hostname())
	}
	key, err := decode(p256dh)
	if err == nil {
		_, err = ecdh.P256().NewPublicKey(key)
	}
	if err != nil {
		return Subscription{}, errors.New("p256dh is not a P-256 public key")
	}
	secret, err := decode(auth)
	if err != nil || len(secret) != 16 {
		return Subscription{}, errors.New("auth is not 16 bytes")
	}
	return Subscription{Endpoint: endpoint, P256dh: b64.EncodeToString(key), Auth: b64.EncodeToString(secret)}, nil
}

// Anything else would let anyone make extras send requests elsewhere, such as to other containers.
func knownPushService(host string) bool {
	switch strings.ToLower(host) {
	case "fcm.googleapis.com", "updates.push.services.mozilla.com", "web.push.apple.com":
		return true
	}
	return strings.HasSuffix(strings.ToLower(host), ".notify.windows.com")
}

type message struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	URL   string `json:"url"`
	Image string `json:"image,omitempty"`
	Tag   string `json:"tag"`
}

// Go's default escaping makes &, < and > six bytes each, which can push a message past one record.
func encode(m message) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	if buf.Len() > maxPayload {
		if m.Body != "" || m.Image != "" {
			m.Body, m.Image = "", ""
			return encode(m)
		}
		return nil, fmt.Errorf("the message is %d bytes, more than %d", buf.Len(), maxPayload)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func (s *Service) welcome(sub Subscription) {
	payload, _ := encode(message{
		Title: "Notifications are on",
		Body:  "You'll get one like this when a new post is published.",
		URL:   s.site,
		Tag:   "welcome",
	})
	switch res := s.send(sub, payload, welcomeTTL, ""); res.outcome {
	case delivered:
	case expired:
		if err := s.store.remove(context.Background(), sub.Endpoint); err != nil {
			log.Printf("push: could not remove a subscription: %v", err)
		}
	default:
		log.Printf("push: welcome not delivered: %s", res.problem)
	}
}

type post struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	URL           string    `json:"url"`
	Status        string    `json:"status"`
	Visibility    string    `json:"visibility"`
	CustomExcerpt string    `json:"custom_excerpt"`
	Excerpt       string    `json:"excerpt"`
	FeatureImage  string    `json:"feature_image"`
	PublishedAt   time.Time `json:"published_at"`
	Tags          []tag     `json:"tags"`
}

type tag struct {
	Slug string `json:"slug"`
}

func (s *Service) Published(body []byte) {
	var payload struct {
		Post struct {
			Current post `json:"current"`
		} `json:"post"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		log.Printf("push: unreadable post.published payload: %v", err)
		return
	}
	p := payload.Post.Current
	if reason := s.skip(p); reason != "" {
		log.Printf("post %s: not sent, %s", p.ID, reason)
		return
	}
	msg := postMessage(p)
	log.Printf("post %s: sending in %s", p.ID, sendDelay)
	// The database waits until then too: Ghost gives up on a webhook after 2 seconds.
	s.later(sendDelay, func() { s.deliver(p.ID, msg) })
}

func (s *Service) deliver(id string, msg message) {
	claim := make([]byte, claimSize)
	rand.Read(claim)
	subs, first, err := s.claim(id, claim)
	for _, delay := range s.retryDelays {
		if err == nil {
			break
		}
		log.Printf("post %s: trying again in %s: %v", id, delay, err)
		time.Sleep(delay)
		subs, first, err = s.claim(id, claim)
	}
	switch {
	case err != nil:
		log.Printf("post %s: not sent, could not record it: %v", id, err)
	case !first:
		log.Printf("post %s: not sent, it already was", id)
	default:
		s.broadcast(id, msg, subs)
	}
}

// claim records the post before anything is sent, so a republish or a repeated webhook never sends it again.
// With the same claim it can be tried again, as MySQL may have recorded the post and only its answer got lost.
func (s *Service) claim(id string, claim []byte) (subs []Subscription, first bool, err error) {
	if subs, err = s.store.all(context.Background()); err != nil {
		return nil, false, err
	}
	first, err = s.store.markSent(context.Background(), id, claim)
	return subs, first, err
}

func postMessage(p post) message {
	excerpt := p.CustomExcerpt
	if excerpt == "" {
		excerpt = p.Excerpt
	}
	return message{
		Title: cut(strings.Join(strings.Fields(p.Title), " "), 300),
		Body:  cut(strings.Join(strings.Fields(excerpt), " "), 400),
		URL:   p.URL,
		Image: p.FeatureImage,
		Tag:   p.ID,
	}
}

func (s *Service) skip(p post) string {
	switch {
	case p.ID == "" || p.URL == "":
		return "the payload has no post"
	case p.Status != "published":
		return "its status is " + p.Status
	case p.Visibility != "public":
		return "it is for " + p.Visibility + " only"
	case s.now().Sub(p.PublishedAt) > maxAge:
		return "it was first published on " + p.PublishedAt.Format(time.DateOnly)
	case slices.Contains(p.Tags, tag{Slug: noPushTag}):
		return "it has the #no-push tag"
	}
	return ""
}

// Bytes, not characters, to fit one push record; at a space, so a Malayalam word keeps its vowel signs.
func cut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	i := max - len("…")
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	s = s[:i]
	if j := strings.LastIndexByte(s, ' '); j > len(s)/2 {
		s = s[:j]
	}
	return strings.TrimRight(s, " ,.;:-–—") + "…"
}

// 1 to 32 URL-safe base64 characters: push services refuse any other Topic (RFC 8030).
func plainToken(t string) bool {
	if t == "" || len(t) > 32 {
		return false
	}
	for _, c := range t {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type outcome int

const (
	delivered outcome = iota
	expired
	retryable
	failed
)

type result struct {
	outcome    outcome
	problem    string
	retryAfter time.Duration
}

func (s *Service) broadcast(id string, msg message, pending []Subscription) {
	payload, err := encode(msg)
	if err != nil {
		log.Printf("post %s: not sent: %v", id, err)
		return
	}
	var sent, failures int
	var gone []string
	problems := map[string]int{}
	for attempt := 0; len(pending) > 0; attempt++ {
		results := s.sendAll(pending, payload, postTTL, id)
		var retry []Subscription
		var wait time.Duration
		for i, res := range results {
			switch {
			case res.outcome == delivered:
				sent++
			case res.outcome == expired:
				gone = append(gone, pending[i].Endpoint)
			case res.outcome == retryable && attempt < len(s.retryDelays):
				retry = append(retry, pending[i])
				wait = max(wait, res.retryAfter)
			default:
				failures++
				problems[res.problem]++
			}
		}
		if len(retry) == 0 {
			break
		}
		time.Sleep(max(s.retryDelays[attempt], min(wait, 15*time.Minute)))
		pending = retry
	}
	if err := s.store.remove(context.Background(), gone...); err != nil {
		log.Printf("push: could not remove expired subscriptions: %v", err)
	}
	line := fmt.Sprintf("post %s: sent %d, removed %d, failed %d", id, sent, len(gone), failures)
	for _, p := range slices.Sorted(maps.Keys(problems)) {
		line += fmt.Sprintf("; %d × %s", problems[p], p)
	}
	log.Print(line)
}

func (s *Service) sendAll(subs []Subscription, payload []byte, ttl time.Duration, topic string) []result {
	results := make([]result, len(subs))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(subs)) {
		wg.Go(func() {
			for i := range jobs {
				results[i] = s.send(subs[i], payload, ttl, topic)
			}
		})
	}
	for i := range subs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

// problem must never quote the endpoint, so errors from Do are left out.
func (s *Service) send(sub Subscription, payload []byte, ttl time.Duration, topic string) result {
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		return result{outcome: failed, problem: "an unreadable endpoint"}
	}
	host := u.Hostname()
	uaPublic, err1 := decode(sub.P256dh)
	secret, err2 := decode(sub.Auth)
	if err1 != nil || err2 != nil {
		return result{outcome: failed, problem: "unreadable keys"}
	}
	body, err := encrypt(payload, uaPublic, secret)
	if err != nil {
		return result{outcome: failed, problem: "not encrypted: " + err.Error()}
	}
	authorization, err := s.vapid.authorization(u, s.now())
	if err != nil {
		return result{outcome: failed, problem: "not signed: " + err.Error()}
	}
	req, err := http.NewRequest(http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return result{outcome: failed, problem: "an unusable endpoint at " + host}
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(int(ttl.Seconds())))
	req.Header.Set("Urgency", "normal")
	if plainToken(topic) {
		req.Header.Set("Topic", topic)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return result{outcome: retryable, problem: "no answer from " + host}
	}
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		return result{outcome: delivered}
	}
	if code == http.StatusNotFound || code == http.StatusGone {
		return result{outcome: expired}
	}
	problem := fmt.Sprintf("%d from %s", code, host)
	// Apple says why, as in {"reason":"BadJwtToken"}. Only a plain word is logged.
	var why struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(reply, &why) == nil && plainToken(why.Reason) {
		problem += ": " + why.Reason
	}
	if code == http.StatusTooManyRequests || code >= 500 {
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return result{outcome: retryable, problem: problem, retryAfter: time.Duration(seconds) * time.Second}
	}
	return result{outcome: failed, problem: problem}
}
