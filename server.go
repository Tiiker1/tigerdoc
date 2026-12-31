package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

type Server struct {
	cfg      *Config
	docker   *Docker
	upgrader websocket.Upgrader
}

func newServer(cfg *Config, docker *Docker) *Server {
	s := &Server{cfg: cfg, docker: docker}
	s.upgrader = websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 4096,
		// Same-origin only: we never accept cross-site websocket upgrades.
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return true // non-browser client
			}
			return s.clientAllowed(r.RemoteAddr)
		},
	}
	return s
}

// handler wires all routes. The LAN guard wraps everything, including the
// websocket endpoint, so the dashboard stays reachable from trusted subnets only.
func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/system", s.handleSystem)
	mux.HandleFunc("GET /api/build", s.handleBuild)
	mux.HandleFunc("GET /api/containers", s.handleListContainers)
	// add-app feature (create container + pull image). Keep handler names explicit for easy reversal.
	mux.HandleFunc("POST /api/containers/create", s.handleCreateContainer)
	mux.HandleFunc("POST /api/images/pull", s.handlePullImage)

	actions := []string{"start", "stop", "restart", "pause", "unpause"}
	for _, action := range actions {
		mux.HandleFunc("POST /api/containers/{id}/"+action, s.makeControlHandler(action))
	}
	mux.HandleFunc("GET /ws/logs", s.handleLogsWS)

	ui, err := fs.Sub(uiFS, "static")
	if err != nil {
		panic(err) // static/ is embedded at build time, so this cannot happen
	}
	// The embedded files have a fixed modification time (go:embed), so the
	// browser would otherwise heuristically cache style.css/app.js forever
	// and never see a rebuilt theme. Force revalidation on every load.
	mux.Handle("GET /", noCache(http.FileServerFS(ui)))

	return s.lanGuard(mux)
}

// noCache tells clients to revalidate every request, so a rebuilt binary's
// embedded UI is always picked up without a manual hard refresh.
func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// lanGuard rejects requests whose source address is not in an allowed subnet.
// Defaults to private/LAN ranges, so the dashboard cannot be reached from the
// public internet even if it were port-forwarded or bound to a public IP.
func (s *Server) lanGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.clientAllowed(r.RemoteAddr) {
			log.Printf("blocked request from %s to %s", r.RemoteAddr, r.URL.Path)
			http.Error(w, "forbidden: outside allowed local network", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientAllowed reports whether a peer address passes the subnet guard.
func (s *Server) clientAllowed(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && s.cfg.allowed(ip)
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	defer cancel()
	info, err := s.docker.EngineInfo(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleBuild(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": version, "build": buildTime})
}

func (s *Server) handleCreateContainer(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var in CreateContainerRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	req, err := normalizeCreateContainerRequest(in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	defer cancel()
	res, err := s.docker.CreateContainer(ctx, req)
	if err != nil {
		// If container was created but start failed, surface as conflict with details.
		if res != nil && res.ID != "" {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":    err.Error(),
				"id":       res.ID,
				"name":     res.Name,
				"warnings": res.Warnings,
			})
			return
		}
		writeError(w, err)
		return
	}
	status := http.StatusCreated
	if res.Started {
		status = http.StatusAccepted
	}
	writeJSON(w, status, res)
}

func (s *Server) handlePullImage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var in PullImageRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	image := strings.TrimSpace(in.Image)
	if image == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "image is required"})
		return
	}
	if len(image) > 256 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "image is too long"})
		return
	}
	// Pull can take a while; give it a generous bounded timeout.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	if err := s.docker.PullImage(ctx, image); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "pulled", "image": image})
}

func normalizeCreateContainerRequest(in CreateContainerRequest) (CreateContainerRequest, error) {
	out := in
	out.Name = strings.TrimSpace(in.Name)
	out.Image = strings.TrimSpace(in.Image)
	out.RestartPolicy = strings.TrimSpace(strings.ToLower(in.RestartPolicy))
	if out.Image == "" {
		return out, fmt.Errorf("image is required")
	}
	if len(out.Image) > 256 {
		return out, fmt.Errorf("image is too long")
	}
	if out.Name != "" {
		if len(out.Name) > 128 {
			return out, fmt.Errorf("name is too long")
		}
		for i, r := range out.Name {
			ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-'
			if !ok || (i == 0 && (r == '.' || r == '-')) {
				return out, fmt.Errorf("invalid container name %q", out.Name)
			}
		}
	}
	switch out.RestartPolicy {
	case "", "no", "always", "unless-stopped", "on-failure":
	default:
		return out, fmt.Errorf("invalid restartPolicy %q", out.RestartPolicy)
	}
	if len(out.Env) > 100 {
		return out, fmt.Errorf("too many environment variables")
	}
	cleanEnv := make([]string, 0, len(out.Env))
	for _, e := range in.Env {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !strings.Contains(e, "=") || strings.HasPrefix(e, "=") {
			return out, fmt.Errorf("invalid env var %q (expected KEY=VALUE)", e)
		}
		if strings.ContainsAny(e, "\n\r\x00") {
			return out, fmt.Errorf("invalid env var %q", e)
		}
		cleanEnv = append(cleanEnv, e)
	}
	out.Env = cleanEnv
	if len(out.Cmd) > 64 {
		return out, fmt.Errorf("command has too many arguments")
	}
	cleanCmd := make([]string, 0, len(out.Cmd))
	for _, a := range in.Cmd {
		if strings.ContainsRune(a, '\x00') {
			return out, fmt.Errorf("invalid command argument")
		}
		if strings.TrimSpace(a) == "" && len(in.Cmd) > 1 {
			continue
		}
		cleanCmd = append(cleanCmd, a)
	}
	// Treat single empty-string command as no command.
	if len(cleanCmd) == 1 && strings.TrimSpace(cleanCmd[0]) == "" {
		cleanCmd = nil
	}
	out.Cmd = cleanCmd

	if len(out.Ports) > 50 {
		return out, fmt.Errorf("too many port mappings")
	}
	cleanPorts := make([]PortBindingRequest, 0, len(out.Ports))
	seen := map[string]bool{}
	for _, p := range in.Ports {
		proto := strings.ToLower(strings.TrimSpace(p.Proto))
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" {
			return out, fmt.Errorf("invalid port protocol %q", p.Proto)
		}
		if p.ContainerPort < 1 || p.ContainerPort > 65535 || p.HostPort < 1 || p.HostPort > 65535 {
			return out, fmt.Errorf("port numbers must be between 1 and 65535")
		}
		ip := strings.TrimSpace(p.HostIP)
		if ip != "" && net.ParseIP(ip) == nil {
			return out, fmt.Errorf("invalid host IP %q", p.HostIP)
		}
		key := fmt.Sprintf("%s:%d:%d/%s", ip, p.HostPort, p.ContainerPort, proto)
		if seen[key] {
			continue
		}
		seen[key] = true
		cleanPorts = append(cleanPorts, PortBindingRequest{HostIP: ip, HostPort: p.HostPort, ContainerPort: p.ContainerPort, Proto: proto})
	}
	out.Ports = cleanPorts
	return out, nil
}
func (s *Server) handleListContainers(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	defer cancel()
	rows, err := s.docker.ListContainers(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) makeControlHandler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
		defer cancel()
		if err := s.docker.Control(ctx, id, action, s.cfg.StopTimeout); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"ok": action})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	msg := err.Error()
	switch {
	case strings.Contains(msg, "No such container") || strings.Contains(msg, "not found"):
		status = http.StatusNotFound
	case strings.Contains(msg, "is not running") || strings.Contains(msg, "is paused"):
		status = http.StatusConflict
	case strings.Contains(msg, "is protected"):
		status = http.StatusForbidden
	}
	log.Printf("api error: %v", err)
	writeJSON(w, status, map[string]string{"error": msg})
}
