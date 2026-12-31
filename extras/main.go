// Command extras runs the blog's features that Ghost lacks, next to Ghost in the same Compose stack.
package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	// The image has no CA certificates of its own.
	_ "golang.org/x/crypto/x509roots/fallback"

	"inovus-blogs/extras/purge"
	"inovus-blogs/extras/push"
	"inovus-blogs/extras/standardsite"
)

const (
	port = "8080"
	// The only port the tunnel reaches, so the webhooks stay internal.
	publicPort = "8081"
	maxBody    = 5 << 20
	// Where subscriptions were kept before the database; imported once, then renamed.
	oldPushFile = "data/push.json"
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
		case "-document-links":
			os.Exit(backfill(os.Args[2:]))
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
	} else if db, err := openDatabase(); err != nil {
		log.Printf("push is off: %v", err)
	} else if pusher, err = push.New(key, ghostURL, db); err != nil {
		log.Printf("push is off: %v", err)
	} else {
		go pusher.Prepare(oldPushFile)
		public := &http.Server{Addr: ":" + publicPort, Handler: pusher.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Second}
		go func() { log.Fatal(public.ListenAndServe()) }()
		log.Printf("push is on, for pages on port %s", publicPort)
	}

	documents, err := documentWriter()
	if err != nil {
		log.Printf("document links are off: %v", err)
	} else {
		log.Print("document links are on")
	}

	mux := routes(secret, purger.Queue, pusher, documents)
	server := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("listening on port %s", port)
	log.Fatal(server.ListenAndServe())
}

// routes serves Ghost's webhooks; pusher and documents are nil while they are off.
func routes(secret []byte, purge func(), pusher *push.Service, documents *standardsite.Writer) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.Handle("POST /hooks/site-changed", ghostWebhook(secret, func(event string, _ []byte) {
		log.Printf("%s: purge queued", event)
		purge()
	}))
	mux.Handle("POST /hooks/post-published", ghostWebhook(secret, func(event string, body []byte) {
		if event != "post.published" {
			log.Printf("%s: ignored, this hook is for post.published", event)
			return
		}
		// Right away, so the link is in before the purge for the publish runs.
		if documents != nil {
			go documents.Published(body)
		}
		if pusher == nil {
			log.Printf("%s: not pushed, push is off", event)
		} else {
			pusher.Published(body)
		}
	}))
	return mux
}

// openDatabase doesn't connect yet, so extras starts and purges the cache even while MySQL is down.
func openDatabase() (*sql.DB, error) {
	password := os.Getenv("MYSQL_EXTRAS_PASSWORD")
	if password == "" {
		return nil, errors.New("MYSQL_EXTRAS_PASSWORD is not set")
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = "extras", password, "extras"
	cfg.Net, cfg.Addr = "tcp", cmp.Or(os.Getenv("MYSQL_ADDR"), "mysql:3306")
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 5*time.Second, 5*time.Second, 5*time.Second
	cfg.InterpolateParams = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	// MySQL allows 40 connections in all, and Ghost needs most of them.
	db.SetMaxOpenConns(3)
	db.SetConnMaxLifetime(3 * time.Minute)
	return db, nil
}

func documentWriter() (*standardsite.Writer, error) {
	key := os.Getenv("GHOST_ADMIN_API_KEY")
	if key == "" {
		return nil, errors.New("GHOST_ADMIN_API_KEY is not set")
	}
	internal, err := url.Parse(os.Getenv("GHOST_INTERNAL_URL"))
	if err != nil || internal.Host == "" {
		return nil, fmt.Errorf("GHOST_INTERNAL_URL is not a URL: %q", os.Getenv("GHOST_INTERNAL_URL"))
	}
	site, err := url.Parse(os.Getenv("GHOST_URL"))
	if err != nil || site.Host == "" {
		return nil, fmt.Errorf("GHOST_URL is not a URL: %q", os.Getenv("GHOST_URL"))
	}
	return standardsite.New(key, internal, site)
}

// backfill runs "-document-links [-write] [slug...]": without -write it only reports.
func backfill(args []string) int {
	write := len(args) > 0 && args[0] == "-write"
	if write {
		args = args[1:]
	}
	documents, err := documentWriter()
	if err == nil {
		err = documents.Backfill(os.Stdout, write, args)
	}
	if err != nil {
		log.Print(err)
		return 1
	}
	return 0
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
