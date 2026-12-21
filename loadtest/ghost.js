// k6 run loadtest/ghost.js   (env vars: see docs/STRESS-TEST.md)
import http from 'k6/http';
import { check, fail } from 'k6';
import { Counter } from 'k6/metrics';
import encoding from 'k6/encoding';
import exec from 'k6/execution';

const BASE_URL = (__ENV.BASE_URL || 'https://ghost-test.inovuslabs.org').replace(/\/$/, '');
const ORIGIN_HOST = __ENV.ORIGIN_HOST || '';
const ADMIN_API_KEY = __ENV.ADMIN_API_KEY || '';
const CONTENT_API_KEY = __ENV.CONTENT_API_KEY || '';
const STEPS = (__ENV.STEPS || '5,10,20,30,45').split(',').map(Number);
const STEP_SECONDS = Number(__ENV.STEP_SECONDS || 60);
const RAMP_SECONDS = 10;
const WRITE_RPS = Number(__ENV.WRITE_RPS || 0.5);
const UPLOAD_EVERY_S = Number(__ENV.UPLOAD_EVERY_S || 10);
const SEED_POSTS = Number(__ENV.SEED_POSTS || 150);
const P95_MS = Number(__ENV.P95_MS || 1000);
const THEME = __ENV.THEME || 'ruby';
const EXPECT_UPLOAD_PREFIX = __ENV.EXPECT_UPLOAD_PREFIX || '';
const IMAGE = __ENV.IMAGE_FILE ? open(__ENV.IMAGE_FILE, 'b') : null;
const MEDIA = __ENV.MEDIA_FILE ? open(__ENV.MEDIA_FILE, 'b') : null;

if (!ADMIN_API_KEY.includes(':')) throw new Error('ADMIN_API_KEY (id:secret) is required');

const TOTAL_SECONDS = STEPS.length * (RAMP_SECONDS + STEP_SECONDS);
const TOPICS = ['engineering', 'design', 'community', 'events', 'tutorials'];
const cfBlocked = new Counter('cf_blocked');

function buildThresholds() {
  const t = {
    cf_blocked: [{ threshold: 'count<1', abortOnFail: true }],
    'http_req_failed{scenario:reads}': [{ threshold: 'rate<0.25', abortOnFail: true, delayAbortEval: '30s' }],
    'http_req_duration{scenario:writes}': ['p(95)<3000'],
    'http_req_failed{scenario:writes}': ['rate<0.01'],
  };
  for (const rps of STEPS) {
    t[`http_req_duration{scenario:reads,step:${rps}rps}`] = [`p(95)<${P95_MS}`];
    t[`http_req_failed{scenario:reads,step:${rps}rps}`] = ['rate<0.01'];
  }
  if (IMAGE) t['http_req_duration{scenario:uploads}'] = ['p(95)<5000'];
  return t;
}

const scenarios = {
  reads: {
    executor: 'ramping-arrival-rate',
    exec: 'reader',
    startRate: 1,
    timeUnit: '1s',
    preAllocatedVUs: 20,
    maxVUs: 300,
    stages: STEPS.flatMap((rps) => [
      { target: rps, duration: `${RAMP_SECONDS}s` },
      { target: rps, duration: `${STEP_SECONDS}s` },
    ]),
  },
};
if (WRITE_RPS > 0) {
  scenarios.writes = {
    executor: 'constant-arrival-rate',
    exec: 'editor',
    rate: 1,
    timeUnit: `${Math.round(1000 / WRITE_RPS)}ms`,
    duration: `${TOTAL_SECONDS}s`,
    preAllocatedVUs: 2,
    maxVUs: 20,
  };
}
if (IMAGE) {
  scenarios.uploads = {
    executor: 'constant-arrival-rate',
    exec: 'uploader',
    rate: 1,
    timeUnit: `${UPLOAD_EVERY_S}s`,
    duration: `${TOTAL_SECONDS}s`,
    preAllocatedVUs: 1,
    maxVUs: 5,
  };
}

export const options = {
  setupTimeout: '10m',
  scenarios,
  thresholds: buildThresholds(),
  summaryTrendStats: ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

function currentStep() {
  let startTime;
  try {
    startTime = exec.scenario.startTime;
  } catch (e) {
    return 'setup';
  }
  const elapsed = (Date.now() - startTime) / 1000;
  const i = Math.floor(elapsed / (RAMP_SECONDS + STEP_SECONDS));
  if (i >= STEPS.length) return 'tail';
  return elapsed - i * (RAMP_SECONDS + STEP_SECONDS) < RAMP_SECONDS ? 'ramp' : `${STEPS[i]}rps`;
}

function baseHeaders(extra = {}) {
  const h = { 'User-Agent': 'inovus-blogs-loadtest/k6', ...extra };
  if (ORIGIN_HOST) {
    h.Host = ORIGIN_HOST;
    h['X-Forwarded-Proto'] = 'https';
  }
  return h;
}

function blockedByCloudflare(res) {
  const mitigated = res.headers['Cf-Mitigated'];
  const cfError = (res.status === 403 || res.status === 429) && (res.headers['Server'] || '').toLowerCase() === 'cloudflare';
  if (mitigated || cfError) {
    cfBlocked.add(1);
    return true;
  }
  return false;
}

const [KEY_ID, KEY_SECRET] = ADMIN_API_KEY.split(':').slice(-2);
if (!/^[0-9a-f]{64}$/.test(KEY_SECRET)) throw new Error('ADMIN_API_KEY must look like <24-char id>:<64-char hex secret>');
const SECRET_BYTES = new Uint8Array(KEY_SECRET.match(/../g).map((h) => parseInt(h, 16)));
let hmacKey = null;
let token = null;
let tokenExp = 0;

async function adminToken() {
  const now = Math.floor(Date.now() / 1000);
  if (token && now < tokenExp - 30) return token;
  if (!hmacKey) {
    hmacKey = await crypto.subtle.importKey('raw', SECRET_BYTES, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']);
  }
  const header = encoding.b64encode(JSON.stringify({ alg: 'HS256', typ: 'JWT', kid: KEY_ID }), 'rawurl');
  const payload = encoding.b64encode(JSON.stringify({ iat: now, exp: now + 300, aud: '/admin/' }), 'rawurl');
  const data = `${header}.${payload}`;
  const sig = await crypto.subtle.sign('HMAC', hmacKey, Uint8Array.from(data, (c) => c.charCodeAt(0)));
  token = `${data}.${encoding.b64encode(sig, 'rawurl')}`;
  tokenExp = now + 300;
  return token;
}

async function admin(method, path, body, name, extraParams = {}) {
  const params = {
    headers: baseHeaders({
      Authorization: `Ghost ${await adminToken()}`,
      'Accept-Version': 'v6.0',
      ...(body && typeof body === 'string' ? { 'Content-Type': 'application/json' } : {}),
    }),
    tags: { name, step: currentStep() },
    redirects: 0,
    ...extraParams,
  };
  const res = http.request(method, `${BASE_URL}/ghost/api/admin${path}`, body || null, params);
  blockedByCloudflare(res);
  return res;
}

function lorem(words) {
  const vocab = 'ghost inovus labs community build ship learn design code team event workshop open source mentor student project campus idea product cloud data web mobile ai research write share'.split(' ');
  let out = [];
  for (let i = 0; i < words; i++) out.push(vocab[(i * 7 + Math.floor(Math.random() * vocab.length)) % vocab.length]);
  return out.join(' ');
}

function articleHtml() {
  let html = '';
  for (let s = 0; s < 6; s++) {
    html += `<h2>${lorem(5)}</h2>`;
    for (let p = 0; p < 3; p++) html += `<p>${lorem(70)}</p>`;
    if (s === 2) html += `<ul><li>${lorem(8)}</li><li>${lorem(8)}</li><li>${lorem(8)}</li></ul>`;
    if (s === 4) html += `<pre><code>const x = ${Math.random()};\nconsole.log(x);</code></pre>`;
  }
  return html;
}

function postBody(fields) {
  return JSON.stringify({ posts: [fields] });
}

function verifyUpload(res, label) {
  const url = res.status === 201 ? (res.json('images.0.url') || res.json('media.0.url')) : null;
  const ok = check(res, {
    [`${label} upload 201`]: (r) => r.status === 201,
    [`${label} url prefix`]: () => !!url && (!EXPECT_UPLOAD_PREFIX || url.startsWith(EXPECT_UPLOAD_PREFIX)),
  });
  if (ok) {
    const get = http.get(url, { tags: { name: `${label}_public_get` } });
    check(get, { [`${label} public url 200`]: (r) => r.status === 200 });
  } else {
    console.error(`${label} upload failed: ${res.status} ${String(res.body).slice(0, 300)}`);
  }
  return url;
}

export async function setup() {
  const site = http.get(`${BASE_URL}/ghost/api/admin/site/`, { headers: baseHeaders({ 'Accept-Version': 'v6.0' }), redirects: 0 });
  if (blockedByCloudflare(site)) fail('Cloudflare is challenging k6: add a WAF skip rule for your IP on the test hostname');
  if (site.status !== 200) fail(`site check failed: ${site.status} (Ghost url/Host/X-Forwarded-Proto mismatch gives 301)`);
  console.log(`target: ${BASE_URL}  ghost ${site.json('site.version')}  url ${site.json('site.url')}`);

  const theme = await admin('PUT', `/themes/${THEME}/activate/`, null, 'setup');
  if (theme.status !== 200) console.warn(`could not activate theme ${THEME}: ${theme.status}`);

  const existing = await admin('GET', '/posts/?filter=tag:loadtest&limit=1&fields=id', null, 'setup');
  if (existing.status !== 200) fail(`admin API auth failed: ${existing.status} ${String(existing.body).slice(0, 200)}`);
  const have = existing.json('meta.pagination.total');
  const missing = Math.max(0, SEED_POSTS - have);
  console.log(`seeding ${missing} posts (${have} already present)`);
  for (let i = 0; i < missing; i++) {
    const res = await admin('POST', '/posts/?source=html', postBody({
      title: `Loadtest ${have + i + 1}: ${lorem(6)}`,
      html: articleHtml(),
      status: 'published',
      tags: [{ name: 'loadtest' }, { name: TOPICS[i % TOPICS.length] }],
    }), 'setup');
    if (res.status !== 201) fail(`seed post failed: ${res.status} ${String(res.body).slice(0, 200)}`);
  }

  const list = await admin('GET', '/posts/?filter=tag:loadtest%2Bstatus:published&limit=all&fields=slug', null, 'setup');
  const slugs = list.json('posts').map((p) => p.slug);
  const users = await admin('GET', '/users/?limit=1&fields=slug', null, 'setup');
  const authorSlug = users.json('users.0.slug');

  if (IMAGE) verifyUpload(await uploadImage('setup'), 'image');
  if (MEDIA) {
    const res = await admin('POST', '/media/upload/', { file: http.file(MEDIA, 'loadtest.mp4', 'video/mp4') }, 'setup');
    verifyUpload(res, 'media');
  }

  return { slugs, authorSlug, pages: Math.max(2, Math.floor(slugs.length / 12)) };
}

function pick(arr) {
  return arr[Math.floor(Math.random() * arr.length)];
}

function bust(path) {
  return `${path}${path.includes('?') ? '&' : '?'}cb=${Math.floor(Math.random() * 1e9)}`;
}

export function reader(data) {
  const r = Math.random();
  let path;
  let name;
  if (r < 0.45) [path, name] = [`/${pick(data.slugs)}/`, 'post'];
  else if (r < 0.6) [path, name] = ['/', 'home'];
  else if (r < 0.7) [path, name] = [`/page/${2 + Math.floor(Math.random() * (data.pages - 1))}/`, 'home_page_n'];
  else if (r < 0.8) [path, name] = [`/tag/${pick(TOPICS)}/`, 'tag'];
  else if (r < 0.85) [path, name] = [`/author/${data.authorSlug}/`, 'author'];
  else if (r < 0.9) [path, name] = ['/rss/', 'rss'];
  else if (r < 0.93) [path, name] = ['/sitemap-posts.xml', 'sitemap'];
  else if (CONTENT_API_KEY) [path, name] = [`/ghost/api/content/posts/?key=${CONTENT_API_KEY}&limit=15&include=tags,authors&page=${1 + Math.floor(Math.random() * data.pages)}`, 'content_api'];
  else [path, name] = [`/${pick(data.slugs)}/`, 'post'];

  const res = http.get(`${BASE_URL}${bust(path)}`, { headers: baseHeaders(), tags: { name, step: currentStep() }, redirects: 0 });
  if (blockedByCloudflare(res)) return;
  check(res, { 'read 200': (x) => x.status === 200 });
}

export async function editor() {
  const title = `Loadtest edit ${exec.vu.idInTest}-${exec.scenario.iterationInTest}: ${lorem(5)}`;
  const created = await admin('POST', '/posts/?source=html', postBody({
    title,
    html: articleHtml(),
    status: 'draft',
    tags: [{ name: 'loadtest' }, { name: pick(TOPICS) }],
  }), 'admin_create');
  if (!check(created, { 'create 201': (r) => r.status === 201 })) return;
  let post = created.json('posts.0');

  for (let i = 1; i <= 2; i++) {
    const upd = await admin('PUT', `/posts/${post.id}/?source=html`, postBody({
      title: `${title} (rev ${i})`,
      html: articleHtml(),
      updated_at: post.updated_at,
    }), 'admin_update');
    if (!check(upd, { 'update 200': (r) => r.status === 200 })) return;
    post = upd.json('posts.0');
  }

  const pub = await admin('PUT', `/posts/${post.id}/`, postBody({ status: 'published', updated_at: post.updated_at }), 'admin_publish');
  if (!check(pub, { 'publish 200': (r) => r.status === 200 })) return;

  const page = http.get(`${BASE_URL}/${pub.json('posts.0.slug')}/`, { headers: baseHeaders(), tags: { name: 'read_after_publish', step: currentStep() }, redirects: 0 });
  check(page, { 'published post renders': (r) => r.status === 200 });
}

async function uploadImage(name) {
  return admin('POST', '/images/upload/', { file: http.file(IMAGE, 'loadtest.jpg', 'image/jpeg'), purpose: 'image' }, name);
}

export async function uploader() {
  verifyUpload(await uploadImage('admin_image_upload'), 'image');
}
