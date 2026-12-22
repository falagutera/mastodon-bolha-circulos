// circulos draws the people closest to an account of a Mastodon instance, from
// the instance's own database. See README.md.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gitlab.gutocarvalho.net/open/base/goweb/logkit"
	"gitlab.gutocarvalho.net/open/base/goweb/metrics"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed assets
var assetFS embed.FS

type config struct {
	listen       string
	baseURL      string
	instance     string
	domain       string
	clientID     string
	clientSecret string
	secret       []byte
	lang         string
	cacheTTL     time.Duration
	dbHost       string
	dbPort       string
	dbUser       string
	dbPassword   string
	dbName       string
	dbSSLMode    string

	metrics metrics.Config // the /metrics listener; off when empty
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func loadConfig() (config, error) {
	c := config{
		listen:       env("CIRCLES_LISTEN", ":8080"),
		baseURL:      strings.TrimRight(os.Getenv("CIRCLES_BASE_URL"), "/"),
		clientID:     os.Getenv("CIRCLES_CLIENT_ID"),
		clientSecret: os.Getenv("CIRCLES_CLIENT_SECRET"),
		secret:       []byte(os.Getenv("CIRCLES_SECRET")),
		instance:     strings.TrimRight(os.Getenv("CIRCLES_INSTANCE"), "/"),
		lang:         env("CIRCLES_LANG", "en"),
		cacheTTL:     time.Hour,
		dbHost:       os.Getenv("CIRCLES_DB_HOST"),
		dbPort:       env("CIRCLES_DB_PORT", "5432"),
		dbUser:       os.Getenv("CIRCLES_DB_USER"),
		dbPassword:   os.Getenv("CIRCLES_DB_PASSWORD"),
		dbName:       env("CIRCLES_DB_NAME", "mastodon_production"),
		dbSSLMode:    env("CIRCLES_DB_SSLMODE", "prefer"),
	}
	c.metrics.Listen = os.Getenv("CIRCLES_METRICS_LISTEN")
	if c.metrics.Check() != nil {
		return c, fmt.Errorf("CIRCLES_METRICS_LISTEN must be host:port or :port, got %q", c.metrics.Listen)
	}
	if v := os.Getenv("CIRCLES_CACHE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return c, fmt.Errorf("CIRCLES_CACHE_TTL: %w", err)
		}
		c.cacheTTL = d
	}
	u, err := url.Parse(c.instance)
	if err != nil || u.Host == "" {
		return c, fmt.Errorf("CIRCLES_INSTANCE must be a URL like https://example.social")
	}
	c.domain = u.Host
	if _, err := strconv.Atoi(c.dbPort); err != nil {
		return c, fmt.Errorf("CIRCLES_DB_PORT: %w", err)
	}
	switch {
	case c.baseURL == "":
		return c, fmt.Errorf("CIRCLES_BASE_URL is required")
	case c.clientID == "" || c.clientSecret == "":
		return c, fmt.Errorf("CIRCLES_CLIENT_ID and CIRCLES_CLIENT_SECRET are required")
	case len(c.secret) < 32:
		return c, fmt.Errorf("CIRCLES_SECRET must have at least 32 characters")
	}
	if c.dbHost == "" || c.dbUser == "" || c.dbPassword == "" {
		return c, fmt.Errorf("CIRCLES_DB_HOST, CIRCLES_DB_USER and CIRCLES_DB_PASSWORD are required")
	}
	return c, nil
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the local server and exit")
	flag.Parse()
	if *healthcheck {
		resp, err := http.Get("http://127.0.0.1" + env("CIRCLES_LISTEN", ":8080") + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	logkit.Init("circulos", version) // one JSON object per line from here on
	cfg, err := loadConfig()
	if err != nil {
		logkit.Fatal(err)
	}
	db, err := openStore(context.Background(), cfg)
	if err != nil {
		logkit.Fatal(err)
	}
	if err := db.check(context.Background()); err != nil {
		logkit.Fatal(err)
	}
	tmpl, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		logkit.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	api := &instanceAPI{base: cfg.instance, domain: cfg.domain, client: client}
	s := newServer(cfg, tmpl, client, newBuilder(db, api, cfg))
	log.Printf("listening on %s for %s", cfg.listen, cfg.domain)
	s.probes.Check("database", db.pool.Ping)
	m := s.newMetrics()
	m.Health(health(map[string]func(context.Context) error{"database": db.pool.Ping}))
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           m.HTTP(s.routes()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := m.Start(ctx, cfg.metrics.Listen); err != nil {
		logkit.Fatal(err)
	}
	if err := s.probes.Serve(ctx, srv); err != nil { // returns after the requests in flight end
		logkit.Fatal(err)
	}
}
