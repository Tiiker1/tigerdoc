package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// add-app file import: upload a .zip / files / folder, or point at a folder
// already on the server, then run it in a container with a bind mount.
// All host paths are validated before they reach Docker.

const (
	maxImportUploadBytes  = 64 << 20  // 64 MB uploaded archive or files
	maxImportExtractBytes = 256 << 20 // 256 MB extracted app
	maxImportFiles        = 5000
)

type ImportAppResponse struct {
	CreateContainerResponse
	Runtime       string   `json:"runtime"`
	AppDir        string   `json:"appDir,omitempty"`
	HostPort      int      `json:"hostPort,omitempty"`
	ContainerPort int      `json:"containerPort,omitempty"`
	Command       []string `json:"command,omitempty"`
}

type appRuntimeSpec struct {
	name          string
	image         string
	workDir       string
	containerPort int
	hostPort      int
}

var appRuntimes = map[string]appRuntimeSpec{
	"nodejs": {name: "nodejs", image: "node:26-alpine", workDir: "/app", containerPort: 3000, hostPort: 3000},
	"python": {name: "python", image: "python:3.15-alpine", workDir: "/app", containerPort: 8000, hostPort: 8000},
	"static": {name: "static", image: "nginx:alpine", workDir: "/usr/share/nginx/html", containerPort: 80, hostPort: 8080},
}

// suggested runtime images shown in the per-app runtime controls (latest first).
var runtimeImages = map[string][]string{
	"nodejs": {"node:26-alpine", "node:24-alpine", "node:22-alpine"},
	"python": {"python:3.15-alpine", "python:3.14-alpine", "python:3.13-alpine"},
}

type AppRuntimeInfo struct {
	Managed   bool     `json:"managed"`
	CanManage bool     `json:"canManage"`
	Runtime   string   `json:"runtime,omitempty"`
	AppDir    string   `json:"appDir,omitempty"`
	Image     string   `json:"image"`
	Cmd       []string `json:"cmd,omitempty"`
	Env       []string `json:"env,omitempty"`
	Versions  []string `json:"versions,omitempty"`
}

type UpdateAppRuntimeRequest struct {
	Image     string   `json:"image,omitempty"`
	Cmd       []string `json:"cmd,omitempty"`
	Env       []string `json:"env,omitempty"`
	Reinstall bool     `json:"reinstall,omitempty"`
	Start     *bool    `json:"start,omitempty"` // defaults to true
}

func (s *Server) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var in struct {
		ID          string `json:"id"`
		Force       bool   `json:"force"`
		DeleteFiles bool   `json:"deleteFiles"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "container id is required"})
		return
	}
	inspectCtx, inspectCancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	insp, inspectErr := s.docker.InspectContainer(inspectCtx, id)
	inspectCancel()

	appDir := ""
	note := ""
	if in.DeleteFiles {
		if inspectErr == nil && insp != nil && insp.Config.Labels["tigerdoc.managed"] == "1" {
			appDir = strings.TrimSpace(insp.Config.Labels["tigerdoc.appdir"])
		}
		if appDir == "" {
			note = "No TigerDoc-managed app folder is attached to this container; only the container was removed."
		} else if ok, reason := s.safeManagedAppDir(appDir); !ok {
			note = reason
			appDir = ""
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	defer cancel()
	if inspectErr == nil && insp != nil && insp.State.Running && !in.Force {
		_ = s.docker.Control(ctx, id, "stop", s.cfg.StopTimeout)
	}
	err := s.docker.Remove(ctx, id, in.Force)
	if err != nil && !in.Force {
		// Stop may have been skipped or refused; retry with force once.
		err = s.docker.Remove(ctx, id, true)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	filesDeleted := false
	if appDir != "" {
		if rmErr := os.RemoveAll(appDir); rmErr == nil {
			filesDeleted = true
		} else {
			note = "Container removed, but app files could not be deleted: " + rmErr.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": "deleted", "id": id, "filesDeleted": filesDeleted, "appDir": appDir, "note": note,
	})
}

// safeManagedAppDir only allows deleting app folders inside APPS_DIR, never
// APPS_DIR itself or arbitrary host paths.
func (s *Server) safeManagedAppDir(appDir string) (bool, string) {
	base := filepath.Clean(s.cfg.AppsDir)
	if base == "" || !filepath.IsAbs(base) {
		return false, "APPS_DIR is not an absolute path; app files were kept."
	}
	clean := filepath.Clean(appDir)
	if clean == base || !strings.HasPrefix(clean, base+string(os.PathSeparator)) {
		return false, "App folder is outside APPS_DIR; app files were kept."
	}
	if err := checkHostImportPath(clean); err != nil {
		return false, "App folder is not an allowed path; app files were kept."
	}
	return true, ""
}

func (s *Server) handleGetAppRuntime(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	defer cancel()
	insp, err := s.docker.InspectContainer(ctx, id)
	if err != nil {
		writeError(w, err)
		return
	}
	labels := insp.Config.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	managed := labels["tigerdoc.managed"] == "1"
	runtimeName := labels["tigerdoc.runtime"]
	writeJSON(w, http.StatusOK, AppRuntimeInfo{
		Managed:   managed,
		CanManage: managed && (runtimeName == "nodejs" || runtimeName == "python"),
		Runtime:   runtimeName,
		AppDir:    strings.TrimSpace(labels["tigerdoc.appdir"]),
		Image:     insp.Config.Image,
		Cmd:       insp.Config.Cmd,
		Env:       userEnv(insp.Config.Env),
		Versions:  runtimeImages[runtimeName],
	})
}

// handleUpdateAppRuntime applies per-app Node.js/Python runtime settings by
// recreating the container with the same name, ports, binds and labels.
func (s *Server) handleUpdateAppRuntime(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var in UpdateAppRuntimeRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ListTimeout)
	defer cancel()
	insp, err := s.docker.InspectContainer(ctx, id)
	if err != nil {
		writeError(w, err)
		return
	}
	labels := insp.Config.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	runtimeName := labels["tigerdoc.runtime"]
	if labels["tigerdoc.managed"] != "1" || (runtimeName != "nodejs" && runtimeName != "python") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "runtime controls are only available for apps added through TigerDoc"})
		return
	}

	image := strings.TrimSpace(in.Image)
	if image == "" {
		image = insp.Config.Image
	}
	cmd := in.Cmd
	if len(cmd) == 0 {
		cmd = insp.Config.Cmd
	}
	if in.Reinstall {
		cmd = withDependencyInstall(runtimeName, cmd)
	}
	env := insp.Config.Env
	if in.Env != nil {
		env = append([]string{}, in.Env...)
	}
	ports, err := portBindingsFromInspect(insp)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(ports) > 0 {
		hasPort := false
		for _, e := range env {
			if strings.HasPrefix(e, "PORT=") {
				hasPort = true
				break
			}
		}
		if !hasPort {
			env = append(env, "PORT="+strconv.Itoa(ports[0].ContainerPort))
		}
	}
	restart := insp.HostConfig.RestartPolicy.Name
	if restart == "" {
		restart = "unless-stopped"
	}
	start := true
	if in.Start != nil {
		start = *in.Start
	}
	req := CreateContainerRequest{
		Name:          strings.TrimPrefix(insp.Name, "/"),
		Image:         image,
		Cmd:           cmd,
		Env:           env,
		Ports:         ports,
		Binds:         insp.HostConfig.Binds,
		WorkingDir:    insp.Config.WorkingDir,
		RestartPolicy: restart,
		Start:         start,
		Labels:        labels,
	}
	req, err = normalizeCreateContainerRequest(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Containers are immutable: stop and remove the old one before recreating
	// it with the same name. App files are untouched.
	if insp.State.Running {
		_ = s.docker.Control(ctx, id, "stop", s.cfg.StopTimeout)
	}
	if err := s.docker.Remove(ctx, id, true); err != nil {
		writeError(w, err)
		return
	}
	res, err := s.createContainer(r, req)
	writeCreateResult(w, res, err)
}

func portBindingsFromInspect(insp *dockerInspectResponse) ([]PortBindingRequest, error) {
	var out []PortBindingRequest
	for key, bindings := range insp.HostConfig.PortBindings {
		parts := strings.SplitN(key, "/", 2)
		cp, err := strconv.Atoi(parts[0])
		if err != nil || cp < 1 || cp > 65535 {
			continue
		}
		proto := "tcp"
		if len(parts) == 2 && parts[1] != "" {
			proto = strings.ToLower(parts[1])
		}
		for _, b := range bindings {
			hp, err := strconv.Atoi(strings.TrimSpace(b.HostPort))
			if err != nil || hp < 1 || hp > 65535 {
				continue
			}
			out = append(out, PortBindingRequest{
				HostIP: b.HostIP, HostPort: hp, ContainerPort: cp, Proto: proto,
			})
		}
	}
	return out, nil
}

var dockerBaseEnv = map[string]bool{
	"PATH": true, "HOSTNAME": true, "HOME": true, "NODE_VERSION": true,
	"YARN_VERSION": true, "PYTHON_VERSION": true, "PIP_VERSION": true,
	"GPG_KEY": true, "LANG": true, "LC_ALL": true,
}

// userEnv strips base-image and Docker-injected variables so the runtime editor
// shows only settings that are meaningful to the user.
func userEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		k, _, ok := strings.Cut(e, "=")
		if ok && dockerBaseEnv[k] {
			continue
		}
		out = append(out, e)
	}
	return out
}

func withDependencyInstall(runtime string, cmd []string) []string {
	install := dependencyInstallSnippet(runtime)
	if install == "" {
		return cmd
	}
	if len(cmd) == 0 {
		return []string{"sh", "-c", install}
	}
	if len(cmd) == 3 && cmd[0] == "sh" && cmd[1] == "-c" {
		body := stripDependencyInstall(install, cmd[2])
		return []string{"sh", "-c", install + "; " + body}
	}
	quoted := make([]string, len(cmd))
	for i, a := range cmd {
		quoted[i] = shellQuote(a)
	}
	return []string{"sh", "-c", install + "; exec " + strings.Join(quoted, " ")}
}

func dependencyInstallSnippet(runtime string) string {
	switch runtime {
	case "nodejs":
		return "if [ -f package.json ]; then npm install --omit=dev; fi"
	case "python":
		return "if [ -f requirements.txt ]; then pip install --no-cache-dir -r requirements.txt; fi"
	default:
		return ""
	}
}

// stripDependencyInstall avoids running the same install twice when an imported
// app's command already begins with the install snippet.
func stripDependencyInstall(install, body string) string {
	for _, sep := range []string{"; ", " && ", ";"} {
		if strings.HasPrefix(body, install+sep) {
			return strings.TrimSpace(strings.TrimPrefix(body, install+sep))
		}
	}
	return strings.TrimSpace(body)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func (s *Server) handleImportApp(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxImportUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid upload: " + err.Error()})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	f := r.MultipartForm.Value

	name := strings.TrimSpace(formVal(f, "name"))
	source := strings.ToLower(strings.TrimSpace(formVal(f, "source")))
	if source == "" {
		source = "upload"
	}
	if source != "upload" && source != "path" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid import source"})
		return
	}

	var appDir string
	var cleanupDir bool
	if source == "path" {
		hostPath := strings.TrimSpace(formVal(f, "hostPath"))
		if !filepath.IsAbs(hostPath) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "server folder path must be absolute"})
			return
		}
		if err := checkHostImportPath(hostPath); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		appDir = filepath.Clean(hostPath)
		info, err := os.Stat(appDir)
		if err != nil || !info.IsDir() {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "server folder does not exist or is not a directory: " + appDir})
			return
		}
		if name == "" {
			name = filepath.Base(appDir)
		}
	} else {
		if err := validateAppName(name); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		base := s.cfg.AppsDir
		if base == "" {
			base = "/var/lib/tigerdoc/apps"
		}
		if !filepath.IsAbs(base) {
			abs, err := filepath.Abs(base)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "invalid APPS_DIR"})
				return
			}
			base = abs
		}
		if err := checkHostImportPath(base); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "APPS_DIR is not allowed: " + err.Error()})
			return
		}
		appDir = filepath.Join(base, name)
		if _, err := os.Stat(appDir); err == nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "app folder already exists for " + name + " — pick a different name, or choose 'Server folder' to reuse it"})
			return
		}
		if err := os.MkdirAll(appDir, 0755); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot create app folder: " + err.Error()})
			return
		}
		cleanupDir = true
		if err := saveUploadedApp(r, appDir); err != nil {
			_ = os.RemoveAll(appDir)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}

	if err := validateAppName(name); err != nil {
		if cleanupDir {
			_ = os.RemoveAll(appDir)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	runtimeName := strings.ToLower(strings.TrimSpace(formVal(f, "runtime")))
	if runtimeName == "" || runtimeName == "auto" {
		runtimeName = detectAppRuntime(appDir)
	}
	spec, ok := appRuntimes[runtimeName]
	if !ok {
		if cleanupDir {
			_ = os.RemoveAll(appDir)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid runtime"})
		return
	}

	hostPort, err := parseOptionalPort(formVal(f, "port"), spec.hostPort)
	if err != nil {
		if cleanupDir {
			_ = os.RemoveAll(appDir)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "port: " + err.Error()})
		return
	}
	containerPort, err := parseOptionalPort(formVal(f, "containerPort"), spec.containerPort)
	if err != nil {
		if cleanupDir {
			_ = os.RemoveAll(appDir)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "container port: " + err.Error()})
		return
	}

	image := strings.TrimSpace(formVal(f, "image"))
	if image == "" {
		image = spec.image
	}
	restart := strings.TrimSpace(formVal(f, "restartPolicy"))
	if restart == "" {
		restart = "unless-stopped"
	}
	start := formVal(f, "start") != "false" && formVal(f, "start") != "0"

	cmd := splitCommandJSON(formVal(f, "cmd"))
	if len(cmd) == 0 {
		cmd = runtimeCommand(runtimeName, appDir, containerPort)
	}
	env := []string{"PORT=" + strconv.Itoa(containerPort)}
	if runtimeName == "nodejs" {
		env = append(env, "NODE_ENV=production")
	}
	if runtimeName == "python" {
		env = append(env, "PYTHONUNBUFFERED=1")
	}
	for _, line := range strings.Split(formVal(f, "env"), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			env = append(env, line)
		}
	}

	mountTarget := spec.workDir
	mountMode := ""
	if runtimeName == "static" {
		mountMode = ":ro"
	}
	req := CreateContainerRequest{
		Name:          name,
		Image:         image,
		Cmd:           cmd,
		Env:           env,
		Ports:         []PortBindingRequest{{HostPort: hostPort, ContainerPort: containerPort, Proto: "tcp"}},
		Binds:         []string{appDir + ":" + mountTarget + mountMode},
		WorkingDir:    spec.workDir,
		RestartPolicy: restart,
		Start:         start,
		Labels: map[string]string{
			"tigerdoc.managed": "1",
			"tigerdoc.runtime": runtimeName,
			"tigerdoc.appdir":  appDir,
		},
	}
	req, err = normalizeCreateContainerRequest(req)
	if err != nil {
		if cleanupDir {
			_ = os.RemoveAll(appDir)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	res, err := s.createContainer(r, req)
	if err != nil {
		if cleanupDir {
			// Keep uploaded files so the user can retry after e.g. a pull failure.
			err = fmt.Errorf("%w (imported files kept at %s)", err, appDir)
		}
		writeCreateResult(w, res, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ImportAppResponse{
		CreateContainerResponse: *res,
		Runtime:                 runtimeName,
		AppDir:                  appDir,
		HostPort:                hostPort,
		ContainerPort:           containerPort,
		Command:                 cmd,
	})
}

func formVal(f map[string][]string, key string) string {
	if v := f[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func validateAppName(name string) error {
	if name == "" {
		return fmt.Errorf("app name is required")
	}
	if len(name) > 128 {
		return fmt.Errorf("app name is too long")
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-'
		if !ok || (i == 0 && (r == '.' || r == '-')) {
			return fmt.Errorf("invalid app name %q (use letters, numbers, _ . -; start with a letter or number)", name)
		}
	}
	return nil
}

func parseOptionalPort(raw string, def int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("must be a number between 1 and 65535")
	}
	return n, nil
}

func splitCommandJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err == nil {
		return out
	}
	return strings.Fields(raw)
}

// saveUploadedApp writes uploaded files or extracts a single .zip archive into
// appDir, then unwraps a common top-level folder (as produced by "Compress folder").
func saveUploadedApp(r *http.Request, appDir string) error {
	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		files = r.MultipartForm.File["file"]
	}
	if len(files) == 0 {
		return fmt.Errorf("choose a .zip archive or app files to upload (or enter a server folder path)")
	}
	if len(files) == 1 && strings.EqualFold(filepath.Ext(files[0].Filename), ".zip") {
		f, err := files[0].Open()
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxImportUploadBytes+1))
		if err != nil {
			return err
		}
		if len(data) > maxImportUploadBytes {
			return fmt.Errorf("archive is too large (limit 64 MB)")
		}
		if err := extractZipApp(data, appDir); err != nil {
			return err
		}
	} else {
		if len(files) > maxImportFiles {
			return fmt.Errorf("too many files (limit %d)", maxImportFiles)
		}
		var rawPaths []string
		if err := json.Unmarshal([]byte(formVal(r.MultipartForm.Value, "paths")), &rawPaths); err != nil {
			rawPaths = nil
		}
		names := make([]string, len(files))
		for i, fh := range files {
			rel := fh.Filename
			if i < len(rawPaths) && rawPaths[i] != "" {
				rel = rawPaths[i]
			}
			safe, err := safeRelPath(rel)
			if err != nil {
				return err
			}
			names[i] = safe
		}
		stripCommonRoot(names)
		var total int64
		for i, fh := range files {
			src, err := fh.Open()
			if err != nil {
				return err
			}
			target := filepath.Join(appDir, names[i])
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				src.Close()
				return err
			}
			dst, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
			if err != nil {
				src.Close()
				return err
			}
			n, err := io.Copy(dst, io.LimitReader(src, maxImportExtractBytes-total+1))
			src.Close()
			dst.Close()
			if err != nil {
				return err
			}
			total += n
			if total > maxImportExtractBytes {
				return fmt.Errorf("uploaded files exceed the 256 MB limit")
			}
		}
	}
	return unwrapSingleRootDir(appDir)
}

func extractZipApp(data []byte, appDir string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("invalid zip archive: %w", err)
	}
	if len(zr.File) > maxImportFiles {
		return fmt.Errorf("too many files in archive (limit %d)", maxImportFiles)
	}
	var total int64
	for _, zf := range zr.File {
		if zf.Mode()&os.ModeSymlink != 0 || zf.Mode()&os.ModeIrregular != 0 {
			return fmt.Errorf("archive contains unsupported entries (symlinks are not allowed): %s", zf.Name)
		}
		rel, err := safeRelPath(zf.Name)
		if err != nil {
			return err
		}
		target := filepath.Join(appDir, rel)
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
		if err != nil {
			rc.Close()
			return err
		}
		n, err := io.Copy(dst, io.LimitReader(rc, maxImportExtractBytes-total+1))
		rc.Close()
		dst.Close()
		if err != nil {
			return err
		}
		total += n
		if total > maxImportExtractBytes {
			return fmt.Errorf("archive exceeds the 256 MB extracted limit")
		}
	}
	return nil
}

func safeRelPath(raw string) (string, error) {
	raw = strings.ReplaceAll(raw, "\\", "/")
	raw = strings.TrimPrefix(raw, "/")
	raw = strings.ReplaceAll(raw, "\x00", "")
	clean := path.Clean(raw)
	if clean == "." || clean == "/" || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.Contains(clean, "/../") {
		return "", fmt.Errorf("unsafe file path %q", raw)
	}
	return filepath.FromSlash(clean), nil
}

// stripCommonRoot removes "folder/" from paths like folder/server.js when a
// browser uploads a directory via webkitRelativePath.
func stripCommonRoot(paths []string) {
	if len(paths) == 0 || !strings.Contains(paths[0], "/") {
		return
	}
	root := strings.SplitN(paths[0], "/", 2)[0]
	for _, p := range paths {
		if !strings.HasPrefix(p, root+"/") {
			return
		}
	}
	for i, p := range paths {
		paths[i] = strings.TrimPrefix(p, root+"/")
	}
}

// unwrapSingleRootDir handles zips created as "Compress my-app folder" where
// every file is nested under one top-level directory.
func unwrapSingleRootDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return nil
	}
	root := filepath.Join(dir, entries[0].Name())
	inner, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, e := range inner {
		src := filepath.Join(root, e.Name())
		dst := filepath.Join(dir, e.Name())
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	return os.Remove(root)
}

func detectAppRuntime(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "static"
	}
	has := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		lower := strings.ToLower(e.Name())
		has[lower] = true
		if strings.HasSuffix(lower, ".py") {
			has["*.py"] = true
		}
		if strings.HasSuffix(lower, ".html") {
			has["*.html"] = true
		}
	}
	switch {
	case has["package.json"]:
		return "nodejs"
	case has["requirements.txt"], has["pyproject.toml"], has["*.py"]:
		return "python"
	default:
		return "static"
	}
}

func firstExisting(dir string, names ...string) string {
	for _, n := range names {
		if info, err := os.Stat(filepath.Join(dir, n)); err == nil && info.Mode().IsRegular() {
			return n
		}
	}
	return ""
}

func packageJSONHasStart(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil || len(data) > 1<<20 {
		return false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return false
	}
	return strings.TrimSpace(pkg.Scripts["start"]) != ""
}

// runtimeCommand builds a sensible start command for imported apps: installs
// declared dependencies and starts the detected entrypoint.
func runtimeCommand(runtime, dir string, containerPort int) []string {
	switch runtime {
	case "nodejs":
		install := dependencyInstallSnippet(runtime) + "; "
		if packageJSONHasStart(dir) {
			return []string{"sh", "-c", install + "exec npm start"}
		}
		entry := firstExisting(dir, "server.js", "app.js", "index.js", "main.js", "src/server.js", "src/index.js")
		if entry == "" {
			return []string{"sh", "-c", install + "exec node ."}
		}
		return []string{"sh", "-c", install + "exec node " + strconv.Quote(entry)}

	case "python":
		install := dependencyInstallSnippet(runtime) + "; "
		entry := firstExisting(dir, "app.py", "main.py", "server.py", "wsgi.py", "manage.py")
		if entry == "" {
			if files, err := os.ReadDir(dir); err == nil {
				for _, e := range files {
					if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".py") {
						entry = e.Name()
						break
					}
				}
			}
		}
		if entry != "" {
			return []string{"sh", "-c", install + "exec python " + strconv.Quote(entry)}
		}
		return []string{"python", "-m", "http.server", strconv.Itoa(containerPort)}
	}
	return nil // nginx:alpine serves /usr/share/nginx/html by default
}
