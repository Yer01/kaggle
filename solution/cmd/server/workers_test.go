package main

import (
	"bytes"
	"encoding/binary"
	"testing"
)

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
