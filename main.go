package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed page.html
var pageHTML string
var page = template.Must(template.New("page").Parse(pageHTML))

const table = `CREATE TABLE IF NOT EXISTS tasks (
  id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, title text NOT NULL,
  done boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now())`

type task struct {
	ID    int
	Title string
	Done  bool
}

var (
	mu   sync.Mutex
	pool *pgxpool.Pool
)

// database connects on first use. Plexivo gives the connection string and the
// database's own certificate.
func database(ctx context.Context) (*pgxpool.Pool, error) {
	mu.Lock()
	defer mu.Unlock()
	if pool != nil {
		return pool, nil
	}
	raw := os.Getenv("DATABASE_URL")
	if raw == "" {
		return nil, errors.New("DATABASE_URL is not set yet")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("DATABASE_URL cannot be read")
	}
	ca := os.Getenv("DATABASE_CA_CERT")
	if ca != "" {
		q := u.Query()
		q.Del("sslrootcert")
		q.Set("sslmode", "require")
		u.RawQuery = q.Encode()
	}
	config, err := pgxpool.ParseConfig(u.String())
	if err != nil {
		return nil, errors.New("DATABASE_URL cannot be read")
	}
	if ca != "" {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(ca)) {
			return nil, errors.New("DATABASE_CA_CERT is not a certificate")
		}
		config.ConnConfig.TLSConfig = &tls.Config{RootCAs: roots, ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	}
	config.MaxConns = 5
	made, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		return nil, err
	}
	if _, err := made.Exec(ctx, table); err != nil {
		made.Close()
		return nil, err
	}
	pool = made
	return pool, nil
}

func show(w http.ResponseWriter, status int, tasks []task, ready bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := page.Execute(w, map[string]any{"Tasks": tasks, "Ready": ready}); err != nil {
		log.Print(err)
	}
}

// withDB answers "almost there" until the database is connected.
func withDB(next func(http.ResponseWriter, *http.Request, *pgxpool.Pool) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		db, err := database(ctx)
		if err != nil {
			log.Printf("database not ready: %v", err)
			show(w, http.StatusServiceUnavailable, nil, false)
			return
		}
		if err := next(w, r.WithContext(ctx), db); err != nil {
			log.Print(err)
			http.Error(w, "Something went wrong. Try again.", http.StatusInternalServerError)
		}
	}
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /{$}", withDB(func(w http.ResponseWriter, r *http.Request, db *pgxpool.Pool) error {
		rows, err := db.Query(r.Context(), "SELECT id, title, done FROM tasks ORDER BY done, id DESC LIMIT 100")
		if err != nil {
			return err
		}
		tasks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[task])
		if err != nil {
			return err
		}
		show(w, http.StatusOK, tasks, true)
		return nil
	}))
	mux.HandleFunc("POST /tasks", withDB(func(w http.ResponseWriter, r *http.Request, db *pgxpool.Pool) error {
		title := []rune(strings.TrimSpace(r.FormValue("title")))
		if len(title) > 200 {
			title = title[:200]
		}
		if len(title) > 0 {
			if _, err := db.Exec(r.Context(), "INSERT INTO tasks (title) VALUES ($1)", string(title)); err != nil {
				return err
			}
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}))
	mux.HandleFunc("POST /tasks/{id}/done", withDB(func(w http.ResponseWriter, r *http.Request, db *pgxpool.Pool) error {
		if id, err := strconv.Atoi(r.PathValue("id")); err == nil {
			if _, err := db.Exec(r.Context(), "UPDATE tasks SET done = NOT done WHERE id = $1", id); err != nil {
				return err
			}
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}))

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	server := &http.Server{Addr: ":" + port, Handler: http.MaxBytesHandler(mux, 8<<10), ReadHeaderTimeout: 5 * time.Second}
	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	go func() {
		<-stop.Done()
		ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = server.Shutdown(ctx)
	}()
	log.Printf("listening on %s", port)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
