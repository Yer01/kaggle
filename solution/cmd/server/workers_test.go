package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSubmitBalancesOutstandingSteps(t *testing.T) {
	scratch := filepath.Join("..", "..", "..", ".local", "pool-tests")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(scratch, "assignment-")
	if err != nil {
		t.Fatal(err)
	}
	p := &processPool{root: root, apply: func(string, string, int, *float64) {}}
	for device := range p.workers {
		p.workers[device] = &childWorker{ready: true, jobs: make(map[string]jobWeight), inbox: make(chan []byte, maxAssignedJobs)}
	}
	// The first job has more remaining steps until it reports progress.
	for _, job := range []struct {
		id     string
		steps  int
		device int
	}{
		{"first", 11, 0}, {"second", 6, 1}, {"third", 1, 0},
	} {
		if err := p.Submit(job.id, json.RawMessage(`{}`), job.steps); err != nil {
			t.Fatal(err)
		}
		select {
		case body := <-p.workers[job.device].inbox:
			var message struct {
				ID         string
				Type       string
				TotalSteps int `json:"total_steps"`
			}
			if json.Unmarshal(body, &message) != nil || message.ID != job.id || message.Type != "submit" || message.TotalSteps != job.steps {
				t.Fatal("incorrect assignment payload")
			}
		default:
			t.Fatal("expected one assignment to the least-loaded worker")
		}
		if job.id == "second" {
			loss := 0.5
			p.event(p.workers[0], workerEvent{Type: "progress", ID: "first", DoneSteps: 10, Loss: &loss})
		}
	}
	for _, w := range p.workers {
		if len(w.inbox) != 0 {
			t.Fatal("unexpected extra dispatch")
		}
	}
}

func TestReadEventRejectsInvalidFrames(t *testing.T) {
	for _, frame := range [][]byte{
		{0, 0}, {0, 0, 0, 0}, {0, 1, 0, 1}, {0, 0, 0, 8, '{'}, {0, 0, 0, 1, '!'},
	} {
		if _, err := readEvent(bytes.NewReader(frame)); err == nil {
			t.Fatal("invalid event frame accepted")
		}
	}
	body := []byte(`{"type":"ready"}`)
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	ev, err := readEvent(bytes.NewReader(append(frame, body...)))
	if err != nil || ev.Type != "ready" {
		t.Fatal("valid readiness event rejected")
	}
}

func TestWorkerFailureIsIsolated(t *testing.T) {
	failed := make(map[string]int)
	p := &processPool{apply: func(id, event string, _ int, _ *float64) {
		if event != "failed" {
			t.Fatalf("unexpected transition %q", event)
		}
		failed[id]++
	}}
	first := &childWorker{ready: true, jobs: map[string]jobWeight{"first": {2, 1}}}
	second := &childWorker{ready: true, jobs: map[string]jobWeight{"second": {2, 2}}}
	p.workers = [workerCount]*childWorker{first, second}
	if !p.Ready() || p.event(first, workerEvent{Type: "published", ID: "second"}) {
		t.Fatal("unexpected readiness or cross-worker event accepted")
	}
	p.lost(first)
	if p.Ready() || failed["first"] != 1 || failed["second"] != 0 || len(second.jobs) != 1 {
		t.Fatal("worker loss violated readiness or job isolation")
	}
}

func TestPublicationDoesNotBlockOtherWorker(t *testing.T) {
	entered := make(chan struct{})
	resume := make(chan struct{})
	defer close(resume)
	p := &processPool{apply: func(id, _ string, _ int, _ *float64) {
		if id == "first" {
			close(entered)
			<-resume
		}
	}}
	first := &childWorker{ready: true, jobs: map[string]jobWeight{"first": {1, 0}}}
	second := &childWorker{ready: true, jobs: map[string]jobWeight{"second": {2, 2}}}
	p.workers = [workerCount]*childWorker{first, second}
	go p.event(first, workerEvent{Type: "published", ID: "first"})
	<-entered
	done := make(chan bool, 1)
	go func() { done <- p.Ready() && p.event(second, workerEvent{Type: "started", ID: "second"}) }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("second worker unavailable")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("archive publication blocked the other worker")
	}
}
