-- The code of an authenticator app that signing in to the web page asks for after the API key. One row means it is on. The
-- secret is sealed under the master key. last_counter is the 30-second step of the last code that was taken, so that none
-- is taken twice. A recovery code is there until it is used; only its HMAC under the master key is stored. Times are UTC
-- Unix milliseconds.
CREATE TABLE sign_in_code (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    secret_ciphertext BLOB NOT NULL,
    last_counter INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE TABLE sign_in_recovery_codes (
    code_hash BLOB PRIMARY KEY
);
