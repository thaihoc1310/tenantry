-- +goose Up

-- The Namespace's Services with a TCP port, as the controller reports them
-- in status.namespaces[].services: the portal's Route form offers them.
ALTER TABLE workspace_namespaces
    ADD COLUMN services jsonb NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE workspace_namespaces DROP COLUMN services;
