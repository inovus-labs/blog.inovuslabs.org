# Inovus Blogs

Infrastructure for [blog.inovuslabs.org](https://blog.inovuslabs.org): Ghost and MySQL on one IPv6-only AWS Lightsail instance (Mumbai, 1 GB), reached only through a Cloudflare Tunnel. Uploads live in Cloudflare R2, and the database is backed up nightly to a private R2 bucket.

```mermaid
---
config:
  layout: elk
  flowchart:
    wrappingWidth: 400
---
flowchart TD
    GH["`**GitHub**
    Actions · Renovate`"]:::ops
    U(["`**Users**
    readers · writers · admins`"]):::user
    CF["`**Cloudflare**
    DNS · Tunnel · Web Analytics
    Cache (5 min, purged via extras)
    Rules (headers, rewrites)
    Images (resizing)
    Workers Routes (ActivityPub)
    Access (deploy SSH)`"]:::cf
    H["`**Lightsail**
    Mumbai · 1 GB · IPv6 only
    Ghost · MySQL · cloudflared · extras`"]:::host
    BK[("`**R2 · backups**
    private · kept 30 days`")]:::data
    BS["`**Better Stack**
    uptime · status.inovuslabs.org`"]:::alert
    UP[("`**R2 · uploads**
    inovus-blogs · public`")]:::data

    GH -->|Deploys on merge| CF
    U -->|HTTPS| CF
    CF -->|Tunnel · web and SSH| H
    H -.->|Nightly backup| BK
    H -.->|Heartbeat| BS
    H -->|Uploads| UP
    CF -->|Images| UP

    classDef user  fill:#DBEAFE,stroke:#3B82F6,color:#1E3A8A;
    classDef ops   fill:#DCFCE7,stroke:#22C55E,color:#14532D;
    classDef cf    fill:#FFE4CC,stroke:#F38020,color:#7C2D12;
    classDef host  fill:#E5E7EB,stroke:#374151,color:#111827;
    classDef data  fill:#FEF3C7,stroke:#F59E0B,color:#78350F;
    classDef alert fill:#6C63FF,stroke:#4F46E5,color:#FFFFFF;
```

The host has no inbound ports except SSH from one fixed IPv6 address. Everything runs from `docker-compose.yml` and one `.env`, so moving to another host is a copy and a restore.

## Layout

| Path | What it is |
|---|---|
| `docker-compose.yml` | MySQL, Ghost, cloudflared, and an `rclone` tools service used by backups. Image versions are pinned here |
| `.env.example` | Every setting, with where each secret comes from. Copy to `.env` (never committed) |
| `ghost/Dockerfile` | Ghost image with the [ghos3](https://www.npmjs.com/package/ghos3) R2 storage adapter. Ghost and the adapter are pinned here |
| `ghost/s3-adapter.js` | The storage adapter Ghost uses: ghos3, but each upload is stored under a random 10-character ID instead of its own name |
| `mysql/low-ram.cnf` | MySQL tuning for a 1 GB host |
| `extras/` | Go service for the features Ghost lacks: clearing Cloudflare's cache whenever the site changes, browser notifications for new posts, and each new post's Standard.site document link. `deploy.sh` builds it, so the host gets only the binary |
| `scripts/bootstrap-host.sh` | One-time host prep: swap, Docker, log rotation, unattended upgrades |
| `scripts/extras-db.sh` | Create the `extras` database and its user next to Ghost's. `deploy.sh` runs it every time |
| `scripts/restore.sh` | Replace the `ghost` or `extras` database from a `.sql` or `.sql.gz` dump of it |
| `scripts/backup.sh` | Put dumps of both databases and the content in one `.tar`, upload it to R2, prune old ones |
| `scripts/deploy.sh` | Deploy `master`: back up, update files and images, restart what changed |
| `.github/workflows/deploy.yml` | Runs `deploy.sh` on every merge to `master`, over SSH through the tunnel |
| `systemd/` | Timer that runs `backup.sh` nightly |
| `loadtest/ghost.js` | k6 stress test |
| `renovate.json` | Weekly update pull requests for every pinned version |

## Set up a host

1. Create a Lightsail instance with Debian and the 1 GB IPv6-only plan, in `ap-south-1`. In its firewall, allow only SSH, and only from your IPv6 address.
2. Copy the repo to `/opt/inovus-blogs`, then run `sudo ./scripts/bootstrap-host.sh` and log in again.
3. `cp .env.example .env && chmod 600 .env`, then fill it in. Generate the three MySQL passwords with `openssl rand -hex 24`.
4. In Cloudflare, create a tunnel and put its token in `.env`. Add the public hostname `blog.inovuslabs.org` → `http://ghost:2368`, and above it the same hostname with the path `^/push/` → `http://extras:8081`. The `blog` DNS record must be a proxied CNAME to `<tunnel-id>.cfargotunnel.com`.
5. Start MySQL and load the latest backup from R2, `inovus-blogs-<time>.tar`. It holds the two databases and the content archive, with the Nova theme, routes and redirects.

   ```sh
   mkdir -p dumps               # as your user; Docker would create it as root
   docker compose run --rm rclone lsf r2:inovus-blogs-backups/ghost/
   docker compose run --rm rclone copy r2:inovus-blogs-backups/ghost/<backup>.tar /dumps/
   tar -xf dumps/<backup>.tar -C dumps
   docker compose up -d --wait mysql
   ./scripts/restore.sh dumps/<backup>/ghost-db.sql.gz
   ./scripts/restore.sh dumps/<backup>/extras-db.sql.gz
   docker compose run --rm --no-deps -T --entrypoint tar ghost -C /var/lib/ghost/content -xzf - < dumps/<backup>/ghost-content.tar.gz
   docker compose up -d --wait mysql ghost cloudflared
   ```

   `extras` isn't started here: its binary comes only with a deploy, so it starts with the first one, at the end of step 7.

6. Turn on backups:

   ```sh
   ./scripts/backup.sh          # check that inovus-blogs-<time>.tar lands in r2:inovus-blogs-backups/ghost/
   sudo install -m 644 systemd/inovus-blogs-backup.* /etc/systemd/system/
   sudo systemctl daemon-reload && sudo systemctl enable --now inovus-blogs-backup.timer
   ```

7. Turn on deploys from GitHub Actions:
   - Make an SSH key pair. Put the private key in the `DEPLOY_SSH_KEY` secret of the repo's `production` environment. Add the public key to `~/.ssh/authorized_keys` as `restrict,from="fc00::/7" ssh-ed25519 …`, so it works only through the tunnel.
   - Put the host's new SSH host key in `.github/workflows/deploy.yml`, and its IPv6 address in the `blog-ssh` tunnel route (see Good to know).
   - Run the first deploy: Actions → Deploy → Run workflow.

## Operations

| Task | Command |
|---|---|
| Status | `docker compose ps` |
| Logs | `docker compose logs --tail 200 ghost` |
| Extras logs (cache purges, notifications, document links) | `docker compose logs --tail 50 extras` |
| Back up now | `sudo systemctl start inovus-blogs-backup` |
| Backup history | `journalctl -u inovus-blogs-backup --since -3d` |
| Restore from R2 | `docker compose run --rm rclone copy r2:inovus-blogs-backups/ghost/<backup>.tar /dumps/`, `tar -xf dumps/<backup>.tar -C dumps`, then `./scripts/restore.sh dumps/<backup>/ghost-db.sql.gz` (or `extras-db.sql.gz`) and `docker compose up -d`. The other database isn't touched. Delete the unpacked folder afterwards |
| Deploy | Merge to `master`; see [Deploys](#deploys) |

## Deploys

Every merge to `master` goes live by itself, usually within a few minutes:

1. A change reaches `master` only through a pull request, and only one account can merge it.
2. The merge starts the Deploy workflow (`.github/workflows/deploy.yml`). Merges that change only `README.md` or `renovate.json` don't deploy. Deploys run one at a time, in order. The workflow first tests `extras` with a throwaway MySQL and a stand-in for the push services, so no reader gets a notification from it. If a test fails, nothing is deployed.
3. The workflow reaches the host's SSH through the Cloudflare Tunnel, at `blog-ssh.inovuslabs.org`. GitHub's runners have no IPv6, and the host's firewall lets in only one address, so this is the only way in. Cloudflare Access in front of that address lets in only the workflow's service token, and the host accepts the deploy key only through the tunnel.
4. `scripts/deploy.sh` builds the `extras` binary on the runner, checks that the host's `.env` has every required setting, backs up the databases and content, then ships the committed files and that binary, pulls and builds images, restarts only what changed, and waits until every container is healthy. On the host, this runs as its own systemd unit, `inovus-blogs-deploy`, so a dropped connection can't stop it halfway. That happens when cloudflared updates and restarts the tunnel the deploy came in through.
5. Last, it checks that the site answers and prints the live Ghost version.

If a deploy fails, GitHub emails you, and the run's log in the Actions tab shows the failed step and the host's output. A run that fails before or during the backup has changed nothing on the host. To undo a change, merge a pull request that reverts it; for Ghost updates, see Good to know.

- **Deploy again** without a change: Actions → Deploy → Run workflow.
- **Deploy from your laptop**, if GitHub or the tunnel is down. It needs Go, to build `extras`. With `master` pulled: `SSH_KEY=~/.ssh/<key> ./scripts/deploy.sh admin@<IPv6 address>`.
- **Secrets** are in the repo's `production` environment, which only `master` can use: `DEPLOY_SSH_KEY`, and the Access service token as `CF_ACCESS_CLIENT_ID` and `CF_ACCESS_CLIENT_SECRET`. If the token expires or is rotated in Cloudflare, update those two.

## Updates

- [Renovate](https://github.com/apps/renovate) opens a pull request every Monday for each pinned version with a newer release: Ghost and the adapter in `ghost/Dockerfile`, and MySQL (8.4 releases only), cloudflared and rclone in `docker-compose.yml`, Go and its libraries in `extras/go.mod`, and the actions in `.github/workflows/`. Weekly, because Ghost ships security fixes in ordinary releases and publishes the details about a week later. It runs as Mend's free Renovate app. Its Dependency Dashboard (issue #1) opens while updates are pending and closes itself once none are left; ticking an update there opens its pull request without waiting for Monday.
- Nothing merges by itself. Merging a pull request deploys it; see [Deploys](#deploys).
- The server's Debian packages update themselves: `bootstrap-host.sh` turns on daily security updates. Kernel updates need a reboot, which never happens on its own. Now and then, check for `/var/run/reboot-required`, and if it exists, run `sudo reboot`. The site is down for about a minute, and every container starts again by itself.
- Docker itself comes from Docker's own package source, which the automatic updates skip. Every month or two, run `sudo apt update && sudo apt upgrade`. Docker's `live-restore` setting keeps the containers running through patch updates; a bigger version jump restarts them briefly.
- The [Nova](https://github.com/decoded-cipher/nova) theme isn't part of the image or tracked by Renovate. It lives in Ghost's content, like any uploaded theme, and is in every nightly backup. To update it, upload `nova.zip` from its [latest release](https://github.com/decoded-cipher/nova/releases/latest) in Ghost Admin's design settings, keeping that file name.

## Backups

- **Schedule:** every night at 02:00 IST (20:30 UTC). If the server was off then, the backup runs at the next boot.
- **Contents:** one file a night, `inovus-blogs-<time>.tar`, with a gzipped `mysqldump` each of the `ghost` and `extras` databases, and an archive of themes, settings (routes, redirects) and data. Images aren't included, because they are already in R2.
- **Location:** `inovus-blogs-backups/ghost/` in R2, with a copy in `dumps/` on the host.
- **Retention:** 30 days (`BACKUP_KEEP_DAYS`). Old copies are deleted only after a successful upload, so if backups stop, the last good ones stay.
- **Alerts:** the script pings a Better Stack heartbeat on success and `<URL>/fail` on any error. A missed night raises an incident too. Better Stack also checks the site itself and shows its uptime on [status.inovuslabs.org](https://status.inovuslabs.org).
- `pre-migration/` in the same bucket holds a database dump from the blog's previous host. Pruning never touches it.

## Good to know

- **IPv6 only.** Neither the host nor its containers have IPv4, so Ghost can't reach anything that is IPv4-only, such as Stripe. Newsletters, and bookmark cards for IPv4-only sites such as github.com, work through the kiosk Worker (below). Docker Hub, npm, Debian, R2, Gmail and Better Stack all work over IPv6. If IPv4 is ever needed, switch the instance's networking type to dual-stack in Lightsail; it moves to the dual-stack plan.
- **Ghost updates are one-way.** On first boot, a newer Ghost migrates the database, and there is no downgrade. To roll back, first run `restore.sh` with the backup `deploy.sh` took (it leaves Ghost stopped), then merge a pull request that reverts the version bump. The replaced image stays as `inovus-blogs/ghost:previous`.
- **The `inovus-blogs` bucket is public** at `blog-assets.inovuslabs.org`. Its r2.dev URL is off (R2 → `inovus-blogs` → Settings). Backups must never go there; `backup.sh` refuses to.
- **Ghost stores full image URLs** in posts, revisions and user profiles. If `R2_PUBLIC_URL` ever changes, rewrite the old URLs in the database too.
- **Uploads are stored as `YYYY/MM/<id>.<ext>`**, where `<id>` is 10 random lowercase letters and digits, not under the name they were uploaded with. A few older files don't follow this pattern and are kept on purpose, because old post revisions or links outside the blog point to them. A file card still shows the attachment's original name, but a reader who saves it gets the ID name.
- **`master` is protected.** Every change goes through a pull request, admins included, and only one account can merge (Settings → Branches).
- **Some settings live in Cloudflare, outside this repo.** All are on `blog.inovuslabs.org` unless noted:
  - The kiosk Worker (repo `inovus-labs/kiosk.inovuslabs.org`) serves `/.well-known/site.standard.publication`, which Ghost can't serve. The blog's `<link rel="site.standard.publication">` is in Ghost's site-wide code injection (Settings → Code injection → Site header), and each post's `<link rel="site.standard.document">` is in that post's own code injection, put there by `extras` (see below). They point at records in the AT Protocol PDS at `pds.inovuslabs.org` (repo `inovus-labs/pds.inovuslabs.org`), which tie the blog and its posts to the `@inovuslabs.org` identity on AT Protocol, the network Bluesky runs on, for apps that read standard.site records. The kiosk Worker creates each post's record when it shares the post to Bluesky.
  - The same Worker sends `/.ghost/activitypub/*`, `/.well-known/webfinger` and `/.well-known/nodeinfo` to Ghost's ActivityPub service, `ap.ghost.org`, so none of these requests reach the host. `ap.ghost.org` has no IPv6, so the host couldn't reach it anyway. This is what makes the blog followable as `@blog@inovuslabs.org` from Mastodon, Threads and other social web apps; `inovuslabs.org/.well-known/webfinger` redirects here for that handle. If the Worker goes, the blog silently stops federating.
  - The same Worker makes bookmark cards for pages Ghost can't fetch, such as github.com, which has no IPv6. When Ghost's link preview endpoint (`/ghost/api/admin/oembed/`) answers that it couldn't make the card, the Worker fetches the page from Cloudflare and answers in Ghost's format. Only signed-in staff get that far. Everything else under `/ghost` goes straight to Ghost.
  - The same Worker passes Ghost's Mailgun requests on to `api.mailgun.net`, which has no IPv6. Ghost calls it at `kiosk-cms.inovuslabs.org/v3`, and it lets through only what Ghost needs, for `blogs.inovuslabs.org`. The Mailgun key stays on the host; the Worker doesn't store it. If the Worker goes, newsletters stop.
  - A cache rule caches pages for as long as Ghost's `Cache-Control` allows: 5 minutes, set by `caching__frontend__maxAge`. It skips Ghost's admin, members, preview and email paths, and any visitor with a member or staff cookie. Ghost doesn't clear Cloudflare's cache itself, so `extras` does it (see below).
  - A URL rewrite rule, *Resize blog images*, sends JPEG, PNG, WebP and GIF requests on `blog-assets.inovuslabs.org` through Cloudflare's image transformations, with `fit=scale-down,format=auto,width=(m=auto,dt=1600)`. It takes browsers, which list WebP in their `Accept` header, and every GIF: phones get 768 px and other browsers 1600 px, as AVIF or WebP, at the same URLs; the originals in R2 don't change. Ghost's own resizing doesn't work with R2 (its `/size/` URLs return 404), so without this every image is served at full size. Ghost's resizing on upload is off as well (`imageOptimization__resize`), so each image is stored once, exactly as uploaded. Transformed images carry no EXIF data, so a photo's GPS location isn't served here, but it can be read from the stored file at `blog.inovuslabs.org/content/images/<path>`, which Ghost serves from the bucket unchanged. Animated GIFs become animated WebP, with every frame and its timing kept, and browsers without WebP still get a GIF. Animations over 50 megapixels in total (width × height × frames) are served unchanged. Transformations are on for the zone, with `blog-assets.inovuslabs.org` as the only allowed source (Images → Transformations → Settings). The Free plan includes 5,000 unique transformations a month, and the blog needs about 1,500 at most.
  - A second URL rewrite rule, *Share images for bots*, takes the JPEG, PNG and WebP requests on `blog-assets.inovuslabs.org` that the first rule doesn't: anything that doesn't list WebP in its `Accept` header, and the link preview bots of WhatsApp, Facebook, LinkedIn, X, Telegram, Slack and Discord, named by user agent. They get a JPEG that fits in 1,200 × 1,200 px (`width=1200,height=1200,fit=scale-down,format=jpeg,quality=75,background=white`). Without it, those bots get the original format, a large PNG with an alpha channel reaches them unchanged, and WhatsApp then shows no thumbnail. Share images hosted elsewhere, such as Unsplash, aren't covered.
  - A response header rule adds `Strict-Transport-Security: max-age=31536000`.
  - The minimum TLS version is 1.2, for the whole `inovuslabs.org` zone.
  - `blog-ssh.inovuslabs.org` is a tunnel route to the host's SSH, for the deploy workflow. An Access application in front of it lets in only the workflow's service token.
- **ActivityPub webhook timeouts are harmless.** Ghost logs `WEBHOOK_DELIVERY_FAILURE … ETIMEDOUT` for its ActivityPub webhooks on every publish, because it waits only 2 seconds and `ap.ghost.org` answers later. The service still handles them. To check that a post went out, look for it in `/.ghost/activitypub/outbox/index`, requested with `Accept: application/activity+json`.
- **Cache purging.** Whenever the public site changes, Ghost fires its Site changed webhook, and `extras` clears `blog.inovuslabs.org` from Cloudflare's cache. This covers publishing, editing a published post, unpublishing, scheduled posts going live, settings and theme changes. Saving a draft doesn't fire it.
  - The webhook is in Ghost Admin → Settings → Integrations → Extras, with the event Site changed (rebuild), the target URL `http://extras.internal:8080/hooks/site-changed`, and `GHOST_WEBHOOK_SECRET` as its secret. It lives in the database, so a restore brings it back.
  - Purges wait 3 seconds to group the events from one edit, and are at least 15 seconds apart. Cloudflare's Free plan allows 5 a minute, shared by the whole account.
  - If a purge fails, the service logs it and retries for about 2 minutes. After that, pages are still at most 5 minutes stale.
- **Two databases, one MySQL.** `extras` keeps its data in its own `extras` database, with a user that can open nothing else. Ghost's user can open only `ghost`, and Ghost's updates change only that one. To change `MYSQL_EXTRAS_PASSWORD`, edit `.env`, then run `./scripts/extras-db.sh` and `docker compose up -d extras`.
- **Newsletters.** Ghost sends them through Mailgun, from `blogs.inovuslabs.org`. Every other email, such as sign-in links, the welcome email and staff alerts, goes through Gmail.
  - The Mailgun settings are in `docker-compose.yml`, with the key in `.env`. Ghost ignores the ones in its admin.
  - Each newsletter's sender address, in Ghost Admin → Settings → Newsletters, must end in `@blogs.inovuslabs.org`. Without one Ghost uses the Gmail address, which Mailgun can't sign for, so the email is likely to land in spam. `@inovuslabs.org` would be rejected, because that domain's DMARC policy is strict.
  - The domain only sends: it has no MX record, so set a reply-to address that is somewhere else.
  - Mailgun's free plan allows 100 emails a day, and each recipient counts as one.
- **Push notifications.** `extras` can send browser notifications for new posts, through the browsers' own push services, which cost nothing and work over IPv6. It is off while `VAPID_PRIVATE_KEY` is empty, and with that set, a deploy stops before changing anything if `MYSQL_EXTRAS_PASSWORD` is missing; `cd extras && go run . -vapid-keys` makes a key. The key must never change: a new one silently cuts off every subscriber, and `.env` isn't backed up, so keep a copy elsewhere. Subscriptions are in the `extras` database.
- **Document links.** When a public post is first published, `extras` adds its `<link rel="site.standard.document">` to the post's code injection (Post settings → Code injection → Post header), after anything already there. The link names the record the kiosk Worker creates for the post. Its key is made from the publish time and the path, the same way in both places (`extras/standardsite` and the Worker's `standard-site.ts`), so neither has to ask the other.
  - It is off while `GHOST_ADMIN_API_KEY` is empty. The key is the Admin API key of the Extras integration in Ghost Admin, and `extras` reaches Ghost inside the stack, at `http://ghost:2368`.
  - It runs on the Extras integration's Post published webhook: target URL `http://extras.internal:8080/hooks/post-published`, with `GHOST_WEBHOOK_SECRET` as its secret. Push notifications use the same webhook.
  - A post that already has a document link is left alone, even if its slug changes later: the record keeps the key it was made with. Ghost treats the write like any edit: it saves a revision, changes the post's updated time, sends its edit webhooks (ActivityPub's too), and its Site changed webhook clears the cache.
  - For a post without a link, such as one whose webhook was missed: `docker compose exec extras /extras -document-links` lists what it would add, and `-document-links -write [slug …]` adds it, to every published post or only the slugs given.
- **Visitor analytics** come from Cloudflare Web Analytics, with Google Analytics alongside for its history. Both scripts are in Ghost Admin → Settings → Code injection → Site header, which lives in the database. The Cloudflare snippet is installed by hand there, not by Cloudflare's automatic setup, which on the Free plan covers every `inovuslabs.org` subdomain and Ghost Admin too. Ghost's own web analytics stays off: it needs Tinybird, which has no IPv6, and Ghost greys out its switch until Tinybird is set up.
- **DNS:** a wildcard `*.inovuslabs.org` record exists. If the `blog` record is ever missing, visitors get Netlify 404s. If it points anywhere but the tunnel, they get Cloudflare error 1000.
- **Capacity:** the plan's CPU is burstable, with a 10% sustained baseline. While burst credit lasts, Ghost serves about 10 uncached pages a second comfortably. Sustained, expect about 1–2. Re-measure with `loadtest/ghost.js` (k6) against a test install with `R2_PATH_PREFIX=loadtest`.
