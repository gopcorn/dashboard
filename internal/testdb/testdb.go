// Package testdb gives each test package its own PostgreSQL database, so that packages that run at the
// same time (go test ./... runs them in parallel) do not empty the tables of each other.
package testdb

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	mu      sync.Mutex
	created = map[string]string{}
)

// URL returns the address of a database for the test package name: the database of
// DASHBOARD_TEST_DATABASE_URL with "_name" after its name. It makes the database the first time.
// It skips the test when the variable is not set.
func URL(t *testing.T, name string) string {
	t.Helper()
	base := os.Getenv("DASHBOARD_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("DASHBOARD_TEST_DATABASE_URL is not set")
	}
	mu.Lock()
	defer mu.Unlock()
	if u, ok := created[name]; ok {
		return u
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("DASHBOARD_TEST_DATABASE_URL: %v", err)
	}
	db := strings.TrimPrefix(u.Path, "/")
	if db == "" {
		db = "postgres"
	}
	db += "_" + name
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{db}.Sanitize())
	var pe *pgconn.PgError
	if err != nil && !(errors.As(err, &pe) && pe.Code == "42P04") { // 42P04: the database exists
		t.Fatal(err)
	}
	u.Path = "/" + db
	created[name] = u.String()
	return created[name]
}
