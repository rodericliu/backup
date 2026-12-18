// Package server implements backup-server: the web and management API, the
// agent API and background maintenance (PRD 5.1, 8).
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rodericliu/backup/internal/crypto"
	"github.com/rodericliu/backup/internal/server/assistant"
	"github.com/rodericliu/backup/internal/server/config"
	"github.com/rodericliu/backup/internal/store"
	"github.com/rodericliu/backup/internal/version"
	"github.com/rodericliu/backup/web"
)

// API path prefixes (PRD 8).
const (
	AgentAPIPrefix = "/api/agent/v1"
	WebAPIPrefix   = "/api/v1"
)

// Options configures a Server.
type Options struct {
	Store  *store.Store
	Sealer *crypto.Sealer
	Config *config.Config
	Logger *slog.Logger
	// UI is the built web UI; default the embedded one.
	UI fs.FS
	// Now returns the current time; default time.Now.
	Now func() time.Time
	// Directory authenticates Windows AD users; nil disables AD login.
	Directory Directory
}

// Server is the backup-server application.
type Server struct {
	store  *store.Store
	sealer *crypto.Sealer
	cfg    *config.Config
	log    *slog.Logger
	now    func() time.Time
	dir    Directory

	web   *http.ServeMux
	agent *http.ServeMux
	// adminRoutes are the web API patterns registered with adminAPI.
	adminRoutes []string
	// tasks run every minute in the background.
	tasks   []task
	limiter loginLimiter
	hub     hub
	events  broker

	// ai is nil when the assistant is disabled or has no API key; aiKey
	// describes the key. Both are guarded by aiMu.
	aiMu  sync.RWMutex
	ai    *assistant.Client
	aiKey apiKeyState
	// aiBusy holds the sessions generating an answer.
	aiBusy  sync.Map
	aiSlots chan struct{}

	// wecomMu serializes the WeCom task and changes of its settings, which
	// both write its state.
	wecomMu   sync.Mutex
	wecomHTTP *http.Client
}

type task struct {
	name string
	run  func(context.Context) error
}

// New returns a server with all routes registered.
func New(opts Options) *Server {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.UI == nil {
		opts.UI = web.FS()
	}
	s := &Server{
		store:  opts.Store,
		sealer: opts.Sealer,
		cfg:    opts.Config,
		log:    opts.Logger,
		now:    opts.Now,
		dir:    opts.Directory,
		web:    http.NewServeMux(),
		agent:  http.NewServeMux(),

		aiSlots:   make(chan struct{}, maxConcurrentAnswers),
		wecomHTTP: &http.Client{},
	}
	s.routes()
	s.web.Handle("GET /", s.uiHandler(opts.UI))
	return s
}

func (s *Server) routes() {
	s.web.Handle("GET /healthz", s.handle(s.healthz))
	s.agent.Handle("GET /healthz", s.handle(s.healthz))

	s.web.Handle("POST "+WebAPIPrefix+"/auth/login", sameOrigin(s.handle(s.login)))
	s.web.Handle("GET "+WebAPIPrefix+"/auth/config", s.handle(s.authConfig))
	s.webAPI("POST /auth/logout", s.logout)
	s.webAPI("GET /auth/me", s.me)
	s.webAPI("POST /auth/password", s.changePassword)
	s.webAPI("GET /info", s.info)

	s.adminAPI("GET /users", s.listUsers)
	s.adminAPI("POST /users", s.createUser)
	s.adminAPI("PATCH /users/{id}", s.updateUser)
	s.adminAPI("POST /users/{id}/password", s.resetPassword)

	s.adminAPI("GET /audit-logs", s.listAuditLogs)

	s.webAPI("GET /api-tokens", s.listAPITokens)
	s.webAPI("POST /api-tokens", s.createAPIToken)
	s.webAPI("DELETE /api-tokens/{id}", s.deleteAPIToken)

	s.webAPI("GET /hosts", s.listHosts)
	s.webAPI("GET /hosts/{id}", s.getHost)
	s.adminAPI("PATCH /hosts/{id}", s.updateHost)
	s.webAPI("GET /hosts/{id}/containers", s.hostContainers)
	s.adminAPI("POST /hosts/{id}/revoke", s.revokeHost)
	s.adminAPI("GET /register-tokens", s.listRegisterTokens)
	s.adminAPI("POST /register-tokens", s.createRegisterToken)
	s.adminAPI("DELETE /register-tokens/{id}", s.deleteRegisterToken)

	s.adminAPI("GET /project-templates", s.projectTemplates)
	s.webAPI("GET /projects", s.listProjects)
	s.adminAPI("POST /projects", s.createProject)
	s.adminAPI("POST /projects/recommend-offset", s.recommendOffset)
	s.webAPI("GET /projects/{id}", s.getProject)
	s.adminAPI("PUT /projects/{id}", s.updateProject)
	s.adminAPI("PATCH /projects/{id}", s.patchProject)
	s.adminAPI("DELETE /projects/{id}", s.deleteProject)
	s.adminAPI("POST /projects/{id}/run", s.runProject)
	s.adminAPI("POST /projects/test-connection", s.testConnection)
	s.adminAPI("POST /hosts/{id}/rescan", s.rescanHost)
	s.adminAPI("POST /jobs/{id}/cancel", s.cancelJob)
	s.adminAPI("POST /jobs/{id}/log/request", s.requestJobLog)
	s.adminAPI("GET /commands/{id}", s.getCommand)

	s.webAPI("GET /jobs", s.listJobs)
	s.webAPI("GET /jobs/{id}", s.getJob)
	s.webAPI("GET /jobs/{id}/log", s.getJobLog)
	s.webAPI("GET /jobs/{id}/restore", s.restoreGuide)
	s.webAPI("GET /projects/{id}/chains", s.projectChains)
	s.webAPI("GET /schedule", s.hostSchedule)
	s.webAPI("GET /dashboard", s.dashboard)
	s.webAPI("GET /events/stream", s.eventStream)

	s.webAPI("GET /assistant/config", s.assistantInfo)
	s.adminAPI("GET /settings/assistant", s.getAssistantSettings)
	s.adminAPI("PUT /settings/assistant", s.putAssistantKey)
	s.adminAPI("DELETE /settings/assistant", s.deleteAssistantKey)
	s.adminAPI("POST /settings/assistant/test", s.testAssistantKey)
	s.adminAPI("GET /settings/wecom", s.getWecom)
	s.adminAPI("PUT /settings/wecom", s.putWecom)
	s.adminAPI("DELETE /settings/wecom", s.deleteWecom)
	s.adminAPI("POST /settings/wecom/test", s.testWecom)
	s.adminAPI("POST /settings/wecom/report", s.sendWecomReport)
	s.webAPI("GET /assistant/sessions", s.listAssistantSessions)
	s.webAPI("POST /assistant/sessions", s.createAssistantSession)
	s.webAPI("GET /assistant/sessions/{id}", s.getAssistantSession)
	s.webAPI("PATCH /assistant/sessions/{id}", s.renameAssistantSession)
	s.webAPI("DELETE /assistant/sessions/{id}", s.deleteAssistantSession)
	s.webAPI("POST /assistant/sessions/{id}/messages", s.assistantChat)

	for _, method := range []string{"POST", "GET", "DELETE"} {
		s.web.Handle(method+" "+MCPPath, s.handle(s.serveMCP))
	}

	s.agentAPI("POST /register", s.register)
	s.agentAPI("POST /heartbeat", s.requireAgent(s.heartbeat))
	s.agentAPI("GET /config", s.requireAgent(s.agentConfig))
	s.agentAPI("POST /jobs/{id}/events", s.requireAgent(s.jobEvents))
	s.agentAPI("PUT /jobs/{id}", s.requireAgent(s.putJob))
	s.agentAPI("POST /jobs/{id}/log", s.requireAgent(s.uploadJobLog))
	s.agentAPI("GET /commands", s.requireAgent(s.pollCommands))
	s.agentAPI("POST /commands/{id}/result", s.requireAgent(s.commandResult))

	s.tasks = append(s.tasks,
		task{"delete expired sessions", s.deleteExpiredSessions},
		task{"expire commands", s.expireCommands},
		task{"purge deleted projects", s.purgeDeleted},
		task{"WeCom report and alerts", s.notifyWecom},
	)
}

// webAPI registers an authenticated web API route; pattern is
// "METHOD /path" relative to WebAPIPrefix.
func (s *Server) webAPI(pattern string, h handlerFunc) {
	method, path, _ := strings.Cut(pattern, " ")
	s.web.Handle(method+" "+WebAPIPrefix+path, sameOrigin(s.requireUser(s.handle(h))))
}

// adminAPI registers a web API route that only administrators may use;
// other users get 403 FORBIDDEN (PRD U-4).
func (s *Server) adminAPI(pattern string, h handlerFunc) {
	s.adminRoutes = append(s.adminRoutes, pattern)
	s.webAPI(pattern, requireAdmin(h))
}

// agentAPI registers an agent API route relative to AgentAPIPrefix.
func (s *Server) agentAPI(pattern string, h handlerFunc) {
	method, path, _ := strings.Cut(pattern, " ")
	s.agent.Handle(method+" "+AgentAPIPrefix+path, s.handle(h))
}

// WebHandler serves the web UI and the management API.
func (s *Server) WebHandler() http.Handler {
	return s.forwardedFor(s.accessLog(securityHeaders(s.web)))
}

// AgentHandler serves the agent API.
func (s *Server) AgentHandler() http.Handler { return s.accessLog(s.agent) }

// Handler serves both APIs on one listener, used when agent_listen is empty.
func (s *Server) Handler() http.Handler {
	web, agent := s.WebHandler(), s.AgentHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == AgentAPIPrefix || strings.HasPrefix(r.URL.Path, AgentAPIPrefix+"/") {
			agent.ServeHTTP(w, r)
			return
		}
		web.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

type health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	Error   string `json:"error,omitzero"`
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.Warn("health check: database unavailable", "err", err)
		return writeJSON(w, http.StatusServiceUnavailable, health{Status: "unavailable", Version: version.Version, Error: "database unavailable"})
	}
	return writeJSON(w, http.StatusOK, health{Status: "ok", Version: version.Version})
}

// Run serves HTTPS on the configured listeners and runs background
// maintenance until ctx is done, then shuts down gracefully.
func (s *Server) Run(ctx context.Context, tlsConfig *tls.Config) error {
	type listener struct {
		addr    string
		handler http.Handler
	}
	listeners := []listener{{s.cfg.Listen, s.WebHandler()}}
	if s.cfg.AgentListen != "" {
		listeners = append(listeners, listener{s.cfg.AgentListen, s.AgentHandler()})
	} else {
		listeners[0].handler = s.Handler()
	}

	var servers []*http.Server
	errc := make(chan error, len(listeners))
	for _, l := range listeners {
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			for _, srv := range servers {
				srv.Close()
			}
			return fmt.Errorf("listen %s: %w", l.addr, err)
		}
		srv := &http.Server{
			Handler:           l.handler,
			TLSConfig:         tlsConfig,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}
		servers = append(servers, srv)
		s.log.Info("listening", "addr", ln.Addr().String())
		go func() {
			if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}

	var wg sync.WaitGroup
	wg.Go(func() { s.maintain(ctx) })

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if e := srv.Shutdown(shutdown); e != nil {
			err = errors.Join(err, e)
		}
	}
	wg.Wait()
	return err
}

// maintain runs the background tasks every minute until ctx is done.
func (s *Server) maintain(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		s.runTasks(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) runTasks(ctx context.Context) {
	for _, t := range s.tasks {
		if ctx.Err() != nil {
			return
		}
		if err := t.run(ctx); err != nil {
			s.log.Error("background task", "task", t.name, "err", err)
		}
	}
}

// LoadTLS loads the server certificate and returns a TLS configuration.
func LoadTLS(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load server certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}
