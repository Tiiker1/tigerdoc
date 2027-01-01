package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// createMockDaemon extends the fake Docker Engine with image listing and
// optional "missing image" simulation to test add-app flows end to end.
type createMockDaemon struct {
	srv          *httptest.Server
	mu           sync.Mutex
	actions      []string
	createBodies []map[string]any
	missingImage string
	pulled       map[string]bool
	inspect      map[string]map[string]any
}

func newCreateMockDaemon(t *testing.T) *createMockDaemon {
	m := &createMockDaemon{pulled: map[string]bool{}, inspect: map[string]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ServerVersion": "27.0.1", "ApiVersion": "1.46", "Name": "lab-host",
			"OSType": "linux", "Architecture": "x86_64",
		})
	})
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	mux.HandleFunc("/images/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"Id": "sha256:aaaabbbbccccddddeeeeffff00001111", "RepoTags": []string{"node:20-alpine", "nginx:alpine"}, "Size": 12345, "Created": 1000},
			{"Id": "sha256:11112222333344445555666677778888", "RepoTags": []string{"python:3.12-alpine"}, "Size": 54321, "Created": 2000},
			{"Id": "sha256:00000000000000000000000000000000", "RepoTags": []string{"<none>:<none>"}},
		})
	})
	mux.HandleFunc("/images/create", func(w http.ResponseWriter, r *http.Request) {
		img := r.URL.Query().Get("fromImage")
		if tag := r.URL.Query().Get("tag"); tag != "" {
			img += ":" + tag
		}
		m.mu.Lock()
		m.actions = append(m.actions, "pull:"+img)
		m.pulled[img] = true
		m.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"Download complete"}` + "\n"))
	})
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		img, _ := body["Image"].(string)
		m.mu.Lock()
		m.createBodies = append(m.createBodies, body)
		m.actions = append(m.actions, "create:"+r.URL.Query().Get("name"))
		missing := m.missingImage == img && !m.pulled[img]
		m.mu.Unlock()
		if missing {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "No such image: " + img})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "new1234567890abcd", "Warnings": []string{}})
	})
	mux.HandleFunc("/containers/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/json")
			m.mu.Lock()
			insp := m.inspect[id]
			m.mu.Unlock()
			if insp == nil {
				http.Error(w, "no such container", http.StatusNotFound)
				return
			}
			writeJSON(w, http.StatusOK, insp)
			return
		}
		m.mu.Lock()
		m.actions = append(m.actions, r.Method+" "+r.URL.Path)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func startMockDashboard(t *testing.T, daemon *createMockDaemon, appsDir string) *httptest.Server {
	t.Helper()
	cfg := &Config{
		StopTimeout:    10 * time.Second,
		ListTimeout:    5 * time.Second,
		AppsDir:        appsDir,
		AllowedSubnets: parseSubnets(t, "127.0.0.0/8", "::1/128"),
	}
	d, err := newDocker("tcp://" + strings.TrimPrefix(daemon.srv.URL, "http://"))
	if err != nil {
		t.Fatalf("newDocker: %v", err)
	}
	ts := httptest.NewServer(newServer(cfg, d).handler())
	t.Cleanup(ts.Close)
	return ts
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func multipartRequest(t *testing.T, url string, fields map[string]string, fileField, fileName string, fileData []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if fileData != nil {
		fw, err := mw.CreateFormFile(fileField, fileName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(fileData); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestListImages(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	ts := startMockDashboard(t, daemon, t.TempDir())
	res, err := http.Get(ts.URL + "/api/images")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	var rows []ImageRow
	if err := json.NewDecoder(res.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].RepoTags[0] != "node:20-alpine" || rows[1].RepoTags[0] != "python:3.12-alpine" {
		t.Fatalf("unexpected images: %+v", rows)
	}
}

func TestCreateAutoPullsMissingImage(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	daemon.missingImage = "node:20-alpine"
	ts := startMockDashboard(t, daemon, t.TempDir())
	body, _ := json.Marshal(map[string]any{"name": "my-node", "image": "node:20-alpine", "start": true})
	res, err := http.Post(ts.URL+"/api/containers/create", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("want 202, got %d: %s", res.StatusCode, raw)
	}
	joined := strings.Join(daemon.actions, "|")
	if !strings.Contains(joined, "pull:node:20-alpine") {
		t.Fatalf("expected auto-pull, got actions: %v", daemon.actions)
	}
	if strings.Count(joined, "create:my-node") != 2 {
		t.Fatalf("expected create retry after pull, got: %v", daemon.actions)
	}
}

func TestImportAppZipNodeJS(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	daemon.missingImage = "node:20-alpine"
	appsDir := t.TempDir()
	ts := startMockDashboard(t, daemon, appsDir)

	zipData := makeZip(t, map[string]string{
		"my-node-app/package.json": `{"name":"demo","scripts":{"start":"node server.js"}}`,
		"my-node-app/server.js":    "console.log('hi')",
	})
	req := multipartRequest(t, ts.URL+"/api/apps/import",
		map[string]string{"name": "demo-app", "runtime": "auto", "port": "3100"},
		"files", "demo.zip", zipData)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("want 202, got %d: %s", res.StatusCode, raw)
	}
	var resp ImportAppResponse
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Runtime != "nodejs" || resp.HostPort != 3100 || resp.ContainerPort != 3000 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(appsDir, "demo-app", "server.js")); err != nil {
		t.Fatalf("expected extracted server.js: %v", err)
	}
	if len(daemon.createBodies) != 2 {
		t.Fatalf("want 2 create bodies (initial + retry after pull), got %d", len(daemon.createBodies))
	}
	body := daemon.createBodies[len(daemon.createBodies)-1]
	hostCfg, _ := body["HostConfig"].(map[string]any)
	binds, _ := hostCfg["Binds"].([]any)
	if len(binds) != 1 || !strings.Contains(binds[0].(string), "demo-app:/app") {
		t.Fatalf("unexpected binds: %v", binds)
	}
	cmd, _ := body["Cmd"].([]any)
	if len(cmd) != 3 || !strings.Contains(cmd[2].(string), "npm start") {
		t.Fatalf("unexpected cmd: %v", cmd)
	}
	if !strings.Contains(strings.Join(daemon.actions, "|"), "pull:node:20-alpine") {
		t.Fatalf("missing auto-pull: %v", daemon.actions)
	}
}

func TestImportAppServerFolderPython(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	ts := startMockDashboard(t, daemon, t.TempDir())
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "app.py"), []byte("print('hi')"), 0644); err != nil {
		t.Fatal(err)
	}
	req := multipartRequest(t, ts.URL+"/api/apps/import",
		map[string]string{"source": "path", "hostPath": folder, "name": "py-app", "port": "8123"},
		"", "", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("want 202, got %d: %s", res.StatusCode, raw)
	}
	var resp ImportAppResponse
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Runtime != "python" || resp.AppDir != folder {
		t.Fatalf("unexpected response: %+v", resp)
	}
	hostCfg := daemon.createBodies[len(daemon.createBodies)-1]["HostConfig"].(map[string]any)
	binds := hostCfg["Binds"].([]any)
	if !strings.HasSuffix(binds[0].(string), ":/app") {
		t.Fatalf("unexpected bind: %v", binds)
	}
}

func TestImportAppRejectsUnsafePaths(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	ts := startMockDashboard(t, daemon, t.TempDir())
	for _, hostPath := range []string{"/etc", "/var/run/docker.sock", "/"} {
		req := multipartRequest(t, ts.URL+"/api/apps/import",
			map[string]string{"source": "path", "hostPath": hostPath, "name": "bad"}, "", "", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("hostPath %s: want 400 got %d", hostPath, res.StatusCode)
		}
	}
	zipData := makeZip(t, map[string]string{"../escape.txt": "bad"})
	req := multipartRequest(t, ts.URL+"/api/apps/import",
		map[string]string{"name": "escape"}, "files", "bad.zip", zipData)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("zip traversal: want 400 got %d", res.StatusCode)
	}
}

func managedInspect(id, name, appDir, runtime string) map[string]any {
	return map[string]any{
		"Id":   id,
		"Name": "/" + name,
		"Config": map[string]any{
			"Image": "node:20-alpine",
			"Cmd":   []string{"sh", "-c", "exec npm start"},
			"Env":   []string{"PATH=/usr/local/bin:/usr/bin", "PORT=3000", "FOO=bar"},
			"Labels": map[string]string{
				"tigerdoc.managed": "1",
				"tigerdoc.runtime": runtime,
				"tigerdoc.appdir":  appDir,
			},
			"WorkingDir": "/app",
		},
		"HostConfig": map[string]any{
			"Binds": []string{appDir + ":/app"},
			"PortBindings": map[string]any{
				"3000/tcp": []map[string]any{{"HostIp": "0.0.0.0", "HostPort": "3100"}},
			},
			"RestartPolicy": map[string]string{"Name": "unless-stopped"},
		},
		"State": map[string]any{"Running": true},
	}
}

func postJSON(t *testing.T, url string, body any) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestDeleteAppRemovesContainerAndFiles(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	appsDir := t.TempDir()
	appDir := filepath.Join(appsDir, "demo")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.js"), []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	daemon.inspect["abc123"] = managedInspect("abc123", "demo", appDir, "nodejs")
	ts := startMockDashboard(t, daemon, appsDir)

	res := postJSON(t, ts.URL+"/api/apps/delete", map[string]any{"id": "abc123", "deleteFiles": true})
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("want 200, got %d: %s", res.StatusCode, raw)
	}
	var resp map[string]any
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp["filesDeleted"] != true || resp["appDir"] != appDir {
		t.Fatalf("unexpected delete response: %v", resp)
	}
	if _, err := os.Stat(appDir); !os.IsNotExist(err) {
		t.Fatalf("expected app files removed, stat err = %v", err)
	}
	joined := strings.Join(daemon.actions, "|")
	if !strings.Contains(joined, "POST /containers/abc123/stop") || !strings.Contains(joined, "DELETE /containers/abc123") {
		t.Fatalf("missing stop/remove actions: %v", daemon.actions)
	}
}

func TestDeleteAppKeepsFilesOutsideAppsDir(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	appsDir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	daemon.inspect["abc123"] = managedInspect("abc123", "demo", outside, "nodejs")
	ts := startMockDashboard(t, daemon, appsDir)

	res := postJSON(t, ts.URL+"/api/apps/delete", map[string]any{"id": "abc123", "deleteFiles": true})
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("want 200, got %d: %s", res.StatusCode, raw)
	}
	var resp map[string]any
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp["filesDeleted"] != false {
		t.Fatalf("expected files kept, got %v", resp)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Fatalf("outside file should be kept: %v", err)
	}
	// APPS_DIR itself must never be deleted either.
	daemon.inspect["def456"] = managedInspect("def456", "all", appsDir, "nodejs")
	res2 := postJSON(t, ts.URL+"/api/apps/delete", map[string]any{"id": "def456", "deleteFiles": true})
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", res2.StatusCode)
	}
	if _, err := os.Stat(appsDir); err != nil {
		t.Fatalf("APPS_DIR must not be removed: %v", err)
	}
}

func TestGetAndUpdateAppRuntime(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	appsDir := t.TempDir()
	appDir := filepath.Join(appsDir, "demo")
	daemon.inspect["abc123"] = managedInspect("abc123", "demo", appDir, "nodejs")
	ts := startMockDashboard(t, daemon, appsDir)

	res, err := http.Get(ts.URL + "/api/apps/abc123/runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("want 200, got %d: %s", res.StatusCode, raw)
	}
	var info AppRuntimeInfo
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if !info.Managed || !info.CanManage || info.Runtime != "nodejs" || info.Image != "node:20-alpine" {
		t.Fatalf("unexpected runtime info: %+v", info)
	}
	if len(info.Versions) == 0 || info.Versions[0] != "node:20-alpine" {
		t.Fatalf("missing version suggestions: %+v", info.Versions)
	}
	joinedEnv := strings.Join(info.Env, "|")
	if strings.Contains(joinedEnv, "PATH=") || !strings.Contains(joinedEnv, "FOO=bar") {
		t.Fatalf("unexpected env: %v", info.Env)
	}

	res2 := postJSON(t, ts.URL+"/api/apps/abc123/runtime", map[string]any{
		"image":     "node:22-alpine",
		"env":       []string{"PORT=3000", "FOO=baz"},
		"reinstall": true,
	})
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusAccepted {
		raw, _ := io.ReadAll(res2.Body)
		t.Fatalf("want 202, got %d: %s", res2.StatusCode, raw)
	}
	if len(daemon.createBodies) == 0 {
		t.Fatal("expected container recreation")
	}
	body := daemon.createBodies[len(daemon.createBodies)-1]
	if body["Image"] != "node:22-alpine" {
		t.Fatalf("unexpected image: %v", body["Image"])
	}
	cmd, _ := body["Cmd"].([]any)
	if len(cmd) < 2 || !strings.Contains(fmt.Sprint(cmd), "npm install --omit=dev") {
		t.Fatalf("expected dependency install in cmd: %v", cmd)
	}
	env := fmt.Sprint(body["Env"])
	if !strings.Contains(env, "FOO=baz") || !strings.Contains(env, "PORT=3000") {
		t.Fatalf("unexpected env: %v", body["Env"])
	}
	hostCfg, _ := body["HostConfig"].(map[string]any)
	binds, _ := hostCfg["Binds"].([]any)
	if len(binds) != 1 || binds[0] != appDir+":/app" {
		t.Fatalf("unexpected binds: %v", binds)
	}
	portBindings, _ := hostCfg["PortBindings"].(map[string]any)
	if fmt.Sprint(portBindings["3000/tcp"]) != fmt.Sprint([]any{map[string]any{"HostIp": "0.0.0.0", "HostPort": "3100"}}) {
		t.Fatalf("unexpected port bindings: %v", portBindings)
	}
	labels, _ := body["Labels"].(map[string]any)
	if labels["tigerdoc.managed"] != "1" {
		t.Fatalf("labels lost on recreate: %v", labels)
	}
	joined := strings.Join(daemon.actions, "|")
	if !strings.Contains(joined, "POST /containers/abc123/stop") || !strings.Contains(joined, "DELETE /containers/abc123") || !strings.Contains(joined, "POST /containers/new1234567890abcd/start") {
		t.Fatalf("missing recreate actions: %v", daemon.actions)
	}
}

func TestRuntimeUpdateRejectsUnmanagedAndDeduplicatesInstall(t *testing.T) {
	daemon := newCreateMockDaemon(t)
	appsDir := t.TempDir()
	daemon.inspect["plain"] = managedInspect("plain", "nginx", appsDir, "")
	daemon.inspect["unmanaged"] = managedInspect("unmanaged", "custom", appsDir, "nodejs")
	daemon.inspect["unmanaged"]["Config"].(map[string]any)["Labels"] = map[string]string{}
	ts := startMockDashboard(t, daemon, appsDir)

	for _, id := range []string{"plain", "unmanaged"} {
		res := postJSON(t, ts.URL+"/api/apps/"+id+"/runtime", map[string]any{"image": "node:24-alpine"})
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d", id, res.StatusCode)
		}
	}
	if len(daemon.createBodies) != 0 {
		t.Fatalf("unexpected recreation: %d", len(daemon.createBodies))
	}

	cmd := withDependencyInstall("nodejs", []string{"sh", "-c", dependencyInstallSnippet("nodejs") + "; exec npm start"})
	if len(cmd) != 3 || strings.Count(cmd[2], "npm install --omit=dev") != 1 || !strings.Contains(cmd[2], "exec npm start") {
		t.Fatalf("expected single install prefix, got %v", cmd)
	}
	cmd = withDependencyInstall("python", []string{"python", "app.py"})
	if len(cmd) != 3 || !strings.Contains(cmd[2], "pip install --no-cache-dir -r requirements.txt") || !strings.Contains(cmd[2], "exec 'python' 'app.py'") {
		t.Fatalf("expected wrapped python command, got %v", cmd)
	}
}
