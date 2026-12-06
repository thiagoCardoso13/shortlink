CREATE TABLE links (
    code       text PRIMARY KEY,
    url        text        NOT NULL,
    token_hash bytea       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz,
    clicks     bigint      NOT NULL DEFAULT 0
);

-- Only rows that can expire are indexed: the purge job scans this, the redirect path never does.
CREATE INDEX links_expires_idx ON links (expires_at) WHERE expires_at IS NOT NULL;
