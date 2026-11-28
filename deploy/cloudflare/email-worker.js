// deploy/cloudflare/email-worker.js
// Cloudflare Email Routing worker that forwards raw MIME payloads with HMAC authentication.
// Bindings required:
// - NEXUSMAIL_URL: target instance URL (e.g. https://mail.example.com)
// - NEXUSMAIL_INBOUND_SECRET: shared HMAC secret (Secret environment variable)

export default {
  async email(message, env) {
    const raw = await new Response(message.raw).arrayBuffer()
    const ts = Math.floor(Date.now() / 1000).toString()
    const from = encodeURIComponent(message.from)
    const to = encodeURIComponent(message.to)
    const bodyHash = hex(await crypto.subtle.digest('SHA-256', raw))
    const key = await crypto.subtle.importKey(
      'raw',
      new TextEncoder().encode(env.NEXUSMAIL_INBOUND_SECRET),
      { name: 'HMAC', hash: 'SHA-256' },
      false,
      ['sign']
    )
    const base = ['v1', ts, from, to, bodyHash].join('\n')
    const signature = hex(await crypto.subtle.sign('HMAC', key, new TextEncoder().encode(base)))

    const response = await fetch(`${env.NEXUSMAIL_URL}/api/v1/inbound/webhook`, {
      method: 'POST',
      headers: {
        'Content-Type': 'message/rfc822',
        'X-Nexus-Timestamp': ts,
        'X-Nexus-Envelope-From': from,
        'X-Nexus-Envelope-To': to,
        'X-Nexus-Signature': `v1=${signature}`,
      },
      body: raw,
    })

    if (response.status === 404) {
      return message.setReject('Unknown recipient')
    }
    if (!response.ok) {
      throw new Error(`NexusMail inbound failed: ${response.status}`)
    }
  },
}

function hex(buffer) {
  return [...new Uint8Array(buffer)].map(byte => byte.toString(16).padStart(2, '0')).join('')
}
