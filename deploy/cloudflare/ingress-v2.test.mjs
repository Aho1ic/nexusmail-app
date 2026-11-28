// deploy/cloudflare/ingress-v2.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import worker, {
  rfc3986Encode,
  toLowerHex,
  toBase64Url,
  generateNonce,
  generateDeliveryId,
  buildCanonicalString,
  computeSignature,
  readBoundedStream,
  deliverToGateway,
  handleEmail,
  handleQueue,
  attemptDelivery,
  classifyStatus,
  parseRetryAfter,
  computeRetryDelaySeconds,
  importSpoolKey,
  encryptSpoolObject,
  decryptSpoolObject,
  DEFAULT_MAX_BODY_BYTES,
  MAX_SPOOL_AGE_MS,
  CANONICAL_PATH,
  FETCH_TIMEOUT_MS,
  SPOOL_BACKOFF_SECONDS,
  DEFAULT_DLQ_NAME,
} from './ingress-v2.js';

// --- Test doubles ------------------------------------------------------------

// An obviously fake spool key: base64 of 32 bytes of 0x07.
const TEST_SPOOL_KEY = Buffer.alloc(32, 7).toString('base64');
const TEST_SECRET = 'test-secret-key-32-chars-long-123';
const TEST_RAW = 'Subject: Spooled\r\nFrom: someone@sender.example\r\n\r\nYour code is 424242\r\n';

// In-memory R2 bucket with the subset of the binding the Worker uses.
function memoryBucket() {
  const objects = new Map();
  const calls = { put: [], get: [], delete: [] };
  return {
    objects,
    calls,
    async put(key, value) {
      calls.put.push(key);
      objects.set(key, new Uint8Array(value).slice());
      return { key };
    },
    async get(key) {
      calls.get.push(key);
      const bytes = objects.get(key);
      if (!bytes) return null;
      return { key, size: bytes.length, arrayBuffer: async () => bytes.slice().buffer };
    },
    async delete(key) {
      calls.delete.push(key);
      objects.delete(key);
    },
  };
}

// In-memory Queue producer. Bodies are round-tripped through JSON, as the reference must survive the
// queue's serialisation unchanged.
function memoryQueue() {
  const sent = [];
  return {
    sent,
    async send(body, options = {}) {
      sent.push({ body: JSON.parse(JSON.stringify(body)), options });
    },
  };
}

// A delivered Queue message: records ack/retry calls in order.
function queueMessage(body, attempts = 1) {
  const calls = [];
  return {
    body,
    attempts,
    calls,
    ack() {
      calls.push({ op: 'ack' });
    },
    retry(options) {
      calls.push({ op: 'retry', options });
    },
  };
}

function emailMessage(raw = TEST_RAW) {
  const rejects = [];
  return {
    from: 'sender@example.com',
    to: 'box@temp.example',
    raw: new TextEncoder().encode(raw).buffer,
    rejects,
    setReject(reason) {
      rejects.push(reason);
    },
  };
}

function spoolEnv(overrides = {}) {
  return {
    NEXUSMAIL_URL: 'https://gateway.example.com',
    NEXUSMAIL_INBOUND_SECRET: TEST_SECRET,
    NEXUSMAIL_KEY_ID: 'cf-ingress-01',
    NEXUSMAIL_SPOOL_KEY: TEST_SPOOL_KEY,
    SPOOL_BUCKET: memoryBucket(),
    INGRESS_QUEUE: memoryQueue(),
    ...overrides,
  };
}

// The gateway's uniform error envelope. Its message text must never reach a log or a reject reason.
function gatewayError(status, code, headers = {}) {
  return new Response(
    JSON.stringify({ error: { code, message: 'gateway detail that must not be logged', request_id: 'r1' } }),
    { status, headers: { 'Content-Type': 'application/json', ...headers } },
  );
}

// Runs fn with console output captured, so tests can both silence and inspect the Worker's log lines.
async function captureConsole(fn) {
  const lines = [];
  const saved = { log: console.log, warn: console.warn, error: console.error };
  for (const level of ['log', 'warn', 'error']) {
    console[level] = (...args) => lines.push({ level, text: args.map(String).join(' ') });
  }
  try {
    return { result: await fn(), lines };
  } finally {
    Object.assign(console, saved);
  }
}

// Asserts no captured log line carries message content, an address, the gateway origin, or the
// gateway's message text.
function assertContentFree(lines) {
  const needles = [
    '424242',
    'Subject',
    'someone@sender.example',
    'sender@example.com',
    'box@temp.example',
    'gateway.example.com',
    'gateway detail',
  ];
  for (const { text } of lines) {
    for (const needle of needles) {
      assert.ok(!text.includes(needle), `log line leaks "${needle}": ${text}`);
    }
  }
}

// Spools one message through the real direct path (the gateway answers 503) and returns the queue
// reference it wrote, so consumer tests start from real ciphertext and a real reference.
async function spoolOne(env, raw = TEST_RAW) {
  const message = emailMessage(raw);
  const { result } = await captureConsole(() =>
    handleEmail(message, { ...env, fetch: async () => gatewayError(503, 'ingress_busy', { 'Retry-After': '1' }) }),
  );
  assert.strictEqual(result.status, 'spooled');
  return env.INGRESS_QUEUE.sent.at(-1).body;
}

// Recomputes the v2 signature from captured request headers and the plaintext body.
async function signatureMatches(headers, plaintext, secret) {
  const canonical = buildCanonicalString({
    keyId: headers['X-Nexus-Key-Id'],
    timestampMs: headers['X-Nexus-Timestamp-Ms'],
    nonce: headers['X-Nexus-Nonce'],
    deliveryId: headers['X-Nexus-Delivery-Id'],
    envelopeFrom: decodeURIComponent(headers['X-Nexus-Envelope-From']),
    envelopeTo: decodeURIComponent(headers['X-Nexus-Envelope-To']),
    bodyHashHex: toLowerHex(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(plaintext))),
  });
  return headers['X-Nexus-Signature'] === `v2=${await computeSignature(canonical, secret)}`;
}

test('rfc3986Encode: unreserved characters stay unencoded', () => {
  const unreserved = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~';
  assert.strictEqual(rfc3986Encode(unreserved), unreserved);
});

test('rfc3986Encode: space encodes as %20, never +', () => {
  assert.strictEqual(rfc3986Encode('hello world+test'), 'hello%20world%2Btest');
});

test('rfc3986Encode: uppercase hex and RFC3986 reserved characters', () => {
  assert.strictEqual(rfc3986Encode("user'name!*(test)@example.com"), 'user%27name%21%2A%28test%29%40example.com');
  assert.strictEqual(rfc3986Encode('user/sub?q=1&v=2'), 'user%2Fsub%3Fq%3D1%26v%3D2');
});

test('rfc3986Encode: UTF-8 characters encode correctly', () => {
  assert.strictEqual(rfc3986Encode('测试@example.com'), '%E6%B5%8B%E8%AF%95%40example.com');
});

test('toLowerHex and toBase64Url', () => {
  const bytes = new Uint8Array([0, 15, 16, 255]);
  assert.strictEqual(toLowerHex(bytes), '000f10ff');

  // Base64Url should not contain +, /, or =
  const testBytes = new Uint8Array([251, 255, 254]);
  const b64url = toBase64Url(testBytes);
  assert.strictEqual(b64url.includes('+'), false);
  assert.strictEqual(b64url.includes('/'), false);
  assert.strictEqual(b64url.includes('='), false);
});

test('generateNonce and generateDeliveryId format', () => {
  const nonce = generateNonce();
  assert.ok(nonce.length >= 20); // 16 bytes base64url is 22 chars
  assert.match(nonce, /^[A-Za-z0-9_-]+$/);

  const deliveryId = generateDeliveryId();
  assert.match(deliveryId, /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i);
});

test('buildCanonicalString: exact structure according to §9.5', () => {
  const canonical = buildCanonicalString({
    method: 'POST',
    path: '/api/gateway/v2/ingress/deliver',
    keyId: 'key_prod_01',
    timestampMs: 1791590400000,
    nonce: 'dGVzdG5vbmNlMTIzNDU2Nw',
    deliveryId: '550e8400-e29b-41d4-a716-446655440000',
    envelopeFrom: 'alice+tag@sender.com',
    envelopeTo: 'temp.user@domain.com',
    bodyHashHex: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
  });

  const expected = [
    'v2',
    'POST',
    '/api/gateway/v2/ingress/deliver',
    'key_prod_01',
    '1791590400000',
    'dGVzdG5vbmNlMTIzNDU2Nw',
    '550e8400-e29b-41d4-a716-446655440000',
    'alice%2Btag%40sender.com',
    'temp.user%40domain.com',
    'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
  ].join('\n');

  assert.strictEqual(canonical, expected);
});

test('computeSignature: verified HMAC-SHA256 signature', async () => {
  const canonical = 'v2\nPOST\n/api/gateway/v2/ingress/deliver\ntest';
  const secret = 'super-secret-key-for-ingress-testing-32b';
  const sig = await computeSignature(canonical, secret);
  assert.ok(sig.length > 20);
  assert.match(sig, /^[A-Za-z0-9_-]+$/);

  // Recomputing with same secret produces exact same signature
  const sig2 = await computeSignature(canonical, secret);
  assert.strictEqual(sig, sig2);

  // Different secret produces different signature
  const sigDiff = await computeSignature(canonical, 'different-secret-key');
  assert.notStrictEqual(sig, sigDiff);
});

test('readBoundedStream: handles small stream and respects size limit', async () => {
  const smallData = new TextEncoder().encode('Subject: Hello\r\n\r\nWorld');
  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(smallData);
      controller.close();
    },
  });

  const read = await readBoundedStream(stream, 1024);
  assert.strictEqual(new TextDecoder().decode(read), 'Subject: Hello\r\n\r\nWorld');
});

test('readBoundedStream: throws PAYLOAD_TOO_LARGE when exceeding max limit', async () => {
  const largeChunk = new Uint8Array(100);
  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(largeChunk);
      controller.enqueue(largeChunk);
      controller.close();
    },
  });

  await assert.rejects(
    async () => {
      await readBoundedStream(stream, 150);
    },
    err => {
      assert.strictEqual(err.code, 'PAYLOAD_TOO_LARGE');
      return true;
    }
  );
});

test('deliverToGateway: sends correct headers and body', async () => {
  let capturedUrl = '';
  let capturedHeaders = {};
  let capturedBody = null;

  const mockFetch = async (url, options) => {
    capturedUrl = url;
    capturedHeaders = options.headers;
    capturedBody = options.body;
    return new Response(JSON.stringify({ accepted: true }), { status: 200 });
  };

  const rawBytes = new TextEncoder().encode('Raw MIME message content');
  const bodyHashHex = toLowerHex(await crypto.subtle.digest('SHA-256', rawBytes));

  const response = await deliverToGateway({
    targetUrl: 'https://gateway.example.com',
    secret: 'test-secret',
    keyId: 'k1',
    deliveryId: 'uuid-1234',
    envelopeFrom: 'sender@example.com',
    envelopeTo: 'rcpt@example.com',
    rawBytes,
    bodyHashHex,
    fetchFn: mockFetch,
  });

  assert.strictEqual(response.status, 200);
  assert.strictEqual(capturedUrl, 'https://gateway.example.com/api/gateway/v2/ingress/deliver');
  assert.strictEqual(capturedHeaders['Content-Type'], 'message/rfc822');
  assert.strictEqual(capturedHeaders['X-Nexus-Key-Id'], 'k1');
  assert.strictEqual(capturedHeaders['X-Nexus-Delivery-Id'], 'uuid-1234');
  assert.strictEqual(capturedHeaders['X-Nexus-Envelope-From'], 'sender%40example.com');
  assert.strictEqual(capturedHeaders['X-Nexus-Envelope-To'], 'rcpt%40example.com');
  assert.match(capturedHeaders['X-Nexus-Signature'], /^v2=[A-Za-z0-9_-]+$/);
  // The stated digest is the canonical string's last line, so the gateway can verify before reading the body.
  assert.strictEqual(capturedHeaders['X-Nexus-Content-SHA256'], bodyHashHex);
  assert.match(capturedHeaders['X-Nexus-Content-SHA256'], /^[0-9a-f]{64}$/);
  assert.strictEqual(capturedHeaders['X-Nexus-Timestamp-Ms'].length > 10, true);
  assert.strictEqual(capturedHeaders['X-Nexus-Nonce'].length > 10, true);
  assert.strictEqual(capturedBody, rawBytes);
});

test('attemptDelivery: never asks fetch for redirect "error", and a redirect is a temporary outcome', async () => {
  // The Workers runtime throws on redirect: 'error' before sending anything; this fake does the same.
  let redirectMode = null;
  const workersLikeFetch = async (_url, options) => {
    redirectMode = options.redirect;
    if (options.redirect === 'error') {
      throw new TypeError('Invalid redirect value, must be one of "follow" or "manual"');
    }
    return new Response(null, { status: 302, headers: { Location: 'https://elsewhere.example/' } });
  };
  const rawBytes = new TextEncoder().encode('Raw MIME message content');
  const outcome = await attemptDelivery({
    targetUrl: 'https://gateway.example.com:8443',
    secret: 'test-secret',
    keyId: 'k1',
    deliveryId: 'uuid-redirect',
    envelopeFrom: 'sender@example.com',
    envelopeTo: 'rcpt@example.com',
    rawBytes,
    bodyHashHex: toLowerHex(await crypto.subtle.digest('SHA-256', rawBytes)),
    fetchFn: workersLikeFetch,
  });
  assert.strictEqual(redirectMode, 'manual');
  assert.strictEqual(outcome.kind, 'temporary');
  assert.strictEqual(outcome.status, 302);
});

test('handleEmail: successful delivery', async () => {
  const message = {
    from: 'sender@example.com',
    to: 'dest@nexusmail.example.com',
    raw: new TextEncoder().encode('MIME: test email').buffer,
    setReject: () => assert.fail('setReject should not be called'),
  };

  const env = {
    NEXUSMAIL_URL: 'https://gateway.example.com',
    NEXUSMAIL_INBOUND_SECRET: 'test-secret-key-32-chars-long-123',
    NEXUSMAIL_KEY_ID: 'cf-ingress-01',
    fetch: async () => new Response(JSON.stringify({ ok: true }), { status: 200 }),
  };

  const result = await handleEmail(message, env);
  assert.strictEqual(result.status, 'delivered');
  assert.ok(result.deliveryId);
});

test('handleEmail: unknown recipient (404) calls setReject', async () => {
  let rejectReason = '';
  const message = {
    from: 'sender@example.com',
    to: 'unknown@nexusmail.example.com',
    raw: new TextEncoder().encode('MIME: test email').buffer,
    setReject: reason => {
      rejectReason = reason;
    },
  };

  const env = {
    NEXUSMAIL_URL: 'https://gateway.example.com',
    NEXUSMAIL_INBOUND_SECRET: 'test-secret',
    fetch: async () => new Response('Not Found', { status: 404 }),
  };

  const result = await handleEmail(message, env);
  assert.strictEqual(result.status, 'rejected');
  assert.strictEqual(result.reason, 'unknown_recipient');
  // The reject reason reaches the sender's bounce, so it is a content-free machine code.
  assert.strictEqual(rejectReason, 'unknown_recipient');
});

test('handleEmail: payload exceeding size limit rejects with message size error', async () => {
  let rejectReason = '';
  const message = {
    from: 'sender@example.com',
    to: 'large@nexusmail.example.com',
    raw: new Uint8Array(2000),
    setReject: reason => {
      rejectReason = reason;
    },
  };

  const env = {
    NEXUSMAIL_URL: 'https://gateway.example.com',
    NEXUSMAIL_INBOUND_SECRET: 'test-secret',
    MAX_MESSAGE_BYTES: '1000',
  };

  const result = await handleEmail(message, env);
  assert.strictEqual(result.status, 'rejected');
  assert.strictEqual(result.reason, 'message_too_large');
  assert.strictEqual(rejectReason, 'message_too_large');
});

test('handleEmail: Go Gateway 500 triggers Queue spool fallback if bound', async () => {
  let spooledMessage = null;
  const mockQueue = {
    send: async msg => {
      spooledMessage = msg;
    },
  };
  const bucket = memoryBucket();

  const message = {
    from: 'sender@example.com',
    to: 'inbox@nexusmail.example.com',
    raw: new TextEncoder().encode('MIME: transient failure test').buffer,
  };

  const env = {
    NEXUSMAIL_URL: 'https://gateway.example.com',
    NEXUSMAIL_INBOUND_SECRET: 'test-secret',
    INGRESS_QUEUE: mockQueue,
    SPOOL_BUCKET: bucket,
    NEXUSMAIL_SPOOL_KEY: TEST_SPOOL_KEY,
    fetch: async () => new Response('Internal Server Error', { status: 500 }),
  };

  const { result } = await captureConsole(() => handleEmail(message, env));
  assert.strictEqual(result.status, 'spooled');
  assert.ok(spooledMessage);
  assert.strictEqual(spooledMessage.version, 'v2');
  assert.strictEqual(spooledMessage.deliveryId, result.deliveryId);
  assert.strictEqual(spooledMessage.envelopeFrom, 'sender@example.com');
  assert.strictEqual(spooledMessage.envelopeTo, 'inbox@nexusmail.example.com');
  // The queue carries an opaque reference; the raw MIME is an encrypted R2 object.
  assert.strictEqual(spooledMessage.rawBase64, undefined);
  assert.ok(bucket.objects.has(spooledMessage.objectKey));
});

test('handleQueue: consumes spooled message and delivers when server recovers', async () => {
  let delivered = false;
  const env = spoolEnv();
  const reference = await spoolOne(env, 'MIME: spooled test');

  const msg = queueMessage(reference);
  env.fetch = async () => {
    delivered = true;
    return new Response(JSON.stringify({ ok: true }), { status: 200 });
  };

  await captureConsole(() => handleQueue({ messages: [msg] }, env));
  assert.strictEqual(delivered, true);
  assert.deepStrictEqual(msg.calls, [{ op: 'ack' }], 'acked once, never retried');
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0, 'delivered object is deleted');
});

test('handleQueue: drops expired messages (> 5 minutes) without retry', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  const expired = { ...reference, createdAtMs: Date.now() - (MAX_SPOOL_AGE_MS + 10000) }; // 5 min 10s ago
  const msg = queueMessage(expired, 3);

  env.fetch = async () => {
    assert.fail('fetch should not be called for expired message');
  };

  const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));
  assert.deepStrictEqual(msg.calls, [{ op: 'ack' }], 'acked, not retried');
  assert.deepStrictEqual(env.SPOOL_BUCKET.calls.delete, [reference.objectKey], 'expired object is deleted');
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0);

  // The drop is recorded, without content: delivery ID, age and the attempts made.
  const line = lines.find(l => l.text.includes('"spool_expired"'));
  assert.ok(line, 'expiry is logged');
  const logged = JSON.parse(line.text);
  assert.strictEqual(logged.delivery_id, reference.deliveryId);
  assert.ok(logged.age_ms > MAX_SPOOL_AGE_MS);
  assert.strictEqual(logged.attempts, 3);
  assertContentFree(lines);
});

// --- Shared golden vectors -------------------------------------------------
// The same file is loaded by the Go verifier tests. Verifying the exact canonical
// bytes and signature here is what catches a canonical-form or encoder drift
// between the Worker and the gateway before it becomes failed deliveries (§9.5).
test('shared fixture: canonical string and signature match this Worker', async () => {
  const fixturePath = new URL('../../tests/contract/gateway-ingress-signature.json', import.meta.url);
  const fixture = JSON.parse(readFileSync(fixturePath, 'utf8'));
  assert.strictEqual(fixture.scenario, 'gateway_ingress_signature_v2');
  assert.ok(fixture.cases.length > 0, 'fixture has no cases');

  for (const c of fixture.cases) {
    assert.strictEqual(rfc3986Encode(c.envelope_from), c.envelope_from_encoded, `case ${c.name}: from encoding`);
    assert.strictEqual(rfc3986Encode(c.envelope_to), c.envelope_to_encoded, `case ${c.name}: to encoding`);

    const canonical = buildCanonicalString({
      method: 'POST',
      path: CANONICAL_PATH,
      keyId: c.key_id,
      timestampMs: c.timestamp_ms,
      nonce: c.nonce,
      deliveryId: c.delivery_id,
      envelopeFrom: c.envelope_from,
      envelopeTo: c.envelope_to,
      bodyHashHex: c.body_hash,
    });
    assert.strictEqual(canonical, c.canonical, `case ${c.name}: canonical drift`);

    const signature = await computeSignature(canonical, fixture.secret);
    assert.strictEqual(`v2=${signature}`, c.signature, `case ${c.name}: signature drift`);
  }
});

// --- C1: terminal answers reject; only temporary failures spool -----------------

test('classifyStatus: delivered, terminal and temporary classes', () => {
  for (const status of [200, 201, 204]) assert.strictEqual(classifyStatus(status), 'delivered', `${status}`);
  for (const status of [400, 401, 403, 404, 409, 410, 413, 422]) {
    assert.strictEqual(classifyStatus(status), 'terminal', `${status}`);
  }
  for (const status of [301, 408, 429, 500, 502, 503, 504, 520, 524]) {
    assert.strictEqual(classifyStatus(status), 'temporary', `${status}`);
  }
});

test('handleEmail: terminal gateway answers reject with a machine code and are never spooled', async () => {
  const cases = [
    [400, 'invalid_request', 'invalid_request'],
    [401, 'authentication_required', 'ingress_auth_failed'],
    [404, 'resource_not_found', 'unknown_recipient'],
    [409, 'conflict', 'delivery_conflict'],
    [413, 'message_too_large', 'message_too_large'],
    [403, 'forbidden', 'ingress_rejected'],
    [410, 'content_expired', 'ingress_rejected'],
  ];
  for (const [status, code, reason] of cases) {
    const env = spoolEnv({ fetch: async () => gatewayError(status, code) });
    const message = emailMessage();
    const { result, lines } = await captureConsole(() => handleEmail(message, env));

    assert.strictEqual(result.status, 'rejected', `${status}`);
    assert.strictEqual(result.reason, reason, `${status}`);
    assert.deepStrictEqual(message.rejects, [reason], `${status}: rejected once, with the machine code`);
    assert.strictEqual(env.INGRESS_QUEUE.sent.length, 0, `${status}: a terminal answer is never queued`);
    assert.strictEqual(env.SPOOL_BUCKET.calls.put.length, 0, `${status}: nothing is written to R2`);
    assertContentFree(lines);
  }
});

test('handleEmail: a 401 is a configuration fault and is logged as a content-free error', async () => {
  const env = spoolEnv({ fetch: async () => gatewayError(401, 'authentication_required') });
  const message = emailMessage();
  const { lines } = await captureConsole(() => handleEmail(message, env));

  const errors = lines.filter(l => l.level === 'error');
  assert.strictEqual(errors.length, 1, 'exactly one error line for alerting');
  const logged = JSON.parse(errors[0].text);
  assert.strictEqual(logged.event, 'ingress_rejected');
  assert.strictEqual(logged.status, 401);
  assert.strictEqual(logged.code, 'authentication_required');
  assert.strictEqual(logged.reason, 'ingress_auth_failed');
  assert.match(logged.delivery_id, /^[0-9a-f-]{36}$/);
  assertContentFree(lines);

  // An ordinary unknown recipient is not an error.
  const notFound = spoolEnv({ fetch: async () => gatewayError(404, 'resource_not_found') });
  const quiet = await captureConsole(() => handleEmail(emailMessage(), notFound));
  assert.strictEqual(quiet.lines.filter(l => l.level === 'error').length, 0);
});

test('handleQueue: terminal answers are acked and cleaned up, never retried', async () => {
  const cases = [
    [400, 'invalid_request', 'invalid_request'],
    [401, 'authentication_required', 'ingress_auth_failed'],
    [404, 'resource_not_found', 'unknown_recipient'],
    [409, 'conflict', 'delivery_conflict'],
    [413, 'message_too_large', 'message_too_large'],
  ];
  for (const [status, code, reason] of cases) {
    const env = spoolEnv();
    const reference = await spoolOne(env);
    env.fetch = async () => gatewayError(status, code);
    const msg = queueMessage(reference);
    const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));

    assert.deepStrictEqual(msg.calls, [{ op: 'ack' }], `${status}: acked, not retried`);
    assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0, `${status}: object deleted`);
    const line = lines.find(l => l.text.includes('"spool_rejected"'));
    assert.ok(line, `${status}: the drop is logged`);
    const logged = JSON.parse(line.text);
    assert.strictEqual(logged.status, status);
    assert.strictEqual(logged.code, code);
    assert.strictEqual(logged.reason, reason);
    assert.strictEqual(logged.delivery_id, reference.deliveryId);
    assert.strictEqual(line.level, status === 401 ? 'error' : 'warn');
    assertContentFree(lines);
  }
});

// --- C2: bounded, durable spool --------------------------------------------------

test('handleEmail: temporary failures spool an encrypted reference that carries no message content', async () => {
  const rawBytes = new TextEncoder().encode(TEST_RAW);
  const forbidden = ['424242', 'Subject', Buffer.from(rawBytes).toString('base64'), toBase64Url(rawBytes)];
  const cases = [
    ['500', () => gatewayError(500, 'internal_error')],
    ['502 from a proxy', () => new Response('<html>bad gateway</html>', { status: 502 })],
    ['503 ingress_busy', () => gatewayError(503, 'ingress_busy', { 'Retry-After': '1' })],
    ['429 signature_failures_exceeded', () => gatewayError(429, 'signature_failures_exceeded', { 'Retry-After': '30' })],
    ['408', () => new Response('', { status: 408 })],
    [
      'network error',
      () => {
        throw new TypeError('fetch failed: connect ECONNREFUSED https://gateway.example.com');
      },
    ],
  ];
  for (const [name, respond] of cases) {
    const env = spoolEnv({ fetch: async () => respond() });
    const message = emailMessage();
    const { result, lines } = await captureConsole(() => handleEmail(message, env));

    assert.strictEqual(result.status, 'spooled', name);
    assert.deepStrictEqual(message.rejects, [], `${name}: a temporary failure must not reject`);
    assert.strictEqual(env.INGRESS_QUEUE.sent.length, 1, name);

    const { body, options } = env.INGRESS_QUEUE.sent[0];
    const serialized = JSON.stringify(body);
    for (const needle of forbidden) {
      assert.ok(!serialized.includes(needle), `${name}: queue message carries message content`);
    }
    assert.deepStrictEqual(
      Object.keys(body).sort(),
      ['attempts', 'createdAtMs', 'deliveryId', 'envelopeFrom', 'envelopeTo', 'objectKey', 'spool', 'version'],
      `${name}: the reference holds metadata only`,
    );
    assert.strictEqual(body.deliveryId, result.deliveryId);
    assert.strictEqual(body.attempts, 1);
    assert.match(body.objectKey, /^spool\/[A-Za-z0-9_-]{43}$/, `${name}: random object key`);
    assert.strictEqual(options.contentType, 'json');

    const stored = Buffer.from(env.SPOOL_BUCKET.objects.get(body.objectKey));
    assert.ok(!stored.includes('424242') && !stored.includes('Subject'), `${name}: R2 object is not plaintext`);
    assertContentFree(lines);
  }
});

test('handleEmail: the first spool delay honours the gateway Retry-After', async () => {
  const cases = [
    [() => gatewayError(429, 'signature_failures_exceeded', { 'Retry-After': '30' }), 30],
    [() => gatewayError(503, 'ingress_busy', { 'Retry-After': '1' }), SPOOL_BACKOFF_SECONDS[0]],
    [() => new Response('', { status: 500 }), SPOOL_BACKOFF_SECONDS[0]],
  ];
  for (const [respond, expected] of cases) {
    const env = spoolEnv({ fetch: async () => respond() });
    await captureConsole(() => handleEmail(emailMessage(), env));
    assert.strictEqual(env.INGRESS_QUEUE.sent[0].options.delaySeconds, expected);
  }
});

test('handleEmail: without a complete spool a temporary failure throws and does not reject', async () => {
  for (const missing of ['SPOOL_BUCKET', 'INGRESS_QUEUE', 'NEXUSMAIL_SPOOL_KEY']) {
    const env = spoolEnv({ fetch: async () => gatewayError(503, 'ingress_busy') });
    const bucket = env.SPOOL_BUCKET;
    const queue = env.INGRESS_QUEUE;
    delete env[missing];
    const message = emailMessage();

    const { lines } = await captureConsole(() =>
      assert.rejects(handleEmail(message, env), err => {
        assert.ok(err.message.includes(missing), `${missing}: the error names the missing binding`);
        assert.ok(!err.message.includes('box@temp.example'), 'the error carries no address');
        return true;
      }),
    );
    assert.deepStrictEqual(message.rejects, [], `${missing}: a temporary failure is not a reject`);
    assert.strictEqual(bucket.calls.put.length, 0, `${missing}: nothing half-spooled`);
    assert.strictEqual(queue.sent.length, 0, `${missing}: nothing queued`);
    const alert = lines.find(l => l.level === 'error' && l.text.includes('"ingress_spool_unavailable"'));
    assert.ok(alert, `${missing}: alertable error line`);
    assert.strictEqual(JSON.parse(alert.text).cause, 'missing_bindings');
    assertContentFree(lines);
  }

  // A key that is set but is not 32 bytes leaves the spool just as unavailable.
  const short = Buffer.alloc(16, 1).toString('base64');
  const env = spoolEnv({ NEXUSMAIL_SPOOL_KEY: short, fetch: async () => gatewayError(503, 'ingress_busy') });
  const message = emailMessage();
  const { lines } = await captureConsole(() => assert.rejects(handleEmail(message, env)));
  assert.deepStrictEqual(message.rejects, []);
  assert.strictEqual(env.SPOOL_BUCKET.calls.put.length, 0);
  const alert = lines.find(l => l.text.includes('"ingress_spool_unavailable"'));
  assert.strictEqual(JSON.parse(alert.text).cause, 'invalid_spool_key');
  assert.ok(!lines.some(l => l.text.includes(short)), 'the key is never logged');
});

test('handleEmail: a failed enqueue deletes the spooled object and throws', async () => {
  const env = spoolEnv({ fetch: async () => gatewayError(500, 'internal_error') });
  env.INGRESS_QUEUE = {
    send: async () => {
      throw new Error('queue unavailable');
    },
  };
  const message = emailMessage();
  const { lines } = await captureConsole(() => assert.rejects(handleEmail(message, env)));

  assert.strictEqual(env.SPOOL_BUCKET.calls.put.length, 1);
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0, 'no unreferenced object is left behind');
  assert.deepStrictEqual(message.rejects, []);
  assertContentFree(lines);
});

test('handleQueue: redelivery keeps the delivery id, signs afresh, and covers the plaintext digest', async () => {
  const captured = [];
  const env = spoolEnv();
  env.fetch = async (url, init) => {
    captured.push(init.headers);
    return gatewayError(503, 'ingress_busy', { 'Retry-After': '1' });
  };
  const { result } = await captureConsole(() => handleEmail(emailMessage(), env));
  assert.strictEqual(result.status, 'spooled');
  const reference = env.INGRESS_QUEUE.sent[0].body;

  env.fetch = async (url, init) => {
    captured.push(init.headers);
    assert.strictEqual(url, `https://gateway.example.com${CANONICAL_PATH}`);
    assert.strictEqual(new TextDecoder().decode(init.body), TEST_RAW, 'the gateway receives the original MIME');
    // replayed=true is the idempotent answer for a delivery id the gateway already holds: a success.
    return new Response(JSON.stringify({ status: 'accepted', delivery_id: reference.deliveryId, replayed: true }), {
      status: 200,
    });
  };
  const msg = queueMessage(reference);
  await captureConsole(() => handleQueue({ queue: 'nexusmail-ingress-spool', messages: [msg] }, env));

  assert.strictEqual(captured.length, 2);
  const [direct, spooled] = captured;
  assert.strictEqual(spooled['X-Nexus-Delivery-Id'], direct['X-Nexus-Delivery-Id'], 'same delivery id');
  assert.notStrictEqual(spooled['X-Nexus-Nonce'], direct['X-Nexus-Nonce'], 'fresh nonce per attempt');
  assert.strictEqual(spooled['X-Nexus-Key-Id'], 'cf-ingress-01');
  assert.ok(await signatureMatches(direct, TEST_RAW, TEST_SECRET), 'direct signature covers the plaintext');
  assert.ok(await signatureMatches(spooled, TEST_RAW, TEST_SECRET), 'spooled signature covers the plaintext');
  assert.deepStrictEqual(msg.calls, [{ op: 'ack' }]);
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0, 'delivered object is deleted');
});

test('handleQueue: temporary failures retry with backoff, Retry-After as the floor', async () => {
  const cases = [
    // [gateway answer, queue delivery attempt, expected delay]
    [() => gatewayError(503, 'ingress_busy', { 'Retry-After': '20' }), 1, 20],
    [() => gatewayError(429, 'signature_failures_exceeded', { 'Retry-After': '45' }), 1, 45],
    [() => gatewayError(503, 'ingress_busy', { 'Retry-After': '1' }), 3, SPOOL_BACKOFF_SECONDS[3]],
    [() => new Response('', { status: 502 }), 1, SPOOL_BACKOFF_SECONDS[1]],
  ];
  for (const [respond, attempts, expected] of cases) {
    const env = spoolEnv();
    const reference = await spoolOne(env);
    env.fetch = async () => respond();
    const msg = queueMessage(reference, attempts);
    const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));

    assert.deepStrictEqual(msg.calls, [{ op: 'retry', options: { delaySeconds: expected } }]);
    assert.strictEqual(env.SPOOL_BUCKET.objects.size, 1, 'the object is kept for the retry');
    assertContentFree(lines);
  }
});

test('computeRetryDelaySeconds and parseRetryAfter: backoff bounded by the spool window', async () => {
  const now = 1_800_000_000_000;
  const fresh = { createdAtMs: now, nowMs: now };
  assert.strictEqual(computeRetryDelaySeconds({ ...fresh, attemptsMade: 1 }), 5);
  assert.strictEqual(computeRetryDelaySeconds({ ...fresh, attemptsMade: 2 }), 10);
  assert.strictEqual(computeRetryDelaySeconds({ ...fresh, attemptsMade: 5 }), 60);
  assert.strictEqual(computeRetryDelaySeconds({ ...fresh, attemptsMade: 12 }), 60);
  assert.strictEqual(computeRetryDelaySeconds({ ...fresh, attemptsMade: 1, retryAfterSeconds: 30 }), 30);

  // 20 s left: the backoff step is shortened so the last attempt still lands inside the window ...
  const late = { createdAtMs: now - (MAX_SPOOL_AGE_MS - 20_000), nowMs: now };
  assert.strictEqual(computeRetryDelaySeconds({ ...late, attemptsMade: 5 }), 15);
  // ... but a Retry-After reaching past the window is never shortened: the entry expires instead.
  assert.strictEqual(computeRetryDelaySeconds({ ...late, attemptsMade: 5, retryAfterSeconds: 16 }), null);
  assert.strictEqual(computeRetryDelaySeconds({ createdAtMs: now - MAX_SPOOL_AGE_MS, nowMs: now, attemptsMade: 1 }), null);
  assert.strictEqual(computeRetryDelaySeconds({ createdAtMs: Number.NaN, nowMs: now, attemptsMade: 1 }), null);

  // A gateway that keeps failing fast: every attempt lands inside the window, and the number of
  // queue retries stays below the consumer's max_retries, so the DLQ is not reached first.
  let t = now;
  let attemptsMade = 1;
  const delays = [];
  for (;;) {
    const delay = computeRetryDelaySeconds({ attemptsMade, createdAtMs: now, nowMs: t });
    if (delay === null) break;
    delays.push(delay);
    t += delay * 1000;
    attemptsMade += 1;
  }
  assert.ok(t - now < MAX_SPOOL_AGE_MS, 'the last attempt starts inside the window');
  const queueRetries = delays.length - 1; // the first delay is the enqueue delay, the rest are retry() calls
  const example = readFileSync(new URL('./wrangler.example.jsonc', import.meta.url), 'utf8');
  const maxRetries = Number(/"queue":\s*"nexusmail-ingress-spool",[^}]*"max_retries":\s*(\d+)/.exec(example)?.[1]);
  assert.ok(queueRetries < maxRetries, `retries ${queueRetries} must stay below max_retries ${maxRetries}`);

  assert.strictEqual(parseRetryAfter('120', now), 120);
  assert.strictEqual(parseRetryAfter(' 7 ', now), 7);
  assert.strictEqual(parseRetryAfter(new Date(now + 30_000).toUTCString(), now), 30);
  assert.strictEqual(parseRetryAfter(new Date(now - 30_000).toUTCString(), now), 0);
  assert.strictEqual(parseRetryAfter('soon', now), null);
  assert.strictEqual(parseRetryAfter(null, now), null);
});

test('handleQueue: a failure with no attempt left inside the window expires the entry', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  const nearlyExpired = { ...reference, createdAtMs: Date.now() - MAX_SPOOL_AGE_MS + 3000 };
  env.fetch = async () => gatewayError(503, 'ingress_busy', { 'Retry-After': '1' });
  const msg = queueMessage(nearlyExpired, 7);
  const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));

  assert.deepStrictEqual(msg.calls, [{ op: 'ack' }], 'expired now, not retried past the window');
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0);
  const logged = JSON.parse(lines.find(l => l.text.includes('"spool_expired"')).text);
  assert.strictEqual(logged.delivery_id, reference.deliveryId);
  assert.strictEqual(logged.last_status, 503);
  assert.strictEqual(logged.last_code, 'ingress_busy');
  assert.strictEqual(logged.attempts, 8);
  assertContentFree(lines);
});

test('attemptDelivery: a hung gateway is aborted at the timeout and reported as temporary', async () => {
  assert.strictEqual(FETCH_TIMEOUT_MS, 25_000);
  let aborted = false;
  const hangingFetch = (url, init) =>
    new Promise((resolve, reject) => {
      init.signal.addEventListener('abort', () => {
        aborted = true;
        reject(new DOMException('The operation was aborted', 'AbortError'));
      });
    });

  const started = Date.now();
  const outcome = await attemptDelivery({
    targetUrl: 'https://gateway.example.com',
    secret: TEST_SECRET,
    keyId: 'k1',
    deliveryId: '11111111-2222-4333-8444-555555555555',
    envelopeFrom: 'sender@example.com',
    envelopeTo: 'box@temp.example',
    rawBytes: new TextEncoder().encode(TEST_RAW),
    bodyHashHex: '00',
    fetchFn: hangingFetch,
    timeoutMs: 50,
  });
  assert.strictEqual(aborted, true, 'the request was aborted');
  assert.strictEqual(outcome.kind, 'temporary');
  assert.strictEqual(outcome.reason, 'timeout');
  assert.ok(Date.now() - started < 2000);
});

test('handleQueue: the last attempt is cut off at the spool deadline', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  const nearlyExpired = { ...reference, createdAtMs: Date.now() - MAX_SPOOL_AGE_MS + 300 };
  let aborted = false;
  env.fetch = (url, init) =>
    new Promise((resolve, reject) => {
      init.signal.addEventListener('abort', () => {
        aborted = true;
        reject(new DOMException('The operation was aborted', 'AbortError'));
      });
    });
  const msg = queueMessage(nearlyExpired);

  const started = Date.now();
  const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));
  assert.strictEqual(aborted, true);
  assert.ok(Date.now() - started < 5000, 'bounded by the window, not by the 25 s fetch timeout');
  assert.deepStrictEqual(msg.calls, [{ op: 'ack' }]);
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0);
  const logged = JSON.parse(lines.find(l => l.text.includes('"spool_expired"')).text);
  assert.strictEqual(logged.last_reason, 'timeout');
});

test('handleQueue: dead-lettered messages are logged without content and their objects deleted', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  env.fetch = async () => assert.fail('a dead letter is never delivered');
  // What an earlier Worker version left in the DLQ: raw MIME inline. Acking it removes it.
  const legacy = {
    version: 'v2',
    deliveryId: 'legacy-0001',
    createdAtMs: Date.now() - 86_400_000,
    envelopeFrom: 'sender@example.com',
    envelopeTo: 'box@temp.example',
    rawBase64: toBase64Url(new TextEncoder().encode(TEST_RAW)),
  };
  const messages = [queueMessage(reference, 11), queueMessage(legacy, 4)];
  const { lines } = await captureConsole(() => handleQueue({ queue: DEFAULT_DLQ_NAME, messages }, env));

  assert.deepStrictEqual(env.SPOOL_BUCKET.calls.delete, [reference.objectKey]);
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0);
  for (const msg of messages) assert.deepStrictEqual(msg.calls, [{ op: 'ack' }]);
  const alerts = lines.filter(l => l.level === 'error' && l.text.includes('"spool_dead_lettered"'));
  assert.strictEqual(alerts.length, 2, 'one alert per dead letter');
  assert.strictEqual(JSON.parse(alerts[0].text).delivery_id, reference.deliveryId);
  assertContentFree(lines);

  // A renamed dead-letter queue is recognised through INGRESS_DLQ_NAME.
  const renamed = spoolEnv({ INGRESS_DLQ_NAME: 'custom-dlq' });
  const ref2 = await spoolOne(renamed);
  const msg2 = queueMessage(ref2, 11);
  await captureConsole(() => handleQueue({ queue: 'custom-dlq', messages: [msg2] }, renamed));
  assert.deepStrictEqual(msg2.calls, [{ op: 'ack' }]);
  assert.strictEqual(renamed.SPOOL_BUCKET.objects.size, 0);
});

test('handleQueue: a failed cleanup hands the message back instead of acking it', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  env.SPOOL_BUCKET.delete = async () => {
    throw new Error('r2 unavailable');
  };
  env.fetch = async () => new Response('{"status":"accepted"}', { status: 200 });
  const msg = queueMessage(reference);
  const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));

  assert.deepStrictEqual(msg.calls, [{ op: 'retry', options: { delaySeconds: SPOOL_BACKOFF_SECONDS[0] } }]);
  assert.ok(lines.some(l => l.level === 'error' && l.text.includes('"spool_cleanup_failed"')));
});

test('handleQueue: a missing object is acknowledged without a delivery', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  env.SPOOL_BUCKET.objects.clear(); // an earlier delivery of this message already finished
  env.fetch = async () => assert.fail('nothing to deliver');
  const msg = queueMessage(reference, 2);
  await captureConsole(() => handleQueue({ messages: [msg] }, env));
  assert.deepStrictEqual(msg.calls, [{ op: 'ack' }]);
});

test('handleQueue: without its delivery secret the consumer retries instead of signing', async () => {
  const env = spoolEnv();
  const reference = await spoolOne(env);
  delete env.NEXUSMAIL_INBOUND_SECRET;
  env.fetch = async () => assert.fail('an unsigned delivery is never sent');
  const msg = queueMessage(reference);
  const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));

  assert.deepStrictEqual(msg.calls, [{ op: 'retry', options: { delaySeconds: SPOOL_BACKOFF_SECONDS[1] } }]);
  assert.strictEqual(env.SPOOL_BUCKET.objects.size, 1);
  assert.ok(lines.some(l => l.level === 'error' && l.text.includes('"worker_misconfigured"')));
});

test('handleQueue: messages that are not spool references are acknowledged without delivery', async () => {
  const env = spoolEnv();
  env.fetch = async () => assert.fail('an unrecognised message is not delivered');
  const legacy = {
    version: 'v2',
    deliveryId: 'legacy-0002',
    createdAtMs: Date.now(),
    envelopeFrom: 'sender@example.com',
    envelopeTo: 'box@temp.example',
    rawBase64: toBase64Url(new TextEncoder().encode(TEST_RAW)),
    bodyHashHex: '00',
    keyId: 'k1',
  };
  const outsideSpool = { version: 'v2', spool: 1, objectKey: 'exports/report.csv', deliveryId: 'x', createdAtMs: Date.now() };
  const messages = [queueMessage(legacy), queueMessage(outsideSpool), queueMessage(null)];
  const { lines } = await captureConsole(() => handleQueue({ messages }, env));

  for (const msg of messages) assert.deepStrictEqual(msg.calls, [{ op: 'ack' }]);
  assert.strictEqual(env.SPOOL_BUCKET.calls.delete.length, 0, 'nothing outside the spool prefix is touched');
  assertContentFree(lines);
});

// --- C3: the spool is encrypted ----------------------------------------------------

test('spool encryption: round trip, fresh IV, and binding to the delivery id and envelope', async () => {
  const key = await importSpoolKey(TEST_SPOOL_KEY);
  const raw = new TextEncoder().encode(TEST_RAW);
  const binding = {
    deliveryId: '11111111-2222-4333-8444-555555555555',
    envelopeFrom: 'sender@example.com',
    envelopeTo: 'box@temp.example',
  };

  const sealed = await encryptSpoolObject(key, raw, binding);
  assert.strictEqual(sealed[0], 1, 'layout version');
  assert.strictEqual(sealed.length, 1 + 12 + raw.length + 16, 'version + IV + ciphertext + tag');
  assert.ok(!Buffer.from(sealed).includes('424242'), 'ciphertext does not contain the plaintext');
  assert.deepStrictEqual(await decryptSpoolObject(key, sealed, binding), raw);
  // R2 hands back an ArrayBuffer.
  assert.deepStrictEqual(await decryptSpoolObject(key, sealed.slice().buffer, binding), raw);

  const again = await encryptSpoolObject(key, raw, binding);
  assert.notDeepStrictEqual(again.subarray(1, 13), sealed.subarray(1, 13), 'a fresh IV per object');

  await assert.rejects(decryptSpoolObject(key, sealed, { ...binding, deliveryId: '22222222-3333-4444-8555-666666666666' }));
  await assert.rejects(decryptSpoolObject(key, sealed, { ...binding, envelopeTo: 'other@temp.example' }));
  const tampered = sealed.slice();
  tampered[tampered.length - 1] ^= 1;
  await assert.rejects(decryptSpoolObject(key, tampered, binding));
  const otherKey = await importSpoolKey(Buffer.alloc(32, 9).toString('base64'));
  await assert.rejects(decryptSpoolObject(otherKey, sealed, binding));
  const unknownLayout = sealed.slice();
  unknownLayout[0] = 2;
  await assert.rejects(decryptSpoolObject(key, unknownLayout, binding));
});

test('importSpoolKey: only base64 of exactly 32 bytes, and the value is never echoed', async () => {
  const short = Buffer.alloc(16, 1).toString('base64');
  await assert.rejects(importSpoolKey(short), err => !err.message.includes(short));
  await assert.rejects(importSpoolKey(Buffer.alloc(33, 1).toString('base64')));
  await assert.rejects(importSpoolKey('not base64 !!!'));
  await assert.rejects(importSpoolKey(''));
  await importSpoolKey(Buffer.alloc(32, 7).toString('base64url'));
});

test('handleQueue: an object that does not authenticate is dropped loudly and never delivered', async () => {
  // Tampered ciphertext, and a reference edited to point the message at another mailbox.
  const tamper = [
    (env, reference) => {
      const stored = env.SPOOL_BUCKET.objects.get(reference.objectKey);
      stored[stored.length - 1] ^= 0xff;
      return reference;
    },
    (env, reference) => ({ ...reference, envelopeTo: 'attacker@temp.example' }),
  ];
  for (const edit of tamper) {
    const env = spoolEnv();
    const reference = edit(env, await spoolOne(env));
    env.fetch = async () => assert.fail('an object that does not authenticate is never delivered');
    const msg = queueMessage(reference);
    const { lines } = await captureConsole(() => handleQueue({ messages: [msg] }, env));

    assert.deepStrictEqual(msg.calls, [{ op: 'ack' }]);
    assert.strictEqual(env.SPOOL_BUCKET.objects.size, 0);
    const line = lines.find(l => l.text.includes('"spool_rejected"'));
    assert.strictEqual(line.level, 'error');
    assert.strictEqual(JSON.parse(line.text).reason, 'spool_decrypt_failed');
    assert.ok(!line.text.includes('attacker@temp.example'));
  }
});

// --- C4: the HTTP surface reveals nothing -----------------------------------------

test('fetch handler: a bare 404 without the gateway origin or binding state', async () => {
  const env = spoolEnv();
  for (const path of ['/', '/healthz', CANONICAL_PATH]) {
    const response = await worker.fetch(new Request(`https://ingress.example${path}`), env, {});
    assert.strictEqual(response.status, 404, path);
    const text = await response.text();
    assert.strictEqual(text, '', `${path}: empty body`);
    assert.ok(!text.includes(env.NEXUSMAIL_URL));
  }
});
