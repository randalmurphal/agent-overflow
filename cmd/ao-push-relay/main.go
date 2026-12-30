package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/oauth2/google"
)

func main() {
	ctx := context.Background()
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	gcpProject := os.Getenv("GCP_PROJECT_ID")
	if gcpProject == "" {
		log.Fatal("ao-push-relay: GCP_PROJECT_ID is required")
	}
	fcmProject := os.Getenv("FCM_PROJECT_ID")
	if fcmProject == "" {
		fcmProject = gcpProject
	}
	firestoreDB := os.Getenv("FIRESTORE_DATABASE")
	if firestoreDB == "" {
		firestoreDB = "(default)"
	}

	tokens, err := google.DefaultTokenSource(ctx,
		"https://www.googleapis.com/auth/datastore",
		"https://www.googleapis.com/auth/firebase.messaging",
	)
	if err != nil {
		log.Fatalf("ao-push-relay: google ADC token source: %v", err)
	}

	store := NewFirestoreStore(gcpProject, firestoreDB, tokens)
	provider := &RouterProvider{
		Android: NewFCMProvider(fcmProject, tokens),
	}
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           NewServer(store, provider).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	shutErr := make(chan error, 1)
	go func() {
		<-sigCh
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutErr <- srv.Shutdown(shutCtx)
	}()

	log.Printf("ao-push-relay: listening on :%s (project=%s db=%s)", port, gcpProject, firestoreDB)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("ao-push-relay: %v", err)
	}
	if err := <-shutErr; err != nil {
		log.Fatalf("ao-push-relay: shutdown: %v", err)
	}
}
