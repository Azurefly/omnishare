package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"omnishare/internal/api"
	"omnishare/internal/config"
	"omnishare/internal/desktop"
	"omnishare/internal/discovery"
	"omnishare/internal/instance"
	"omnishare/internal/storage"
)

func main() {
	port := flag.Int("port", 0, "HTTP port override")
	dataDir := flag.String("data-dir", defaultDataDir(), "data directory")
	name := flag.String("name", "", "node name override")
	listenAddress := flag.String("listen", "", "listen address override (new workspaces: 127.0.0.1)")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file")
	tlsKey := flag.String("tls-key", "", "TLS private key file")
	noBrowser := flag.Bool("no-browser", false, "do not open the browser automatically")
	shutdownOnStdinClose := flag.Bool("shutdown-on-stdin-close", false, "shut down when the launching desktop process closes stdin")
	storageEngine := flag.String("storage-engine", defaultStorageEngine(), "storage engine: folder (default), sqlite or json")
	migrateStorage := flag.Bool("migrate-storage", false, "migrate omnishare.json to SQLite and exit")
	flag.Parse()
	parentClosed := parentInputClosed(*shutdownOnStdinClose, os.Stdin)

	lock, err := instance.Acquire(*dataDir)
	if err != nil {
		log.Fatalf("instance lock: %v", err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			log.Printf("instance lock release: %v", err)
		}
	}()

	cfg, err := config.New(*dataDir, *port, *name)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *listenAddress != "" || *tlsCert != "" || *tlsKey != "" {
		if err := cfg.ApplyRuntimeOverrides(*listenAddress, *tlsCert, *tlsKey); err != nil {
			log.Fatalf("runtime overrides: %v", err)
		}
	}
	current := cfg.Get()
	if *migrateStorage {
		report, err := migrateStorageNow(current.DataDir)
		if err != nil {
			log.Fatalf("migrate storage: %v", err)
		}
		log.Printf("migration report: %+v", report)
		return
	}
	store, storageState, err := openStorage(current.DataDir, *storageEngine)
	if err != nil {
		log.Fatalf("storage: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Printf("storage close: %v", err)
		}
	}()

	addr := net.JoinHostPort(current.ListenAddress, fmt.Sprintf("%d", current.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %v", addr, err)
	}
	defer listener.Close()

	nodeID, discoveryKey, err := cfg.DiscoveryIdentity()
	if err != nil {
		log.Fatalf("discovery identity: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registry := discovery.NewRegistryWithIdentity(nodeID, discoveryKey)
	// Discovery starts only after the HTTP listener is known to be available.
	if current.AllowLAN {
		scheme := "http"
		if current.TLSCertFile != "" {
			scheme = "https"
		}
		registry.StartWithScheme(ctx, current.NodeName, current.Port, scheme)
	}

	server := api.New(store, cfg, registry)
	server.SetStorageState(storageState)
	server.StartNetworkServices(ctx)
	httpServer := &http.Server{
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Minute,
		WriteTimeout:      30 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}

	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		cleanupLoop(ctx, store, cfg, server)
	}()

	serveErr := make(chan error, 1)
	go func() {
		if current.TLSCertFile != "" {
			serveErr <- httpServer.ServeTLS(listener, current.TLSCertFile, current.TLSKeyFile)
			return
		}
		serveErr <- httpServer.Serve(listener)
	}()

	scheme := "http"
	if current.TLSCertFile != "" {
		scheme = "https"
	}
	localURL := fmt.Sprintf("%s://%s", scheme, net.JoinHostPort("127.0.0.1", fmt.Sprintf("%d", current.Port)))
	browserURL := localURL
	log.Printf("OmniShare v%s started: %s", api.Version, localURL)
	log.Printf("Listen: %s | Data: %s | LAN: %t | TLS: %t", addr, current.DataDir, current.AllowLAN, current.TLSCertFile != "")
	if !*noBrowser && current.AutoOpenBrowser {
		go func() {
			time.Sleep(350 * time.Millisecond)
			if err := desktop.OpenBrowser(browserURL); err != nil {
				log.Printf("browser: %v", err)
			}
		}()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)
	select {
	case sig := <-quit:
		log.Printf("received %s, shutting down", sig)
	case <-parentClosed:
		log.Printf("desktop parent disconnected, shutting down")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("server stopped unexpectedly: %v", err)
		}
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	select {
	case <-cleanupDone:
	case <-time.After(2 * time.Second):
		log.Printf("cleanup worker did not stop within deadline")
	}
	server.FlushDeniedAudits()
}

func openStorage(dataDir, engine string) (storage.Backend, api.StorageState, error) {
	if engine == "folder" {
		return openFolderWorkspace(dataDir)
	}
	if engine == "json" {
		store, err := storage.New(dataDir)
		if err != nil {
			return nil, api.StorageState{}, err
		}
		return store, api.StorageState{Engine: "json"}, nil
	}
	if engine != "sqlite" {
		return nil, api.StorageState{}, fmt.Errorf("unknown storage engine %q: use folder, sqlite or json", engine)
	}
	_, statErr := os.Stat(filepath.Join(dataDir, "omnishare.db"))
	hadSQLite := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, api.StorageState{}, fmt.Errorf("inspect SQLite database: %w", statErr)
	}
	store, err := storage.NewSQLite(dataDir)
	if err == nil {
		// NewSQLite either completes a required import or returns an error. A
		// fresh database and a reopened database have no migration pending.
		return store, api.StorageState{Engine: "sqlite"}, nil
	}
	if hadSQLite {
		// The retained JSON is a migration source, not a synchronized replica.
		// Falling back here can hide every write made since migration.
		return nil, api.StorageState{}, fmt.Errorf("existing SQLite database could not be opened; refusing automatic fallback to stale JSON (restore the database or explicitly select --storage-engine=json): %w", err)
	}
	jsonPath := filepath.Join(dataDir, "omnishare.json")
	if _, statErr := os.Stat(jsonPath); statErr != nil {
		return nil, api.StorageState{}, err
	}
	log.Printf("sqlite unavailable, falling back to JSON (not migrated): %v", err)
	legacy, legacyErr := storage.New(dataDir)
	if legacyErr != nil {
		return nil, api.StorageState{}, fmt.Errorf("sqlite: %v; json fallback: %w", err, legacyErr)
	}
	return legacy, api.StorageState{Engine: "json", MigrationFailed: true, MigrationError: err.Error()}, nil
}

func openFolderWorkspace(dataDir string) (storage.Backend, api.StorageState, error) {
	var seed []byte
	index := filepath.Join(dataDir, "workspace.json")
	if _, err := os.Stat(index); errors.Is(err, os.ErrNotExist) {
		if _, backupErr := os.Stat(index + ".bak"); errors.Is(backupErr, os.ErrNotExist) {
			for _, legacy := range []struct {
				name   string
				engine string
			}{{"omnishare.db", "sqlite"}, {"omnishare.json", "json"}} {
				if _, err := os.Stat(filepath.Join(dataDir, legacy.name)); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return nil, api.StorageState{}, err
				}
				store, _, err := openStorage(dataDir, legacy.engine)
				if err != nil {
					return nil, api.StorageState{}, err
				}
				seed, err = store.Snapshot()
				closeErr := store.Close()
				if err != nil || closeErr != nil {
					return nil, api.StorageState{}, errors.Join(err, closeErr)
				}
				break
			}
		} else if backupErr != nil {
			return nil, api.StorageState{}, backupErr
		}
	} else if err != nil {
		return nil, api.StorageState{}, err
	}
	store, err := storage.NewFolder(dataDir, seed)
	if err != nil {
		return nil, api.StorageState{}, err
	}
	return store, api.StorageState{Engine: "folder"}, nil
}

func migrateStorageNow(dataDir string) (storage.MigrationReport, error) {
	store, err := storage.NewSQLite(dataDir)
	if err != nil {
		return storage.MigrationReport{}, err
	}
	defer store.Close()
	return store.MigrationInfo(), nil
}

func defaultStorageEngine() string {
	if value := os.Getenv("OMNISHARE_STORAGE"); value != "" {
		return value
	}
	return "folder"
}

func cleanupLoop(ctx context.Context, store storage.Backend, cfg *config.Manager, server *api.Server) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer store.FlushStats()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			current := cfg.Get()
			if _, err := store.CleanupExpired(current.RetentionDays); err != nil {
				log.Printf("cleanup expired: %v", err)
			}
			if _, err := store.PruneAudits(current.AuditRetentionDays, current.AuditMaxEvents); err != nil {
				log.Printf("prune audits: %v", err)
			}
			if err := server.PurgeExpiredFileTrash(current.TrashRetentionDays); err != nil {
				log.Printf("purge expired trash: %v", err)
			}
			if folder, ok := store.(*storage.Store); ok {
				if err := folder.PruneMarkdown(); err != nil {
					log.Printf("prune Markdown: %v", err)
				}
			}
		}
	}
}

func defaultDataDir() string {
	if value := os.Getenv("OMNISHARE_DATA_DIR"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "./data"
	}
	return filepath.Join(home, ".omnishare")
}
