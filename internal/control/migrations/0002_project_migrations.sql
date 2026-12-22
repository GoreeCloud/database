-- Versioned migrations of project databases. Holds names and digests, not SQL.
ALTER TABLE control.operations DROP CONSTRAINT operations_kind_check;
ALTER TABLE control.operations ADD CONSTRAINT operations_kind_check
    CHECK (kind IN ('provision', 'rollback', 'migrate'));

-- Digest of the request's content, so one ID cannot be reused for other files.
ALTER TABLE control.operations ADD COLUMN request text NOT NULL DEFAULT '';

CREATE TABLE control.project_migrations (
    project    text NOT NULL REFERENCES control.projects (slug) ON DELETE CASCADE,
    version    integer NOT NULL CHECK (version > 0),
    name       text NOT NULL,
    digest     text NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    state      text NOT NULL CHECK (state IN ('running', 'applied')),
    operation  uuid NOT NULL REFERENCES control.operations (id),
    started_at timestamptz NOT NULL DEFAULT now(),
    applied_at timestamptz,
    PRIMARY KEY (project, version)
);
