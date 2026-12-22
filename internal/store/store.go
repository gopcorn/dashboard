// Package store keeps the dashboard's data in PostgreSQL: users, sessions, passkeys,
// the registry of kernels, the audit log, the history of the numbers and silences.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store is a pool of connections with the dashboard's queries.
type Store struct{ pool *pgxpool.Pool }

// Open connects, runs the migrations that have not run yet and returns the store.
// Several dashboards can start at once: a lock lets one of them migrate.
func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: %w", err)
	}
	s := &Store{pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the pool.
func (s *Store) Close() { s.pool.Close() }

// Exec runs a statement. The tests use it to empty tables.
func (s *Store) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := s.pool.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

// Ping checks the database, for /readyz.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(7351902)`); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock(7351902)`)
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, name).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sqlText, _ := migrationFiles.ReadFile("migrations/" + name)
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlText)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ---------- users ----------

// User is a person who can sign in.
type User struct {
	ID         string
	Username   string
	Hash       string
	Role       string
	MustChange bool
	Disabled   bool
	CreatedAt  time.Time
	LastLogin  *time.Time
}

const userCols = `id::text, username, password_hash, role, must_change, disabled, created_at, last_login`

func scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.Hash, &u.Role, &u.MustChange, &u.Disabled, &u.CreatedAt, &u.LastLogin)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

func (s *Store) UserCount(ctx context.Context) (n int, err error) {
	err = s.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return
}

// CreateUser adds a user. The user name is unique, ignoring case.
func (s *Store) CreateUser(ctx context.Context, username, hash, role string, mustChange bool) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role, must_change) VALUES ($1,$2,$3,$4) RETURNING `+userCols, username, hash, role, mustChange))
	if err != nil && strings.Contains(err.Error(), "users_username") {
		return nil, errors.New("that user name is taken")
	}
	return u, err
}

func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE lower(username) = lower($1)`, name))
}

func (s *Store) UserByID(ctx context.Context, id string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1::uuid`, id))
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY lower(username)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// SetPassword stores a new hash. mustChange is true for a one-time password set by an admin.
func (s *Store) SetPassword(ctx context.Context, id, hash string, mustChange bool) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET password_hash = $2, must_change = $3 WHERE id = $1::uuid`, id, hash, mustChange)
	return err
}

func (s *Store) TouchLogin(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET last_login = now() WHERE id = $1::uuid`, id)
	return err
}

// adminsLeft counts enabled admins other than id.
func (s *Store) adminsLeft(ctx context.Context, tx pgx.Tx, id string) (n int, err error) {
	err = tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'admin' AND NOT disabled AND id <> $1::uuid`, id).Scan(&n)
	return
}

// ErrLastAdmin is returned when a change would leave nobody who can manage users.
var ErrLastAdmin = errors.New("this is the last enabled admin")

// UpdateUser changes the role and the disabled flag. It never removes the last enabled admin.
func (s *Store) UpdateUser(ctx context.Context, id, role string, disabled bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if role != "admin" || disabled {
			if n, err := s.adminsLeft(ctx, tx, id); err != nil {
				return err
			} else if n == 0 {
				var isAdmin bool
				_ = tx.QueryRow(ctx, `SELECT role = 'admin' AND NOT disabled FROM users WHERE id = $1::uuid`, id).Scan(&isAdmin)
				if isAdmin {
					return ErrLastAdmin
				}
			}
		}
		_, err := tx.Exec(ctx, `UPDATE users SET role = $2, disabled = $3 WHERE id = $1::uuid`, id, role, disabled)
		if err == nil && disabled {
			_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1::uuid`, id)
		}
		return err
	})
}

func (s *Store) DeleteUser(ctx context.Context, id string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var isAdmin bool
		if err := tx.QueryRow(ctx, `SELECT role = 'admin' AND NOT disabled FROM users WHERE id = $1::uuid`, id).Scan(&isAdmin); err != nil {
			return ErrNotFound
		}
		if isAdmin {
			if n, err := s.adminsLeft(ctx, tx, id); err != nil {
				return err
			} else if n == 0 {
				return ErrLastAdmin
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1::uuid`, id)
		return err
	})
}

// ---------- sessions ----------

// Session is a signed-in browser.
type Session struct {
	User      User
	CSRF      string
	CreatedAt time.Time
	LastSeen  time.Time
	ExpiresAt time.Time
	Method    string
}

func (s *Store) CreateSession(ctx context.Context, idHash []byte, userID, csrf, ip, ua, method string, expires time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO sessions (id_hash, user_id, csrf, ip, user_agent, method, expires_at) VALUES ($1,$2::uuid,$3,$4,$5,$6,$7)`,
		idHash, userID, csrf, ip, truncate(ua, 300), method, expires)
	return err
}

// GetSession returns the session if it exists, has not passed its maximum age and was used within idle.
func (s *Store) GetSession(ctx context.Context, idHash []byte, idle time.Duration) (*Session, error) {
	var ss Session
	u := &ss.User
	err := s.pool.QueryRow(ctx, `SELECT s.csrf, s.created_at, s.last_seen, s.expires_at, s.method,
		u.id::text, u.username, u.password_hash, u.role, u.must_change, u.disabled, u.created_at, u.last_login
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.id_hash = $1 AND s.expires_at > now() AND s.last_seen > now() - $2::interval AND NOT u.disabled`,
		idHash, fmt.Sprintf("%d seconds", int(idle.Seconds()))).
		Scan(&ss.CSRF, &ss.CreatedAt, &ss.LastSeen, &ss.ExpiresAt, &ss.Method, &u.ID, &u.Username, &u.Hash, &u.Role, &u.MustChange, &u.Disabled, &u.CreatedAt, &u.LastLogin)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &ss, err
}

func (s *Store) TouchSession(ctx context.Context, idHash []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE sessions SET last_seen = now() WHERE id_hash = $1`, idHash)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, idHash []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE id_hash = $1`, idHash)
	return err
}

// DeleteUserSessions ends every session of a user, except the one in keep (may be nil).
func (s *Store) DeleteUserSessions(ctx context.Context, userID string, keep []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1::uuid AND ($2::bytea IS NULL OR id_hash <> $2)`, userID, keep)
	return err
}

// ---------- passkeys ----------

// Passkey is a registered WebAuthn credential.
type Passkey struct {
	ID         int64
	UserID     string
	CredID     []byte
	Credential []byte // JSON of the webauthn credential
	Name       string
	CreatedAt  time.Time
	LastUsed   *time.Time
}

func (s *Store) AddPasskey(ctx context.Context, userID string, credID, credJSON []byte, name string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO passkeys (user_id, cred_id, credential, name) VALUES ($1::uuid,$2,$3,$4)`, userID, credID, credJSON, truncate(name, 80))
	return err
}

func (s *Store) ListPasskeys(ctx context.Context, userID string) ([]Passkey, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, user_id::text, cred_id, credential, name, created_at, last_used FROM passkeys WHERE user_id = $1::uuid ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Passkey
	for rows.Next() {
		var p Passkey
		if err := rows.Scan(&p.ID, &p.UserID, &p.CredID, &p.Credential, &p.Name, &p.CreatedAt, &p.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PasskeyByCred finds the user who owns a credential.
func (s *Store) PasskeyByCred(ctx context.Context, credID []byte) (*Passkey, error) {
	var p Passkey
	err := s.pool.QueryRow(ctx, `SELECT id, user_id::text, cred_id, credential, name, created_at, last_used FROM passkeys WHERE cred_id = $1`, credID).
		Scan(&p.ID, &p.UserID, &p.CredID, &p.Credential, &p.Name, &p.CreatedAt, &p.LastUsed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &p, err
}

func (s *Store) UpdatePasskey(ctx context.Context, credID, credJSON []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE passkeys SET credential = $2, last_used = now() WHERE cred_id = $1`, credID, credJSON)
	return err
}

func (s *Store) DeletePasskey(ctx context.Context, userID string, id int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM passkeys WHERE id = $1 AND user_id = $2::uuid`, id, userID)
	return err
}

// PutCeremony keeps the state of one WebAuthn registration or sign-in for 5 minutes.
func (s *Store) PutCeremony(ctx context.Context, id string, data []byte) error {
	_, _ = s.pool.Exec(ctx, `DELETE FROM ceremonies WHERE expires_at < now()`)
	_, err := s.pool.Exec(ctx, `INSERT INTO ceremonies (id, data, expires_at) VALUES ($1,$2,now() + interval '5 minutes')`, id, data)
	return err
}

// TakeCeremony returns and removes the state, once.
func (s *Store) TakeCeremony(ctx context.Context, id string) ([]byte, error) {
	var data []byte
	err := s.pool.QueryRow(ctx, `DELETE FROM ceremonies WHERE id = $1 AND expires_at > now() RETURNING data`, id).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}

// ---------- sign-in limits ----------

// Failures returns how many sign-ins failed in a row for a key and until when the key is locked.
func (s *Store) Failures(ctx context.Context, key string) (n int, lockedUntil time.Time, err error) {
	var lu *time.Time
	err = s.pool.QueryRow(ctx, `SELECT fails, locked_until FROM login_failures WHERE key = $1`, key).Scan(&n, &lu)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if lu != nil {
		lockedUntil = *lu
	}
	return
}

// RecordFailure counts one failure and returns the new count. lock is how long the key stays locked (0 = not locked).
func (s *Store) RecordFailure(ctx context.Context, key string, lockFor func(n int) time.Duration) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO login_failures (key, fails) VALUES ($1, 1)
			ON CONFLICT (key) DO UPDATE SET fails = CASE WHEN login_failures.updated_at < now() - interval '1 day' THEN 1 ELSE login_failures.fails + 1 END, updated_at = now()
			RETURNING fails`, key).Scan(&n); err != nil {
			return err
		}
		if d := lockFor(n); d > 0 {
			_, err := tx.Exec(ctx, `UPDATE login_failures SET locked_until = now() + $2::interval WHERE key = $1`, key, fmt.Sprintf("%d seconds", int(d.Seconds())))
			return err
		}
		return nil
	})
	return n, err
}

func (s *Store) ClearFailures(ctx context.Context, key string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM login_failures WHERE key = $1`, key)
	return err
}

// ---------- kernels ----------

// KernelRow is a kernel in the registry. The token is sealed.
type KernelRow struct {
	Name, URL         string
	TokenEnc          []byte
	CAFile, Cert, Key string
	Insecure          bool
	MetricsPath       string // where the kernel serves its Prometheus text; "" means /metrics
}

// SyncKernels makes the registry equal to rows: rows are added or updated, and kernels that are no longer listed are removed.
func (s *Store) SyncKernels(ctx context.Context, rows []KernelRow) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		names := make([]string, 0, len(rows))
		for _, r := range rows {
			names = append(names, r.Name)
			if r.MetricsPath == "" {
				r.MetricsPath = "/metrics"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO kernels (name, url, token_enc, ca_file, client_cert, client_key, insecure, metrics_path) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
				ON CONFLICT (name) DO UPDATE SET url=$2, token_enc=$3, ca_file=$4, client_cert=$5, client_key=$6, insecure=$7, metrics_path=$8, updated_at=now()`,
				r.Name, r.URL, r.TokenEnc, r.CAFile, r.Cert, r.Key, r.Insecure, r.MetricsPath); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM kernels WHERE NOT (name = ANY($1))`, names)
		return err
	})
}

func (s *Store) ListKernels(ctx context.Context) ([]KernelRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT name, url, token_enc, ca_file, client_cert, client_key, insecure, metrics_path FROM kernels ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KernelRow
	for rows.Next() {
		var r KernelRow
		if err := rows.Scan(&r.Name, &r.URL, &r.TokenEnc, &r.CAFile, &r.Cert, &r.Key, &r.Insecure, &r.MetricsPath); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- audit ----------

// AuditRow is one thing that a person or the dashboard did.
type AuditRow struct {
	ID     int64
	At     time.Time
	Actor  string
	Action string
	Target string
	IP     string
	Detail []byte
}

func (s *Store) AddAudit(ctx context.Context, actor, action, target, ip string, detailJSON []byte) error {
	if len(detailJSON) == 0 {
		detailJSON = []byte(`{}`)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO audit (actor, action, target, ip, detail) VALUES ($1,$2,$3,$4,$5)`, actor, action, target, ip, detailJSON)
	return err
}

func (s *Store) ListAudit(ctx context.Context, actor, action string, limit int) ([]AuditRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, at, actor, action, target, ip, detail FROM audit
		WHERE ($1 = '' OR actor = $1) AND ($2 = '' OR action LIKE $2 || '%') ORDER BY id DESC LIMIT $3`, actor, action, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.ID, &r.At, &r.Actor, &r.Action, &r.Target, &r.IP, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAuditTargets returns the newest changes sent to the kernels (act.*) whose target is exact, or starts with
// one of prefixes, at most limit.
func (s *Store) ListAuditTargets(ctx context.Context, exact string, prefixes []string, limit int) ([]AuditRow, error) {
	if prefixes == nil {
		prefixes = []string{}
	}
	rows, err := s.pool.Query(ctx, `SELECT id, at, actor, action, target, ip, detail FROM audit
		WHERE action LIKE 'act.%' AND (target = $1 OR EXISTS (SELECT 1 FROM unnest($2::text[]) p WHERE left(target, length(p)) = p))
		ORDER BY id DESC LIMIT $3`, exact, prefixes, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.ID, &r.At, &r.Actor, &r.Action, &r.Target, &r.IP, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAuditRange returns the entries from from to to, the newest first, at most limit. An entry whose action
// matches one of the LIKE patterns in skip is left out. When kernel is not "", an action sent to kernels
// (act.*) counts only if it went to that kernel.
func (s *Store) ListAuditRange(ctx context.Context, from, to time.Time, skip []string, kernel string, limit int) ([]AuditRow, error) {
	if skip == nil {
		skip = []string{}
	}
	rows, err := s.pool.Query(ctx, `SELECT id, at, actor, action, target, ip, detail FROM audit
		WHERE at >= $1 AND at <= $2 AND NOT (action LIKE ANY($3::text[]))
		AND ($4 = '' OR action NOT LIKE 'act.%' OR jsonb_exists(detail->'kernels', $4))
		ORDER BY at DESC, id DESC LIMIT $5`, from, to, skip, kernel, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.ID, &r.At, &r.Actor, &r.Action, &r.Target, &r.IP, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- history of the numbers ----------

// Sample is the rates of one feature of one kernel over one step.
type Sample struct {
	Kernel, Feature string
	Res             int // seconds: 1 or 60
	T               time.Time
	Calls, C4, C5   float64
	InFlight        float64
}

// AddSamples stores samples; one that exists already is replaced.
func (s *Store) AddSamples(ctx context.Context, in []Sample) error {
	if len(in) == 0 {
		return nil
	}
	b := &pgx.Batch{}
	for _, x := range in {
		b.Queue(`INSERT INTO samples (kernel, feature, res, t, calls, c4, c5, in_flight) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (kernel, feature, res, t) DO UPDATE SET calls=$5, c4=$6, c5=$7, in_flight=$8`, x.Kernel, x.Feature, x.Res, x.T, x.Calls, x.C4, x.C5, x.InFlight)
	}
	br := s.pool.SendBatch(ctx, b)
	defer br.Close()
	for range in {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// RollUp turns the 1 second samples of the minutes that are over into 1 minute samples (the mean rate of the minute).
func (s *Store) RollUp(ctx context.Context, upTo time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO samples (kernel, feature, res, t, calls, c4, c5, in_flight)
		SELECT kernel, feature, 60, date_trunc('minute', t), avg(calls), avg(c4), avg(c5), avg(in_flight)
		FROM samples WHERE res = 1 AND t >= $1::timestamptz - interval '2 hours' AND t < date_trunc('minute', $1::timestamptz)
		GROUP BY kernel, feature, date_trunc('minute', t)
		ON CONFLICT (kernel, feature, res, t) DO NOTHING`, upTo)
	return err
}

// Prune deletes 1 second samples older than an hour, and 1 minute samples (the rates, the operation
// samples and the kernel samples) older than days.
func (s *Store) Prune(ctx context.Context, now time.Time, days int) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM samples WHERE res = 1 AND t < $1`, now.Add(-time.Hour)); err != nil {
		return err
	}
	keep := now.Add(-time.Duration(days) * 24 * time.Hour)
	if _, err := s.pool.Exec(ctx, `DELETE FROM samples WHERE res = 60 AND t < $1`, keep); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM op_samples WHERE minute < $1`, keep); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM kernel_samples WHERE minute < $1`, keep); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM silences WHERE until < $1`, now)
	return err
}

// Point is one point of a series: the sum over the kernels asked for.
type Point struct {
	T                       time.Time
	Calls, C4, C5, InFlight float64
}

// Series returns the history for a range, summed over kernels (kernel "" = all) and features (feature "" = all).
func (s *Store) Series(ctx context.Context, kernel, feature string, res int, from, to time.Time) ([]Point, error) {
	rows, err := s.pool.Query(ctx, `SELECT t, sum(calls), sum(c4), sum(c5), sum(in_flight) FROM samples
		WHERE res = $1 AND t >= $2 AND t <= $3 AND ($4 = '' OR kernel = $4) AND ($5 = '' OR feature = $5)
		GROUP BY t ORDER BY t`, res, from, to, kernel, feature)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Point
	for rows.Next() {
		var p Point
		if err := rows.Scan(&p.T, &p.Calls, &p.C4, &p.C5, &p.InFlight); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Features returns the names of the features that have samples (kernel "" = any kernel): one-minute samples
// of the last 24 hours, and one second samples of the last 2 minutes, so a new feature shows before its first
// minute is over. The row with no feature (the in-flight number of a kernel) does not count.
func (s *Store) Features(ctx context.Context, kernel string, now time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT feature FROM samples
		WHERE feature <> '' AND ($1 = '' OR kernel = $1)
		AND ((res = 60 AND t >= $2) OR (res = 1 AND t >= $3))
		ORDER BY feature`, kernel, now.Add(-24*time.Hour), now.Add(-2*time.Minute))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ---------- silences ----------

// Silence mutes the notice of an alert rule on one kernel until a time.
type Silence struct {
	ID     int64
	Kernel string
	Rule   string
	Until  time.Time
	By     string
	Reason string
}

func (s *Store) AddSilence(ctx context.Context, kernel, rule, by, reason string, until time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO silences (kernel, rule, until, by_user, reason) VALUES ($1,$2,$3,$4,$5)`, kernel, rule, until, by, reason)
	return err
}

func (s *Store) ActiveSilences(ctx context.Context) ([]Silence, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, kernel, rule, until, by_user, reason FROM silences WHERE until > now() ORDER BY until`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Silence
	for rows.Next() {
		var x Silence
		if err := rows.Scan(&x.ID, &x.Kernel, &x.Rule, &x.Until, &x.By, &x.Reason); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) DeleteSilence(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM silences WHERE id = $1`, id)
	return err
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
