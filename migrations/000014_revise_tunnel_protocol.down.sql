DROP INDEX IF EXISTS idx_tunnel_allocations_cancel_pending;

ALTER TABLE tunnel_usage_records
    ADD COLUMN purpose varchar(128) NOT NULL DEFAULT 'legacy';
ALTER TABLE tunnel_usage_records ALTER COLUMN purpose DROP DEFAULT;

ALTER TABLE tunnel_allocations
    ADD COLUMN session_id uuid NOT NULL DEFAULT '00000000-0000-4000-8000-000000000000',
    ADD COLUMN purpose varchar(128) NOT NULL DEFAULT 'legacy',
    ADD COLUMN requester_role varchar(8) NOT NULL DEFAULT 'client',
    ADD COLUMN peer_role varchar(8) NOT NULL DEFAULT 'server';
ALTER TABLE tunnel_allocations
    ALTER COLUMN session_id DROP DEFAULT,
    ALTER COLUMN purpose DROP DEFAULT,
    ALTER COLUMN requester_role DROP DEFAULT,
    ALTER COLUMN peer_role DROP DEFAULT,
    ADD CONSTRAINT chk_tunnel_requester_role CHECK (requester_role IN ('client', 'server')),
    ADD CONSTRAINT chk_tunnel_peer_role CHECK (peer_role IN ('client', 'server')),
    ADD CONSTRAINT chk_tunnel_opposite_roles CHECK (requester_role <> peer_role),
    DROP COLUMN cancelled_at;
