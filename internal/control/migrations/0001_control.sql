-- Control catalog. Holds names and states only: no credentials and no project data.
CREATE TABLE control.settings (
    singleton   boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    environment text NOT NULL
);

CREATE TABLE control.projects (
    slug       text PRIMARY KEY CHECK (slug ~ '^[a-z][a-z0-9_]{0,31}$'),
    state      text NOT NULL CHECK (state IN ('reserved', 'ready', 'releasing')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- The primary key makes two projects unable to reserve the same engine name.
CREATE TABLE control.resources (
    kind    text NOT NULL CHECK (kind IN ('database', 'role')),
    name    text NOT NULL,
    purpose text NOT NULL,
    project text NOT NULL REFERENCES control.projects (slug),
    PRIMARY KEY (kind, name),
    UNIQUE (project, purpose)
);

-- Operations outlive a rolled-back project, so project is not a foreign key.
CREATE TABLE control.operations (
    id          uuid PRIMARY KEY,
    kind        text NOT NULL CHECK (kind IN ('provision', 'rollback')),
    project     text NOT NULL,
    state       text NOT NULL CHECK (state IN ('running', 'failed', 'succeeded', 'superseded')),
    step        text NOT NULL DEFAULT 'reserved',
    attempts    integer NOT NULL DEFAULT 1 CHECK (attempts BETWEEN 1 AND 20),
    error_code  text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz
);

CREATE UNIQUE INDEX operations_one_open ON control.operations (project)
    WHERE state IN ('running', 'failed');

CREATE TABLE control.credential_events (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    project    text NOT NULL,
    role       text NOT NULL,
    action     text NOT NULL CHECK (action IN ('issued', 'revoked')),
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
