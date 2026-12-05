package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The HTTP fixture uses the provisional request fields until the official kit arrives.
const acceptanceJob = `{
	"job_id":"same-client-id","tier":"fast",
	"lora":{"r":8,"alpha":16,"target_modules":["q_proj","v_proj"]},
	"train":{"seed":42,"lr":0.001,"epochs":2,"batch_size":2,"max_length":128},
	"examples":[{"instruction":"Say hello","input":"","output":"Hello"}]
}`

type acceptancePool struct {
	readyWorkers int
	submitted    []string
}

func (p *acceptancePool) Ready() bool { return p.readyWorkers == 2 }

func (p *acceptancePool) Submit(id string, _ json.RawMessage, _ int) error {
	p.submitted = append(p.submitted, id)
	return nil
}

type acceptanceReceipt struct {
	ID       string  `json:"job_id"`
	Token    string  `json:"token"`
	Tier     string  `json:"tier"`
	Deadline float64 `json:"deadline"`
}

func acceptanceRequest(handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func acceptanceCode(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("unexpected HTTP status: got %d, want %d", response.Code, want)
	}
}

func acceptanceSubmit(t *testing.T, api http.Handler) acceptanceReceipt {
	t.Helper()
	response := acceptanceRequest(api, http.MethodPost, "/v1/jobs", "", acceptanceJob)
	acceptanceCode(t, response, http.StatusOK)
	var receipt acceptanceReceipt
	if json.Unmarshal(response.Body.Bytes(), &receipt) != nil {
		t.Fatal("POST did not return a JSON job receipt")
	}
	if receipt.ID == "" || receipt.Token == "" || receipt.Tier != "fast" || receipt.Deadline <= 0 {
		t.Fatal("POST returned incomplete or invalid receipt fields")
	}
	return receipt
}

func acceptanceStatus(t *testing.T, api http.Handler, receipt acceptanceReceipt, want string, steps int) {
	t.Helper()
	response := acceptanceRequest(api, http.MethodGet, "/v1/jobs/"+receipt.ID, receipt.Token, "")
	acceptanceCode(t, response, http.StatusOK)
	var state struct {
		Status string   `json:"status"`
		Steps  *int     `json:"done_steps"`
		Total  *int     `json:"total_steps"`
		DoneAt *float64 `json:"done_at"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil {
		t.Fatalf("decoding job status: %v", err)
	}
	if state.Status != want || state.Steps == nil || *state.Steps != steps || state.Total == nil || *state.Total != 2 {
		t.Fatalf("unexpected job status or progress; expected %s at %d/2 steps", want, steps)
	}
	if want == "done" && (state.DoneAt == nil || *state.DoneAt <= 0) {
		t.Fatal("completed job is missing its completion time")
	}
}

func TestAcceptanceReadiness(t *testing.T) {
	pool := &acceptancePool{}
	api := NewAPI(pool, ".")
	for ready := 0; ready <= 2; ready++ {
		pool.readyWorkers = ready
		result := acceptanceRequest(api, http.MethodGet, "/v1/stats", "", "")
		if ready < 2 {
			acceptanceCode(t, result, http.StatusServiceUnavailable)
			continue
		}
		acceptanceCode(t, result, http.StatusOK)
		var counters map[string]json.RawMessage
		if err := json.Unmarshal(result.Body.Bytes(), &counters); err != nil {
			t.Fatalf("decoding stats: %v", err)
		}
		for _, key := range []string{"queued", "running", "done", "failed"} {
			var count *int
			if err := json.Unmarshal(counters[key], &count); err != nil || count == nil || *count != 0 {
				t.Fatalf("expected zero initial jobs in counter %q", key)
			}
		}
	}
}

func TestAcceptanceOwnerChecksOnBothRoutes(t *testing.T) {
	pool := &acceptancePool{readyWorkers: 2}
	api := NewAPI(pool, ".")
	first := acceptanceSubmit(t, api)
	second := acceptanceSubmit(t, api)
	if first.ID == second.ID || first.Token == second.Token {
		t.Fatal("duplicated client ID produced a reused server ID or token")
	}
	if len(pool.submitted) != 2 || pool.submitted[0] != first.ID || pool.submitted[1] != second.ID {
		t.Fatal("expected exactly one dispatch per accepted job")
	}
	for _, suffix := range []string{"", "/adapter"} {
		missing := acceptanceRequest(api, http.MethodGet, "/v1/jobs/unknown"+suffix, first.Token, "")
		acceptanceCode(t, missing, http.StatusNotFound)
		for _, credential := range []string{"", "invalid", second.Token} {
			denied := acceptanceRequest(api, http.MethodGet, "/v1/jobs/"+first.ID+suffix, credential, "")
			acceptanceCode(t, denied, http.StatusNotFound)
			if !bytes.Equal(missing.Body.Bytes(), denied.Body.Bytes()) || missing.Header().Get("Content-Type") != denied.Header().Get("Content-Type") {
				t.Fatalf("route ending in %q reveals job existence on unauthorized access", suffix)
			}
		}
	}
	acceptanceStatus(t, api, second, "queued", 0)
	api.Apply(first.ID, "failed", 0, nil)
	acceptanceStatus(t, api, first, "failed", 0)
	acceptanceStatus(t, api, second, "queued", 0)
}

func TestAcceptancePublicationBeforeDone(t *testing.T) {
	// go test runs from solution/cmd/server. Retain artifacts under the repository's
	// .local directory to respect the project's explicit file-deletion policy.
	scratch := filepath.Join("..", "..", "..", ".local", "acceptance")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(scratch, "publish-")
	if err != nil {
		t.Fatal(err)
	}
	api := NewAPI(&acceptancePool{readyWorkers: 2}, root)
	job := acceptanceSubmit(t, api)
	path := "/v1/jobs/" + job.ID + "/adapter"
	acceptanceStatus(t, api, job, "queued", 0)
	api.Apply(job.ID, "started", 0, nil)
	loss := 0.75
	api.Apply(job.ID, "progress", 1, &loss)
	api.Apply(job.ID, "progress", 1, &loss)
	acceptanceStatus(t, api, job, "running", 1)
	api.Apply(job.ID, "progress", 2, &loss)
	acceptanceStatus(t, api, job, "running", 2)
	acceptanceCode(t, acceptanceRequest(api, http.MethodGet, path, job.Token, ""), http.StatusConflict)

	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	files := map[string]string{"adapter_config.json": "{}", "adapter_model.safetensors": "synthetic weights"}
	for _, name := range []string{"adapter_config.json", "adapter_model.safetensors"} {
		data := files[name]
		if err := writer.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0600, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, job.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "adapter.tar"), archive.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	api.Apply(job.ID, "published", 2, nil)
	acceptanceStatus(t, api, job, "done", 2)
	download := acceptanceRequest(api, http.MethodGet, path, job.Token, "")
	acceptanceCode(t, download, http.StatusOK)
	// The fixture tar has exactly two known root files. Byte equality checks
	// both the archive structure and the complete download through HTTP.
	if !bytes.Equal(download.Body.Bytes(), archive.Bytes()) {
		t.Fatal("downloaded archive differs from the complete published tar")
	}
}
