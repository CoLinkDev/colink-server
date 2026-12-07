ALTER TABLE tunnel_allocations
    ADD COLUMN IF NOT EXISTS cancelled_at timestamptz,
    DROP CONSTRAINT IF EXISTS chk_tunnel_requester_role,
    DROP CONSTRAINT IF EXISTS chk_tunnel_peer_role,
    DROP CONSTRAINT IF EXISTS chk_tunnel_opposite_roles,
    DROP COLUMN IF EXISTS session_id,
    DROP COLUMN IF EXISTS purpose,
    DROP COLUMN IF EXISTS requester_role,
    DROP COLUMN IF EXISTS peer_role;

ALTER TABLE tunnel_usage_records
    DROP COLUMN IF EXISTS purpose;

CREATE INDEX IF NOT EXISTS idx_tunnel_allocations_cancel_pending
    ON tunnel_allocations (node_id, cancelled_at, released_at)
    WHERE cancelled_at IS NOT NULL AND released_at IS NULL;
