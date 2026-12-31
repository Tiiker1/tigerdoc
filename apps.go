package main

import (
	"archive/zip"
	"bytes"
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
	"nodejs": {name: "nodejs", image: "node:20-alpine", workDir: "/app", containerPort: 3000, hostPort: 3000},
	"python": {name: "python", image: "python:3.12-alpine", workDir: "/app", containerPort: 8000, hostPort: 8000},
	"static": {name: "static", image: "nginx:alpine", workDir: "/usr/share/nginx/html", containerPort: 80, hostPort: 8080},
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
		install := "if [ -f package.json ]; then npm install --omit=dev; fi; "
		if packageJSONHasStart(dir) {
			return []string{"sh", "-c", install + "exec npm start"}
		}
		entry := firstExisting(dir, "server.js", "app.js", "index.js", "main.js", "src/server.js", "src/index.js")
		if entry == "" {
			return []string{"sh", "-c", install + "exec node ."}
		}
		return []string{"sh", "-c", install + "exec node " + strconv.Quote(entry)}

	case "python":
		install := "if [ -f requirements.txt ]; then pip install --no-cache-dir -r requirements.txt; fi; "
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
