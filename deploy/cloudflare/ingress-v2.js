// deploy/cloudflare/ingress-v2.js
// Cloudflare Email Routing Worker (v2 Ingress Protocol)
// Bounded streaming, RFC 3986 percent encoding, HMAC-SHA256 signature,
// stable delivery ID, retry signature regeneration, and a bounded encrypted spool
// (AES-256-GCM object in R2, opaque reference in a Queue) for temporary gateway failures.
//
// How a gateway answer is treated (POST /api/gateway/v2/ingress/deliver):
//   2xx                       delivered. `replayed: true` is the idempotent answer for a delivery_id
//                             the gateway already accepted, so it is a success as well.
//   400 401 404 409 413, and  terminal: the same bytes would get the same answer. The SMTP transaction
//   any other 4xx except      is rejected with a content-free machine code and nothing is spooled; the
//   408 and 429               spool consumer acks instead. A 401 means the Worker and the gateway
//                             disagree about the key or the clock, and is logged as an error.
//   408 429 5xx, network      temporary: the message is spooled and retried with backoff that honours
//   error, timeout            Retry-After, for at most MAX_SPOOL_AGE_MS (§9.5 item 3), after which only
//                             a content-free reason is logged and the spooled object is deleted.
//
// Bindings (deploy/cloudflare/README.md):
//   NEXUSMAIL_URL, NEXUSMAIL_KEY_ID, MAX_MESSAGE_BYTES  vars
//   NEXUSMAIL_INBOUND_SECRET                            secret: HMAC transport key
//   NEXUSMAIL_SPOOL_KEY                                 secret: base64 of 32 bytes, AES-256-GCM spool key
//   SPOOL_BUCKET                                        R2 bucket: encrypted spooled messages
//   INGRESS_QUEUE                                       Queue producer: spool references
//   INGRESS_DLQ_NAME                                    var, optional: the dead-letter queue's name

export const DEFAULT_MAX_BODY_BYTES = 10 * 1024 * 1024; // 10 MiB limit
export const MAX_SPOOL_AGE_MS = 5 * 60 * 1000; // 5 minutes max spool lifetime
export const CANONICAL_PATH = '/api/gateway/v2/ingress/deliver';

// One delivery attempt — response headers and the small error body — gets at most this long. Without
// a bound, a hung origin holds the SMTP transaction (direct path) or the consumer (spool path) open
// until the platform kills it, and the spool window could not be enforced.
export const FETCH_TIMEOUT_MS = 25 * 1000;

// Delay before the next attempt after n failed attempts (the direct attempt is attempt 1). Doubling
// from 5 s and capped at 60 s gives about eight attempts inside the five-minute window when the
// gateway fails fast. A Retry-After from the gateway is a floor and is never shortened.
export const SPOOL_BACKOFF_SECONDS = [5, 10, 20, 40, 60];

// How late a redelivered message may come back beyond its requested delay. A retry is scheduled only
// if it lands at least this far inside the window; otherwise the entry is expired now, rather than
// handed back to the queue only to expire on arrival.
export const SPOOL_REDELIVERY_SLACK_SECONDS = 5;

export const DEFAULT_DLQ_NAME = 'nexusmail-ingress-dlq';

// Spool object layout: [version byte][12-byte IV][AES-256-GCM ciphertext || 16-byte tag]. The object
// key is random and carries nothing about the message; the prefix lets an R2 lifecycle rule and the
// consumer's sanity check recognise spool objects.
const SPOOL_OBJECT_PREFIX = 'spool/';
const SPOOL_OBJECT_VERSION = 1;
const SPOOL_KEY_BYTES = 32;
const SPOOL_IV_BYTES = 12;
const SPOOL_TAG_BYTES = 16;
const SPOOL_AAD_LABEL = 'nexusmail-spool-v1';
// Version of the queue reference. A queue message without it — including the inline-raw messages an
// earlier version of this Worker wrote — is not something the consumer can deliver.
const SPOOL_REFERENCE_VERSION = 1;

// The gateway's error body is read only for its machine code, and only this much of it.
const ERROR_BODY_LIMIT_BYTES = 4096;
const SAFE_CODE = /^[a-z][a-z0-9_]{0,63}$/;
const SAFE_ID = /^[A-Za-z0-9-]{1,64}$/;

/**
 * RFC 3986 percent encoder.
 * Only unreserved characters ([A-Za-z0-9_.~-]) remain unencoded.
 * All other characters are %-encoded with uppercase hex digits (%HH).
 * Never uses '+' for spaces.
 */
export function rfc3986Encode(str) {
  if (typeof str !== 'string') return '';
  return encodeURIComponent(str)
    .replace(/[!'()*]/g, c => `%${c.charCodeAt(0).toString(16).toUpperCase()}`)
    .replace(/%[0-9a-f]{2}/g, match => match.toUpperCase());
}

/**
 * Lowercase hex string from ArrayBuffer or Uint8Array.
 */
export function toLowerHex(buffer) {
  const bytes = buffer instanceof Uint8Array ? buffer : new Uint8Array(buffer);
  let hex = '';
  for (let i = 0; i < bytes.length; i++) {
    hex += bytes[i].toString(16).padStart(2, '0');
  }
  return hex;
}

/**
 * URL-safe Base64 encoder without padding (RFC 4648 §5).
 */
export function toBase64Url(buffer) {
  const bytes = buffer instanceof Uint8Array ? buffer : new Uint8Array(buffer);
  let binary = '';
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  const base64 = (typeof btoa === 'function' ? btoa(binary) : Buffer.from(binary, 'binary').toString('base64'));
  return base64.replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

/**
 * Generate at least 128-bit random nonce in base64url format.
 */
export function generateNonce() {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return toBase64Url(bytes);
}

/**
 * Generate a random UUIDv4 string for delivery ID.
 */
export function generateDeliveryId() {
  if (typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  bytes[6] = (bytes[6] & 0x0f) | 0x40; // version 4
  bytes[8] = (bytes[8] & 0x3f) | 0x80; // variant RFC 4122
  const h = toLowerHex(bytes);
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20, 32)}`;
}

/**
 * Constructs the canonical string according to §9.5:
 * v2
 * POST
 * /api/gateway/v2/ingress/deliver
 * <key_id>
 * <timestamp_ms>
 * <nonce_base64url>
 * <delivery_id>
 * <envelope_from_rfc3986>
 * <envelope_to_rfc3986>
 * <raw_sha256_lower_hex>
 */
export function buildCanonicalString({
  method = 'POST',
  path = CANONICAL_PATH,
  keyId,
  timestampMs,
  nonce,
  deliveryId,
  envelopeFrom,
  envelopeTo,
  bodyHashHex,
}) {
  const lines = [
    'v2',
    method.toUpperCase(),
    path,
    String(keyId || ''),
    String(timestampMs),
    nonce,
    deliveryId,
    rfc3986Encode(envelopeFrom),
    rfc3986Encode(envelopeTo),
    bodyHashHex.toLowerCase(),
  ];
  return lines.join('\n');
}

/**
 * Computes HMAC-SHA256 signature over the canonical string.
 * Returns base64url without padding.
 */
export async function computeSignature(canonicalStr, secret) {
  const encoder = new TextEncoder();
  const key = await crypto.subtle.importKey(
    'raw',
    encoder.encode(secret),
    { name: 'HMAC', hash: 'SHA-256' },
    false,
    ['sign']
  );
  const sigBuffer = await crypto.subtle.sign('HMAC', key, encoder.encode(canonicalStr));
  return toBase64Url(sigBuffer);
}

/**
 * Safely reads a stream up to maxBytes without unbounded memory consumption.
 * Throws an Error with code 'PAYLOAD_TOO_LARGE' if stream exceeds limit.
 */
export async function readBoundedStream(stream, maxBytes = DEFAULT_MAX_BODY_BYTES) {
  if (!stream) {
    return new Uint8Array(0);
  }

  // Handle Response / ArrayBuffer inputs if passed
  if (stream instanceof Uint8Array) {
    if (stream.length > maxBytes) {
      const err = new Error(`Message size ${stream.length} bytes exceeds limit ${maxBytes}`);
      err.code = 'PAYLOAD_TOO_LARGE';
      throw err;
    }
    return stream;
  }
  if (stream instanceof ArrayBuffer) {
    if (stream.byteLength > maxBytes) {
      const err = new Error(`Message size ${stream.byteLength} bytes exceeds limit ${maxBytes}`);
      err.code = 'PAYLOAD_TOO_LARGE';
      throw err;
    }
    return new Uint8Array(stream);
  }

  const reader = stream.getReader ? stream.getReader() : null;
  if (!reader) {
    throw new Error('Invalid stream: neither Uint8Array, ArrayBuffer, nor ReadableStream');
  }

  const chunks = [];
  let totalBytes = 0;

  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value) {
        totalBytes += value.length;
        if (totalBytes > maxBytes) {
          const err = new Error(`Message stream exceeds maximum allowed size of ${maxBytes} bytes`);
          err.code = 'PAYLOAD_TOO_LARGE';
          throw err;
        }
        chunks.push(value);
      }
    }
  } finally {
    reader.releaseLock?.();
  }

  const result = new Uint8Array(totalBytes);
  let offset = 0;
  for (const chunk of chunks) {
    result.set(chunk, offset);
    offset += chunk.length;
  }
  return result;
}

/**
 * Deliver payload directly to the Go Gateway via HTTPS.
 * Every call signs afresh: a new timestamp and nonce, the same delivery ID and body hash (§9.5).
 */
export async function deliverToGateway({
  targetUrl,
  secret,
  keyId,
  deliveryId,
  envelopeFrom,
  envelopeTo,
  rawBytes,
  bodyHashHex,
  fetchFn = fetch,
  signal,
}) {
  const timestampMs = Date.now().toString();
  const nonce = generateNonce();

  const canonical = buildCanonicalString({
    method: 'POST',
    path: CANONICAL_PATH,
    keyId,
    timestampMs,
    nonce,
    deliveryId,
    envelopeFrom,
    envelopeTo,
    bodyHashHex,
  });

  const signature = await computeSignature(canonical, secret);

  const url = `${targetUrl.replace(/\/+$/, '')}${CANONICAL_PATH}`;
  const response = await fetchFn(url, {
    method: 'POST',
    headers: {
      'Content-Type': 'message/rfc822',
      'X-Nexus-Key-Id': keyId,
      'X-Nexus-Timestamp-Ms': timestampMs,
      'X-Nexus-Nonce': nonce,
      'X-Nexus-Delivery-Id': deliveryId,
      'X-Nexus-Envelope-From': rfc3986Encode(envelopeFrom),
      'X-Nexus-Envelope-To': rfc3986Encode(envelopeTo),
      'X-Nexus-Signature': `v2=${signature}`,
      // The body hash the signature already covers. Stating it lets the gateway verify this request from its
      // headers before reading the body, and a request it can verify that way is never throttled for the
      // shared egress address it arrives from — which any other caller on that address could otherwise
      // spend with unsigned requests.
      'X-Nexus-Content-SHA256': bodyHashHex,
    },
    body: rawBytes,
    // A redirect is never followed, so the signed request cannot be replayed to another host. 'manual' and not
    // 'error': the Workers runtime refuses 'error' with a TypeError before any request is sent, which made every
    // delivery fail as a network error. A 3xx comes back as a status, and classifyStatus treats it as temporary.
    redirect: 'manual',
    signal,
  });

  return response;
}

/**
 * Classifies a gateway HTTP status as 'delivered', 'terminal' or 'temporary' (table at the top).
 */
export function classifyStatus(status) {
  if (status >= 200 && status < 300) return 'delivered';
  if (status === 408 || status === 429) return 'temporary';
  if (status >= 400 && status < 500) return 'terminal';
  return 'temporary';
}

// The machine code a terminal answer is rejected and logged with. It is never the gateway's message
// text: the reject reason ends up in the external sender's bounce. 404 covers an unknown, closed and
// full mailbox alike, because the gateway answers all three the same way so a sender cannot probe how
// many messages a mailbox has left (§9.5).
const TERMINAL_REASONS = {
  400: 'invalid_request',
  401: 'ingress_auth_failed',
  404: 'unknown_recipient',
  409: 'delivery_conflict',
  413: 'message_too_large',
};

export function terminalReason(status) {
  return TERMINAL_REASONS[status] || 'ingress_rejected';
}

/**
 * Seconds from a Retry-After header value (delta-seconds or HTTP-date); null when absent or unreadable.
 */
export function parseRetryAfter(value, nowMs = Date.now()) {
  if (typeof value !== 'string' || value.trim() === '') return null;
  const trimmed = value.trim();
  if (/^\d+$/.test(trimmed)) return Number(trimmed);
  const at = Date.parse(trimmed);
  if (Number.isNaN(at)) return null;
  return Math.max(0, Math.ceil((at - nowMs) / 1000));
}

/**
 * Seconds to wait before the next attempt of a spooled delivery, or null when no further attempt fits
 * inside the spool window (§9.5 item 3: at most five minutes, measured from when the email arrived).
 *
 * attemptsMade counts the attempts that have already failed, the direct one included. The gateway's
 * Retry-After is a floor: when it reaches past the window the entry is expired instead of being retried
 * early. The backoff step alone is shortened so that the last attempt still lands inside the window.
 */
export function computeRetryDelaySeconds({ attemptsMade, retryAfterSeconds = null, createdAtMs, nowMs = Date.now() }) {
  const latest = Math.floor((createdAtMs + MAX_SPOOL_AGE_MS - nowMs) / 1000) - SPOOL_REDELIVERY_SLACK_SECONDS;
  const floor = Math.max(1, Number.isFinite(retryAfterSeconds) ? retryAfterSeconds : 0);
  if (!(latest >= floor)) return null;
  const made = Number.isInteger(attemptsMade) && attemptsMade > 0 ? attemptsMade : 1;
  const step = SPOOL_BACKOFF_SECONDS[Math.min(made, SPOOL_BACKOFF_SECONDS.length) - 1];
  return Math.min(Math.max(step, floor), latest);
}

/**
 * One signed delivery attempt, bounded by timeoutMs. It never throws: a network error or a timeout is a
 * temporary outcome. The result carries only the status, the gateway's machine code and Retry-After —
 * never the gateway's message text or the request's content.
 */
export async function attemptDelivery({ timeoutMs = FETCH_TIMEOUT_MS, ...delivery }) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), Math.max(0, timeoutMs));
  try {
    const response = await deliverToGateway({ ...delivery, signal: controller.signal });
    const kind = classifyStatus(response.status);
    if (kind === 'delivered') {
      await discardBody(response);
      return { kind, status: response.status, code: null, retryAfterSeconds: null, reason: 'delivered' };
    }
    const retryAfterSeconds = parseRetryAfter(response.headers.get('Retry-After'));
    const code = await readErrorCode(response);
    return {
      kind,
      status: response.status,
      code,
      retryAfterSeconds,
      reason: kind === 'terminal' ? terminalReason(response.status) : 'gateway_unavailable',
    };
  } catch {
    // The error itself is not kept: a fetch error can quote the URL, and why the connection failed
    // does not change what happens next.
    return temporaryOutcome(controller.signal.aborted ? 'timeout' : 'network_error');
  } finally {
    clearTimeout(timer);
  }
}

function temporaryOutcome(reason) {
  return { kind: 'temporary', status: 0, code: null, retryAfterSeconds: null, reason };
}

// Reads the gateway's `{"error":{"code":...}}` code. Bounded, and never throws: classification depends on
// the status alone, so an unreadable body only costs the code in the log.
async function readErrorCode(response) {
  try {
    const bytes = await readBoundedStream(response.body, ERROR_BODY_LIMIT_BYTES);
    const code = JSON.parse(new TextDecoder().decode(bytes))?.error?.code;
    return typeof code === 'string' && SAFE_CODE.test(code) ? code : null;
  } catch {
    await discardBody(response);
    return null;
  }
}

// An unread response body keeps its connection open; the Workers runtime caps simultaneous open
// connections, so a body that is not needed is cancelled.
async function discardBody(response) {
  try {
    await response.body?.cancel();
  } catch {
    // Already consumed or released.
  }
}

// A 401, or the gateway refusing this Worker's egress after repeated signature failures, means the
// Worker and the gateway disagree about the key or the clock. Every delivery fails until a human fixes
// it, so these are logged as errors that alerting can key on.
function isAuthFault(outcome) {
  return outcome.status === 401 || outcome.code === 'signature_failures_exceeded';
}

function outcomeFields(outcome) {
  return { status: outcome.status, code: outcome.code, reason: outcome.reason };
}

/**
 * Content-free structured log line. Callers pass only delivery IDs, statuses, machine codes, ages and
 * counters — never addresses, subjects, bodies or the gateway's message text (§16).
 */
function logEvent(level, event, fields = {}) {
  const line = JSON.stringify({ event, ...fields });
  if (level === 'error') console.error(line);
  else if (level === 'warn') console.warn(line);
  else console.log(line);
}

function readDeliveryConfig(env) {
  const secret = env.NEXUSMAIL_INBOUND_SECRET;
  const targetUrl = env.NEXUSMAIL_URL;
  if (!secret) {
    throw new Error('NEXUSMAIL_INBOUND_SECRET is required');
  }
  if (!targetUrl) {
    throw new Error('NEXUSMAIL_URL is required');
  }
  return { secret, targetUrl, keyId: env.NEXUSMAIL_KEY_ID || 'default', fetchFn: env.fetch || fetch };
}

function rejectMessage(message, reason) {
  if (typeof message.setReject === 'function') {
    message.setReject(reason);
  }
}

function positiveInt(value, fallback) {
  return Number.isInteger(value) && value > 0 ? value : fallback;
}

function safeId(value) {
  return typeof value === 'string' && SAFE_ID.test(value) ? value : null;
}

function decodeBase64(value) {
  const binary = atob(String(value).trim().replace(/-/g, '+').replace(/_/g, '/'));
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    bytes[i] = binary.charCodeAt(i);
  }
  return bytes;
}

/**
 * Imports NEXUSMAIL_SPOOL_KEY (base64 of exactly 32 bytes) as an AES-256-GCM key.
 * The value is never echoed in the error: it is the key.
 */
export async function importSpoolKey(encoded) {
  let bytes = null;
  try {
    bytes = decodeBase64(encoded);
  } catch {
    bytes = null;
  }
  if (!bytes || bytes.length !== SPOOL_KEY_BYTES) {
    throw new Error('NEXUSMAIL_SPOOL_KEY must be base64 of exactly 32 bytes');
  }
  return crypto.subtle.importKey('raw', bytes, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
}

// Additional data binds a spool object to the delivery it was written for. A reference whose delivery
// ID or envelope was changed — to point someone else's message at another mailbox, say — no longer
// authenticates, so the consumer cannot be made to deliver it there.
function spoolAdditionalData({ deliveryId, envelopeFrom, envelopeTo }) {
  return new TextEncoder().encode(
    [SPOOL_AAD_LABEL, String(deliveryId), rfc3986Encode(envelopeFrom), rfc3986Encode(envelopeTo)].join('\n'),
  );
}

/**
 * Encrypts raw MIME for the spool: [version][random 12-byte IV][AES-256-GCM ciphertext || tag].
 */
export async function encryptSpoolObject(key, rawBytes, binding) {
  const iv = crypto.getRandomValues(new Uint8Array(SPOOL_IV_BYTES));
  const sealed = new Uint8Array(
    await crypto.subtle.encrypt({ name: 'AES-GCM', iv, additionalData: spoolAdditionalData(binding) }, key, rawBytes),
  );
  const object = new Uint8Array(1 + SPOOL_IV_BYTES + sealed.length);
  object[0] = SPOOL_OBJECT_VERSION;
  object.set(iv, 1);
  object.set(sealed, 1 + SPOOL_IV_BYTES);
  return object;
}

/**
 * Decrypts a spool object written by encryptSpoolObject. Throws when the layout is unknown or the
 * ciphertext, the key or the bound delivery do not authenticate.
 */
export async function decryptSpoolObject(key, objectBytes, binding) {
  const bytes = objectBytes instanceof Uint8Array ? objectBytes : new Uint8Array(objectBytes);
  if (bytes.length < 1 + SPOOL_IV_BYTES + SPOOL_TAG_BYTES || bytes[0] !== SPOOL_OBJECT_VERSION) {
    throw new Error('spool object layout not recognised');
  }
  const iv = bytes.subarray(1, 1 + SPOOL_IV_BYTES);
  const sealed = bytes.subarray(1 + SPOOL_IV_BYTES);
  const plain = await crypto.subtle.decrypt(
    { name: 'AES-GCM', iv, additionalData: spoolAdditionalData(binding) },
    key,
    sealed,
  );
  return new Uint8Array(plain);
}

function missingSpoolBindings(env) {
  const missing = [];
  if (!env.SPOOL_BUCKET || typeof env.SPOOL_BUCKET.put !== 'function') missing.push('SPOOL_BUCKET');
  if (!env.INGRESS_QUEUE || typeof env.INGRESS_QUEUE.send !== 'function') missing.push('INGRESS_QUEUE');
  if (!env.NEXUSMAIL_SPOOL_KEY) missing.push('NEXUSMAIL_SPOOL_KEY');
  return missing;
}

async function deleteSpoolObject(env, objectKey) {
  if (!env.SPOOL_BUCKET || typeof env.SPOOL_BUCKET.delete !== 'function') return false;
  try {
    await env.SPOOL_BUCKET.delete(objectKey);
    return true;
  } catch {
    return false;
  }
}

/**
 * Holds a temporarily undeliverable message for the queue consumer: the raw MIME is encrypted into a
 * random R2 key, and the queue gets only an opaque reference (§9.5 item 4). Throws — a temporary failure
 * from Email Routing's point of view — when there is no spool to hold the message, or no attempt would
 * fit in the window. What Email Routing does with a thrown email handler is not verified (§9.5 item 6).
 */
async function spoolDelivery(env, { rawBytes, deliveryId, envelopeFrom, envelopeTo, createdAtMs, outcome }) {
  const unavailable = (cause, extra = {}) =>
    logEvent('error', 'ingress_spool_unavailable', { delivery_id: deliveryId, ...outcomeFields(outcome), cause, ...extra });

  const missing = missingSpoolBindings(env);
  if (missing.length > 0) {
    unavailable('missing_bindings', { missing });
    throw new Error(`ingress delivery ${deliveryId} failed temporarily and no spool is bound (missing ${missing.join(', ')})`);
  }

  const delaySeconds = computeRetryDelaySeconds({
    attemptsMade: 1,
    retryAfterSeconds: outcome.retryAfterSeconds,
    createdAtMs,
  });
  if (delaySeconds === null) {
    unavailable('window_exceeded');
    throw new Error(`ingress delivery ${deliveryId} failed temporarily and cannot be retried inside the spool window`);
  }

  let key;
  try {
    key = await importSpoolKey(env.NEXUSMAIL_SPOOL_KEY);
  } catch (err) {
    unavailable('invalid_spool_key');
    throw err;
  }
  const objectKey = SPOOL_OBJECT_PREFIX + toBase64Url(crypto.getRandomValues(new Uint8Array(32)));
  const sealed = await encryptSpoolObject(key, rawBytes, { deliveryId, envelopeFrom, envelopeTo });
  try {
    await env.SPOOL_BUCKET.put(objectKey, sealed);
  } catch {
    logEvent('error', 'ingress_spool_failed', { delivery_id: deliveryId, step: 'r2_put' });
    throw new Error(`ingress delivery ${deliveryId} failed temporarily and could not be spooled`);
  }

  // Envelope and delivery ID are needed to sign the redelivery; the message itself stays in R2.
  const reference = {
    version: 'v2',
    spool: SPOOL_REFERENCE_VERSION,
    objectKey,
    deliveryId,
    envelopeFrom,
    envelopeTo,
    createdAtMs,
    attempts: 1,
  };
  try {
    await env.INGRESS_QUEUE.send(reference, { contentType: 'json', delaySeconds });
  } catch {
    // Without a reference nothing would ever read or delete the object.
    await deleteSpoolObject(env, objectKey);
    logEvent('error', 'ingress_spool_failed', { delivery_id: deliveryId, step: 'queue_send' });
    throw new Error(`ingress delivery ${deliveryId} failed temporarily and could not be spooled`);
  }

  logEvent(isAuthFault(outcome) ? 'error' : 'warn', 'ingress_spooled', {
    delivery_id: deliveryId,
    ...outcomeFields(outcome),
    delay_seconds: delaySeconds,
  });
}

/**
 * Main email handler for Cloudflare Email Routing worker.
 */
export async function handleEmail(message, env, ctx = {}) {
  // The spool window is measured from arrival, so the direct attempt's own time counts against it.
  const receivedAtMs = Date.now();
  const maxBytes = Number(env.MAX_MESSAGE_BYTES) || DEFAULT_MAX_BODY_BYTES;
  const config = readDeliveryConfig(env);

  // 1. Read raw stream boundedly
  let rawBytes;
  try {
    const rawStream = message.raw instanceof ReadableStream ? message.raw : new Response(message.raw).body;
    rawBytes = await readBoundedStream(rawStream, maxBytes);
  } catch (err) {
    if (err.code === 'PAYLOAD_TOO_LARGE') {
      logEvent('warn', 'ingress_rejected', { delivery_id: null, status: null, code: null, reason: 'message_too_large' });
      rejectMessage(message, 'message_too_large');
      return { status: 'rejected', reason: 'message_too_large' };
    }
    throw err;
  }

  // 2. Hash body
  const bodyHashBuffer = await crypto.subtle.digest('SHA-256', rawBytes);
  const bodyHashHex = toLowerHex(bodyHashBuffer);

  // 3. Stable delivery ID: every later attempt, the spooled ones included, reuses it with a fresh nonce
  // and timestamp, so the gateway answers a repeat from its receipt instead of storing it twice.
  const deliveryId = generateDeliveryId();
  const envelopeFrom = message.from;
  const envelopeTo = message.to;

  // 4. Direct attempt
  const outcome = await attemptDelivery({
    ...config,
    deliveryId,
    envelopeFrom,
    envelopeTo,
    rawBytes,
    bodyHashHex,
  });

  if (outcome.kind === 'delivered') {
    return { status: 'delivered', deliveryId };
  }

  if (outcome.kind === 'terminal') {
    // Rejecting while the sender is still connected is what makes the failure visible to them as a
    // bounce. Spooling a terminal answer would accept the message with 250 and then lose it.
    const level = isAuthFault(outcome) ? 'error' : outcome.status === 404 ? 'log' : 'warn';
    logEvent(level, 'ingress_rejected', { delivery_id: deliveryId, ...outcomeFields(outcome) });
    rejectMessage(message, outcome.reason);
    return { status: 'rejected', reason: outcome.reason, deliveryId };
  }

  // 5. Temporary failure: spool, or throw when there is no spool to hold the message.
  await spoolDelivery(env, { rawBytes, deliveryId, envelopeFrom, envelopeTo, createdAtMs: receivedAtMs, outcome });
  return { status: 'spooled', deliveryId };
}

function isSpoolReference(item) {
  return (
    Boolean(item) &&
    item.version === 'v2' &&
    item.spool === SPOOL_REFERENCE_VERSION &&
    typeof item.objectKey === 'string' &&
    item.objectKey.startsWith(SPOOL_OBJECT_PREFIX) &&
    safeId(item.deliveryId) !== null &&
    Number.isFinite(item.createdAtMs)
  );
}

// Finishes a spool entry: log, delete its object, ack. When the delete fails the message is handed back
// instead, so the cleanup is retried rather than the ciphertext left to the bucket's lifecycle rule; a
// redelivery that reaches the gateway again is answered from its receipt for the same delivery ID.
async function settle(msg, env, item, level, event, fields) {
  logEvent(level, event, fields);
  if (await deleteSpoolObject(env, item.objectKey)) {
    msg.ack();
    return;
  }
  logEvent('error', 'spool_cleanup_failed', { delivery_id: item.deliveryId });
  msg.retry({ delaySeconds: SPOOL_BACKOFF_SECONDS[0] });
}

async function redeliver(env, config, item, deadlineMs) {
  if (!config || !env.SPOOL_BUCKET || !env.NEXUSMAIL_SPOOL_KEY) {
    return temporaryOutcome('worker_misconfigured');
  }
  let key;
  try {
    key = await importSpoolKey(env.NEXUSMAIL_SPOOL_KEY);
  } catch {
    return temporaryOutcome('worker_misconfigured');
  }

  const object = await env.SPOOL_BUCKET.get(item.objectKey);
  if (!object) {
    return { kind: 'missing' };
  }
  const sealed = await object.arrayBuffer();

  let rawBytes;
  try {
    rawBytes = await decryptSpoolObject(key, sealed, item);
  } catch {
    // The object does not authenticate: it was altered, or NEXUSMAIL_SPOOL_KEY changed while it was
    // spooled. Retrying the same bytes with the same key cannot fix either.
    return { kind: 'terminal', status: 0, code: null, retryAfterSeconds: null, reason: 'spool_decrypt_failed' };
  }

  // The signature covers the plaintext's SHA-256, exactly as on the direct attempt.
  const bodyHashHex = toLowerHex(await crypto.subtle.digest('SHA-256', rawBytes));
  return attemptDelivery({
    ...config,
    deliveryId: item.deliveryId,
    envelopeFrom: item.envelopeFrom,
    envelopeTo: item.envelopeTo,
    rawBytes,
    bodyHashHex,
    // The last attempt is cut off at the deadline rather than holding the message past it.
    timeoutMs: Math.min(FETCH_TIMEOUT_MS, deadlineMs - Date.now()),
  });
}

async function processSpooled(msg, env, config) {
  const item = msg.body;
  if (!isSpoolReference(item)) {
    // Not a reference this Worker wrote — including the inline-raw messages of an earlier version.
    // Nothing in it can be delivered or cleaned up, so it is acknowledged rather than retried.
    logEvent('warn', 'spool_message_unrecognised', { attempts: positiveInt(msg.attempts, 1) });
    msg.ack();
    return;
  }

  // The reference records the attempts made before it was spooled; the queue counts its own deliveries.
  const attempts = positiveInt(item.attempts, 1) + positiveInt(msg.attempts, 1);
  const deadlineMs = item.createdAtMs + MAX_SPOOL_AGE_MS;
  const fields = () => ({ delivery_id: item.deliveryId, age_ms: Date.now() - item.createdAtMs, attempts });

  if (Date.now() >= deadlineMs) {
    // Redelivered after its window (for example after a consumer crash): no attempt is made, and the
    // previous attempt's status is not known to this delivery.
    await settle(msg, env, item, 'warn', 'spool_expired', { ...fields(), attempts: attempts - 1, last_status: null });
    return;
  }

  let outcome;
  try {
    outcome = await redeliver(env, config, item, deadlineMs);
  } catch {
    outcome = temporaryOutcome('spool_read_failed');
  }

  if (outcome.kind === 'missing') {
    // Delivered and cleaned up by an earlier delivery of this message whose ack did not land.
    logEvent('warn', 'spool_object_missing', fields());
    msg.ack();
    return;
  }
  if (outcome.kind === 'delivered') {
    await settle(msg, env, item, 'log', 'spool_delivered', { ...fields(), status: outcome.status });
    return;
  }
  if (outcome.kind === 'terminal') {
    // The SMTP transaction already ended with 250, so there is no sender to reject; the reason is logged.
    const level = isAuthFault(outcome) || outcome.reason === 'spool_decrypt_failed' ? 'error' : 'warn';
    await settle(msg, env, item, level, 'spool_rejected', { ...fields(), ...outcomeFields(outcome) });
    return;
  }

  const delaySeconds = computeRetryDelaySeconds({
    attemptsMade: attempts,
    retryAfterSeconds: outcome.retryAfterSeconds,
    createdAtMs: item.createdAtMs,
  });
  if (delaySeconds === null) {
    await settle(msg, env, item, 'warn', 'spool_expired', {
      ...fields(),
      last_status: outcome.status,
      last_code: outcome.code,
      last_reason: outcome.reason,
    });
    return;
  }
  logEvent(isAuthFault(outcome) ? 'error' : 'warn', 'spool_retry', {
    ...fields(),
    ...outcomeFields(outcome),
    delay_seconds: delaySeconds,
  });
  msg.retry({ delaySeconds });
}

async function handleSpool(batch, env) {
  let config = null;
  try {
    config = readDeliveryConfig(env);
  } catch {
    const missing = ['NEXUSMAIL_INBOUND_SECRET', 'NEXUSMAIL_URL'].filter(name => !env[name]);
    logEvent('error', 'worker_misconfigured', { missing });
  }
  // One message at a time, so at most one decrypted copy of up to MAX_MESSAGE_BYTES is held per
  // invocation. The consumer is configured with max_batch_size 1, so a hung attempt holds up no other
  // message's batch.
  for (const msg of batch.messages) {
    await processSpooled(msg, env, config);
  }
}

// A message lands here after max_retries on the spool queue — normally only when the consumer itself
// kept failing. Its window is effectively over: the reference is logged without content, the object
// deleted, and the message acked. A message that is not a reference (an earlier Worker's inline-raw
// message) is acked too, which is what removes its plaintext from the queue.
async function handleDeadLetters(batch, env) {
  for (const msg of batch.messages) {
    const item = msg.body;
    const reference = isSpoolReference(item);
    logEvent('error', 'spool_dead_lettered', {
      delivery_id: safeId(item?.deliveryId),
      age_ms: reference ? Date.now() - item.createdAtMs : null,
      attempts: positiveInt(msg.attempts, 1),
      reference,
    });
    if (reference && !(await deleteSpoolObject(env, item.objectKey))) {
      logEvent('error', 'spool_cleanup_failed', { delivery_id: item.deliveryId });
      msg.retry();
      continue;
    }
    msg.ack();
  }
}

/**
 * Queue handler. The spool queue and its dead-letter queue are both consumed by this Worker and told
 * apart by name. Anything that is not the dead-letter queue is treated as the spool, so a renamed queue
 * fails towards delivering rather than towards discarding.
 */
export async function handleQueue(batch, env, ctx = {}) {
  if (batch.queue === (env.INGRESS_DLQ_NAME || DEFAULT_DLQ_NAME)) {
    return handleDeadLetters(batch, env);
  }
  return handleSpool(batch, env);
}

export default {
  async email(message, env, ctx) {
    return handleEmail(message, env, ctx);
  },
  async queue(batch, env, ctx) {
    return handleQueue(batch, env, ctx);
  },
  // This Worker serves Email Routing and its own queues only. Any HTTP request gets a bare 404, so a
  // probe learns nothing: not the gateway origin, not which bindings are configured.
  async fetch() {
    return new Response(null, { status: 404 });
  },
};
