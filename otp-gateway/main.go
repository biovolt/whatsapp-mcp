package main

import (
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	srv := &http.Server{
		Addr:         cfg.Listen,
		Handler:      NewServer(cfg, NewBridge(cfg.BridgeURL, 15*time.Second), time.Now),
		ReadTimeout:  20 * time.Second,
		WriteTimeout: 20 * time.Second,
	}
	log.Printf("otp-gateway listening on %s", cfg.Listen)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server: %v", err)
	}
}
