package push

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync/atomic"
	"time"

	"github.com/knadh/goyesql/v2"
)

type Subscription struct {
	Endpoint string    `json:"endpoint"`
	P256dh   string    `json:"p256dh"`
	Auth     string    `json:"auth"`
	Added    time.Time `json:"added"`
}

var (
	errFull     = errors.New("the subscription limit is reached")
	errNotReady = errors.New("the database is not ready yet")
)

type store interface {
	// prepare must succeed before the other methods work.
	prepare(oldFile string) error
	add(ctx context.Context, sub Subscription, replaces string) (added bool, err error)
	remove(ctx context.Context, endpoints ...string) error
	// markSent is true for the claim that marked the post, also when that claim asks again.
	markSent(ctx context.Context, postID string, claim []byte) (first bool, err error)
	all(ctx context.Context) ([]Subscription, error)
}

//go:embed queries.sql
var queryFile []byte

// The fields are exported so that goyesql can fill them.
type queries struct {
	CreateSubscriptions string `query:"create-subscriptions"`
	CreateSent          string `query:"create-sent"`
	SaveSubscription    string `query:"save-subscription"`
	DeleteSubscription  string `query:"delete-subscription"`
	CountSubscriptions  string `query:"count-subscriptions"`
	ListSubscriptions   string `query:"list-subscriptions"`
	MarkSent            string `query:"mark-sent"`
	SentClaim           string `query:"sent-claim"`
}

type mysqlStore struct {
	db  *sql.DB
	max int
	q   queries
	// Covers the wait for a free connection, which the driver's own timeouts don't.
	timeout time.Duration
	ready   atomic.Bool
}

// newStore doesn't use the database yet, so it works while MySQL is down.
func newStore(db *sql.DB, max int) (*mysqlStore, error) {
	s := &mysqlStore{db: db, max: max, timeout: 5 * time.Second}
	parsed, err := goyesql.ParseBytes(queryFile)
	if err != nil {
		return nil, err
	}
	if err := goyesql.ScanToStruct(&s.q, parsed, nil); err != nil {
		return nil, err
	}
	return s, nil
}

const claimSize = 16

func rowID(endpoint string) []byte {
	sum := sha256.Sum256([]byte(endpoint))
	return sum[:]
}

func (s *mysqlStore) prepare(oldFile string) error {
	for _, table := range []string{s.q.CreateSubscriptions, s.q.CreateSent} {
		if _, err := s.db.Exec(table); err != nil {
			return err
		}
	}
	if err := s.importFile(oldFile); err != nil {
		return err
	}
	s.ready.Store(true)
	return nil
}

// importFile moves in what extras kept in a file before it had a database.
func (s *mysqlStore) importFile(path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var old struct {
		Subscriptions []Subscription `json:"subscriptions"`
		Sent          []string       `json:"sent"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	err = s.transaction(context.Background(), func(tx *sql.Tx) error {
		for _, sub := range old.Subscriptions {
			if _, err := tx.Exec(s.q.SaveSubscription, rowID(sub.Endpoint), sub.Endpoint, sub.P256dh, sub.Auth, sub.Added.UTC()); err != nil {
				return err
			}
		}
		for _, id := range old.Sent {
			if _, err := tx.Exec(s.q.MarkSent, id, make([]byte, claimSize)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Otherwise the next restart would bring back everyone who unsubscribed since.
	return os.Rename(path, path+".imported")
}

func (s *mysqlStore) add(ctx context.Context, sub Subscription, replaces string) (bool, error) {
	if !s.ready.Load() {
		return false, errNotReady
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var added bool
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.q.SaveSubscription, rowID(sub.Endpoint), sub.Endpoint, sub.P256dh, sub.Auth, sub.Added.UTC())
		if err != nil {
			return err
		}
		// MySQL counts 1 for a new row, 2 for a changed one and 0 for an identical one.
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		added = n == 1
		if replaces != "" && replaces != sub.Endpoint {
			if _, err := tx.ExecContext(ctx, s.q.DeleteSubscription, rowID(replaces)); err != nil {
				return err
			}
		}
		if !added {
			return nil
		}
		var count int
		if err := tx.QueryRowContext(ctx, s.q.CountSubscriptions).Scan(&count); err != nil {
			return err
		}
		if count > s.max {
			return errFull
		}
		return nil
	})
	return added && err == nil, err
}

func (s *mysqlStore) remove(ctx context.Context, endpoints ...string) error {
	if !s.ready.Load() {
		return errNotReady
	}
	for _, endpoint := range endpoints {
		ctx, cancel := context.WithTimeout(ctx, s.timeout)
		_, err := s.db.ExecContext(ctx, s.q.DeleteSubscription, rowID(endpoint))
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *mysqlStore) markSent(ctx context.Context, postID string, claim []byte) (bool, error) {
	if !s.ready.Load() {
		return false, errNotReady
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, s.q.MarkSent, postID, claim); err != nil {
		return false, err
	}
	var by []byte
	err := s.db.QueryRowContext(ctx, s.q.SentClaim, postID).Scan(&by)
	return err == nil && bytes.Equal(by, claim), err
}

func (s *mysqlStore) all(ctx context.Context) ([]Subscription, error) {
	if !s.ready.Load() {
		return nil, errNotReady
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, s.q.ListSubscriptions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subs []Subscription
	for rows.Next() {
		var sub Subscription
		if err := rows.Scan(&sub.Endpoint, &sub.P256dh, &sub.Auth); err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

func (s *mysqlStore) transaction(ctx context.Context, do func(*sql.Tx) error) error {
	// MySQL's default level locks the gaps between rows, so sign-ups at the same moment can deadlock.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}
