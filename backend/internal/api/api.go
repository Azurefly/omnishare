package api

import (
	"archive/zip"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"omnishare/internal/aiquota"
	"omnishare/internal/buildinfo"
	"omnishare/internal/config"
	"omnishare/internal/discovery"
	"omnishare/internal/frontend"
	"omnishare/internal/model"
	"omnishare/internal/storage"
)

const (
	Version                 = buildinfo.Version
	maxJSONBody             = 1 << 20
	maxNoteBytes            = 2 << 20
	maxPadBytes             = 10 << 20
	notePreviewBytes        = 2048
	maxTTLSeconds           = 10 * 365 * 24 * 60 * 60
	shareSessionDuration    = 30 * time.Minute
	maxAuthEntries          = 4096
	maxRestoreZIPEntries    = 10000
	maxRestoreManifestFiles = 5000
	// multipartOverheadMB is head-room for the multipart envelope around an
	// archive that is itself capped by the configured backup limit.
	multipartOverheadMB = 64
)

type Server struct {
	store   storage.Backend
	cfg     *config.Manager
	dataDir string
	started time.Time
	// Saving network settings does not rebind the running HTTP listener.
	listenAddress string
	listenPort    int
	lanEnabled    bool
	client        *http.Client
	registry      *discovery.Registry

	ticketKey []byte
	mu        sync.Mutex
	auth      map[string]*authState
	requestIP map[string]int
	shareIP   map[string]int
	counted   map[string]time.Time

	// dataMu keeps each data request on one generation of state/config/blobs.
	// Ordinary requests share the read lock; only the final restore swap takes
	// the write lock. Uploading and validating an archive do not block requests.
	dataMu sync.RWMutex

	deliverySettingsMu  sync.Mutex
	fileStorageMu       sync.Mutex
	activeFileTransfers sync.Map

	storageMu    sync.RWMutex
	storageState StorageState

	// Unauthorized requests are aggregated per client and time window instead
	// of writing one audit row each. A brute-force storm therefore costs one
	// commit per window, not one per request.
	deniedMu     sync.Mutex
	denied       map[string]*deniedBucket
	deniedWindow time.Duration

	// restorePreSwapHook is test-only: it runs after extraction and before the
	// short exclusive swap, so tests can prove uploads are not blocked during
	// the long part of a restore.
	restorePreSwapHook func()

	// requestTotal mirrors the sum of requestIP so the global concurrency check
	// is O(1) instead of iterating every client on each request.
	requestTotal int
	countedSweep time.Time
	authSweep    time.Time

	// Local interface addresses change rarely. Caching them avoids a getifaddrs
	// syscall on every request while still refreshing stale network state. The
	// published snapshot is read without a lock: host validation runs on every
	// request, and a mutex there serialised the whole server.
	localMu    sync.Mutex
	localCache atomic.Pointer[localNetworkSnapshot]
	peers      *peerState
	quota      *aiquota.Manager
}

// localNetworkSnapshot is an immutable view of this host's addresses. Both
// validHost and the device list read it, so a single refresh serves every
// request that arrives inside the TTL.
type localNetworkSnapshot struct {
	addrs      map[string]struct{}
	ips        []string
	lanSubnets []*net.IPNet
	outbound   string
	until      time.Time
}

// localNetworkTTL balances responsiveness to network changes (Wi-Fi switch,
// VPN up) against the cost of the underlying syscalls.
const localNetworkTTL = 30 * time.Second

// authSweepPeriod throttles the failed-login table scan. Expired entries only
// matter for capacity and memory, not for correctness, because every reader
// re-checks the entry's own timestamps.
const authSweepPeriod = time.Minute

type authState struct {
	WindowStart time.Time
	Failures    int
	BlockedTill time.Time
}

// StorageState reports which engine is serving and the outcome of a pending
// legacy JSON import. It is surfaced through /api/v1/health so operators can
// see "not migrated" without reading logs.
type StorageState struct {
	Engine           string `json:"engine"`
	MigrationPending bool   `json:"migration_pending,omitempty"`
	MigrationFailed  bool   `json:"migration_failed,omitempty"`
	MigrationError   string `json:"migration_error,omitempty"`
}

// SetStorageState is called once during startup.
func (s *Server) SetStorageState(st StorageState) {
	s.storageMu.Lock()
	s.storageState = st
	s.storageMu.Unlock()
}

type deniedBucket struct {
	windowStart time.Time
	count       int
}

type mediaTicket struct {
	FileID      string `json:"file_id"`
	Disposition string `json:"disposition"`
	ExpiresUnix int64  `json:"expires_unix"`
	Nonce       string `json:"nonce"`
}

type shareSession struct {
	Token       string `json:"token"`
	ExpiresUnix int64  `json:"expires_unix"`
}

func New(store storage.Backend, cfg *config.Manager, registries ...*discovery.Registry) *Server {
	var registry *discovery.Registry
	if len(registries) > 0 {
		registry = registries[0]
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(fmt.Sprintf("secure random source unavailable: %v", err))
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	initial := cfg.Get()
	server := &Server{
		store: store, cfg: cfg, dataDir: initial.DataDir, started: time.Now(), client: client, registry: registry,
		listenAddress: initial.ListenAddress, listenPort: initial.Port, lanEnabled: initial.AllowLAN,
		ticketKey: key, auth: map[string]*authState{}, requestIP: map[string]int{}, shareIP: map[string]int{}, counted: map[string]time.Time{},
		denied: map[string]*deniedBucket{}, deniedWindow: time.Minute,
	}
	server.initPeers()
	server.quota = aiquota.Open(server.dataDir, cfg.Get().NodeID)
	server.finishInitialization() // Remove an obsolete token file; never generate or read it.
	return server
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/peers/identity", s.peerIdentityHandler)
	mux.HandleFunc("POST /api/v1/peers/bind", s.protected(s.bindPeer))
	mux.HandleFunc("POST /api/v1/peers/accept", s.protected(s.acceptPeer))
	mux.HandleFunc("DELETE /api/v1/peers/{id}", s.protected(s.unbindPeer))
	mux.HandleFunc("PUT /api/v1/peers/{id}/alias", s.protected(s.updatePeerAlias))
	mux.HandleFunc("POST /api/v1/peers/self", s.refreshBoundPeer)
	mux.HandleFunc("DELETE /api/v1/peers/self", s.revokeSelf)
	mux.HandleFunc("GET /peer-media/{ticket}", s.servePeerMedia)
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("POST /api/v1/auth/verify", s.verifyAuth)
	mux.HandleFunc("GET /api/v1/dashboard", s.protected(s.dashboard))
	s.registerQuota(mux)
	mux.HandleFunc("GET /api/v1/config", s.protected(s.getConfig))
	mux.HandleFunc("PUT /api/v1/config", s.protected(s.updateConfig))
	mux.HandleFunc("GET /api/v1/notes", s.protected(s.listNotes))
	mux.HandleFunc("POST /api/v1/notes", s.protected(s.createNote))
	mux.HandleFunc("GET /api/v1/notes/{id}", s.protected(s.getNote))
	mux.HandleFunc("GET /api/v1/notes/{id}/manage", s.protected(s.manageNote))
	mux.HandleFunc("PUT /api/v1/notes/{id}", s.protected(s.updateNote))
	mux.HandleFunc("DELETE /api/v1/notes/{id}", s.protected(s.deleteNote))
	mux.HandleFunc("POST /api/v1/notes/bulk-delete", s.protected(s.bulkDeleteNotes))
	mux.HandleFunc("POST /api/v1/notes/bulk-move", s.protected(s.bulkMoveNotes))
	mux.HandleFunc("GET /n/{id}/raw", s.protected(s.rawNote))
	mux.HandleFunc("GET /api/v1/files", s.protected(s.listFiles))
	mux.HandleFunc("GET /api/v1/files/{id}/reference", s.protected(s.describeFileReference))
	mux.HandleFunc("POST /api/v1/files/{id}/finish-transfer", s.protected(s.finalizeOutgoingFile))
	mux.HandleFunc("GET /api/v1/file-reference/{reference}", s.protected(s.resolveWorkspaceFile))
	mux.HandleFunc("POST /api/v1/file-transfers", s.protected(s.transferFileToLocal))
	mux.HandleFunc("POST /api/v1/local-files/shortcuts", s.protected(s.addFileShortcut))
	mux.HandleFunc("POST /api/v1/local-files/selection", s.protected(s.selectLocalFiles))
	mux.HandleFunc("POST /api/v1/files/upload", s.protected(s.uploadFile))
	mux.HandleFunc("PUT /api/v1/files/{id}", s.protected(s.renameFile))
	mux.HandleFunc("GET /api/v1/files/{id}/download", s.protected(s.downloadFile))
	mux.HandleFunc("GET /api/v1/files/{id}/stream", s.protected(s.streamFile))
	mux.HandleFunc("POST /api/v1/files/{id}/ticket", s.protected(s.createMediaTicket))
	mux.HandleFunc("DELETE /api/v1/files/{id}", s.protected(s.deleteFile))
	mux.HandleFunc("POST /api/v1/files/bulk-delete", s.protected(s.bulkDeleteFiles))
	mux.HandleFunc("POST /api/v1/files/bulk-move", s.protected(s.bulkMoveFiles))
	mux.HandleFunc("GET /media/{ticket}", s.serveMediaTicket)
	mux.HandleFunc("GET /api/v1/pads", s.protected(s.listPads))
	mux.HandleFunc("POST /api/v1/pads", s.protected(s.createPad))
	mux.HandleFunc("GET /api/v1/pads/{id}", s.protected(s.getPad))
	mux.HandleFunc("PUT /api/v1/pads/{id}", s.protected(s.updatePad))
	mux.HandleFunc("DELETE /api/v1/pads/{id}", s.protected(s.deletePad))
	mux.HandleFunc("POST /api/v1/pads/bulk-move", s.protected(s.bulkMovePads))
	mux.HandleFunc("GET /api/v1/folders", s.protected(s.listFolders))
	mux.HandleFunc("POST /api/v1/folders", s.protected(s.createFolder))
	mux.HandleFunc("PUT /api/v1/folders/rename", s.protected(s.renameFolder))
	mux.HandleFunc("POST /api/v1/folders/delete", s.protected(s.deleteFolder))
	mux.HandleFunc("GET /api/v1/devices", s.protected(s.listDevices))
	mux.HandleFunc("GET /api/v1/delivery/config", s.protected(localDelivery(s.deliverySettings)))
	mux.HandleFunc("PUT /api/v1/delivery/config", s.protected(localDelivery(s.deliverySettings)))
	mux.HandleFunc("POST /api/v1/delivery/prepare", s.protected(localDelivery(s.prepareDelivery)))
	mux.HandleFunc("POST /api/v1/delivery/items", s.protected(localDelivery(s.publishDelivery)))
	mux.HandleFunc("GET /api/v1/delivery/items", s.protected(localDelivery(s.manageDeliveries)))
	mux.HandleFunc("DELETE /api/v1/delivery/items/{id}", s.protected(localDelivery(s.manageDeliveries)))
	mux.HandleFunc("GET /api/v1/shares", s.protected(s.listShares))
	mux.HandleFunc("POST /api/v1/shares", s.protected(s.createShare))
	mux.HandleFunc("DELETE /api/v1/shares/{id}", s.protected(s.revokeShare))
	mux.HandleFunc("GET /api/v1/trash", s.protected(s.listTrash))
	mux.HandleFunc("POST /api/v1/trash/{type}/{id}/restore", s.protected(s.restoreTrash))
	mux.HandleFunc("DELETE /api/v1/trash/{type}/{id}", s.protected(s.purgeTrash))
	mux.HandleFunc("DELETE /api/v1/trash", s.protected(s.emptyTrash))
	mux.HandleFunc("GET /api/v1/audit", s.protected(s.listAudit))
	mux.HandleFunc("GET /api/v1/backup", s.protected(s.backup))
	mux.HandleFunc("POST /api/v1/restore", s.protected(s.restore))
	mux.HandleFunc("GET /s/{token}", s.serveShare)
	mux.Handle("/", frontend.Handler())
	return s.common(s.federated(mux))
}

func (s *Server) common(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.validHost(r.Host) {
			http.Error(w, "invalid host", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; worker-src 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/s/") || strings.HasPrefix(r.URL.Path, "/media/") || strings.HasPrefix(r.URL.Path, "/peer-media/") || strings.HasPrefix(r.URL.Path, "/n/") {
			w.Header().Set("Cache-Control", "no-store, private")
			w.Header().Set("Pragma", "no-cache")
		}
		if !s.applyCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ip := clientIP(r)
		reqKey, perIP, globalLimit := ip, 8, 128
		if r.URL.Path == "/api/v1/health" {
			// Isolate health checks from the per-IP API concurrency bucket so heavy
			// localhost bursts cannot starve the desktop watchdog into false restarts.
			reqKey, perIP, globalLimit = "health:"+ip, 16, 192
		}
		if !s.enterRequest(reqKey, perIP, globalLimit) {
			respond(w, http.StatusTooManyRequests, 429, "too many concurrent requests", nil)
			return
		}
		defer s.leaveRequest(reqKey)
		if r.URL.Path != "/api/v1/restore" && r.URL.Path != "/api/v1/health" && r.URL.Path != "/api/v1/peers/identity" &&
			(strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/s/") || strings.HasPrefix(r.URL.Path, "/media/") || strings.HasPrefix(r.URL.Path, "/peer-media/") || strings.HasPrefix(r.URL.Path, "/n/")) {
			s.dataMu.RLock()
			defer s.dataMu.RUnlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) applyCORS(w http.ResponseWriter, r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	allowed := origin == requestOrigin(r)
	if !allowed {
		for _, candidate := range s.cfg.Get().AllowedOrigins {
			if subtle.ConstantTimeCompare([]byte(origin), []byte(candidate)) == 1 {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		respond(w, http.StatusForbidden, 403, "cross-origin request denied", nil)
		return false
	}
	w.Header().Set("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-OmniShare-Key, X-OmniShare-Key-Base64, X-OmniShare-Confirm")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, OPTIONS")
	return true
}

func (s *Server) validHost(raw string) bool {
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	if base := s.cfg.Get().PublicBaseURL; base != "" {
		if u, err := url.Parse(base); err == nil && strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	ip := net.ParseIP(host)
	if ip == nil {
		if s.peers != nil {
			s.peers.tailMu.RLock()
			allowed := s.peers.tailNames[host]
			s.peers.tailMu.RUnlock()
			return allowed
		}
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if s.isLocalAddress(ip) {
		return true
	}
	if s.peers != nil {
		s.peers.tailMu.RLock()
		defer s.peers.tailMu.RUnlock()
		for _, value := range s.peers.tailSelf {
			if net.ParseIP(value).Equal(ip) {
				return true
			}
		}
	}
	return false
}

// isLocalAddress reports whether ip belongs to one of this host's interfaces.
// The hot path is lock-free: results are cached briefly because
// net.InterfaceAddrs performs a syscall and this check runs on every single
// request, including static assets and media range requests.
func (s *Server) isLocalAddress(ip net.IP) bool {
	key := ip.String()
	now := time.Now()
	if snapshot := s.localCache.Load(); snapshot != nil && now.Before(snapshot.until) {
		_, ok := snapshot.addrs[key]
		return ok
	}
	snapshot := s.localNetwork()
	if snapshot == nil {
		return false
	}
	_, ok := snapshot.addrs[key]
	return ok
}

// localNetwork returns the current interface snapshot, refreshing it at most
// once per TTL. Concurrent misses collapse into a single refresh.
func (s *Server) localNetwork() *localNetworkSnapshot {
	now := time.Now()
	if snapshot := s.localCache.Load(); snapshot != nil && now.Before(snapshot.until) {
		return snapshot
	}

	s.localMu.Lock()
	defer s.localMu.Unlock()
	now = time.Now()
	if snapshot := s.localCache.Load(); snapshot != nil && now.Before(snapshot.until) {
		return snapshot
	}

	interfaces, err := net.InterfaceAddrs()
	if err != nil {
		// A transient failure must not lock LAN clients out: keep serving the
		// last known topology instead of publishing an empty one.
		return s.localCache.Load()
	}

	refreshed := &localNetworkSnapshot{addrs: make(map[string]struct{}, len(interfaces))}
	for _, addr := range interfaces {
		ip := addressIP(addr)
		if ip == nil {
			continue
		}
		value := ip.String()
		if _, exists := refreshed.addrs[value]; exists {
			continue
		}
		refreshed.addrs[value] = struct{}{}
		refreshed.ips = append(refreshed.ips, value)
		if subnet, ok := addr.(*net.IPNet); ok && ip.To4() != nil && ip.IsPrivate() {
			refreshed.lanSubnets = append(refreshed.lanSubnets, subnet)
		}
	}
	refreshed.outbound = preferredOutboundIP()
	ttl := localNetworkTTL
	if len(refreshed.ips) == 0 {
		// No usable interface is a transient state (for example during sleep).
		// Re-probe quickly rather than pinning the empty result for a full TTL.
		ttl = 2 * time.Second
	}
	refreshed.until = now.Add(ttl)
	s.localCache.Store(refreshed)
	return refreshed
}

func (s *Server) enterRequest(ip string, perIP, global int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requestTotal >= global || s.requestIP[ip] >= perIP {
		return false
	}
	s.requestIP[ip]++
	s.requestTotal++
	return true
}

func (s *Server) leaveRequest(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requestIP[ip] <= 1 {
		delete(s.requestIP, ip)
	} else {
		s.requestIP[ip]--
	}
	if s.requestTotal > 0 {
		s.requestTotal--
	}
}

func (s *Server) protected(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.requestAuthorized(r) {
			s.recordDenied(r)
			respond(w, http.StatusUnauthorized, 401, "access key required", nil)
			return
		}
		next(w, r)
	}
}

// recordDenied aggregates 401s per source inside a time window. A single
// denied request must not open a write transaction, otherwise a brute-force
// storm can turn every connection attempt into a WAL commit.
func (s *Server) recordDenied(r *http.Request) {
	ip := clientIP(r)
	now := time.Now().UTC()
	var pending *deniedBucket
	s.deniedMu.Lock()
	b, ok := s.denied[ip]
	switch {
	case !ok:
		s.denied[ip] = &deniedBucket{windowStart: now, count: 1}
	case now.Sub(b.windowStart) >= s.deniedWindow:
		pending = b
		s.denied[ip] = &deniedBucket{windowStart: now, count: 1}
	default:
		b.count++
	}
	if len(s.denied) > 2048 {
		pendingBatches := s.denied
		s.denied = map[string]*deniedBucket{}
		s.deniedMu.Unlock()
		for source, bucket := range pendingBatches {
			s.writeDeniedAudit(source, bucket)
		}
	} else {
		s.deniedMu.Unlock()
	}
	if pending != nil {
		s.writeDeniedAudit(ip, pending)
	}
}

func (s *Server) writeDeniedAudit(source string, b *deniedBucket) {
	if b == nil || b.count == 0 {
		return
	}
	_ = s.store.AddAudit("auth_denied", "security", "", "aggregated authorization denials", map[string]interface{}{
		"source":         source,
		"count":          b.count,
		"window_seconds": int(s.deniedWindow.Seconds()),
		"window_start":   b.windowStart.Format(time.RFC3339),
	})
}

// FlushDeniedAudits writes every open bucket. Called on shutdown and by tests
// that need a deterministic write count.
func (s *Server) FlushDeniedAudits() {
	s.deniedMu.Lock()
	pending := s.denied
	s.denied = map[string]*deniedBucket{}
	s.deniedMu.Unlock()
	for source, bucket := range pending {
		s.writeDeniedAudit(source, bucket)
	}
}

func (s *Server) requestAuthorized(r *http.Request) bool {
	if r.Header.Get("X-OmniShare-Peer") != "" && r.URL.Path != "/api/v1/peers/accept" {
		return s.authorizedPeer(r)
	}
	return s.authorized(r)
}

func (s *Server) authorized(r *http.Request) bool {
	if !s.cfg.AccessKeyEnabled() {
		return true
	}
	key := r.Header.Get("X-OmniShare-Key")
	// UTF-8 base64 supports Chinese, whitespace and symbols without relying
	// on browsers allowing non-Latin1 characters in HTTP header values.
	if encoded, ok := r.Header[http.CanonicalHeaderKey("X-OmniShare-Key-Base64")]; ok {
		if len(encoded) != 1 {
			return false
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded[0])
		if err != nil {
			return false
		}
		key = string(decoded)
	}
	return s.cfg.VerifyAccessKey(key)
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	s.storageMu.RLock()
	state := s.storageState
	s.storageMu.RUnlock()
	data := map[string]interface{}{"status": "ok", "version": Version, "access_key_enabled": s.cfg.AccessKeyEnabled(), "node_id": s.cfg.Get().NodeID, "name": s.cfg.Get().NodeName, "workspace_protocol": peerProtocol}
	if state.Engine != "" {
		data["storage"] = state.Engine
		data["storage_migrated"] = !state.MigrationPending && !state.MigrationFailed
	}
	if state.MigrationPending || state.MigrationFailed {
		data["migration"] = "not_migrated"
	}
	if state.MigrationError != "" {
		data["migration_error"] = state.MigrationError
	}
	respond(w, http.StatusOK, 0, "ok", data)
}

func (s *Server) verifyAuth(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.AccessKeyEnabled() {
		respond(w, http.StatusOK, 0, "access key protection is disabled", nil)
		return
	}
	ip := clientIP(r)
	if retry := s.authRetryAfter(ip); retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		respond(w, http.StatusTooManyRequests, 429, "too many failed attempts", nil)
		return
	}
	if s.authorized(r) {
		s.resetAuthFailures(ip)
		_ = s.store.AddAudit("auth_success", "security", "", "authentication succeeded", requestMetadata(r))
		respond(w, http.StatusOK, 0, "authorized", nil)
		return
	}
	s.recordAuthFailure(ip)
	_ = s.store.AddAudit("auth_failure", "security", "", "authentication failed", requestMetadata(r))
	respond(w, http.StatusUnauthorized, 401, "invalid access key", nil)
}

func (s *Server) CleanupAuth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupAuth(time.Now())
}

func (s *Server) cleanupAuth(now time.Time) {
	// Both callers hold s.mu and run on every authentication attempt, so this
	// must not scan the whole table each time. Readers re-check each entry's own
	// timestamps, which makes a periodic sweep sufficient for correctness.
	if len(s.auth) <= maxAuthEntries && now.Before(s.authSweep) {
		return
	}
	for ip, st := range s.auth {
		if st == nil || (now.After(st.BlockedTill) && now.Sub(st.WindowStart) > 10*time.Minute) {
			delete(s.auth, ip)
		}
	}
	// Evict the oldest entries, but cap the work per call: an attacker cycling
	// source addresses must not turn every attempt into an O(n^2) scan.
	for evicted := 0; len(s.auth) > maxAuthEntries && evicted < 64; evicted++ {
		var oldestIP string
		var oldest time.Time
		for ip, st := range s.auth {
			if st == nil {
				oldestIP = ip
				break
			}
			candidate := st.WindowStart
			if !st.BlockedTill.IsZero() && st.BlockedTill.Before(candidate) {
				candidate = st.BlockedTill
			}
			if oldestIP == "" || candidate.Before(oldest) {
				oldestIP, oldest = ip, candidate
			}
		}
		if oldestIP == "" {
			break
		}
		delete(s.auth, oldestIP)
	}
	s.authSweep = now.Add(authSweepPeriod)
}

func (s *Server) authRetryAfter(ip string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupAuth(time.Now())
	st := s.auth[ip]
	if st == nil || time.Now().After(st.BlockedTill) {
		return 0
	}
	return time.Until(st.BlockedTill)
}

func (s *Server) recordAuthFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.cleanupAuth(now)
	st := s.auth[ip]
	if st == nil || now.Sub(st.WindowStart) > 10*time.Minute {
		st = &authState{WindowStart: now}
		s.auth[ip] = st
	}
	st.Failures++
	if st.Failures >= 5 {
		steps := st.Failures - 5
		if steps > 5 {
			steps = 5
		}
		st.BlockedTill = now.Add(time.Duration(1<<steps) * time.Second)
	}
}

func (s *Server) resetAuthFailures(ip string) {
	s.mu.Lock()
	delete(s.auth, ip)
	s.mu.Unlock()
}

func (s *Server) dashboard(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, 0, "success", s.store.Stats())
}

func (s *Server) publicConfig() any {
	c := s.cfg.Public()
	return struct {
		model.PublicConfig
		ActiveLAN       bool `json:"active_lan"`
		RestartRequired bool `json:"network_restart_required"`
	}{c, s.lanEnabled, c.AllowLAN != s.lanEnabled || c.ListenAddress != s.listenAddress || c.Port != s.listenPort}
}

func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, 0, "success", s.publicConfig())
}

func (s *Server) updateConfig(w http.ResponseWriter, r *http.Request) {
	var req model.AppConfig
	if err := decodeJSON(r, &req); err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	current := s.cfg.Get()
	if err := s.cfg.Update(req); err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	s.finishInitialization()
	_ = s.store.AddAudit("config_update", "config", "", "configuration updated", map[string]interface{}{
		"source_ip": clientIP(r), "node_name_changed": current.NodeName != s.cfg.Get().NodeName, "lan_enabled": s.cfg.Get().AllowLAN,
	})
	respond(w, http.StatusOK, 0, "configuration saved; network changes require restart", s.publicConfig())
}

func previewNote(n *model.QuickNote) {
	end := notePreviewBytes
	if len(n.Content) <= end {
		return
	}
	for !utf8.RuneStart(n.Content[end]) {
		end--
	}
	n.Content = n.Content[:end]
	n.ContentPreview = true
}

func (s *Server) listNotes(w http.ResponseWriter, r *http.Request) {
	folder, recursive, err := parseFolderQuery(r)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	items := s.store.ListNotesInFolder(r.URL.Query().Get("q"), r.URL.Query().Get("tag"), folder, recursive)
	preview := r.URL.Query().Get("preview") == "1"
	for i := range items {
		if items[i].IsBurnAfterRead || items[i].MaxReadCount > 0 {
			items[i].Content = ""
			items[i].ContentRedacted = true
		} else if preview {
			previewNote(&items[i])
		}
	}
	respondPage(w, r, items)
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content         string   `json:"content"`
		ContentType     string   `json:"content_type"`
		Folder          string   `json:"folder"`
		Tags            []string `json:"tags"`
		Pinned          bool     `json:"pinned"`
		IsBurnAfterRead bool     `json:"is_burn_after_read"`
		MaxReadCount    int      `json:"max_read_count"`
		TTLSeconds      int64    `json:"ttl_seconds"`
	}
	if !decodeWritingRequest(w, r, &req) || !validWritingSize(w, req.Content, maxNoteBytes) {
		return
	}
	req.Content = strings.TrimSpace(req.Content)
	if req.Content == "" {
		respond(w, http.StatusBadRequest, 400, "content is required", nil)
		return
	}
	if req.MaxReadCount < 0 || req.MaxReadCount > 1_000_000 {
		respond(w, http.StatusBadRequest, 400, "max_read_count is out of range", nil)
		return
	}
	folder, err := storage.NormalizeFolderPath(req.Folder)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	exp, err := expiryFromSeconds(req.TTLSeconds)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	if req.ContentType == "" {
		req.ContentType = detectContentType(req.Content)
	}
	now := time.Now()
	n := model.QuickNote{ID: storage.NewID("n"), Content: req.Content, ContentType: req.ContentType, Folder: folder, Tags: normalizeTags(append(req.Tags, extractTags(req.Content)...)), Pinned: req.Pinned, IsBurnAfterRead: req.IsBurnAfterRead, MaxReadCount: req.MaxReadCount, ExpiresAt: exp, CreatedAt: now, UpdatedAt: now}
	if err := s.store.CreateNote(n); err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusCreated, 0, "created", n)
}

func (s *Server) getNote(w http.ResponseWriter, r *http.Request) {
	var n model.QuickNote
	var err error
	if r.Method == http.MethodHead {
		n, err = s.store.GetNote(r.PathValue("id"))
	} else {
		n, err = s.store.ReadNote(r.PathValue("id"))
	}
	if err != nil {
		respond(w, http.StatusNotFound, 404, "note not found", nil)
		return
	}
	respond(w, http.StatusOK, 0, "success", n)
}

func (s *Server) manageNote(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.GetNote(r.PathValue("id"))
	if err != nil {
		respond(w, http.StatusNotFound, 404, "note not found", nil)
		return
	}
	respond(w, http.StatusOK, 0, "success", n)
}

func (s *Server) updateNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ExpectedUpdatedAt *time.Time `json:"expected_updated_at"`
		Content           *string    `json:"content"`
		Folder            *string    `json:"folder"`
		Tags              *[]string  `json:"tags"`
		Pinned            *bool      `json:"pinned"`
		IsBurnAfterRead   *bool      `json:"is_burn_after_read"`
		MaxReadCount      *int       `json:"max_read_count"`
		TTLSeconds        *int64     `json:"ttl_seconds"`
	}
	if !decodeWritingRequest(w, r, &req) || (req.Content != nil && !validWritingSize(w, *req.Content, maxNoteBytes)) {
		return
	}
	if req.ExpectedUpdatedAt == nil {
		respond(w, http.StatusPreconditionRequired, 428, "缺少随手记版本，请升级后重新打开编辑器", nil)
		return
	}
	updated, err := s.store.UpdateNote(r.PathValue("id"), func(n *model.QuickNote) error {
		// Both stores invoke this callback inside the write transaction.
		if !n.UpdatedAt.Equal(*req.ExpectedUpdatedAt) {
			return storage.ErrVersionConflict
		}
		if req.Content != nil {
			n.Content = *req.Content
			n.ContentType = detectContentType(*req.Content)
		}
		if req.Folder != nil {
			folder, fErr := storage.NormalizeFolderPath(*req.Folder)
			if fErr != nil {
				return fErr
			}
			n.Folder = folder
		}
		if req.Tags != nil {
			n.Tags = normalizeTags(*req.Tags)
		}
		if req.Pinned != nil {
			n.Pinned = *req.Pinned
		}
		if req.IsBurnAfterRead != nil {
			n.IsBurnAfterRead = *req.IsBurnAfterRead
		}
		if req.MaxReadCount != nil {
			if *req.MaxReadCount < 0 || *req.MaxReadCount > 1_000_000 || (*req.MaxReadCount > 0 && *req.MaxReadCount < n.ReadCount) {
				return errors.New("max_read_count is out of range")
			}
			n.MaxReadCount = *req.MaxReadCount
		}
		if req.TTLSeconds != nil {
			exp, err := expiryFromSeconds(*req.TTLSeconds)
			if err != nil {
				return err
			}
			n.ExpiresAt = exp
		}
		return nil
	})
	if errors.Is(err, storage.ErrVersionConflict) {
		respond(w, http.StatusConflict, 409, "随手记已在其他位置更新，当前输入已保留，可另存副本", nil)
		return
	}
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "note not found", nil)
		return
	}
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	respond(w, http.StatusOK, 0, "updated", updated)
}

func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request) {
	count, err := s.store.DeleteNotes([]string{r.PathValue("id")})
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "note not found", nil)
		return
	}
	if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusOK, 0, "moved to trash", map[string]int{"deleted": count})
}

func (s *Server) bulkDeleteNotes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	count, err := s.store.DeleteNotes(req.IDs)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusOK, 0, "moved to trash", map[string]int{"deleted": count})
}

func (s *Server) rawNote(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.GetNote(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="note.txt"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, n.Content)
	}
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) {
	folder, recursive, err := parseFolderQuery(r)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	items := s.store.ListFilesInFolder(r.URL.Query().Get("q"), r.URL.Query().Get("type"), folder, recursive)
	filter := r.URL.Query().Get("storage")
	if filter != "" && filter != "shortcut" && filter != "copy" && filter != "unavailable" && filter != "record" {
		respond(w, 400, 400, "未知的文件存储类型", nil)
		return
	}
	visible := items[:0]
	for _, item := range items {
		kind := storage.FileStorageKind(item.StoragePath)
		if filter != "" && filter != kind && !(filter == "unavailable" && kind == "shortcut") {
			continue
		}
		file := s.presentFile(item)
		if filter != "unavailable" || file.SourceFileError != "" {
			visible = append(visible, file)
		}
	}
	respondPage(w, r, visible)
}

func (s *Server) uploadFile(w http.ResponseWriter, r *http.Request) {
	allowLongTransfer(w)
	cfg := s.cfg.Get()
	maxBytes := cfg.MaxUploadMB * 1024 * 1024
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+2*1024*1024)
	reader, err := r.MultipartReader()
	if err != nil {
		respond(w, http.StatusBadRequest, 400, "multipart upload required", nil)
		return
	}
	stagingDir := filepath.Join(s.dataDir, "uploads", ".staging")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	var stagingPath, filename, mimeType, digest, rawFolder string
	var size int64
	var ttl int64
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			if stagingPath != "" {
				_ = os.Remove(stagingPath)
			}
			respond(w, http.StatusBadRequest, 400, partErr.Error(), nil)
			return
		}
		var source io.Reader = part
		sourceName := part.FileName()
		if part.FormName() == "local_path" && sourceName == "" {
			file, err := s.openLocalPart(r, part)
			if err != nil {
				_ = part.Close()
				if stagingPath != "" {
					_ = os.Remove(stagingPath)
				}
				respond(w, 400, 400, err.Error(), nil)
				return
			}
			defer file.Close()
			source, sourceName = file, filepath.Base(file.Name())
		}
		if sourceName == "" {
			data, _ := io.ReadAll(io.LimitReader(part, 1024))
			switch part.FormName() {
			case "ttl_seconds":
				ttl, _ = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
			case "folder":
				rawFolder = string(data)
			}
			_ = part.Close()
			continue
		}
		if stagingPath != "" {
			_ = part.Close()
			_ = os.Remove(stagingPath)
			respond(w, http.StatusBadRequest, 400, "only one file per request is allowed", nil)
			return
		}
		filename = sanitizeFilename(sourceName)
		if filename == "" {
			_ = part.Close()
			respond(w, http.StatusBadRequest, 400, "invalid file name", nil)
			return
		}
		token, tokenErr := storage.NewSecureToken()
		if tokenErr != nil {
			_ = part.Close()
			respond(w, http.StatusInternalServerError, 500, tokenErr.Error(), nil)
			return
		}
		stagingPath = filepath.Join(stagingDir, token)
		dst, createErr := os.OpenFile(stagingPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if createErr != nil {
			_ = part.Close()
			respond(w, http.StatusInternalServerError, 500, createErr.Error(), nil)
			return
		}
		h := sha256.New()
		prefix := make([]byte, 512)
		n, readErr := io.ReadFull(source, prefix)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			_ = dst.Close()
			_ = part.Close()
			_ = os.Remove(stagingPath)
			respond(w, http.StatusBadRequest, 400, readErr.Error(), nil)
			return
		}
		prefix = prefix[:n]
		mimeType = http.DetectContentType(prefix)
		written, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(io.MultiReader(bytes.NewReader(prefix), source), maxBytes+1))
		size = written
		closeErr := dst.Close()
		_ = part.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(stagingPath)
			if copyErr == nil {
				copyErr = closeErr
			}
			respond(w, http.StatusBadRequest, 400, copyErr.Error(), nil)
			return
		}
		if size > maxBytes {
			_ = os.Remove(stagingPath)
			respond(w, http.StatusRequestEntityTooLarge, 413, "file exceeds upload limit", nil)
			return
		}
		digest = hex.EncodeToString(h.Sum(nil))
	}
	if stagingPath == "" {
		respond(w, http.StatusBadRequest, 400, "file is required", nil)
		return
	}
	defer os.Remove(stagingPath)
	folder, err := storage.NormalizeFolderPath(rawFolder)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	exp, err := expiryFromSeconds(ttl)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	id := storage.NewID("f")
	asset := model.FileAsset{
		ID: id, FileName: filename, FileSize: size, MIMEType: mimeType, Folder: folder,
		FileHash: digest, IsVideo: strings.HasPrefix(mimeType, "video/"),
		DownloadURL: "/api/v1/files/" + id + "/download", ExpiresAt: exp, CreatedAt: time.Now(),
	}
	asset.StoragePath = s.managedFilePath(asset)
	if asset.IsVideo {
		asset.StreamURL = "/api/v1/files/" + id + "/stream"
	}
	s.fileStorageMu.Lock()
	err = s.commitFileBlob(stagingPath, asset, false)
	s.fileStorageMu.Unlock()
	if errors.Is(err, errBlobIntegrity) {
		respond(w, 409, 409, err.Error(), nil)
	} else if err != nil {
		respond(w, 500, 500, err.Error(), nil)
	} else {
		respond(w, 201, 0, "uploaded", s.presentFile(asset))
	}
}

func (s *Server) renameFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FileName *string `json:"file_name"`
		Folder   *string `json:"folder"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	if req.FileName == nil && req.Folder == nil {
		respond(w, http.StatusBadRequest, 400, "file_name or folder is required", nil)
		return
	}
	asset, err := s.store.UpdateFile(r.PathValue("id"), req.FileName, req.Folder)
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "file not found", nil)
		return
	}
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	respond(w, http.StatusOK, 0, "renamed", s.presentFile(asset))
}

func (s *Server) downloadFile(w http.ResponseWriter, r *http.Request) { s.serveAsset(w, r, false) }
func (s *Server) streamFile(w http.ResponseWriter, r *http.Request)   { s.serveAsset(w, r, true) }

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, inline bool) {
	asset, err := s.store.GetFile(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.serveFile(w, r, asset, inline, shouldCountDownload(r))
}

func (s *Server) createMediaTicket(w http.ResponseWriter, r *http.Request) {
	asset, err := s.store.GetFile(r.PathValue("id"))
	if err != nil {
		respond(w, http.StatusNotFound, 404, "file not found", nil)
		return
	}
	if _, err := s.readableFile(asset); err != nil {
		respond(w, 409, 409, err.Error(), nil)
		return
	}
	var req struct {
		Disposition string `json:"disposition"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			respond(w, http.StatusBadRequest, 400, err.Error(), nil)
			return
		}
	}
	if req.Disposition != "inline" {
		req.Disposition = "attachment"
	}
	nonce, err := storage.NewSecureToken()
	if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	ticket := mediaTicket{FileID: asset.ID, Disposition: req.Disposition, ExpiresUnix: time.Now().Add(10 * time.Minute).Unix(), Nonce: nonce}
	signed, err := s.signValue(ticket)
	if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusCreated, 0, "ticket created", map[string]interface{}{"url": s.safeBaseURL(r) + "/media/" + signed, "expires_at": time.Unix(ticket.ExpiresUnix, 0)})
}

func (s *Server) serveMediaTicket(w http.ResponseWriter, r *http.Request) {
	var ticket mediaTicket
	if err := s.verifySignedValue(r.PathValue("ticket"), &ticket); err != nil || time.Now().Unix() >= ticket.ExpiresUnix {
		http.Error(w, "media ticket expired", http.StatusGone)
		return
	}
	asset, err := s.store.GetFile(ticket.FileID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	inline := ticket.Disposition == "inline"
	count := r.Method == http.MethodGet && s.markTicketCounted(ticket.Nonce, time.Unix(ticket.ExpiresUnix, 0))
	s.serveFile(w, r, asset, inline, count)
}

func (s *Server) markTicketCounted(nonce string, expires time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	// Sweep expired tickets only when the map grows or once per minute instead
	// of scanning every entry on each media request.
	if len(s.counted) > 256 || now.After(s.countedSweep) {
		for key, exp := range s.counted {
			if now.After(exp) {
				delete(s.counted, key)
			}
		}
		s.countedSweep = now.Add(time.Minute)
	}
	if _, ok := s.counted[nonce]; ok {
		return false
	}
	s.counted[nonce] = expires
	return true
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, asset model.FileAsset, inline, count bool) {
	f, err := s.openAsset(asset)
	if err != nil {
		if errors.Is(err, errShortcutMissing) || errors.Is(err, errShortcutUnavailable) || errors.Is(err, errShortcutChanged) || errors.Is(err, errBlobIntegrity) {
			http.Error(w, err.Error(), http.StatusConflict)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", asset.MIMEType)
	w.Header().Set("ETag", `"sha256-`+asset.FileHash+`"`)
	disposition := "attachment"
	if inline && safeInlineMIME(asset.MIMEType) {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", disposition+`; filename*=UTF-8''`+url.PathEscape(asset.FileName))
	if count && r.Method == http.MethodGet {
		if err := s.store.IncrementDownload(asset.ID); err != nil {
			http.Error(w, "could not record download", http.StatusInternalServerError)
			return
		}
	}
	http.ServeContent(w, r, asset.FileName, asset.CreatedAt, f)
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	s.deleteFiles(w, []string{r.PathValue("id")})
}

func (s *Server) bulkDeleteFiles(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	s.deleteFiles(w, req.IDs)
}

func (s *Server) deleteFiles(w http.ResponseWriter, ids []string) {
	s.fileStorageMu.Lock()
	defer s.fileStorageMu.Unlock()
	for _, id := range ids {
		if _, busy := s.activeFileTransfers.Load(id); busy {
			respond(w, 409, 409, "文件正在转移，请稍后再删除", nil)
			return
		}
	}
	deleted, err := s.store.DeleteFiles(ids)
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "file not found", nil)
		return
	}
	if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusOK, 0, "moved to trash", map[string]int{"deleted": len(deleted)})
}

func (s *Server) listPads(w http.ResponseWriter, r *http.Request) {
	folder, recursive, err := parseFolderQuery(r)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	items := s.store.ListPadsInFolder(r.URL.Query().Get("q"), folder, recursive)
	for i := range items {
		items[i].Content = ""
	}
	respondPage(w, r, items)
}

func (s *Server) createPad(w http.ResponseWriter, r *http.Request) {
	var req struct{ Title, Content, Folder string }
	if !decodeWritingRequest(w, r, &req) || !validWritingSize(w, req.Content, maxPadBytes) {
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" || len([]rune(req.Title)) > 200 {
		respond(w, http.StatusBadRequest, 400, "invalid document title", nil)
		return
	}
	folder, err := storage.NormalizeFolderPath(req.Folder)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	now := time.Now()
	p := model.PadDocument{ID: storage.NewID("pad"), Title: req.Title, Content: req.Content, Folder: folder, Version: 1, CreatedAt: now, UpdatedAt: now}
	if err := s.store.CreatePad(p); err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusCreated, 0, "created", p)
}

func (s *Server) getPad(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.GetPad(r.PathValue("id"))
	if err != nil {
		respond(w, http.StatusNotFound, 404, "document not found", nil)
		return
	}
	respond(w, http.StatusOK, 0, "success", p)
}

func (s *Server) updatePad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title, Content string
		Folder         *string `json:"folder"`
		Version        int
	}
	if !decodeWritingRequest(w, r, &req) || !validWritingSize(w, req.Content, maxPadBytes) {
		return
	}
	p, err := s.store.UpdatePadWithFolder(r.PathValue("id"), req.Title, req.Content, req.Folder, req.Version)
	if errors.Is(err, storage.ErrVersionConflict) {
		current, _ := s.store.GetPad(r.PathValue("id"))
		respond(w, http.StatusConflict, 409, "version conflict", current)
		return
	}
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "document not found", nil)
		return
	}
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	respond(w, http.StatusOK, 0, "saved", p)
}

func (s *Server) deletePad(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeletePad(r.PathValue("id")); errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "document not found", nil)
	} else if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
	} else {
		respond(w, http.StatusOK, 0, "moved to trash", nil)
	}
}

func (s *Server) listShares(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, 0, "success", s.store.ListShares())
}

func (s *Server) createShare(w http.ResponseWriter, r *http.Request) {
	s.storageMu.RLock()
	folderWorkspace := s.storageState.Engine == "folder"
	s.storageMu.RUnlock()
	if folderWorkspace {
		respond(w, 412, 412, "请先配置公开交付服务器，再从公开交付创建链接", nil)
		return
	}
	var req struct {
		ObjectType     string `json:"object_type"`
		ObjectID       string `json:"object_id"`
		TTLSeconds     int64  `json:"ttl_seconds"`
		MaxAccessCount int    `json:"max_access_count"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	if req.MaxAccessCount < 0 || req.MaxAccessCount > 1_000_000 {
		respond(w, http.StatusBadRequest, 400, "max_access_count is out of range", nil)
		return
	}
	name, err := s.shareObjectName(req.ObjectType, req.ObjectID)
	if err != nil {
		respond(w, http.StatusNotFound, 404, "object not found", nil)
		return
	}
	exp, err := expiryFromSeconds(req.TTLSeconds)
	if err != nil {
		respond(w, http.StatusBadRequest, 400, err.Error(), nil)
		return
	}
	token, err := storage.NewSecureToken()
	if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	link := model.ShareLink{ID: storage.NewID("shr"), Token: token, ObjectType: req.ObjectType, ObjectID: req.ObjectID, Name: name, MaxAccessCount: req.MaxAccessCount, ExpiresAt: exp, CreatedAt: time.Now(), Status: "active"}
	link.URL = s.safeBaseURL(r) + "/s/" + token
	if err := s.store.CreateShare(link); err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
		return
	}
	respond(w, http.StatusCreated, 0, "share created", link)
}

func (s *Server) revokeShare(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RevokeShare(r.PathValue("id")); errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "share not found", nil)
	} else if err != nil {
		respond(w, http.StatusInternalServerError, 500, err.Error(), nil)
	} else {
		respond(w, http.StatusOK, 0, "revoked", nil)
	}
}

func (s *Server) shareObjectName(kind, id string) (string, error) {
	switch kind {
	case "note":
		n, err := s.store.GetNote(id)
		return compactText(n.Content, 80), err
	case "file":
		f, err := s.store.GetFile(id)
		if err == nil {
			if path, pathErr := s.readableFile(f); pathErr != nil {
				return "", pathErr
			} else if info, statErr := os.Stat(path); statErr != nil || info.Size() != f.FileSize {
				return "", storage.ErrNotFound
			}
		}
		return f.FileName, err
	case "pad":
		p, err := s.store.GetPad(id)
		return p.Title, err
	default:
		return "", errors.New("unsupported object type")
	}
}

func (s *Server) serveShare(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if !s.enterShare(clientIP(r) + "|" + token) {
		http.Error(w, "too many share requests", http.StatusTooManyRequests)
		return
	}
	defer s.leaveShare(clientIP(r) + "|" + token)
	newSession := !s.validShareSession(r, token)
	link, err := s.store.LookupShareByToken(token, !newSession)
	if err != nil {
		s.writeShareError(w, err)
		return
	}
	// Validate the target, including the physical blob, before consuming a limited access.
	if err := s.validateShareTarget(link); err != nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodHead && newSession {
		link, err = s.store.ConsumeShare(token)
		if err != nil {
			s.writeShareError(w, err)
			return
		}
		s.setShareSession(w, link)
	}
	switch link.ObjectType {
	case "note":
		var n model.QuickNote
		if r.Method == http.MethodHead || !newSession {
			n, err = s.store.GetNote(link.ObjectID)
		} else {
			n, err = s.store.ReadNote(link.ObjectID)
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		serveSharedText(w, r, link.Name, n.Content)
	case "pad":
		p, getErr := s.store.GetPad(link.ObjectID)
		if getErr != nil {
			http.NotFound(w, r)
			return
		}
		serveSharedText(w, r, p.Title, p.Content)
	case "file":
		f, getErr := s.store.GetFile(link.ObjectID)
		if getErr != nil {
			http.NotFound(w, r)
			return
		}
		s.servePublicFile(w, r, f)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) validateShareTarget(link model.ShareLink) error {
	switch link.ObjectType {
	case "note":
		_, err := s.store.GetNote(link.ObjectID)
		return err
	case "pad":
		_, err := s.store.GetPad(link.ObjectID)
		return err
	case "file":
		f, err := s.store.GetFile(link.ObjectID)
		if err != nil {
			return err
		}
		path, err := s.readableFile(f)
		if err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() != f.FileSize {
			return storage.ErrNotFound
		}
		return nil
	default:
		return storage.ErrNotFound
	}
}

func (s *Server) shareCookieSecure() bool {
	cfg := s.cfg.Get()
	if cfg.TLSCertFile != "" {
		return true
	}
	if u, err := url.Parse(cfg.PublicBaseURL); err == nil {
		return strings.EqualFold(u.Scheme, "https")
	}
	return false
}

func shouldCountDownload(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	rangeHeader := strings.TrimSpace(r.Header.Get("Range"))
	return rangeHeader == "" || strings.HasPrefix(rangeHeader, "bytes=0-")
}

func (s *Server) enterShare(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shareIP[key] >= 4 {
		return false
	}
	s.shareIP[key]++
	return true
}
func (s *Server) leaveShare(key string) {
	s.mu.Lock()
	if s.shareIP[key] <= 1 {
		delete(s.shareIP, key)
	} else {
		s.shareIP[key]--
	}
	s.mu.Unlock()
}

func (s *Server) writeShareError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrShareExpired), errors.Is(err, storage.ErrShareRevoked), errors.Is(err, storage.ErrShareExhausted):
		http.Error(w, err.Error(), http.StatusGone)
	default:
		http.Error(w, "share not found", http.StatusNotFound)
	}
}

func (s *Server) servePublicFile(w http.ResponseWriter, r *http.Request, f model.FileAsset) {
	file, err := s.openAsset(f)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", f.MIMEType)
	w.Header().Set("ETag", `"sha256-`+f.FileHash+`"`)
	disposition := "attachment"
	if safeInlineMIME(f.MIMEType) {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", disposition+`; filename*=UTF-8''`+url.PathEscape(f.FileName))
	http.ServeContent(w, r, f.FileName, f.CreatedAt, file)
}

func serveSharedText(w http.ResponseWriter, r *http.Request, title, content string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>%s</title><style>body{max-width:900px;margin:48px auto;padding:0 24px;font:16px/1.7 system-ui;background:#f7f8fa;color:#172033}pre{white-space:pre-wrap;word-break:break-word;background:white;padding:24px;border-radius:14px;box-shadow:0 6px 28px #0001}</style><h1>%s</h1><pre>%s</pre>`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(content))
}

func (s *Server) setShareSession(w http.ResponseWriter, link model.ShareLink) {
	expires := time.Now().Add(shareSessionDuration)
	if link.ExpiresAt != nil && link.ExpiresAt.Before(expires) {
		expires = *link.ExpiresAt
	}
	value, err := s.signValue(shareSession{Token: link.Token, ExpiresUnix: expires.Unix()})
	if err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "omnishare_share", Value: value, Path: "/s/" + link.Token, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.shareCookieSecure(), Expires: expires, MaxAge: int(time.Until(expires).Seconds())})
}

func (s *Server) validShareSession(r *http.Request, token string) bool {
	cookie, err := r.Cookie("omnishare_share")
	if err != nil {
		return false
	}
	var session shareSession
	return s.verifySignedValue(cookie.Value, &session) == nil && session.Token == token && time.Now().Unix() < session.ExpiresUnix
}

func (s *Server) signValue(value interface{}) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	mac := hmac.New(sha256.New, s.ticketKey)
	_, _ = mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (s *Server) verifySignedValue(value string, target interface{}) error {
	parts := strings.Split(value, ".")
	if len(parts) != 2 {
		return errors.New("invalid signature")
	}
	provided, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, s.ticketKey)
	_, _ = mac.Write([]byte(parts[0]))
	expected := mac.Sum(nil)
	if len(provided) != len(expected) || subtle.ConstantTimeCompare(provided, expected) != 1 {
		return errors.New("invalid signature")
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func (s *Server) safeBaseURL(r *http.Request) string {
	cfg := s.cfg.Get()
	if cfg.PublicBaseURL != "" {
		return strings.TrimRight(cfg.PublicBaseURL, "/")
	}
	if s.validHost(r.Host) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + r.Host
	}
	scheme := "http"
	if cfg.TLSCertFile != "" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://127.0.0.1:%d", scheme, cfg.Port)
}

func compactText(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	r := []rune(value)
	if len(r) <= limit {
		return value
	}
	return string(r[:limit]) + "…"
}

func (s *Server) listTrash(w http.ResponseWriter, r *http.Request) {
	items := s.store.ListTrash(r.URL.Query().Get("type"))
	respondPage(w, r, items)
}

func (s *Server) restoreTrash(w http.ResponseWriter, r *http.Request) {
	s.fileStorageMu.Lock()
	defer s.fileStorageMu.Unlock()
	if err := s.store.RestoreTrash(r.PathValue("type"), r.PathValue("id")); errors.Is(err, storage.ErrNotFound) {
		respond(w, http.StatusNotFound, 404, "trash item not found", nil)
	} else if err != nil {
		respond(w, http.StatusConflict, 409, err.Error(), nil)
	} else {
		respond(w, http.StatusOK, 0, "restored", nil)
	}
}

func (s *Server) purgeTrash(w http.ResponseWriter, r *http.Request) {
	s.fileStorageMu.Lock()
	defer s.fileStorageMu.Unlock()
	warning, err := s.purgeTrashItem(r.PathValue("type"), r.PathValue("id"))
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, 404, 404, "trash item not found", nil)
	} else if err != nil {
		respond(w, 500, 500, err.Error(), nil)
	} else {
		respond(w, http.StatusOK, 0, "permanently deleted", map[string]string{"warning": warning})
	}
}

// File blob publication and physical removal share fileStorageMu.
func (s *Server) purgeTrashItem(kind, id string) (string, error) {
	var stagedFrom, stagedTo string
	if kind == "file" {
		f, err := s.store.GetTrashedFile(id)
		if err != nil {
			return "", err
		}
		if err := storage.ValidateStoragePath(f.StoragePath); err != nil {
			return "", err
		}
		if f.StoragePath != "" && !s.store.StorageReferencedByOthers(f.StoragePath, f.ID) {
			stagedFrom = filepath.Join(s.dataDir, f.StoragePath)
			stagedTo = filepath.Join(s.dataDir, "uploads", ".purging", f.ID)
			if err := os.MkdirAll(filepath.Dir(stagedTo), 0o700); err != nil {
				return "", err
			}
			if err := os.Rename(stagedFrom, stagedTo); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	if _, err := s.store.PurgeTrash(kind, id); err != nil {
		if stagedTo != "" {
			_ = os.Rename(stagedTo, stagedFrom)
		}
		return "", err
	}
	if stagedTo != "" {
		if err := os.Remove(stagedTo); err != nil && !errors.Is(err, os.ErrNotExist) {
			warning := "metadata removed; physical purge is pending"
			_ = s.store.AddAudit("purge_pending", "file", id, warning, map[string]interface{}{"path": filepath.Base(stagedTo), "error": err.Error()})
			return warning, nil
		}
	}
	return "", nil
}

// PurgeExpiredFileTrash uses the same publication lock as interactive file
// deletion and transfer so a new reference cannot race a physical unlink.
func (s *Server) PurgeExpiredFileTrash(days int) error {
	s.dataMu.RLock()
	defer s.dataMu.RUnlock()
	s.fileStorageMu.Lock()
	defer s.fileStorageMu.Unlock()
	files, _, err := s.store.PurgeExpiredTrash(days)
	if err != nil {
		return err
	}
	for _, f := range files {
		if f.StoragePath == "" || s.store.StorageReferencedByOthers(f.StoragePath, f.ID) {
			continue
		}
		if invalid := storage.ValidateStoragePath(f.StoragePath); invalid != nil {
			err = errors.Join(err, invalid)
			continue
		}
		if removeErr := os.Remove(filepath.Join(s.dataDir, f.StoragePath)); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
			_ = s.store.AddAudit("purge_pending", "file", f.ID, "automatic physical deletion failed", nil)
		}
	}
	return err
}

func (s *Server) emptyTrash(w http.ResponseWriter, _ *http.Request) {
	s.fileStorageMu.Lock()
	defer s.fileStorageMu.Unlock()
	files, count, err := s.store.EmptyTrash()
	if errors.Is(err, storage.ErrNotFound) {
		respond(w, 200, 0, "trash already empty", map[string]int{"deleted": 0})
		return
	}
	if err != nil {
		respond(w, 500, 500, err.Error(), nil)
		return
	}
	failed := []string{}
	seen := map[string]bool{}
	for _, f := range files {
		if f.StoragePath == "" || seen[f.StoragePath] || s.store.StorageReferencedByOthers(f.StoragePath, f.ID) {
			continue
		}
		if storage.ValidateStoragePath(f.StoragePath) != nil {
			failed = append(failed, f.ID)
			continue
		}
		seen[f.StoragePath] = true
		if err := os.Remove(filepath.Join(s.dataDir, f.StoragePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = append(failed, f.ID)
		}
	}
	if len(failed) > 0 {
		_ = s.store.AddAudit("purge_pending", "trash", "", "some physical files could not be removed", map[string]interface{}{"file_ids": failed})
	}
	respond(w, http.StatusOK, 0, "trash emptied", map[string]interface{}{"deleted": count, "files": len(files), "physical_delete_failures": failed})
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	respond(w, http.StatusOK, 0, "success", s.store.ListAudits(limit))
}

func (s *Server) listDevices(w http.ResponseWriter, r *http.Request) {
	s.workspaceDevices(w, r)
}

func readBackupPassword(h http.Header) (string, error) {
	const name = "X-OmniShare-Backup-Password"
	raw, encoded := h.Values(name), h.Values(name+"-Base64")
	if len(encoded) == 0 && len(raw) <= 1 {
		return h.Get(name), nil
	}
	if len(encoded) == 1 && len(raw) == 0 {
		b, err := base64.StdEncoding.Strict().DecodeString(encoded[0])
		if err == nil && len(b) > 0 && utf8.Valid(b) {
			return string(b), nil
		}
	}
	return "", errors.New("备份口令编码无效，请重新输入")
}

func (s *Server) backup(w http.ResponseWriter, r *http.Request) {
	allowLongTransfer(w)
	password, err := readBackupPassword(r.Header)
	if err != nil {
		respond(w, 400, 400, err.Error(), nil)
		return
	}
	tmp, err := os.CreateTemp(s.dataDir, "omnishare-backup-*.zip")
	if err != nil {
		respond(w, 500, 500, err.Error(), nil)
		return
	}
	name := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(name)
	manifest, err := s.generateBackup(name)
	if err != nil {
		respond(w, 500, 500, err.Error(), nil)
		return
	}
	f, err := os.Open(name)
	if err != nil {
		respond(w, 500, 500, err.Error(), nil)
		return
	}
	defer f.Close()

	// A password turns the archive into a real AES-256-GCM encrypted package.
	// Both paths stream from the temporary ZIP, so a multi-gigabyte backup never
	// has to fit in memory.
	stamp := time.Now().Format("20060102-150405")
	if password == "" {
		info, _ := f.Stat()
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="omnishare-backup-`+stamp+`.zip"`)
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="omnishare-backup-`+stamp+`.osb"`)
	encoder, err := NewBackupEncryptWriter(w, password, manifest)
	if err != nil {
		respond(w, 500, 500, err.Error(), nil)
		return
	}
	if _, err := io.Copy(encoder, f); err != nil {
		return
	}
	if err := encoder.Close(); err != nil {
		return
	}
}

func (s *Server) generateBackup(path string) (model.BackupManifest, error) {
	configJSON, err := s.cfg.BackupJSON()
	if err != nil {
		return model.BackupManifest{}, err
	}
	var manifest model.BackupManifest
	err = s.store.WithSnapshot(func(stateJSON []byte, files []model.FileAsset) error {
		manifest = model.BackupManifest{FormatVersion: 1, AppVersion: Version, CreatedAt: time.Now().UTC(), StateSHA256: hexDigest(stateJSON), ConfigSHA256: hexDigest(configJSON), Files: []model.BackupFileManifest{}}
		unique := map[string]model.FileAsset{}
		for _, f := range files {
			if f.StoragePath != "" {
				unique[f.StoragePath] = f
			}
		}
		paths := make([]string, 0, len(unique))
		for p := range unique {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		limit := s.cfg.Get().BackupMaxMB * 1024 * 1024
		var total int64
		for _, p := range paths {
			f := unique[p]
			full := filepath.Join(s.dataDir, p)
			info, err := os.Stat(full)
			if err != nil {
				return fmt.Errorf("backup missing file %s: %w", f.ID, err)
			}
			digest := f.FileHash
			if shortcutBlob(p) {
				if _, err := s.readShortcut(f); err != nil || info.Size() > 16<<10 {
					return fmt.Errorf("backup shortcut integrity failure for %s", f.ID)
				}
				data, err := os.ReadFile(full)
				if err != nil {
					return err
				}
				digest = hexDigest(data)
			} else if info.Size() != f.FileSize || !fileHashMatches(full, f.FileHash) {
				return fmt.Errorf("backup integrity failure for %s", f.ID)
			}
			total += info.Size()
			if total > limit {
				// Producing an archive restore would refuse is worse than failing
				// here with an actionable message.
				return fmt.Errorf("backup exceeds the configured %d MB limit; raise backup_max_mb first", s.cfg.Get().BackupMaxMB)
			}
			manifest.Files = append(manifest.Files, model.BackupFileManifest{ID: f.ID, ArchivePath: filepath.ToSlash(p), Size: info.Size(), SHA256: digest})
		}
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		zw := zip.NewWriter(out)
		writeBytes := func(name string, data []byte) error {
			h := &zip.FileHeader{Name: name, Method: zip.Deflate}
			h.SetMode(0o600)
			entry, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			_, err = entry.Write(data)
			return err
		}
		if err := writeBytes("omnishare.json", stateJSON); err != nil {
			_ = zw.Close()
			_ = out.Close()
			return err
		}
		if err := writeBytes("config.json", configJSON); err != nil {
			_ = zw.Close()
			_ = out.Close()
			return err
		}
		for _, item := range manifest.Files {
			full := filepath.Join(s.dataDir, filepath.FromSlash(item.ArchivePath))
			src, err := os.Open(full)
			if err != nil {
				_ = zw.Close()
				_ = out.Close()
				return err
			}
			header := &zip.FileHeader{Name: item.ArchivePath, Method: zip.Store}
			header.SetMode(0o600)
			entry, err := zw.CreateHeader(header)
			if err == nil {
				_, err = io.Copy(entry, src)
			}
			_ = src.Close()
			if err != nil {
				_ = zw.Close()
				_ = out.Close()
				return err
			}
		}
		manifestJSON, _ := json.MarshalIndent(manifest, "", "  ")
		if err := writeBytes("backup-manifest.json", manifestJSON); err != nil {
			_ = zw.Close()
			_ = out.Close()
			return err
		}
		if err := zw.Close(); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
	return manifest, err
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	allowLongTransfer(w)
	if r.Header.Get("X-OmniShare-Confirm") != "RESTORE-BACKUP" {
		respond(w, 400, 400, "restore requires X-OmniShare-Confirm: RESTORE-BACKUP", nil)
		return
	}
	password, err := readBackupPassword(r.Header)
	if err != nil {
		respond(w, 400, 400, err.Error(), nil)
		return
	}
	// Restore accepts a backup no larger than the export allows; the old
	// MaxUploadMB-derived cap silently rejected archives the server had just
	// produced.
	backupLimit := s.cfg.Get().BackupMaxMB * 1024 * 1024
	max := backupLimit + multipartOverheadMB*1024*1024
	r.Body = http.MaxBytesReader(w, r.Body, max)
	// A restore may upload for hours on a slow link, but a dead connection must
	// still be reclaimed. Reset an idle timer on every successful read instead
	// of using a fixed total timeout.
	idleBody := newIdleTimeoutBody(r.Body, restoreIdleTimeout, w)
	defer idleBody.Stop()
	r.Body = idleBody
	reader, err := r.MultipartReader()
	if err != nil {
		respond(w, 400, 400, "multipart backup upload required", nil)
		return
	}
	var archive string
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			respond(w, 400, 400, err.Error(), nil)
			return
		}
		var source io.Reader = part
		if part.FormName() == "local_path" && part.FileName() == "" {
			max = backupLimit
			file, err := s.openLocalPart(r, part)
			if err != nil {
				respond(w, 400, 400, err.Error(), nil)
				return
			}
			defer file.Close()
			source = file
		} else if part.FormName() != "backup" || part.FileName() == "" {
			_ = part.Close()
			continue
		}
		tmp, err := os.CreateTemp(s.dataDir, "restore-*.zip")
		if err != nil {
			respond(w, 500, 500, err.Error(), nil)
			return
		}
		archive = tmp.Name()
		copied, copyErr := io.Copy(tmp, io.LimitReader(source, max+1))
		closeErr := tmp.Close()
		_ = part.Close()
		if copied > max {
			_ = os.Remove(archive)
			respond(w, 413, 413, "备份文件超过恢复上限", nil)
			return
		}
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(archive)
			respond(w, 400, 400, "could not save backup", nil)
			return
		}
		break
	}
	if archive == "" {
		respond(w, 400, 400, "backup file is required", nil)
		return
	}
	defer os.Remove(archive)

	// Restore accepts both the encrypted .osb container and the legacy plain
	// ZIP, so upgrades do not strand older backups.
	var expected *model.BackupManifest
	if encrypted, err := IsEncryptedBackup(archive); err != nil {
		respond(w, 400, 400, "could not inspect backup", nil)
		return
	} else if encrypted {
		if password == "" {
			respond(w, 400, 400, "这是加密备份，请输入导出时使用的备份口令", nil)
			return
		}
		decrypted, err := os.CreateTemp(s.dataDir, "restore-decrypted-*.zip")
		if err != nil {
			respond(w, 500, 500, err.Error(), nil)
			return
		}
		decryptedPath := decrypted.Name()
		defer os.Remove(decryptedPath)
		src, err := os.Open(archive)
		if err != nil {
			_ = decrypted.Close()
			respond(w, 400, 400, "could not read backup", nil)
			return
		}
		header, decErr := DecryptBackup(src, decrypted, password)
		// Older WebViews sent a ByteString header and HTTP trimmed its outer
		// whitespace. Only retry that representation for an old archive when
		// the first record failed authentication and no bytes were written.
		if errors.Is(decErr, errFirstBackupRecord) && !header.ExactPassword && r.Header.Get("X-OmniShare-Backup-Password-Base64") != "" {
			if old := legacyBrowserPassword(password); old != "" && old != password {
				if _, err := src.Seek(0, io.SeekStart); err == nil {
					header, decErr = DecryptBackup(src, decrypted, old)
				}
			}
		}
		_ = src.Close()
		closeErr := decrypted.Close()
		if closeErr != nil {
			respond(w, 500, 500, "无法写入解密后的备份文件", nil)
			return
		}
		if decErr != nil {
			respond(w, 400, 400, "备份口令不正确，或备份文件已损坏", nil)
			return
		}
		expected = &header.Manifest
		archive = decryptedPath
	}
	if err := s.applyRestore(archive, expected); err != nil {
		respond(w, 409, 409, err.Error(), nil)
		return
	}
	_ = s.store.AddAudit("restore", "backup", "", "backup restored", requestMetadata(r))
	respond(w, 200, 0, "backup restored; restart is recommended", nil)
}

func (s *Server) applyRestore(archive string, expected *model.BackupManifest) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	if len(zr.File) > maxRestoreZIPEntries {
		return errors.New("backup contains too many ZIP entries")
	}
	entries := map[string]*zip.File{}
	limit := uint64(s.cfg.Get().BackupMaxMB) << 20
	var compressedTotal, uncompressedTotal uint64
	for _, f := range zr.File {
		clean := filepath.ToSlash(filepath.Clean(f.Name))
		if strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || clean == "." {
			return errors.New("backup contains unsafe path")
		}
		if _, exists := entries[clean]; exists {
			return fmt.Errorf("backup contains duplicate path: %s", clean)
		}
		entries[clean] = f
		compressedTotal += uint64(f.CompressedSize64)
		uncompressedTotal += f.UncompressedSize64
		if uncompressedTotal > limit {
			return errors.New("backup uncompressed size exceeds the configured backup limit")
		}
		if f.UncompressedSize64 > limit {
			return fmt.Errorf("backup file exceeds size limit: %s", clean)
		}
		if compressedTotal > limit {
			return errors.New("backup compressed size exceeds the configured backup limit")
		}
	}
	manifestFile, stateFile, configFile := entries["backup-manifest.json"], entries["omnishare.json"], entries["config.json"]
	if manifestFile == nil || stateFile == nil || configFile == nil {
		return errors.New("backup manifest, state or config is missing")
	}
	readZip := func(f *zip.File, limit int64) ([]byte, error) {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, limit))
	}
	manifestJSON, err := readZip(manifestFile, 4*1024*1024)
	if err != nil {
		return err
	}
	var manifest model.BackupManifest
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		return err
	}
	if manifest.FormatVersion != 1 {
		return errors.New("unsupported backup format")
	}
	// The encrypted header is authenticated and carries a copy of the manifest.
	// Both copies must agree, which catches truncation or a container/archive
	// mismatch before anything is extracted.
	if expected != nil {
		if manifest.StateSHA256 != expected.StateSHA256 || manifest.ConfigSHA256 != expected.ConfigSHA256 || len(manifest.Files) != len(expected.Files) {
			return errors.New("encrypted header manifest does not match the archive")
		}
		expectedFiles := map[string]model.BackupFileManifest{}
		for _, item := range expected.Files {
			expectedFiles[item.ArchivePath] = item
		}
		for _, item := range manifest.Files {
			if other, ok := expectedFiles[item.ArchivePath]; !ok || other.Size != item.Size || other.SHA256 != item.SHA256 || other.ID != item.ID {
				return errors.New("encrypted header file manifest does not match the archive")
			}
		}
	}
	if len(manifest.Files) > maxRestoreManifestFiles {
		return errors.New("backup manifest contains too many files")
	}
	manifestPaths := map[string]struct{}{}
	var manifestTotal uint64
	for _, item := range manifest.Files {
		clean := filepath.ToSlash(filepath.Clean(item.ArchivePath))
		if err := storage.ValidateStoragePath(clean); err != nil {
			return fmt.Errorf("backup contains unsafe manifest path: %s", item.ArchivePath)
		}
		if _, exists := manifestPaths[clean]; exists {
			return fmt.Errorf("backup manifest contains duplicate path: %s", clean)
		}
		manifestPaths[clean] = struct{}{}
		if item.Size < 0 || uint64(item.Size) > limit {
			return fmt.Errorf("backup file exceeds size limit: %s", clean)
		}
		manifestTotal += uint64(item.Size)
		if manifestTotal > limit {
			return errors.New("backup manifest size exceeds the configured backup limit")
		}
		if entries[clean] == nil {
			return fmt.Errorf("backup file missing: %s", item.ArchivePath)
		}
	}
	stateJSON, err := readZip(stateFile, 256*1024*1024)
	if err != nil {
		return err
	}
	if hexDigest(stateJSON) != manifest.StateSHA256 {
		return errors.New("state checksum mismatch")
	}
	configJSON, err := readZip(configFile, 16*1024*1024)
	if err != nil {
		return err
	}
	if hexDigest(configJSON) != manifest.ConfigSHA256 {
		return errors.New("config checksum mismatch")
	}
	stage := filepath.Join(s.dataDir, "restore-staging-"+storage.NewID("r"))
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, item := range manifest.Files {
		f := entries[item.ArchivePath]
		if f == nil {
			return fmt.Errorf("backup file missing: %s", item.ArchivePath)
		}
		target := filepath.Join(stage, filepath.FromSlash(item.ArchivePath))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			_ = src.Close()
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), src)
		_ = src.Close()
		closeErr := dst.Close()
		if copyErr != nil || closeErr != nil {
			return errors.New("could not extract backup")
		}
		if n != item.Size || hex.EncodeToString(h.Sum(nil)) != item.SHA256 {
			return fmt.Errorf("backup file checksum mismatch: %s", item.ArchivePath)
		}
	}
	newUploads := filepath.Join(stage, "uploads")
	if err := os.MkdirAll(newUploads, 0o700); err != nil {
		return err
	}

	// Everything above (unzip and checksum verification) runs
	// without the exclusive lock, so uploads and downloads keep flowing while a
	// multi-gigabyte archive is extracted.
	if s.restorePreSwapHook != nil {
		s.restorePreSwapHook()
	}
	return s.commitRestore(newUploads, stateJSON, configJSON)
}

// commitRestore is the short critical section: it swaps the staged uploads
// directory, replaces the state and restores config. Only this window blocks
// concurrent data requests, not the whole extraction.
func (s *Server) commitRestore(newUploads string, stateJSON, configJSON []byte) error {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()

	// Capture rollback state only after all in-flight data requests finish.
	// A snapshot taken during extraction can predate successful writes, making
	// a failed restore silently discard them while returning their blobs.
	oldState, err := s.store.Snapshot()
	if err != nil {
		return err
	}
	oldConfig, err := s.cfg.BackupJSON()
	if err != nil {
		return err
	}

	oldUploads := filepath.Join(s.dataDir, "uploads.pre-restore")
	_ = os.RemoveAll(oldUploads)
	currentUploads := filepath.Join(s.dataDir, "uploads")
	hadUploads := false
	if _, statErr := os.Stat(currentUploads); statErr == nil {
		hadUploads = true
		if err := os.Rename(currentUploads, oldUploads); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	restoreUploads := func() {
		_ = os.RemoveAll(currentUploads)
		if hadUploads {
			_ = os.Rename(oldUploads, currentUploads)
		} else {
			_ = os.MkdirAll(currentUploads, 0o700)
		}
	}
	if err := os.Rename(newUploads, currentUploads); err != nil {
		restoreUploads()
		return err
	}
	if err := s.store.ReplaceStateJSON(stateJSON); err != nil {
		restoreUploads()
		_ = s.store.ReplaceStateJSON(oldState)
		return err
	}
	// A crafted archive can carry a state file whose references are absent from
	// the manifest, so check every referenced blob before declaring success.
	if err := s.verifyReferencedBlobs(stateJSON); err != nil {
		restoreUploads()
		_ = s.store.ReplaceStateJSON(oldState)
		return err
	}
	if err := s.cfg.RestoreJSON(configJSON); err != nil {
		restoreUploads()
		_ = s.store.ReplaceStateJSON(oldState)
		_ = s.cfg.RestoreJSON(oldConfig)
		return err
	}
	s.finishInitialization()
	if err := os.RemoveAll(oldUploads); err != nil {
		_ = s.store.AddAudit("restore_warning", "backup", "", "old uploads cleanup failed", map[string]interface{}{"error": err.Error()})
	}
	return os.MkdirAll(filepath.Join(currentUploads, ".staging"), 0o700)
}

// allowLongTransfer clears the server's global 30 minute read/write deadlines
// for the three endpoints that legitimately move gigabytes. Without this a
// slow link still fails no matter what budget the client allows itself.
func allowLongTransfer(w http.ResponseWriter) {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})
}

// verifyReferencedBlobs confirms that every file the restored state points at
// actually exists after the swap. Without this a tampered archive can leave a
// library full of dangling records while the restore reports success.
func (s *Server) verifyReferencedBlobs(stateJSON []byte) error {
	var snapshot struct {
		Files []model.FileAsset `json:"files"`
	}
	if err := json.Unmarshal(stateJSON, &snapshot); err != nil {
		return err
	}
	for _, f := range snapshot.Files {
		if f.StoragePath == "" {
			continue
		}
		if err := storage.ValidateStoragePath(f.StoragePath); err != nil {
			return err
		}
		info, err := os.Stat(filepath.Join(s.dataDir, filepath.FromSlash(f.StoragePath)))
		if err != nil || info.IsDir() {
			return fmt.Errorf("restored state references a missing blob for file %s", f.ID)
		}
	}
	return nil
}

func networkType(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return "unknown"
	}
	if parsed.IsLoopback() {
		return "loopback"
	}
	if v4 := parsed.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return "tailscale"
	}
	return "lan"
}
func detectContentType(value string) string {
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return "text/uri-list"
	}
	if strings.Contains(trimmed, "\n") && (strings.Contains(trimmed, "```") || strings.Contains(trimmed, "func ") || strings.Contains(trimmed, "class ")) {
		return "text/x-code"
	}
	return "text/plain"
}
func extractTags(value string) []string {
	fields := strings.Fields(value)
	out := []string{}
	for _, f := range fields {
		if strings.HasPrefix(f, "#") && len([]rune(f)) > 1 {
			out = append(out, strings.Trim(strings.TrimPrefix(f, "#"), ".,，。;；:：!?！？"))
		}
	}
	return out
}
func normalizeTags(tags []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, tag := range tags {
		tag = strings.TrimPrefix(strings.TrimSpace(tag), "#")
		tag = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, tag)
		r := []rune(tag)
		if len(r) > 40 {
			tag = string(r[:40])
		}
		key := strings.ToLower(tag)
		if tag != "" && !seen[key] {
			seen[key] = true
			out = append(out, tag)
		}
		if len(out) >= 20 {
			break
		}
	}
	sort.Strings(out)
	return out
}

// A single decoded byte can occupy six bytes in JSON (for example, \u003c).
// Apply the same wire limit at the proxy, signature check and request decoder.
func writingBodyLimit(method, path string) int {
	route, ok := strings.CutPrefix(path, "/api/v1/")
	if !ok {
		return maxJSONBody
	}
	resource, id, hasID := strings.Cut(route, "/")
	create := method == http.MethodPost && !hasID
	update := method == http.MethodPut && id != "" && !strings.Contains(id, "/")
	if !create && !update {
		return maxJSONBody
	}
	switch resource {
	case "notes":
		return 6*maxNoteBytes + maxJSONBody
	case "pads":
		return 6*maxPadBytes + maxJSONBody
	}
	return maxJSONBody
}

func decodeWritingRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	limit := writingBodyLimit(r.Method, r.URL.Path)
	err := decodeOneJSON(http.MaxBytesReader(w, r.Body, int64(limit)), target)
	if err == nil {
		return true
	}
	var over *http.MaxBytesError
	if errors.As(err, &over) {
		respond(w, 413, 413, "请求过大，请缩短正文或精简附加信息", nil)
	} else {
		respond(w, 400, 400, err.Error(), nil)
	}
	return false
}

func validWritingSize(w http.ResponseWriter, content string, limit int) bool {
	if len(content) <= limit {
		return true
	}
	respond(w, 413, 413, fmt.Sprintf("正文超出 %d MiB 限制，请缩短后再保存", limit>>20), nil)
	return false
}

func decodeJSON(r *http.Request, target interface{}) error {
	return decodeOneJSON(http.MaxBytesReader(nil, r.Body, maxJSONBody), target)
}

func decodeOneJSON(reader io.Reader, target any) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra interface{}
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain exactly one JSON value")
		}
		return err
	}
	return nil
}

func respond(w http.ResponseWriter, status, code int, message string, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(model.APIResponse{Code: code, Message: message, Data: data})
}

func pageBounds(r *http.Request) (int, int) {
	limit := 100
	offset := 0
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n >= 0 {
		offset = n
	}
	return offset, limit
}

func respondPage[T any](w http.ResponseWriter, r *http.Request, items []T) {
	total := len(items)
	offset, limit := pageBounds(r)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	respond(w, 200, 0, "success", items[offset:end])
}

func expiryFromSeconds(seconds int64) (*time.Time, error) {
	if seconds < 0 || seconds > maxTTLSeconds {
		return nil, errors.New("ttl_seconds is out of range")
	}
	if seconds == 0 {
		return nil, nil
	}
	t := time.Now().Add(time.Duration(seconds) * time.Second)
	return &t, nil
}
func sanitizeFilename(value string) string {
	value = filepath.Base(strings.TrimSpace(value))
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u202a' || r == '\u202b' || r == '\u202d' || r == '\u202e' || r == '\u2066' || r == '\u2067' || r == '\u2068' || r == '\u2069' {
			return -1
		}
		return r
	}, value)
	r := []rune(value)
	if len(r) > 240 {
		value = string(r[:240])
	}
	if value == "." || value == "" {
		return ""
	}
	return value
}
func safeInlineMIME(value string) bool {
	value = strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	return strings.HasPrefix(value, "video/") || strings.HasPrefix(value, "audio/") || value == "image/png" || value == "image/jpeg" || value == "image/gif" || value == "image/webp" || value == "image/avif"
}
func fileHashMatches(path, expected string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if len(actual) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}
func hexDigest(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}
func requestMetadata(r *http.Request) map[string]interface{} {
	return map[string]interface{}{"ip": clientIP(r), "method": r.Method, "path": r.URL.Path, "user_agent": compactText(r.UserAgent(), 160)}
}

var _ = mime.TypeByExtension
