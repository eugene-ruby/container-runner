package runner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func apiRequest(h http.Handler, method, path, body, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestHTTPContractAndSecretHandling(t *testing.T) {
	s, _ := setup(t)
	var logs bytes.Buffer
	h := NewAPI(s, "api-secret", slog.New(slog.NewTextHandler(&logs, nil)))
	id := uuid.NewString()
	cases := []struct {
		method, path, body, key string
		status                  int
	}{
		{"GET", "/health", "", "", 200}, {"GET", "/v1/jobs", "", "", 401}, {"GET", "/v1/unknown", "", "", 401},
		{"GET", "/v1/unknown", "", "api-secret", 404}, {"PUT", "/v1/jobs", "", "api-secret", 405},
		{"POST", "/v1/jobs", `{"public_id":"` + id + `","volumes":[{"name":"workspace"}]}`, "api-secret", 201},
		{"POST", "/v1/jobs", `{"public_id":"` + id + `"}`, "api-secret", 409},
		{"POST", "/v1/jobs", `{"public_id":"invalid"}`, "api-secret", 400},
		{"GET", "/v1/jobs/invalid", "", "api-secret", 400},
		{"POST", "/v1/jobs", `{"public_id":"` + uuid.NewString() + `","unknown":true}`, "api-secret", 400},
		{"POST", "/v1/jobs", `{} {}`, "api-secret", 400},
		{"POST", "/v1/jobs/" + id + "/containers", `{"name":"worker","image":"test","env":{"PASSWORD":"env-secret"},"command":["cmd-secret"]}`, "api-secret", 201},
		{"POST", "/v1/jobs/" + id + "/containers/worker/start", "", "api-secret", 200},
		{"POST", "/v1/jobs/" + id + "/containers/worker/start", "", "api-secret", 200},
		{"POST", "/v1/jobs/" + id + "/containers/worker/stop", "", "api-secret", 200},
		{"GET", "/v1/jobs/" + id + "/containers/worker/logs?tail=10", "", "api-secret", 200},
		{"GET", "/v1/jobs/" + id + "/containers/worker", "", "api-secret", 200},
		{"DELETE", "/v1/jobs/" + id + "/containers/worker", "", "api-secret", 204},
		{"DELETE", "/v1/jobs/" + id + "/containers/worker", "", "api-secret", 204},
		{"POST", "/v1/jobs/" + id + "/containers/worker/start", "", "api-secret", 410},
		{"GET", "/v1/jobs/" + id + "/containers/worker", "", "api-secret", 200},
		{"GET", "/v1/jobs?status=active&limit=1&offset=0", "", "api-secret", 200},
		{"GET", "/v1/jobs?limit=101", "", "api-secret", 400}, {"GET", "/v1/jobs?offset=-1", "", "api-secret", 400},
		{"GET", "/v1/jobs?status=finished", "", "api-secret", 400}, {"GET", "/v1/jobs?unknown=1", "", "api-secret", 400},
		{"DELETE", "/v1/jobs/" + id, "", "api-secret", 204}, {"DELETE", "/v1/jobs/" + id, "", "api-secret", 204},
		{"GET", "/v1/jobs/" + id + "/containers/worker/logs", "", "api-secret", 410},
		{"GET", "/v1/jobs/" + id, "", "api-secret", 200},
	}
	for _, c := range cases {
		w := apiRequest(h, c.method, c.path, c.body, c.key)
		if w.Code != c.status {
			t.Fatalf("%s %s: %d want %d: %s", c.method, c.path, w.Code, c.status, w.Body.String())
		}
		if w.Code != 204 {
			if !json.Valid(w.Body.Bytes()) {
				t.Fatalf("invalid JSON %s", w.Body.String())
			}
		}
		for _, secret := range []string{"env-secret", "cmd-secret", "api-secret"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("secret in HTTP response")
			}
		}
	}
	for _, secret := range []string{"env-secret", "cmd-secret", "api-secret"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("secret in HTTP logs")
		}
	}
	var dbpath string
	rows, e := s.Store.DB.Query("PRAGMA database_list")
	if e != nil {
		t.Fatal(e)
	}
	for rows.Next() {
		var seq int
		var name, path string
		if e = rows.Scan(&seq, &name, &path); e != nil {
			t.Fatal(e)
		}
		if name == "main" {
			dbpath = path
		}
	}
	rows.Close()
	for _, path := range []string{dbpath, dbpath + "-wal"} {
		data, e := os.ReadFile(path)
		if e != nil && !os.IsNotExist(e) {
			t.Fatal(e)
		}
		for _, secret := range []string{"env-secret", "cmd-secret", "api-secret"} {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("secret persisted in %s", filepath.Base(path))
			}
		}
	}
}
func TestHealthFailuresAndErrorSanitization(t *testing.T) {
	s, f := setup(t)
	var logs bytes.Buffer
	h := NewAPI(s, "key", slog.New(slog.NewTextHandler(&logs, nil)))
	f.healthError = fmt.Errorf("SECRET Docker failure")
	w := apiRequest(h, "GET", "/health", "", "")
	if w.Code != 503 || strings.Contains(w.Body.String(), "SECRET") {
		t.Fatal(w.Code, w.Body.String())
	}
	f.healthError = nil
	j := mustJob(t, s)
	f.createFailure = "container"
	w = apiRequest(h, "POST", "/v1/jobs/"+j.PublicID+"/containers", `{"name":"x","image":"local","env":{"SECRET":"value"}}`, "key")
	if w.Code != 502 || !strings.Contains(w.Body.String(), "dependency_error") {
		t.Fatal(w.Code, w.Body.String())
	}
	if e := s.Store.DB.Close(); e != nil {
		t.Fatal(e)
	}
	w = apiRequest(h, "GET", "/health", "", "")
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
}
func TestPagination(t *testing.T) {
	s, _ := setup(t)
	for i := 0; i < 3; i++ {
		mustJob(t, s)
	}
	h := NewAPI(s, "key", slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, offset := range []int{0, 2} {
		w := apiRequest(h, "GET", fmt.Sprintf("/v1/jobs?limit=2&offset=%d", offset), "", "key")
		var out struct {
			Items   []Job
			HasMore bool `json:"has_more"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil {
			t.Fatal(e)
		}
		if offset == 0 && (len(out.Items) != 2 || !out.HasMore) {
			t.Fatal(w.Body.String())
		}
		if offset == 2 && (len(out.Items) != 1 || out.HasMore) {
			t.Fatal(w.Body.String())
		}
	}
}
func TestValidation(t *testing.T) {
	for _, in := range []ContainerInput{{Name: "../bad", Image: "local"}, {Name: "ok", Image: "local", Volumes: []MountInput{{"v", "relative", false}}}, {Name: "ok", Image: "local", Ports: []PortInput{{80, 0}}}, {Name: "ok", Image: "local", Ports: []PortInput{{80, 4101}, {81, 4101}}}, {Name: "ok", Image: "local", Env: map[string]string{"A=B": "value"}}} {
		if in.validate() == nil {
			t.Fatalf("accepted %+v", in)
		}
	}
	s, _ := setup(t)
	_, e := s.CreateJob(context.Background(), JobInput{PublicID: uuid.NewString(), Volumes: []VolumeInput{{"same"}, {"same"}}})
	faultStatus(t, e, 400)
}
func TestConfig(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, e := ParseConfig(get(map[string]string{"API_KEY": "secret"}))
	if e != nil || c.Port != 8080 || c.RetentionDays != 30 {
		t.Fatal(c, e)
	}
	for _, m := range []map[string]string{{}, {"API_KEY": "x", "HTTP_PORT": "0"}, {"API_KEY": "x", "JOB_RETENTION_DAYS": "-1"}, {"API_KEY": "x", "LOG_LEVEL": "invalid"}} {
		if _, e = ParseConfig(get(m)); e == nil {
			t.Fatalf("accepted %+v", m)
		}
	}
}
func TestLogFramingAndBounds(t *testing.T) {
	var stream bytes.Buffer
	frame := func(kind byte, s string) {
		h := []byte{kind, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
		stream.Write(h)
		stream.WriteString(s)
	}
	frame(1, "output")
	frame(2, "error")
	out, e := readLogs(&stream, 8)
	if e != nil || out.Stdout != "output" || out.Stderr != "er" || !out.Truncated {
		t.Fatal(out, e)
	}
	if _, e = readLogs(strings.NewReader("broken"), 10); e == nil {
		t.Fatal("broken frame accepted")
	}
}
