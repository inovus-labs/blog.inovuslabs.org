// Package standardsite adds each post's Standard.site document link to its code injection, so apps that read
// standard.site records, such as Bluesky, can tell the post belongs to the blog's publication.
package standardsite

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	did    = "did:plc:2fftr5c2q5za7tbw5fmoowjt"
	marker = `rel="site.standard.document"`
	fields = "id,slug,url,status,visibility,published_at,updated_at,codeinjection_head"
	s32    = "234567abcdefghijklmnopqrstuvwxyz"
	maxRaw = 4 << 20
)

// Key is the post's record key on Bluesky, and must stay the same as documentKey in the kiosk Worker
// (worker/src/lib/standard-site.ts), which creates the record. It is a TID: the publish time, with its clock
// bits hashed from the path. Escaped paths are ASCII, so bytes and the Worker's UTF-16 units agree.
func Key(published time.Time, path string) string {
	clock := 0
	for i := 0; i < len(path); i++ {
		clock = (clock*31 + int(path[i])) % 1024
	}
	value := uint64(published.UnixMilli())*1000<<10 | uint64(clock)
	key := make([]byte, 13)
	for i := len(key) - 1; i >= 0; i-- {
		key[i] = s32[value&31]
		value >>= 5
	}
	return string(key)
}

func Link(published time.Time, path string) string {
	return fmt.Sprintf(`<link rel="site.standard.document" href="at://%s/site.standard.document/%s">`, did, Key(published, path))
}

type post struct {
	ID                string    `json:"id"`
	Slug              string    `json:"slug"`
	URL               string    `json:"url"`
	Status            string    `json:"status"`
	Visibility        string    `json:"visibility"`
	PublishedAt       time.Time `json:"published_at"`
	UpdatedAt         string    `json:"updated_at"`
	CodeinjectionHead string    `json:"codeinjection_head"`
}

// withLink returns the post's code injection with its document link added, or why it gets none.
func withLink(p post) (head, skip string) {
	switch {
	case p.Status != "published":
		return "", "its status is " + p.Status
	// The kiosk shares only public posts, so no other post has a record.
	case p.Visibility != "public":
		return "", "it is for " + p.Visibility + " only"
	// Kept even if the slug changes later: the record's key never does.
	case strings.Contains(p.CodeinjectionHead, marker):
		return "", "it already has a document link"
	case p.PublishedAt.IsZero():
		return "", "it has no publish date"
	}
	u, err := url.Parse(p.URL)
	if err != nil || u.Path == "" {
		return "", fmt.Sprintf("its URL %q has no path", p.URL)
	}
	head = strings.TrimRight(p.CodeinjectionHead, " \t\r\n")
	if head != "" {
		head += "\n"
	}
	return head + Link(p.PublishedAt, u.EscapedPath()), ""
}

type Writer struct {
	api, host   string
	keyID       string
	secret      []byte
	client      *http.Client
	retryDelays []time.Duration
	pause       time.Duration
}

var errCollision = errors.New("the post changed while it was being updated")

// New takes the Admin API key of a Ghost custom integration, as "<id>:<secret>", and the address Ghost answers
// on inside the stack. site is Ghost's public URL, sent as the host so Ghost answers as it would publicly.
func New(adminKey string, internal, site *url.URL) (*Writer, error) {
	id, hexSecret, _ := strings.Cut(adminKey, ":")
	secret, err := hex.DecodeString(hexSecret)
	if _, idErr := hex.DecodeString(id); id == "" || idErr != nil || err != nil || len(secret) == 0 {
		return nil, errors.New(`the Admin API key is not "<id>:<secret>"`)
	}
	return &Writer{
		api:    strings.TrimSuffix(internal.String(), "/") + "/ghost/api/admin",
		host:   site.Host,
		keyID:  id,
		secret: secret,
		client: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		retryDelays: []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute},
		pause:       time.Second,
	}, nil
}

// Published adds the link to a newly published post, from its post.published webhook.
func (w *Writer) Published(body []byte) {
	var payload struct {
		Post struct {
			Current struct {
				ID string `json:"id"`
			} `json:"current"`
		} `json:"post"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Post.Current.ID == "" {
		log.Print("document link: the post.published payload has no post")
		return
	}
	id := payload.Post.Current.ID
	for attempt := 0; ; attempt++ {
		result, err := w.add(id)
		if err == nil {
			log.Printf("post %s: document link %s", id, result)
			return
		}
		var permanent *permanentError
		if errors.As(err, &permanent) || attempt == len(w.retryDelays) {
			log.Printf("post %s: no document link added: %v", id, err)
			return
		}
		log.Printf("post %s: document link failed, retrying: %v", id, err)
		time.Sleep(w.retryDelays[attempt])
	}
}

// add reads the post fresh, since the webhook may be older than the post, and says what it did.
func (w *Writer) add(id string) (string, error) {
	for range 3 {
		p, err := w.get(id)
		if err != nil {
			return "", err
		}
		head, skip := withLink(p)
		if skip != "" {
			return "not added, " + skip, nil
		}
		err = w.update(p, head)
		if !errors.Is(err, errCollision) {
			return "added", err
		}
	}
	return "", errCollision
}

// Backfill adds the link to every published post, or only to the given slugs. Without write it only reports.
func (w *Writer) Backfill(out io.Writer, write bool, slugs []string) error {
	filter := "status:published"
	if len(slugs) > 0 {
		filter += "+slug:[" + strings.Join(slugs, ",") + "]"
	}
	var added, skipped int
	for page := 1; page != 0; {
		var list struct {
			Posts []post `json:"posts"`
			Meta  struct {
				Pagination struct {
					Next int `json:"next"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		query := url.Values{"filter": {filter}, "fields": {fields}, "limit": {"100"}, "page": {fmt.Sprint(page)}, "order": {"published_at asc"}}
		if err := w.call(http.MethodGet, "/posts/?"+query.Encode(), nil, &list); err != nil {
			return err
		}
		for _, p := range list.Posts {
			head, skip := withLink(p)
			switch {
			case skip != "":
				skipped++
				fmt.Fprintf(out, "%s: skipped, %s\n", p.Slug, skip)
			case !write:
				added++
				fmt.Fprintf(out, "%s: would add %s\n", p.Slug, head[strings.LastIndex(head, "<link"):])
			default:
				if _, err := w.add(p.ID); err != nil {
					return fmt.Errorf("%s: %w", p.Slug, err)
				}
				added++
				fmt.Fprintf(out, "%s: added\n", p.Slug)
				// Each edit makes Ghost send its webhooks and save a revision.
				time.Sleep(w.pause)
			}
		}
		page = list.Meta.Pagination.Next
	}
	verb := "added"
	if !write {
		verb = "to add"
	}
	fmt.Fprintf(out, "%d %s, %d skipped\n", added, verb, skipped)
	return nil
}

func (w *Writer) get(id string) (post, error) {
	var resp struct {
		Posts []post `json:"posts"`
	}
	if err := w.call(http.MethodGet, "/posts/"+url.PathEscape(id)+"/?fields="+fields, nil, &resp); err != nil {
		return post{}, err
	}
	if len(resp.Posts) != 1 {
		return post{}, &permanentError{"Ghost returned no post"}
	}
	return resp.Posts[0], nil
}

// update sends only the code injection, with updated_at so Ghost refuses it if the post changed since it was read.
func (w *Writer) update(p post, head string) error {
	body, _ := json.Marshal(map[string][]map[string]string{"posts": {{"updated_at": p.UpdatedAt, "codeinjection_head": head}}})
	return w.call(http.MethodPut, "/posts/"+url.PathEscape(p.ID)+"/", body, nil)
}

type permanentError struct{ msg string }

func (e *permanentError) Error() string { return e.msg }

func (w *Writer) call(method, path string, body []byte, into any) error {
	req, err := http.NewRequest(method, w.api+path, bytes.NewReader(body))
	if err != nil {
		return &permanentError{err.Error()}
	}
	req.Host = w.host
	req.Header.Set("Authorization", "Ghost "+w.token())
	req.Header.Set("Content-Type", "application/json")
	// Otherwise Ghost redirects to its https URL.
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRaw))
	switch {
	case resp.StatusCode == http.StatusConflict:
		return errCollision
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return fmt.Errorf("%s %s: HTTP %d %s", method, path, resp.StatusCode, ghostMessage(raw))
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return &permanentError{fmt.Sprintf("%s %s: Ghost redirected to %s", method, path, resp.Header.Get("Location"))}
	case resp.StatusCode >= 400:
		return &permanentError{fmt.Sprintf("%s %s: HTTP %d %s", method, path, resp.StatusCode, ghostMessage(raw))}
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			return &permanentError{fmt.Sprintf("%s %s: unreadable answer: %v", method, path, err)}
		}
	}
	return nil
}

func ghostMessage(raw []byte) string {
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &resp) == nil && len(resp.Errors) > 0 {
		return resp.Errors[0].Message
	}
	return strings.TrimSpace(string(raw[:min(len(raw), 200)]))
}

// token is the short-lived JWT Ghost's Admin API takes from integrations.
func (w *Writer) token() string {
	now := time.Now().Unix()
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT","kid":"` + w.keyID + `"}`))
	claims := enc.EncodeToString(fmt.Appendf(nil, `{"iat":%d,"exp":%d,"aud":"/admin/"}`, now, now+300))
	mac := hmac.New(sha256.New, w.secret)
	mac.Write([]byte(header + "." + claims))
	return header + "." + claims + "." + enc.EncodeToString(mac.Sum(nil))
}
