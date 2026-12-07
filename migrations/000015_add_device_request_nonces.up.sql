CREATE TABLE device_request_nonces (
    device_id uuid NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    nonce bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (device_id, nonce),
    CONSTRAINT chk_device_request_nonce_length CHECK (octet_length(nonce) = 16)
);

CREATE INDEX idx_device_request_nonces_expiry ON device_request_nonces (expires_at);
