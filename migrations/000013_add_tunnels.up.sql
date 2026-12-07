CREATE TABLE tunnel_allocations (
    tunnel_id uuid PRIMARY KEY,
    account_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    request_id uuid NOT NULL,
    request_hash bytea NOT NULL,
    -- Snapshot identities survive device deletion for idempotency and metering.
    requester_device_id uuid NOT NULL,
    peer_device_id uuid NOT NULL,
    node_id uuid NOT NULL,
    node_url text NOT NULL,
    exchange_until timestamptz NOT NULL,
    cancelled_at timestamptz,
    started_at timestamptz,
    ended_at timestamptz,
    released_at timestamptz,
    close_code integer,
    bytes_client_to_server bigint NOT NULL DEFAULT 0,
    bytes_server_to_client bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT chk_tunnel_distinct_devices CHECK (requester_device_id <> peer_device_id),
    CONSTRAINT chk_tunnel_usage_nonnegative CHECK (bytes_client_to_server >= 0 AND bytes_server_to_client >= 0)
);

CREATE UNIQUE INDEX idx_tunnel_allocations_account_request
    ON tunnel_allocations (account_id, request_id);
CREATE UNIQUE INDEX idx_tunnel_allocations_account_tunnel
    ON tunnel_allocations (account_id, tunnel_id);
CREATE INDEX idx_tunnel_allocations_account_active
    ON tunnel_allocations (account_id, ended_at, released_at);
CREATE INDEX idx_tunnel_allocations_node
    ON tunnel_allocations (node_id, ended_at, released_at);
CREATE INDEX idx_tunnel_allocations_release
    ON tunnel_allocations (exchange_until, started_at, ended_at, released_at);

CREATE INDEX idx_tunnel_allocations_cancel_pending
    ON tunnel_allocations (node_id, cancelled_at, released_at)
    WHERE cancelled_at IS NOT NULL AND released_at IS NULL;

CREATE TABLE tunnel_usage_records (
    tunnel_id uuid PRIMARY KEY REFERENCES tunnel_allocations(tunnel_id) ON DELETE CASCADE,
    account_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    node_id uuid NOT NULL,
    started_at timestamptz,
    ended_at timestamptz,
    close_code integer,
    bytes_client_to_server bigint NOT NULL DEFAULT 0,
    bytes_server_to_client bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT chk_tunnel_usage_record_nonnegative CHECK (bytes_client_to_server >= 0 AND bytes_server_to_client >= 0)
);

CREATE INDEX idx_tunnel_usage_records_account ON tunnel_usage_records (account_id, updated_at);

CREATE TABLE tunnel_daily_usage (
    account_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    usage_date date NOT NULL,
    bytes bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, usage_date),
    CONSTRAINT chk_tunnel_daily_usage_nonnegative CHECK (bytes >= 0)
);
