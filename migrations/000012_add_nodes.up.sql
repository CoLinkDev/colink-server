CREATE TABLE node_key_set_revisions (
    revision uuid PRIMARY KEY,
    kind varchar(32) NOT NULL,
    kids text[] NOT NULL,
    public_keys jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT chk_node_key_set_kind CHECK (kind = 'tunnel')
);

CREATE INDEX idx_node_key_set_revisions_kind_created
    ON node_key_set_revisions (kind, created_at DESC);

CREATE TABLE nodes (
    id uuid PRIMARY KEY,
    kind varchar(32) NOT NULL,
    base_url text NOT NULL,
    protocols text[] NOT NULL,
    state varchar(16) NOT NULL,
    build_version varchar(128) NOT NULL,
    keys_revision uuid,
    max_tunnels bigint NOT NULL,
    latitude double precision,
    longitude double precision,
    active_tunnels bigint NOT NULL DEFAULT 0,
    egress_bps bigint NOT NULL DEFAULT 0,
    heartbeat_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT chk_node_kind CHECK (kind = 'tunnel'),
    CONSTRAINT chk_node_state CHECK (state IN ('active', 'draining')),
    CONSTRAINT chk_node_capacity_load CHECK (max_tunnels > 0 AND active_tunnels >= 0 AND egress_bps >= 0),
    CONSTRAINT chk_node_location CHECK (
        (latitude IS NULL AND longitude IS NULL) OR
        (latitude BETWEEN -90 AND 90 AND longitude BETWEEN -180 AND 180)
    )
);

CREATE UNIQUE INDEX idx_nodes_base_url ON nodes (base_url);
CREATE INDEX idx_nodes_kind_heartbeat ON nodes (kind, heartbeat_at DESC);
