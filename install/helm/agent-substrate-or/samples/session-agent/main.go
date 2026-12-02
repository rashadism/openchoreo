// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// session-agent is a small workload for trying out sessions on Agent Substrate.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	started   = time.Now().UTC()
	stateDir  = envOr("STATE_DIR", "/workspace")
	notesFile = filepath.Join(stateDir, "notes.txt")
	bornFile  = filepath.Join(stateDir, "first-start")
	working   atomic.Int64
)

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	// A suspend follows SIGTERM, and a process that has exited cannot be suspended.
	signal.Ignore(syscall.SIGTERM)

	// Written once by the first start of a revision, then copied into every session.
	if _, err := os.Stat(bornFile); os.IsNotExist(err) {
		_ = os.WriteFile(bornFile, []byte(started.Format(time.RFC3339Nano)), 0o600)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /busy", busy)
	mux.HandleFunc("POST /work", work)
	mux.HandleFunc("GET /{$}", info)
	mux.HandleFunc("GET /notes", readNotes)
	mux.HandleFunc("POST /notes", addNote)
	mux.HandleFunc("POST /fetch", fetch)

	server := &http.Server{Addr: ":80", Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("session-agent listening on %s, state in %s", server.Addr, stateDir)
	log.Fatal(server.ListenAndServe())
}

func info(w http.ResponseWriter, r *http.Request) {
	born, _ := os.ReadFile(bornFile)
	notes, _ := os.ReadFile(notesFile)
	writeJSON(w, map[string]any{
		"processStarted": started.Format(time.RFC3339Nano),
		"firstStart":     string(born),
		"notes":          strings.Count(string(notes), "\n"),
		"session":        r.Header.Get("X-Session-Id"),
		"env":            os.Getenv("GREETING"),
	})
}

func readNotes(w http.ResponseWriter, _ *http.Request) {
	notes, err := os.ReadFile(notesFile)
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(notes)
}

func addNote(w http.ResponseWriter, r *http.Request) {
	note, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f, err := os.OpenFile(notesFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%s\n", strings.TrimSpace(string(note))); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Work is saved before the answer, since a suspend can follow it.
	if err := f.Sync(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// work keeps the busy probe reporting work for the given number of seconds.
func work(w http.ResponseWriter, r *http.Request) {
	seconds, err := strconv.Atoi(r.URL.Query().Get("seconds"))
	if err != nil || seconds < 1 || seconds > 3600 {
		http.Error(w, "seconds must be between 1 and 3600", http.StatusBadRequest)
		return
	}
	working.Add(1)
	go func() {
		time.Sleep(time.Duration(seconds) * time.Second)
		working.Add(-1)
	}()
	w.WriteHeader(http.StatusAccepted)
}

func busy(w http.ResponseWriter, _ *http.Request) {
	if working.Load() > 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type fetchRequest struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// fetch makes one outbound call, so egress rules can be tried from inside a session.
func fetch(w http.ResponseWriter, r *http.Request) {
	var in fetchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil || in.URL == "" {
		http.Error(w, "send JSON with a url", http.StatusBadRequest)
		return
	}
	if in.Method == "" {
		in.Method = http.MethodGet
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, in.Method, in.URL, strings.NewReader(in.Body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for name, value := range in.Headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	writeJSON(w, map[string]any{"status": resp.StatusCode, "body": string(body)})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
