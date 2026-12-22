// Command extras runs the blog's features that Ghost lacks, next to Ghost in the same Compose stack.
package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
)

const (
	port    = "8080"
	maxBody = 5 << 20
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) > 1 && os.Args[1] == "-healthcheck" {
		os.Exit(healthcheck())
	}

	ghostURL, err := url.Parse(env("GHOST_URL"))
	if err != nil || ghostURL.Hostname() == "" {
		log.Fatalf("GHOST_URL is not a URL: %q", os.Getenv("GHOST_URL"))
	}
	secret := []byte(env("GHOST_WEBHOOK_SECRET"))
	purger := purge.New(env("CLOUDFLARE_ZONE_ID"), env("CLOUDFLARE_PURGE_TOKEN"), ghostURL.Hostname())
	go purger.Run()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.Handle("POST /hooks/site-changed", ghostWebhook(secret, func(event string) {
		log.Printf("%s: purge queued", event)
		purger.Queue()
	}))

	server := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("listening on port %s", port)
	log.Fatal(server.ListenAndServe())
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

// ghostWebhook checks a Ghost webhook's signature and passes its event name to handle.
func ghostWebhook(secret []byte, handle func(event string)) http.Handler {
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
		handle(cmp.Or(payload.Event, "unknown event"))
		// Ghost waits only 2 seconds for an answer, and deletes the webhook if it ever gets a 410.
		w.WriteHeader(http.StatusAccepted)
	})
}

// validSignature checks Ghost's "sha256=<hex>, t=<ms>" header. There is no freshness check:
// so far a replayed webhook can only cause one more purge.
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
