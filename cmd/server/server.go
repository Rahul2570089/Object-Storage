package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func newMux(server *StorageServer) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/buckets/", server.handleBucket)
	mux.HandleFunc("/buckets", server.handleListBuckets)
	mux.HandleFunc("/objects/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/objects/")
		if !strings.Contains(path, "/") {
			server.handleListObjects(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			server.handlePutObject(w, r)
		case http.MethodDelete:
			server.handleDeleteObject(w, r)
		default:
			server.handleGetObject(w, r)
		}
	})

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})
	mux.Handle("/metrics", promhttp.Handler())
	return mux
}

func main() {
	var (
		addr        = flag.String("addr", ":8080", "listen address")
		dataDir     = flag.String("data", "./storage", "data directory")
		compression = flag.String("compression", "zstd", "compression for new objects: zstd or none")
		level       = flag.String("zstd-level", "default", "zstd level: fastest, default, better or best")
		lcInterval  = flag.Duration("lifecycle-interval", time.Hour, "how often lifecycle rules run (0 disables)")
	)
	flag.Parse()

	opts, err := ParseStorageOptions(*compression, *level)
	if err != nil {
		log.Fatal(err)
	}

	storage := NewObjectStorageWithOptions(*dataDir, opts)
	server := NewStorageServer(storage)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *lcInterval > 0 {
		storage.StartLifecycle(ctx, *lcInterval)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           metricsMiddleware(newMux(server)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
		close(done)
	}()

	log.Printf("Object storage server starting on %s (data: %s, compression: %s, lifecycle every %s)",
		*addr, *dataDir, *compression, *lcInterval)
	log.Println("API endpoints:")
	log.Println("  PUT /buckets/{name} - Create bucket")
	log.Println("  GET /buckets - List buckets")
	log.Println("  DELETE /buckets/{name} - Delete an empty bucket")
	log.Println("  GET|PUT|DELETE /buckets/{name}/lifecycle - Expiry rules")
	log.Println("  PUT /objects/{bucket}/{key} - Upload object")
	log.Println("  GET /objects/{bucket}/{key} - Download object")
	log.Println("  GET /objects/{bucket} - List objects in bucket")
	log.Println("  GET /metrics - Prometheus metrics")

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("Server failed to start:", err)
	}
	<-done
}
