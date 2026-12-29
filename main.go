package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/account"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/api"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/config"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/db"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/github"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/migrate"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/search"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/storage"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"
	"github.com/Willpatbarr/LaminarFlow-Backend/migrations"
	"github.com/Willpatbarr/LaminarFlow-Backend/web"
)

const (
	// Short on purpose: a container healthcheck that hangs is indistinguishable
	// from one that failed, but takes the whole interval to say so.
	healthcheckTimeout = 2 * time.Second

	// How long in-flight requests get to finish after a termination signal.
	shutdownTimeout = 10 * time.Second
)

func main() {
	// A HEALTHCHECK in a distroless image has no shell and no curl, so the
	// binary checks itself. Handled before anything else so it never opens a
	// database connection or reads config it does not need.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(os.Args[2:]))
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	pool, err := db.Connect(context.Background(), cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer pool.Close()

	log.Print("connected to postgres")

	if err := ensureSchema(context.Background(), pool, cfg.MigrateOnStartup); err != nil {
		log.Fatalf("schema: %v", err)
	}

	// After the schema, because it reads search_index_version. A failure is logged and
	// startup goes on: search stays stale until the next start retries (LAM-143).
	if _, err := search.NewService(pool).EnsureCurrent(context.Background()); err != nil {
		log.Printf("search: index rebuild failed, search may show old snippets until the next start: %v", err)
	}

	bundle, err := frontendFS(cfg.FrontendDir)
	if err != nil {
		log.Fatalf("frontend: %v", err)
	}

	hub := realtime.NewHub(realtime.Options{})
	files, err := storage.NewLocal(cfg.AttachmentDir)
	if err != nil {
		log.Fatalf("attachments: %v", err)
	}
	log.Printf("attachments: %s, up to %d bytes each", files.Root(), cfg.MaxAttachmentBytes)

	mux := api.NewMux(pool, bundle, hub, api.WithAttachments(files, cfg.MaxAttachmentBytes))

	// No ReadTimeout, WriteTimeout or TimeoutHandler, and that is load-bearing: GET
	// /api/v1/ws is a connection that lives for hours, and a server-wide write deadline
	// or a handler that buffers the response would end or break it. Nothing here wraps
	// the mux, so there is nothing to exempt the route from. If a timeout is ever added,
	// the change feed must be carved out of it (ADR 0005).
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: mux}

	// SIGTERM is what `docker stop` sends. Without handling it the process died with
	// every socket open and no close frame, which a browser reads as a network failure
	// rather than a restart.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// Its own context, ended first on the way down, and waited for: a poll must not be
	// writing when the pool closes.
	pollCtx, stopPolling := context.WithCancel(context.Background())
	var polling sync.WaitGroup
	if cfg.GitHubEnabled() {
		poller := github.NewPoller(github.NewClient(github.DefaultBaseURL, cfg.GitHubToken), github.NewService(pool),
			ticket.NewService(pool), account.NewService(pool), api.NewGitHubAnnouncer(pool, hub), cfg.GitHubRepoList(), cfg.GitHubAccount)
		log.Printf("github: following %s", strings.Join(cfg.GitHubRepoList(), ", "))
		polling.Go(func() { poller.Run(pollCtx) })
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		<-stop
		stopPolling()

		// The hub first: http.Server.Shutdown does not wait for hijacked connections,
		// so a WebSocket would otherwise outlive it.
		hub.Close()

		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("laminarflow backend listening on %s", srv.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Printf("serve: %v", err)
		stopPolling()
		polling.Wait()
		hub.Close()
		pool.Close()
		os.Exit(1)
	}

	<-done
	polling.Wait()
}

// ensureSchema brings the database up to date, or refuses to start.
//
// Serving against a schema this binary does not match is the failure worth
// preventing: it does not announce itself at startup, it announces itself as a
// missing column on whichever request happens to touch the new table first.
func ensureSchema(ctx context.Context, pool *pgxpool.Pool, autoApply bool) error {
	loaded, err := migrate.Load(migrations.FS)
	if err != nil {
		return err
	}

	// Before anything else, including auto-apply: a database that is ahead of
	// this binary (an image rolled back without `migrate down`) must not be
	// served, and Up would otherwise report nothing to do and carry on.
	ahead, err := migrate.Ahead(ctx, pool, loaded)
	if err != nil {
		return err
	}
	if len(ahead) > 0 {
		return fmt.Errorf(
			"database schema is newer than this binary: applied migration(s) %s are unknown here (newest this binary knows: %04d). "+
				"Deploy a newer image, or roll the schema back with `migrate down` first",
			formatVersions(ahead), loaded[len(loaded)-1].Version)
	}

	if autoApply {
		applied, err := migrate.Up(ctx, pool, loaded)
		if err != nil {
			return err
		}
		for _, m := range applied {
			log.Printf("applied migration %04d_%s", m.Version, m.Name)
		}
		return nil
	}

	pending, err := migrate.Pending(ctx, pool, loaded)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf(
			"%d migration(s) pending, oldest %04d_%s - run `migrate up`, or set MIGRATE_ON_STARTUP=true",
			len(pending), pending[0].Version, pending[0].Name)
	}

	log.Print("schema is up to date")
	return nil
}

func formatVersions(vs []int64) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = fmt.Sprintf("%04d", v)
	}
	return strings.Join(parts, ", ")
}

// frontendFS picks the bundle the server will serve. An empty dir means the
// bundle embedded at build time, which is what a deployed binary uses.
func frontendFS(dir string) (fs.FS, error) {
	if dir != "" {
		log.Printf("serving frontend from %s", dir)
		return os.DirFS(dir), nil
	}

	// The embedded FS is rooted at the module, so strip the directory name to
	// make index.html sit at the root of what the handler sees.
	sub, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		return nil, fmt.Errorf("open embedded bundle: %w", err)
	}

	return sub, nil
}

// healthcheck asks the running server whether it is alive and returns a process
// exit code. The optional argument is the path to request: it defaults to
// /healthz, so the image's own HEALTHCHECK does not fail on a database blip and
// get a healthy process restarted. The compose file passes /healthz/db, so the
// app service only reports healthy while the database is reachable too.
func healthcheck(args []string) int {
	path := "/healthz"
	if len(args) > 0 {
		path = args[0]
	}
	if !strings.HasPrefix(path, "/") {
		fmt.Fprintf(os.Stderr, "healthcheck: path %q must start with /\n", path)
		return 2
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = config.DefaultPort
	}

	client := &http.Client{Timeout: healthcheckTimeout}

	resp, err := client.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: status %d\n", resp.StatusCode)
		return 1
	}

	return 0
}
