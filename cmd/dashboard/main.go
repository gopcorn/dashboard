// Command dashboard is a web dashboard for a fleet of gopcorn kernels.
//
//	dashboard               run the server
//	dashboard reset-admin   set a new one-time password for the admin (when nobody can sign in)
//	dashboard version
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/opstats"
	"github.com/gopcorn/dashboard/internal/secrets"
	"github.com/gopcorn/dashboard/internal/store"
	"github.com/gopcorn/dashboard/internal/web"
)

// version is set at build time: -ldflags "-X main.version=1.0.0".
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "", "serve":
		err = serve(log)
	case "reset-admin":
		err = resetAdmin(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("unknown command %q (use: serve, reset-admin, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dashboard:", err)
		os.Exit(1)
	}
}

func serve(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	box, err := secrets.New(cfg.SecretKey)
	if err != nil {
		return err
	}
	policy, err := auth.NewPolicy(cfg.Blocklist)
	if err != nil {
		return err
	}
	if err := bootstrapAdmin(ctx, st, cfg, log); err != nil {
		return err
	}
	if err := syncKernels(ctx, st, box, cfg); err != nil {
		return err
	}

	hist := newHistory(st, cfg, log)
	fl := fleet.NewFleet(nil)
	if cfg.HistoryOn {
		fl = fleet.NewFleet(hist.add)
	}
	rows, err := st.ListKernels(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		tok, err := box.Open(r.TokenEnc, "kernel:"+r.Name)
		if err != nil {
			return fmt.Errorf("kernel %s: the stored token cannot be opened: is DASHBOARD_SECRET_KEY the key that was used before? (%w)", r.Name, err)
		}
		n, err := fleet.New(fleet.Options{Name: r.Name, URL: r.URL, Token: string(tok), CAFile: r.CAFile, Cert: r.Cert, Key: r.Key, Insecure: r.Insecure, MetricsPath: r.MetricsPath})
		if err != nil {
			return err
		}
		for _, k := range cfg.Kernels {
			if k.Name != r.Name {
				continue
			}
			for _, p := range k.FeatureLogs {
				pn, err := fleet.New(fleet.Options{Name: r.Name, URL: p.URL, Token: p.Token, CAFile: r.CAFile, Cert: r.Cert, Key: r.Key, Insecure: r.Insecure})
				if err != nil {
					return err
				}
				n.AddFeatureLogs(pn)
			}
		}
		fl.Add(n)
	}
	if len(rows) == 0 {
		log.Warn("no kernels are set up: set DASHBOARD_KERNELS_FILE or DASHBOARD_KERNELS")
	}

	srv, err := web.New(cfg, st, fl, policy, log)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Addr: cfg.Addr, Handler: srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	go fl.Run(ctx)
	pollDone := make(chan struct{})
	if cfg.HistoryOn {
		go hist.run(ctx)
		// Once a minute: the latency and the errors of each operation (from /metrics), and the state of each kernel.
		go func() {
			defer close(pollDone)
			opstats.New(fl, st, log).Run(ctx)
		}()
	} else {
		close(pollDone)
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "origin", cfg.Origin, "tls", cfg.TLSCert != "", "kernels", len(rows), "version", version)
		if cfg.TLSCert != "" {
			errc <- httpSrv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
		} else {
			if !cfg.Dev {
				log.Warn("serving plain HTTP: TLS must end at a proxy in front of the dashboard")
			}
			errc <- httpSrv.ListenAndServe()
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = httpSrv.Shutdown(sctx)
	if errors.Is(err, context.DeadlineExceeded) { // live streams do not end by themselves
		err = httpSrv.Close()
	}
	select { // the poller stops its reads at once, and may finish a write
	case <-pollDone:
	case <-time.After(10 * time.Second):
	}
	return err
}

// bootstrapAdmin makes the first admin from the config when the database has no users.
func bootstrapAdmin(ctx context.Context, st *store.Store, cfg *config.Config, log *slog.Logger) error {
	n, err := st.UserCount(ctx)
	if err != nil || n > 0 {
		return err
	}
	if cfg.AdminPass == "" {
		return errors.New("there are no users yet: set DASHBOARD_ADMIN_PASSWORD (or DASHBOARD_ADMIN_PASSWORD_FILE) for the first admin. It must be changed at the first sign in")
	}
	h, err := auth.HashPassword(cfg.AdminPass)
	if err != nil {
		return err
	}
	if _, err := st.CreateUser(ctx, cfg.AdminUser, h, web.RoleAdmin, true); err != nil {
		return err
	}
	log.Info("created the first admin: sign in and change the password", "user", cfg.AdminUser)
	return nil
}

// syncKernels writes the kernels of the config to the registry, with the tokens sealed.
func syncKernels(ctx context.Context, st *store.Store, box *secrets.Box, cfg *config.Config) error {
	orDefault := func(v, d string) string {
		if v != "" {
			return v
		}
		return d
	}
	rows := make([]store.KernelRow, 0, len(cfg.Kernels))
	for _, k := range cfg.Kernels {
		rows = append(rows, store.KernelRow{
			Name: k.Name, URL: k.URL, TokenEnc: box.Seal([]byte(k.Token), "kernel:"+k.Name),
			CAFile: orDefault(k.CAFile, cfg.DefaultCA), Cert: orDefault(k.ClientCert, cfg.DefaultCert), Key: orDefault(k.ClientKey, cfg.DefaultKey), Insecure: k.Insecure,
			MetricsPath: k.MetricsPath,
		})
	}
	return st.SyncKernels(ctx, rows)
}

// resetAdmin gives a user a new one-time password, makes the user an enabled admin, and ends the sessions.
// It creates the user if there is none with that name. Run it on the machine that runs the dashboard.
func resetAdmin(args []string) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	name := cfg.AdminUser
	if len(args) > 0 {
		name = args[0]
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	pw := auth.GeneratePassword()
	h, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	u, err := st.UserByName(ctx, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if u, err = st.CreateUser(ctx, name, h, web.RoleAdmin, true); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := st.SetPassword(ctx, u.ID, h, true); err != nil {
			return err
		}
		if err := st.UpdateUser(ctx, u.ID, web.RoleAdmin, false); err != nil {
			return err
		}
		_ = st.DeleteUserSessions(ctx, u.ID, nil)
	}
	_ = st.ClearFailures(ctx, "user:"+name)
	_ = st.AddAudit(ctx, "cli", "user.reset_admin", u.Username, "", nil)
	fmt.Printf("User:     %s\nPassword: %s\n\nThis password works once: the dashboard asks for a new one at the first sign in.\n", u.Username, pw)
	return nil
}
