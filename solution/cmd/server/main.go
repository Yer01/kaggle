package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func run(ctx context.Context, listener net.Listener, python, script, root string) error {
	defer listener.Close()
	if script == "" || root == "" {
		return errors.New("supply -worker-script and -artifact-root")
	}
	info, err := os.Stat(script)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("worker script must be an existing regular file")
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return fmt.Errorf("prepare artifact directory: %w", err)
	}
	workers, stopWorkers := context.WithCancel(ctx)
	pool := &processPool{root: root, startupFailure: make(chan error, 1)}
	api := NewAPI(pool, root)
	pool.apply = api.Apply
	defer func() {
		stopWorkers()
		pool.wg.Wait()
	}()
	for device := range pool.workers {
		if err := pool.start(workers, python, script, device); err != nil {
			return fmt.Errorf("start worker %d: %w", device, err)
		}
	}
	server := &http.Server{
		Handler: api, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 2 * time.Minute, IdleTimeout: time.Minute,
	}
	defer server.Close()
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-pool.startupFailure:
		return err
	case err := <-served:
		return err
	}
}

func main() {
	python := flag.String("python", "python", "Python interpreter for workers")
	script := flag.String("worker-script", "", "Python worker entry point")
	root := flag.String("artifact-root", "", "private directory for job archives")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", "127.0.0.1:8000")
	if err != nil {
		log.Fatal("bind API: ", err)
	}
	if err := run(ctx, listener, *python, *script, *root); err != nil {
		log.Fatal(err)
	}
}
