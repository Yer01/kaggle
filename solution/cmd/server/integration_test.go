//go:build integration

package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkerExitBeforeReadinessStopsService(t *testing.T) {
	python := os.Getenv("MULTILORA_TEST_PYTHON")
	if python == "" {
		t.Fatal("set MULTILORA_TEST_PYTHON to the test interpreter")
	}
	scratch := filepath.Join("..", "..", "..", ".local", "integration")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	// An empty Python source exits cleanly without performing the readiness handshake.
	child, err := os.CreateTemp(scratch, "exit-before-ready-*.py")
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = run(ctx, listener, python, child.Name(), scratch)
	if ctx.Err() != nil || err == nil || !strings.Contains(err.Error(), "before readiness") {
		t.Fatalf("unexpected startup result: %v", err)
	}
}

// Exercise the application's normal listener, both child handshakes, dispatch and shutdown.
func TestLiveHTTPThroughPython(t *testing.T) {
	python := os.Getenv("MULTILORA_TEST_PYTHON")
	if python == "" {
		t.Fatal("set MULTILORA_TEST_PYTHON to the test interpreter")
	}
	repo := filepath.Join("..", "..", "..")
	script := filepath.Join(repo, "tests", "fixtures", "protocol_worker.py")
	root := filepath.Join(repo, ".local", "integration")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	exit := make(chan error, 1)
	go func() { exit <- run(ctx, listener, python, script, root) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-exit:
			if err != nil {
				t.Errorf("server exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("server failed to reap workers on shutdown")
		}
	})
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	for {
		select {
		case err := <-exit:
			exit <- err
			t.Fatal("local server exited before readiness", err)
		default:
		}
		response, err := client.Get(base + "/v1/stats")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if ctx.Err() != nil {
			t.Fatal("workers never reached readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}
	response, err := client.Post(base+"/v1/jobs", "application/json", strings.NewReader(acceptanceJob))
	if err != nil {
		t.Fatal(err)
	}
	var receipt acceptanceReceipt
	err = json.NewDecoder(response.Body).Decode(&receipt)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || err != nil || receipt.ID == "" || receipt.Token == "" {
		t.Fatal("invalid job receipt")
	}
	get := func(suffix string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/jobs/"+receipt.ID+suffix, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+receipt.Token)
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	for {
		resp := get("")
		var state progressView
		err := json.NewDecoder(resp.Body).Decode(&state)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || state.Status == "failed" {
			t.Fatal("job status failed")
		}
		if state.Status == "done" {
			if state.DoneSteps != 2 || state.TotalSteps != 2 || state.DoneAt == nil {
				t.Fatal("incomplete progress at publication")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	resp := get("/adapter")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal("download failed")
	}
	archive := tar.NewReader(resp.Body)
	for _, name := range []string{"adapter_config.json", "adapter_model.safetensors"} {
		header, err := archive.Next()
		if err != nil || header.Name != name || header.Size == 0 || header.Typeflag != tar.TypeReg {
			t.Fatalf("missing archive member %q", name)
		}
	}
	if _, err := archive.Next(); err != io.EOF {
		t.Fatal("unexpected archive contents")
	}
}
