-- Changes requested through the administration API. Holds no token or password.
CREATE TABLE control.admin_plans (
    id          uuid PRIMARY KEY,
    person      text NOT NULL,
    application text NOT NULL,
    action      text NOT NULL CHECK (action IN ('create_project', 'disable_login', 'remove_project')),
    project     text NOT NULL,
    role        text NOT NULL DEFAULT '',
    -- What the project looked like when the plan was made.
    seen        text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    started_at  timestamptz,
    finished_at timestamptz,
    result      text
);

CREATE INDEX admin_plans_started ON control.admin_plans (started_at);

-- Who asked for what, and how it ended.
CREATE TABLE control.admin_events (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at          timestamptz NOT NULL DEFAULT now(),
    person      text NOT NULL,
    application text NOT NULL,
    action      text NOT NULL,
    project     text NOT NULL,
    plan        uuid,
    result      text NOT NULL
);

CREATE INDEX admin_events_at ON control.admin_events (at);
