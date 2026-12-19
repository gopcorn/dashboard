package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// These tests need a PostgreSQL database that they may fill: set DASHBOARD_TEST_DATABASE_URL.
func testStore(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("DASHBOARD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("DASHBOARD_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	for _, tbl := range []string{"sessions", "passkeys", "ceremonies", "login_failures", "kernels", "audit", "samples", "silences", "users"} {
		if _, err := s.pool.Exec(ctx, "DELETE FROM "+tbl); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestUsersAndLastAdmin(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	admin, err := s.CreateUser(ctx, "Alice", "hash", "admin", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, "alice", "hash", "viewer", true); err == nil {
		t.Error("a user name that differs only in case was accepted")
	}
	if u, err := s.UserByName(ctx, "ALICE"); err != nil || u.ID != admin.ID || !u.MustChange {
		t.Errorf("lookup ignoring case: %v %v", u, err)
	}
	if err := s.UpdateUser(ctx, admin.ID, "viewer", false); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("demoting the last admin: %v", err)
	}
	if err := s.UpdateUser(ctx, admin.ID, "admin", true); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("disabling the last admin: %v", err)
	}
	if err := s.DeleteUser(ctx, admin.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("deleting the last admin: %v", err)
	}
	bob, _ := s.CreateUser(ctx, "bob", "hash", "admin", false)
	if err := s.UpdateUser(ctx, admin.ID, "viewer", false); err != nil {
		t.Errorf("demoting one of two admins: %v", err)
	}
	if err := s.DeleteUser(ctx, bob.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("deleting the only admin left: %v", err)
	}
}

func TestSessionsExpire(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	u, _ := s.CreateUser(ctx, "carol", "hash", "viewer", false)
	if err := s.CreateSession(ctx, []byte("a"), u.ID, "csrf", "1.2.3.4", "ua", "password", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, []byte("a"), 30*time.Minute); err != nil {
		t.Errorf("fresh session: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE sessions SET last_seen = now() - interval '31 minutes'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, []byte("a"), 30*time.Minute); !errors.Is(err, ErrNotFound) {
		t.Errorf("idle session: %v", err)
	}
	_ = s.TouchSession(ctx, []byte("a"))
	if _, err := s.pool.Exec(ctx, `UPDATE sessions SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, []byte("a"), 30*time.Minute); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session: %v", err)
	}
	// A disabled user's sessions stop working at once, and a second admin keeps the dashboard manageable.
	_, _ = s.CreateUser(ctx, "root", "hash", "admin", false)
	_ = s.CreateSession(ctx, []byte("b"), u.ID, "csrf", "", "", "password", time.Now().Add(time.Hour))
	_ = s.UpdateUser(ctx, u.ID, "viewer", true)
	if _, err := s.GetSession(ctx, []byte("b"), time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("session of a disabled user: %v", err)
	}
}

func TestFailuresLockAndReset(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	lock := func(n int) time.Duration {
		if n >= 3 {
			return time.Minute
		}
		return 0
	}
	for i := 1; i <= 3; i++ {
		if n, err := s.RecordFailure(ctx, "user:x", lock); err != nil || n != i {
			t.Fatalf("failure %d: n=%d err=%v", i, n, err)
		}
	}
	n, until, _ := s.Failures(ctx, "user:x")
	if n != 3 || time.Until(until) < 50*time.Second {
		t.Errorf("n=%d until=%v", n, until)
	}
	_ = s.ClearFailures(ctx, "user:x")
	if n, _, _ := s.Failures(ctx, "user:x"); n != 0 {
		t.Errorf("after clear n=%d", n)
	}
}

func TestKernelsSamplesAndCeremonies(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	if err := s.SyncKernels(ctx, []KernelRow{{Name: "a", URL: "https://a", TokenEnc: []byte("x")}, {Name: "b", URL: "https://b", TokenEnc: []byte("y")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncKernels(ctx, []KernelRow{{Name: "b", URL: "https://b2", TokenEnc: []byte("z")}}); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.ListKernels(ctx)
	if len(rows) != 1 || rows[0].Name != "b" || rows[0].URL != "https://b2" || string(rows[0].TokenEnc) != "z" {
		t.Errorf("kernels = %+v", rows)
	}

	base := time.Now().Truncate(time.Minute).Add(-5 * time.Minute)
	var in []Sample
	for i := 0; i < 120; i++ {
		in = append(in, Sample{Kernel: "b", Feature: "shop", Res: 1, T: base.Add(time.Duration(i) * time.Second), Calls: 10, C5: 1})
		in = append(in, Sample{Kernel: "b", Feature: "", Res: 1, T: base.Add(time.Duration(i) * time.Second), InFlight: 3})
	}
	if err := s.AddSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.RollUp(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	pts, err := s.Series(ctx, "b", "", 60, base.Add(-time.Minute), time.Now())
	if err != nil || len(pts) < 2 || pts[0].Calls != 10 || pts[0].C5 != 1 || pts[0].InFlight != 3 {
		t.Errorf("minute series = %+v, %v", pts, err)
	}
	if one, _ := s.Series(ctx, "", "nothing", 1, base, time.Now()); len(one) != 0 {
		t.Errorf("a feature that does not exist has points: %v", one)
	}
	if err := s.Prune(ctx, time.Now().Add(2*time.Hour), 30); err != nil {
		t.Fatal(err)
	}
	if left, _ := s.Series(ctx, "b", "", 1, base.Add(-time.Hour), time.Now()); len(left) != 0 {
		t.Errorf("1 second samples older than an hour were kept: %d", len(left))
	}

	if err := s.PutCeremony(ctx, "c1", []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if b, err := s.TakeCeremony(ctx, "c1"); err != nil || string(b) != `{"a": 1}` {
		t.Errorf("take: %q %v", b, err)
	}
	if _, err := s.TakeCeremony(ctx, "c1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a ceremony can be taken only once: %v", err)
	}
}
