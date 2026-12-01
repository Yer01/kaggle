package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// WorkerPool owns assignment and execution; credentials never cross this boundary.
type WorkerPool interface {
	Ready() bool
	Submit(id string, payload json.RawMessage, totalSteps int) error
}

const (
	maxJobBodyBytes = 32 << 20 // Limit per-request memory before parsing examples.
	minFastWindow   = time.Minute
	batchWindow     = 6 * time.Minute
)

type progressView struct {
	Status     string   `json:"status"`
	DoneSteps  int      `json:"done_steps"`
	TotalSteps int      `json:"total_steps"`
	Loss       *float64 `json:"loss"`
	DoneAt     *int64   `json:"done_at"`
}

type jobRecord struct {
	view    progressView
	digest  [sha256.Size]byte
	tier    string
	started time.Time
}

type API struct {
	pool        WorkerPool
	archiveRoot string
	mu          sync.RWMutex
	jobs        map[string]*jobRecord
	fastMean    time.Duration
}

func NewAPI(pool WorkerPool, archiveRoot string) *API {
	return &API{pool: pool, archiveRoot: archiveRoot, jobs: make(map[string]*jobRecord)}
}

// These nested field names describe the local fixture pending the official generator.
type trainRequest struct {
	ClientID string `json:"job_id"`
	Tier     string `json:"tier"`
	Lora     struct {
		Rank    int      `json:"r"`
		Alpha   float64  `json:"alpha"`
		Targets []string `json:"target_modules"`
	} `json:"lora"`
	Train struct {
		Seed      *int64  `json:"seed"`
		Rate      float64 `json:"lr"`
		Epochs    int     `json:"epochs"`
		BatchSize int     `json:"batch_size"`
		MaxLength int     `json:"max_length"`
	} `json:"train"`
	Examples []struct {
		Instruction *string `json:"instruction"`
		Input       *string `json:"input,omitempty"`
		Output      *string `json:"output"`
	} `json:"examples"`
}

func (req *trainRequest) steps() (int, bool) {
	train, lora := req.Train, req.Lora
	if strings.TrimSpace(req.ClientID) == "" || (req.Tier != "fast" && req.Tier != "batch") {
		return 0, false
	}
	if lora.Rank < 4 || lora.Rank > 64 || lora.Alpha <= 0 || len(lora.Targets) == 0 {
		return 0, false
	}
	seen := make(map[string]bool)
	for _, name := range lora.Targets {
		switch name {
		case "q_proj", "k_proj", "v_proj", "o_proj", "gate_proj", "up_proj", "down_proj":
		default:
			return 0, false
		}
		if seen[name] {
			return 0, false
		}
		seen[name] = true
	}
	if len(req.Examples) == 0 || train.Epochs <= 0 || train.BatchSize <= 0 || train.MaxLength <= 0 || train.Seed == nil || train.Rate <= 0 {
		return 0, false
	}
	for _, example := range req.Examples {
		if example.Instruction == nil || example.Output == nil {
			return 0, false
		}
	}
	perEpoch := 1 + (len(req.Examples)-1)/train.BatchSize
	if train.Epochs > math.MaxInt/perEpoch {
		return 0, false
	}
	return perEpoch * train.Epochs, true
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		// An interrupted client write cannot be retried after headers are committed.
		return
	}
}

func (api *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/jobs":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		api.submit(w, r)
	case "/v1/stats":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !api.pool.Ready() {
			http.Error(w, "workers unavailable", http.StatusServiceUnavailable)
			return
		}
		counts := map[string]int{"queued": 0, "running": 0, "done": 0, "failed": 0}
		api.mu.RLock()
		for _, job := range api.jobs {
			counts[job.view.Status]++
		}
		api.mu.RUnlock()
		writeJSON(w, counts)
	default:
		api.getJob(w, r)
	}
}

func randomHex(size int) (string, error) {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (api *API) submit(w http.ResponseWriter, r *http.Request) {
	if !api.pool.Ready() {
		http.Error(w, "workers unavailable", http.StatusServiceUnavailable)
		return
	}
	var req trainRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJobBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid job", http.StatusBadRequest)
		return
	}
	steps, valid := req.steps()
	if !valid || decoder.Decode(&json.RawMessage{}) != io.EOF {
		http.Error(w, "invalid job", http.StatusBadRequest)
		return
	}
	// Forward the validated projection, including canonical JSON keys.
	payload, err := json.Marshal(&req)
	if err != nil {
		http.Error(w, "invalid job", http.StatusBadRequest)
		return
	}
	id, err := randomHex(16)
	if err != nil {
		http.Error(w, "job creation failed", http.StatusInternalServerError)
		return
	}
	token, err := randomHex(32)
	if err != nil {
		http.Error(w, "job creation failed", http.StatusInternalServerError)
		return
	}
	api.mu.Lock()
	if _, collision := api.jobs[id]; collision {
		api.mu.Unlock()
		http.Error(w, "job creation failed", http.StatusInternalServerError)
		return
	}
	api.jobs[id] = &jobRecord{
		view:   progressView{Status: "queued", TotalSteps: steps},
		digest: sha256.Sum256([]byte(token)),
		tier:   req.Tier,
	}
	window := batchWindow
	if req.Tier == "fast" {
		window = max(minFastWindow, 3*api.fastMean)
	}
	deadline := time.Now().Add(window).Unix()
	api.mu.Unlock()
	if err := api.pool.Submit(id, payload, steps); err != nil {
		// Submit may synchronously dispatch events. A rejected handoff never returns credentials.
		api.mu.Lock()
		delete(api.jobs, id)
		api.mu.Unlock()
		http.Error(w, "workers unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, struct {
		ID       string `json:"job_id"`
		Token    string `json:"token"`
		Tier     string `json:"tier"`
		Deadline int64  `json:"deadline"`
	}{id, token, req.Tier, deadline})
}

func (api *API) getJob(w http.ResponseWriter, r *http.Request) {
	tail, matched := strings.CutPrefix(r.URL.Path, "/v1/jobs/")
	id, resource, hasSuffix := strings.Cut(tail, "/")
	if !matched || id == "" || (hasSuffix && resource != "adapter") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 {
		http.NotFound(w, r)
		return
	}
	scheme, token, ok := strings.Cut(auth[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		http.NotFound(w, r)
		return
	}
	digest := sha256.Sum256([]byte(token))
	api.mu.RLock()
	job, exists := api.jobs[id]
	if !exists || subtle.ConstantTimeCompare(job.digest[:], digest[:]) != 1 {
		api.mu.RUnlock()
		http.NotFound(w, r)
		return
	}
	view := job.view
	api.mu.RUnlock()
	if !hasSuffix {
		writeJSON(w, view)
		return
	}
	if view.Status != "done" {
		http.Error(w, "adapter unavailable", http.StatusConflict)
		return
	}
	file, size, err := api.openArchive(id)
	if err != nil {
		http.Error(w, "adapter read failed", http.StatusInternalServerError)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if _, err := io.CopyN(w, file, size); err != nil {
		// Avoid reporting a successful truncated download.
		panic(http.ErrAbortHandler)
	}
}

func (api *API) openArchive(id string) (*os.File, int64, error) {
	// Only server-generated IDs from the registry reach the server-owned directory.
	path := filepath.Join(api.archiveRoot, id, "adapter.tar")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, 0, errors.New("expected a nonempty regular adapter archive")
	}
	file, err := os.Open(path)
	return file, info.Size(), err
}

// Apply consumes ordered events from the worker assigned to id. The pool verifies ownership.
func (api *API) Apply(id, event string, steps int, loss *float64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	job := api.jobs[id]
	if job == nil || job.view.Status == "failed" || job.view.Status == "done" {
		return
	}
	switch event {
	case "started":
		if job.view.Status == "queued" {
			job.started = time.Now()
			job.view.Status = "running"
		}
	case "progress":
		if job.view.Status != "running" || steps <= job.view.DoneSteps || steps > job.view.TotalSteps || loss == nil {
			return
		}
		if math.IsNaN(*loss) || math.IsInf(*loss, 0) {
			return
		}
		recordedLoss := *loss
		job.view.DoneSteps = steps
		job.view.Loss = &recordedLoss
	case "published":
		if job.view.Status != "running" || job.view.DoneSteps != job.view.TotalSteps {
			job.view.Status = "failed"
			return
		}
		// A slow filesystem must not block authorization and polling for other jobs.
		api.mu.Unlock()
		file, _, err := api.openArchive(id)
		if err == nil {
			err = file.Close()
		}
		api.mu.Lock()
		if api.jobs[id] != job || job.view.Status != "running" {
			return
		}
		if err != nil {
			job.view.Status = "failed"
			return
		}
		now := time.Now()
		timestamp := now.Unix()
		job.view.Status = "done"
		job.view.DoneAt = &timestamp
		if job.tier == "fast" {
			elapsed := now.Sub(job.started)
			if api.fastMean == 0 {
				api.fastMean = elapsed
			} else {
				api.fastMean += (elapsed - api.fastMean) / 4
			}
		}
	case "failed":
		job.view.Status = "failed"
	}
}
