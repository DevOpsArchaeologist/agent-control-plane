CREATE TABLE agent_registry (
    tenant_id text NOT NULL,
    agent_id text NOT NULL,
    application_id text NOT NULL,
    display_name text NOT NULL,
    description text NOT NULL DEFAULT '',
    status text NOT NULL CHECK (status IN ('registered', 'archived')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, agent_id)
);

CREATE INDEX agent_registry_tenant_updated
    ON agent_registry (tenant_id, updated_at DESC);

CREATE INDEX agent_registry_tenant_name
    ON agent_registry (tenant_id, lower(display_name));

CREATE TABLE agent_registry_audit (
    event_id bigserial PRIMARY KEY,
    tenant_id text NOT NULL,
    agent_id text NOT NULL,
    action text NOT NULL CHECK (action IN ('created', 'updated')),
    actor text NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, agent_id)
        REFERENCES agent_registry (tenant_id, agent_id)
);

CREATE INDEX agent_registry_audit_tenant_time
    ON agent_registry_audit (tenant_id, occurred_at DESC);
