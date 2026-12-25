// Command extras runs the blog's features that Ghost lacks, next to Ghost in the same Compose stack.
package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	// The image has no CA certificates of its own.
	_ "golang.org/x/crypto/x509roots/fallback"

	"inovus-blogs/extras/purge"
	"inovus-blogs/extras/push"
)

const (
	port = "8080"
	// The only port the tunnel reaches, so the webhooks stay internal.
	publicPort = "8081"
	maxBody    = 5 << 20
	// /data/push.json in the image, extras/data/push.json under go run.
	pushFile = "data/push.json"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-healthcheck":
			os.Exit(healthcheck())
		case "-vapid-keys":
			private, public, err := push.NewKey()
			if err != nil {
				log.Fatal(err)
			}
			fmt.Printf("VAPID_PRIVATE_KEY=%s\n# Public key, served at /push/key: %s\n", private, public)
			return
		}
	}

	ghostURL, err := url.Parse(env("GHOST_URL"))
	if err != nil || ghostURL.Hostname() == "" {
		log.Fatalf("GHOST_URL is not a URL: %q", os.Getenv("GHOST_URL"))
	}
	secret := []byte(env("GHOST_WEBHOOK_SECRET"))
	purger := purge.New(env("CLOUDFLARE_ZONE_ID"), env("CLOUDFLARE_PURGE_TOKEN"), ghostURL.Hostname())
	go purger.Run()

	// A push problem must not stop cache purging.
	var pusher *push.Service
	if key := os.Getenv("VAPID_PRIVATE_KEY"); key == "" {
		log.Print("push is off: VAPID_PRIVATE_KEY is not set")
	} else if pusher, err = push.New(key, ghostURL, pushFile); err != nil {
		log.Printf("push is off: %v", err)
	} else {
		public := &http.Server{Addr: ":" + publicPort, Handler: pusher.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Second}
		go func() { log.Fatal(public.ListenAndServe()) }()
		log.Printf("push is on, for pages on port %s", publicPort)
	}

	mux := routes(secret, purger.Queue, pusher)
	server := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("listening on port %s", port)
	log.Fatal(server.ListenAndServe())
}

// routes serves Ghost's webhooks; pusher is nil while push is off.
func routes(secret []byte, purge func(), pusher *push.Service) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.Handle("POST /hooks/site-changed", ghostWebhook(secret, func(event string, _ []byte) {
		log.Printf("%s: purge queued", event)
		purge()
	}))
	mux.Handle("POST /hooks/post-published", ghostWebhook(secret, func(event string, body []byte) {
		switch {
		case event != "post.published":
			log.Printf("%s: ignored, this hook is for post.published", event)
		case pusher == nil:
			log.Printf("%s: ignored, push is off", event)
		default:
			pusher.Published(body)
		}
	}))
	return mux
}

func env(name string) string {
	value := os.Getenv(name)
	if value == "" {
		log.Fatalf("%s is not set", name)
	}
	return value
}

func healthcheck() int {
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://[::1]:" + port + "/health")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// ghostWebhook checks a Ghost webhook's signature and passes its event name and body to handle.
func ghostWebhook(secret []byte, handle func(event string, body []byte)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !validSignature(secret, body, r.Header.Get("X-Ghost-Signature")) {
			log.Print("rejected a webhook without a valid signature")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var payload struct {
			Event string `json:"event"`
		}
		_ = json.Unmarshal(body, &payload)
		handle(cmp.Or(payload.Event, "unknown event"), body)
		// Ghost waits only 2 seconds for an answer, and deletes the webhook if it ever gets a 410.
		w.WriteHeader(http.StatusAccepted)
	})
}

// validSignature checks Ghost's "sha256=<hex>, t=<ms>" header. There is no freshness check: a replayed
// webhook can only cause one more purge, and push never sends the same post twice.
func validSignature(secret, body []byte, header string) bool {
	var sig, ts string
	for part := range strings.SplitSeq(header, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch key {
		case "sha256":
			sig = value
		case "t":
			ts = value
		}
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	mac.Write([]byte(ts))
	return hmac.Equal([]byte(sig), []byte(hex.EncodeToString(mac.Sum(nil))))
}
