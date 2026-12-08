-- Attachments fetched on demand were cached in their transfer encoding: a base64 PDF
-- was stored, and downloaded, as base64 text (2026-12-01 R14). The fetch now decodes
-- the part before caching it. Every cached copy came from that path, so each one is
-- released and the next download fetches the part again. The blobs are cache tier,
-- reclaimed by the usual eviction; nothing the user wrote is touched.
UPDATE attachments
SET blob_id = NULL, fetch_state = 'metadata', last_error = NULL
WHERE blob_id IS NOT NULL;
