-- goyesql reads a comment with a colon as a tag, and puts each query on one line, so never end a line of SQL with a comment.

-- name: create-subscriptions
-- Keyed by the endpoint's hash, because endpoints are too long for a key and MySQL compares text ignoring case.
CREATE TABLE IF NOT EXISTS push_subscriptions (
  id       BINARY(32) NOT NULL PRIMARY KEY,
  endpoint TEXT NOT NULL,
  p256dh   VARCHAR(87) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  auth     VARCHAR(22) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  added    DATETIME NOT NULL
);

-- name: create-sent
CREATE TABLE IF NOT EXISTS push_sent (
  post_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
  sent    DATETIME NOT NULL,
  claim   BINARY(16) NOT NULL
);

-- name: save-subscription
INSERT INTO push_subscriptions (id, endpoint, p256dh, auth, added) VALUES (?, ?, ?, ?, ?) AS new
ON DUPLICATE KEY UPDATE p256dh = new.p256dh, auth = new.auth;

-- name: delete-subscription
DELETE FROM push_subscriptions WHERE id = ?;

-- name: count-subscriptions
SELECT COUNT(*) FROM push_subscriptions;

-- name: list-subscriptions
SELECT endpoint, p256dh, auth FROM push_subscriptions;

-- name: mark-sent
INSERT INTO push_sent (post_id, sent, claim) VALUES (?, UTC_TIMESTAMP(), ?)
ON DUPLICATE KEY UPDATE post_id = post_id;

-- name: sent-claim
SELECT claim FROM push_sent WHERE post_id = ?;
