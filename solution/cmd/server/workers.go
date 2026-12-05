package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const (
	workerCount     = 2
	maxFrameBytes   = 32 << 20
	maxEventBytes   = 64 << 10
	maxAssignedJobs = 128
	maxQueuedBytes  = 64 << 20
	dispatchTimeout = 15 * time.Second
	startupTimeout  = 5 * time.Minute
)

type workerEvent struct {
	Type      string   `json:"type"`
	ID        string   `json:"id"`
	DoneSteps int      `json:"done_steps"`
	Loss      *float64 `json:"loss"`
}

type childWorker struct {
	ready       bool
	dead        bool
	jobs        map[string]jobWeight
	queuedBytes int
	inbox       chan []byte
}

type jobWeight struct {
	total     int
	remaining int
}

type processPool struct {
	mu             sync.Mutex
	workers        [workerCount]*childWorker
	root           string
	startupFailure chan error
	apply          func(string, string, int, *float64)
	wg             sync.WaitGroup
}

func (p *processPool) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readyLocked()
}

func (p *processPool) readyLocked() bool {
	for _, w := range p.workers {
		if w == nil || !w.ready || w.dead {
			return false
		}
	}
	return true
}

func (p *processPool) Submit(id string, payload json.RawMessage, steps int) error {
	msg := struct {
		Type       string          `json:"type"`
		ID         string          `json:"id"`
		Payload    json.RawMessage `json:"payload"`
		TotalSteps int             `json:"total_steps"`
	}{"submit", id, payload, steps}
	frame, err := json.Marshal(msg)
	if err != nil || len(frame) > maxFrameBytes {
		return errors.New("job exceeds the worker framing limit")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.readyLocked() {
		return errors.New("workers unavailable")
	}
	var selected *childWorker
	var best float64
	for _, w := range p.workers {
		if len(w.jobs) >= maxAssignedJobs || len(w.inbox) == cap(w.inbox) || w.queuedBytes+len(frame) > maxQueuedBytes {
			continue
		}
		var work float64
		for _, job := range w.jobs {
			work += float64(job.remaining)
		}
		if selected == nil || work < best || (work == best && len(w.jobs) < len(selected.jobs)) {
			selected, best = w, work
		}
	}
	if selected == nil {
		return errors.New("both worker queues are full")
	}
	if err := os.Mkdir(filepath.Join(p.root, id), 0700); err != nil {
		return fmt.Errorf("create private job directory: %w", err)
	}
	selected.jobs[id] = jobWeight{steps, steps}
	selected.queuedBytes += len(frame)
	selected.inbox <- frame
	return nil
}

func readEvent(r io.Reader) (workerEvent, error) {
	var event workerEvent
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return event, err
	}
	if size == 0 || size > maxEventBytes {
		return event, errors.New("invalid worker event size")
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return event, err
	}
	err := json.Unmarshal(body, &event)
	return event, err
}

func (p *processPool) event(w *childWorker, ev workerEvent) bool {
	p.mu.Lock()
	if !w.ready {
		w.ready = ev.Type == "ready" && ev.ID == ""
		p.mu.Unlock()
		return w.ready
	}
	job, owned := w.jobs[ev.ID]
	if !owned {
		p.mu.Unlock()
		return false
	}
	switch ev.Type {
	case "started":
	case "progress":
		if ev.DoneSteps >= 0 && ev.DoneSteps <= job.total {
			job.remaining = min(job.remaining, job.total-ev.DoneSteps)
			w.jobs[ev.ID] = job
		}
	case "failed", "published":
		delete(w.jobs, ev.ID)
	default:
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()
	p.apply(ev.ID, ev.Type, ev.DoneSteps, ev.Loss)
	return true
}

func (p *processPool) lost(w *childWorker) {
	p.mu.Lock()
	w.dead = true
	jobs := w.jobs
	w.jobs = nil
	p.mu.Unlock()
	for id := range jobs {
		p.apply(id, "failed", 0, nil)
	}
	// Release queued payloads even when a child exits before reading them.
	for {
		select {
		case <-w.inbox:
		default:
			return
		}
	}
}

func (p *processPool) start(parent context.Context, python, script string, device int) error {
	ctx, cancel := context.WithCancel(parent)
	cmd := exec.CommandContext(ctx, python, "-B", script)
	cmd.Env = append(os.Environ(), fmt.Sprintf("CUDA_VISIBLE_DEVICES=%d", device), "MULTILORA_ARTIFACT_ROOT="+p.root)
	// Worker diagnostics go to the service log so crashes are visible. The worker never logs tokens or example text.
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		in.Close()
		out.Close()
		return err
	}
	w := &childWorker{jobs: make(map[string]jobWeight), inbox: make(chan []byte, maxAssignedJobs)}
	p.mu.Lock()
	p.workers[device] = w
	p.mu.Unlock()
	p.wg.Add(2)
	go func() {
		defer p.wg.Done()
		defer in.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-w.inbox:
				p.mu.Lock()
				w.queuedBytes -= len(frame)
				p.mu.Unlock()
				timer := time.AfterFunc(dispatchTimeout, cancel)
				err := binary.Write(in, binary.BigEndian, uint32(len(frame)))
				if err == nil {
					_, err = io.Copy(in, bytes.NewReader(frame))
				}
				timer.Stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	go func() {
		defer p.wg.Done()
		timer := time.AfterFunc(startupTimeout, cancel)
		initialized := false
		for {
			ev, err := readEvent(out)
			if err != nil || !p.event(w, ev) {
				break
			}
			if ev.Type == "ready" {
				initialized = true
				timer.Stop()
			}
		}
		timer.Stop()
		if !initialized && parent.Err() == nil {
			select {
			case p.startupFailure <- fmt.Errorf("worker %d exited before readiness", device):
			default:
			}
		}
		cancel()
		p.lost(w)
		_ = cmd.Wait() // Worker exit has already been reflected in its assigned jobs.
	}()
	return nil
}
