-- Where the latency poller reads the Prometheus text of a kernel.
ALTER TABLE kernels ADD COLUMN metrics_path text NOT NULL DEFAULT '/metrics';

-- The upper bounds, in seconds, of the latency buckets of a kernel, stored once. A row of op_samples
-- names its bounds, so a kernel with other bounds (or bounds that changed at a restart) is never mixed up.
-- The last bucket of a row is +Inf and has no bound here.
CREATE TABLE op_bounds (
    id     smallserial PRIMARY KEY,
    bounds double precision[] NOT NULL UNIQUE
);

-- What one operation of one kernel did in one minute: the growth of the kernel's running totals
-- between two reads of /metrics. Only minutes with calls have a row. span_seconds is the time between
-- the two reads (60 normally, more after a read that failed): calls / span_seconds is the rate.
-- Every number is a sum, so rows add up exactly across kernels and minutes.
CREATE TABLE op_samples (
    kernel       text NOT NULL,
    feature      text NOT NULL,
    op           text NOT NULL,
    minute       timestamptz NOT NULL,
    span_seconds double precision NOT NULL,
    calls        bigint NOT NULL,
    errors_4xx   bigint NOT NULL,
    errors_5xx   bigint NOT NULL,
    codes        jsonb NOT NULL DEFAULT '{}', -- "409 insufficient_funds" -> count, status 400 and up
    sum_seconds  double precision NOT NULL,
    bounds_id    smallint NOT NULL REFERENCES op_bounds (id),
    buckets      bigint[] NOT NULL,            -- calls per bucket, not cumulative; one more than the bounds
    restarted    boolean NOT NULL DEFAULT false, -- the kernel restarted between the two reads
    PRIMARY KEY (kernel, feature, op, minute)
);
CREATE INDEX op_samples_minute ON op_samples (minute);

-- One row for each kernel and minute, from the live stream.
CREATE TABLE kernel_samples (
    kernel         text NOT NULL,
    minute         timestamptz NOT NULL,
    alerts_firing  int NOT NULL,
    dropped_events bigint NOT NULL, -- stream events that the kernel dropped for this dashboard in the minute
    uptime_seconds double precision NOT NULL,
    restarts       int NOT NULL,    -- restarts that the dashboard saw in the minute (a new start time in the stream hello)
    PRIMARY KEY (kernel, minute)
);
CREATE INDEX kernel_samples_minute ON kernel_samples (minute);
