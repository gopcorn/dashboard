CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    username      text NOT NULL,
    password_hash text NOT NULL,
    role          text NOT NULL CHECK (role IN ('viewer', 'operator', 'admin')),
    must_change   boolean NOT NULL DEFAULT true,
    disabled      boolean NOT NULL DEFAULT false,
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_login    timestamptz
);
CREATE UNIQUE INDEX users_username ON users (lower(username));

CREATE TABLE sessions (
    id_hash    bytea PRIMARY KEY,
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    csrf       text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_seen  timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    ip         text NOT NULL DEFAULT '',
    user_agent text NOT NULL DEFAULT '',
    method     text NOT NULL DEFAULT 'password'
);
CREATE INDEX sessions_user ON sessions (user_id);

CREATE TABLE passkeys (
    id         bigserial PRIMARY KEY,
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    cred_id    bytea NOT NULL UNIQUE,
    credential jsonb NOT NULL,
    name       text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used  timestamptz
);
CREATE INDEX passkeys_user ON passkeys (user_id);

CREATE TABLE ceremonies (
    id         text PRIMARY KEY,
    data       jsonb NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE TABLE login_failures (
    key          text PRIMARY KEY,
    fails        int NOT NULL,
    locked_until timestamptz,
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE kernels (
    name        text PRIMARY KEY,
    url         text NOT NULL,
    token_enc   bytea NOT NULL,
    ca_file     text NOT NULL DEFAULT '',
    client_cert text NOT NULL DEFAULT '',
    client_key  text NOT NULL DEFAULT '',
    insecure    boolean NOT NULL DEFAULT false,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE audit (
    id     bigserial PRIMARY KEY,
    at     timestamptz NOT NULL DEFAULT now(),
    actor  text NOT NULL,
    action text NOT NULL,
    target text NOT NULL DEFAULT '',
    ip     text NOT NULL DEFAULT '',
    detail jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_at ON audit (at DESC);

-- res is the step in seconds: 1 or 60. kernel '' with feature '' would be the whole fleet, which is summed when read.
CREATE TABLE samples (
    kernel    text NOT NULL,
    feature   text NOT NULL,
    res       smallint NOT NULL,
    t         timestamptz NOT NULL,
    calls     double precision NOT NULL,
    c4        double precision NOT NULL,
    c5        double precision NOT NULL,
    in_flight double precision NOT NULL,
    PRIMARY KEY (kernel, feature, res, t)
);
CREATE INDEX samples_t ON samples (res, t);

CREATE TABLE silences (
    id         bigserial PRIMARY KEY,
    kernel     text NOT NULL,
    rule       text NOT NULL,
    until      timestamptz NOT NULL,
    by_user    text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX silences_until ON silences (until);
