package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const validationFixture = `{"job_id":"test","tier":"fast","lora":{"r":4,"alpha":8,"target_modules":["q_proj","v_proj"]},"train":{"seed":0,"lr":0.001,"epochs":2,"batch_size":1,"max_length":128},"examples":[{"instruction":"one","output":"two"},{"instruction":"three","output":"four"}]}`

type validationPool struct {
	submissions int
	onSubmit    func(string) error
}

func (p *validationPool) Ready() bool { return true }

func (p *validationPool) Submit(id string, _ json.RawMessage, _ int) error {
	p.submissions++
	if p.onSubmit != nil {
		return p.onSubmit(id)
	}
	return nil
}

func TestInvalidRequestsDoNotReachWorkers(t *testing.T) {
	for _, tc := range []struct {
		name string
		from string
		to   string
	}{
		{"null", validationFixture, "null"},
		{"trailing document", validationFixture, validationFixture + " {}"},
		{"unknown field", `"tier"`, `"unused":0,"tier"`},
		{"invalid tier", `"fast"`, `"priority"`},
		{"rank low", `"r":4`, `"r":3`},
		{"rank high", `"r":4`, `"r":65`},
		{"zero alpha", `"alpha":8`, `"alpha":0`},
		{"unknown target", `"v_proj"`, `"example"`},
		{"duplicate target", `"v_proj"`, `"q_proj"`},
		{"missing seed", `"seed":0,`, ""},
		{"negative rate", `"lr":0.001`, `"lr":-1`},
		{"zero epochs", `"epochs":2`, `"epochs":0`},
		{"zero batch size", `"batch_size":1`, `"batch_size":0`},
		{"step overflow", `"epochs":2`, `"epochs":9223372036854775807`},
		{"null output", `"two"`, `null`},
		{"null examples", `[{"instruction":"one","output":"two"},{"instruction":"three","output":"four"}]`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(validationFixture, tc.from, tc.to, 1)
			if body == validationFixture {
				t.Fatal("fixture modification did not match")
			}
			pool := &validationPool{}
			api := NewAPI(pool, ".")
			response := httptest.NewRecorder()
			api.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/jobs", strings.NewReader(body)))
			if response.Code != http.StatusBadRequest || pool.submissions != 0 {
				t.Fatalf("invalid request got status %d and %d dispatches", response.Code, pool.submissions)
			}
		})
	}
}

func TestRejectedDispatchIsNotCounted(t *testing.T) {
	pool := &validationPool{}
	api := NewAPI(pool, ".")
	pool.onSubmit = func(id string) error {
		api.Apply(id, "failed", 0, nil)
		return errors.New("worker unavailable during dispatch")
	}
	response := httptest.NewRecorder()
	api.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/jobs", strings.NewReader(validationFixture)))
	if response.Code != http.StatusServiceUnavailable || pool.submissions != 1 {
		t.Fatalf("worker failure got status %d and %d dispatches", response.Code, pool.submissions)
	}
	stats := httptest.NewRecorder()
	api.ServeHTTP(stats, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
	var counts map[string]int
	if err := json.Unmarshal(stats.Body.Bytes(), &counts); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"queued", "running", "done", "failed"} {
		if n, exists := counts[state]; !exists || n != 0 {
			t.Fatalf("rejected dispatch left an incorrect %s count", state)
		}
	}
}
