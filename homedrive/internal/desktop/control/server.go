package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	httpx "github.com/asnowfix/home-drive/homedrive/internal/http"
)

const (
	// maxBodyBytes is the request body limit, as in the 6.6.2 table.
	maxBodyBytes = 1 << 20
	// readHeaderTimeout matches internal/http.
	readHeaderTimeout = 10 * time.Second
	// idleTimeout closes idle keep-alive connections; it is above the 25 s
	// long-poll wait of the change feed (#220).
	idleTimeout = 60 * time.Second
	// defaultStatsTTL bounds how often VFS.Stats() (which walks the
	// directory cache) runs when several clients poll.
	defaultStatsTTL = 2 * time.Second
)

// ErrPeerRejected is returned by a PeerCheck to refuse a connection.
var ErrPeerRejected = errors.New("control: peer is not the agent's user")

// Options configure a Server. Only Runtime and MountPoint are required.
type Options struct {
	Runtime *Runtime
	// MountPoint is the cleaned absolute mount path from config;
	// MountPointResolved is EvalSymlinks(parent)/base (design section 6.2).
	MountPoint         string
	MountPointResolved string
	Version            string
	// CacheCapBytes is the effective VFS cache cap reported as cache.cap_bytes.
	CacheCapBytes int64
	// Stats may be nil or set later with SetStats; until it reports ready,
	// GET /v1/mount answers 503 "starting".
	Stats StatsSource
	// StatsTTL caches Stats for that long (0: 2 s; negative: no caching).
	StatsTTL time.Duration
	// Metrics may be nil.
	Metrics *httpx.Metrics
	Log     *slog.Logger
	Now     func() time.Time
	// PeerCheck decides whether to keep a connection. Nil selects the
	// SO_PEERCRED same-UID check; tests inject a fake.
	PeerCheck func(*net.UnixConn) error
}

// Server is the desktop control server.
type Server struct {
	opt     Options
	epoch   string
	log     *slog.Logger
	metrics *httpx.Metrics
	srv     *http.Server
	state   atomic.Value // State

	mu       sync.RWMutex
	routes   map[string]map[string]http.Handler // path -> method -> handler
	contribs []MountContributor
	seq      SeqSource
	stats    StatsSource
	cached   cachedStats

	// statsMu serialises VFS.Stats() (a directory-tree walk) without
	// blocking the endpoints that do not need it.
	statsMu sync.Mutex

	// ctx is cancelled when shutdown starts; it is the base context of every
	// request. Long-running handlers (the change-feed long-poll) must watch
	// it so a stop is not delayed.
	ctx    context.Context
	cancel context.CancelFunc
	errc   chan error // receives a fatal Serve error (buffered, at most one)

	listenMu sync.Mutex
	ln       net.Listener
	done     chan struct{}
}

type cachedStats struct {
	at    time.Time
	stats CacheStats
	ok    bool
}

// NewServer builds a server in state "starting". It listens on nothing until
// Start.
func NewServer(opt Options) (*Server, error) {
	if opt.Runtime == nil {
		return nil, errors.New("control: Options.Runtime is required")
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.StatsTTL == 0 {
		opt.StatsTTL = defaultStatsTTL
	}
	if opt.PeerCheck == nil {
		opt.PeerCheck = sameUserCheck(os.Getuid())
	}
	if opt.Metrics == nil {
		opt.Metrics = httpx.NewMetrics()
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("control: epoch: %w", err)
	}
	s := &Server{
		opt: opt, epoch: hex.EncodeToString(b[:]), log: opt.Log, metrics: opt.Metrics,
		routes: make(map[string]map[string]http.Handler), stats: opt.Stats,
		done: make(chan struct{}), errc: make(chan error, 1),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.state.Store(StateStarting)
	s.srv = &http.Server{
		Handler:           http.HandlerFunc(s.dispatch),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return s.ctx },
	}
	err := errors.Join(
		s.Handle(http.MethodGet, "/v1/mount", http.HandlerFunc(s.handleMount)),
		s.Handle(http.MethodGet, "/healthz", http.HandlerFunc(s.handleHealthz)),
		s.Handle(http.MethodGet, "/metrics", http.HandlerFunc(s.handleMetrics)),
	)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// sameUserCheck is the production PeerCheck: SO_PEERCRED must report uid.
func sameUserCheck(uid int) func(*net.UnixConn) error {
	return func(c *net.UnixConn) error {
		if runtime.GOOS != "linux" {
			return nil // no SO_PEERCRED; the 0700 dir and 0600 socket remain
		}
		got, err := peerUID(c)
		if err != nil {
			return err
		}
		if int(got) != uid {
			return fmt.Errorf("%w: uid %d", ErrPeerRejected, got)
		}
		return nil
	}
}

// Epoch is the random per-process identifier reported in every document.
func (s *Server) Epoch() string { return s.epoch }

// Metrics returns the collector served by GET /metrics.
func (s *Server) Metrics() *httpx.Metrics { return s.metrics }

// SetState sets the lifecycle state reported by GET /v1/mount.
func (s *Server) SetState(st State) { s.state.Store(st) }

// State is the lifecycle state last set with SetState; the change feed
// (#220) compares it between ticks.
func (s *Server) State() State { return s.state.Load().(State) }

// SetStats sets (or replaces) the VFS statistics source.
func (s *Server) SetStats(src StatsSource) {
	// statsMu first: an in-flight cacheStats must not write a value from
	// the old source back after the swap.
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	s.mu.Lock()
	s.stats, s.cached = src, cachedStats{}
	s.mu.Unlock()
}

// SetSeqSource plugs in the change-feed position (#220). Without one, seq
// is 0.
func (s *Server) SetSeqSource(src SeqSource) {
	s.mu.Lock()
	s.seq = src
	s.mu.Unlock()
}

// AddContributor registers a contributor to the mount document (#219, #220).
func (s *Server) AddContributor(c MountContributor) {
	s.mu.Lock()
	s.contribs = append(s.contribs, c)
	s.mu.Unlock()
}

// Handle registers h for method and the exact path. It returns an error for
// a duplicate registration. Handlers receive requests whose body is already
// capped at 1 MiB; they answer errors through WriteError.
func (s *Server) Handle(method, path string, h http.Handler) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.routes[path] == nil {
		s.routes[path] = make(map[string]http.Handler)
	}
	if _, dup := s.routes[path][method]; dup {
		return fmt.Errorf("control: %s %s is already registered", method, path)
	}
	s.routes[path][method] = h
	return nil
}

// Start unlinks a stale socket (the token lock and the discovery lock are
// held by now), listens, sets the socket to 0600, publishes desktop.json and
// serves in the background.
func (s *Server) Start() error {
	sock := s.opt.Runtime.SocketPath()
	if err := removeStaleSocket(sock); err != nil {
		return err
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("control: listen on %q: %w", sock, err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("control: chmod socket: %w", err)
	}
	err = writeDiscovery(s.opt.Runtime.DiscoveryPath(), Discovery{
		Schema: SchemaVersion, API: APIVersion, Socket: sock,
		MountPoint: s.opt.MountPoint, MountPointResolved: s.opt.MountPointResolved,
	})
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.listenMu.Lock()
	s.ln = &peerListener{UnixListener: ln.(*net.UnixListener), check: s.opt.PeerCheck, log: s.log}
	s.listenMu.Unlock()
	go func() {
		defer close(s.done)
		if err := s.srv.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("control server stopped", "op", "control", "error", err)
			s.errc <- fmt.Errorf("control: serve: %w", err)
		}
	}()
	s.log.Info("control server listening", "op", "control", "socket", sock)
	return nil
}

// removeStaleSocket unlinks a leftover socket file and refuses to touch
// anything else.
func removeStaleSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("control: stat %q: %w", path, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("control: %q exists and is not a socket", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("control: remove stale socket: %w", err)
	}
	return nil
}

// Err receives the error if the accept loop dies for any reason other than
// Shutdown. The agent treats it as fatal.
func (s *Server) Err() <-chan error { return s.errc }

// Done returns a channel closed when shutdown starts; the same signal is the
// context of every request. Long-running handlers must watch it.
func (s *Server) Done() <-chan struct{} { return s.ctx.Done() }

// Shutdown cancels the request contexts, stops accepting, waits for
// in-flight requests until ctx expires, and removes the socket.
// desktop.json stays.
func (s *Server) Shutdown(ctx context.Context) error {
	s.cancel()
	err := s.srv.Shutdown(ctx)
	s.listenMu.Lock()
	started := s.ln != nil
	s.listenMu.Unlock()
	if started {
		<-s.done
	}
	if err != nil {
		_ = s.srv.Close()
		return fmt.Errorf("control: shutdown: %w", err)
	}
	return nil
}

// peerListener closes connections that fail the peer check.
type peerListener struct {
	*net.UnixListener
	check func(*net.UnixConn) error
	log   *slog.Logger
}

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if err := l.check(c); err != nil {
			l.log.Warn("control connection refused", "op", "control", "error", err)
			_ = c.Close()
			continue
		}
		return c, nil
	}
}
