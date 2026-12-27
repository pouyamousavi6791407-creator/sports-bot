// Command bot runs the Telegram bot and the 1xbet REST API in one process.
// Render (and any other host) sets PORT; /healthz is used for health checks
// and for UptimeRobot pings that keep the free instance awake.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"xbet-api/internal/api"
	"xbet-api/internal/bot"
	"xbet-api/internal/model"
	"xbet-api/internal/xbet"
)

// defaultMirrors mirrors cmd/server: regional gateways first, then .com mirrors.
var defaultMirrors = []string{
	"1xbet.ng", "1xlite-11151.pro", "1xbet.co.ke", "1xbet.ci", "1xbet.ug",
	"1xbet.com", "ua.1xbet.com", "de.1xbet.com", "in.1xbet.com",
	"tr.1xbet.com", "br.1xbet.com",
}

var sports = []model.Sport{
	{ID: 1, Name: "Football"}, {ID: 2, Name: "Ice Hockey"}, {ID: 3, Name: "Basketball"},
	{ID: 4, Name: "Tennis"}, {ID: 5, Name: "Baseball"}, {ID: 6, Name: "Volleyball"},
	{ID: 7, Name: "Rugby"}, {ID: 8, Name: "Handball"}, {ID: 9, Name: "Boxing"},
	{ID: 10, Name: "Table Tennis"}, {ID: 13, Name: "American Football"},
	{ID: 18, Name: "Motorsport"}, {ID: 21, Name: "Darts"}, {ID: 40, Name: "Esports"},
	{ID: 56, Name: "Martial Arts"}, {ID: 189, Name: "UFC"},
}

func main() {
	token := strings.TrimSpace(os.Getenv("BOT_TOKEN"))
	if token == "" {
		log.Fatal("BOT_TOKEN is not set (see .env.example)")
	}

	cfg, err := bot.LoadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	mirrors := defaultMirrors
	if v := os.Getenv("XBET_MIRRORS"); v != "" {
		mirrors = nil
		for _, m := range strings.Split(v, ",") {
			if m = strings.TrimSpace(m); m != "" {
				mirrors = append(mirrors, m)
			}
		}
	}

	src := xbet.NewClient(xbet.ClientOptions{
		Mirrors: mirrors,
		Lng:     "en",
		Timeout: 15 * time.Second,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Re-probe demoted mirrors so they can rejoin the pool.
	go func() {
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				src.ProbeMirrors(ctx)
			}
		}
	}()

	srv := &http.Server{
		Addr: ":" + port,
		Handler: api.New(api.Options{
			Fetcher: src,
			Sports:  sports,
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("http listening on :%s (healthz: /healthz)", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http: %v", err)
		}
	}()

	b := bot.New(token, src, cfg)
	go func() {
		log.Println("telegram bot: polling started")
		if err := b.Run(ctx); err != nil {
			log.Printf("telegram bot stopped: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
