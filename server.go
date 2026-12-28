package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Server is the local HTTP API the station page calls on 127.0.0.1:
//
//	GET  /v1/status  -> version, paired, printers           (no auth)
//	POST /v1/pair    -> { code } -> { token }               (single-use code from the tray)
//	POST /v1/prepare -> same body as print: gets the label ready, prints nothing
//	POST /v1/print   -> { printer, format, data(base64) }   (Authorization: Bearer <token>)
//
// Only the configured portal origins pass CORS, so another website open in the
// same browser cannot reach the agent.
type Server struct {
	cfg     *Config
	pairing *Pairing
	spooler Spooler
	version string
	// onPaired lets the tray refresh its menu after a successful pairing.
	onPaired func()
	// scanners lists plugged-in barcode scanners; nil means use the OS lister.
	scanners func() ([]Scanner, error)
}

const maxLabelBytes = 8 << 20 // a 4x6 PDF is well under 1 MB; ZPL a few KB

func (s *Server) Handler() http.Handler {
	if s.scanners == nil {
		s.scanners = cachedScanners(listScanners)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", s.handleStatus)
	mux.HandleFunc("/v1/pair", s.handlePair)
	mux.HandleFunc("/v1/print", s.handlePrint)
	mux.HandleFunc("/v1/prepare", s.handlePrepare)
	mux.HandleFunc("/v1/quit", s.handleQuit)
	return s.cors(mux)
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !s.cfg.AllowsOrigin(origin) {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "600")
			// Chrome's Private Network Access check for https pages calling localhost.
			w.Header().Set("Access-Control-Allow-Private-Network", "true")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusResponse struct {
	Version  string    `json:"version"`
	Paired   bool      `json:"paired"`
	Printers []Printer `json:"printers"`
	Scanners []Scanner `json:"scanners"`
	// AutoUpdate is true where the agent installs new releases by itself (Windows).
	AutoUpdate bool   `json:"auto_update"`
	Error      string `json:"error,omitempty"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp := statusResponse{Version: s.version, Paired: s.cfg.Token != "", AutoUpdate: autoUpdateSupported}
	printers, err := s.spooler.ListPrinters()
	if err != nil {
		resp.Error = "could not list printers: " + err.Error()
	}
	if printers == nil {
		printers = []Printer{}
	}
	resp.Printers = printers
	// Scanner detection is best effort: a failure here must not hide the printers.
	scanners, err := s.scanners()
	if err != nil {
		log.Printf("list scanners: %v", err)
	}
	if scanners == nil {
		scanners = []Scanner{}
	}
	resp.Scanners = scanners
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "send the 6-digit code"})
		return
	}
	token, ok := s.pairing.Redeem(strings.TrimSpace(body.Code))
	if !ok {
		// A wrong guess costs a second, so a stray script cannot run through the codes.
		time.Sleep(time.Second)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "that code is wrong or has expired; get a new one from the printer icon"})
		return
	}
	s.cfg.Token = token
	if err := s.cfg.Save(); err != nil {
		log.Printf("save config: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "could not save the pairing on this computer"})
		return
	}
	if s.onPaired != nil {
		s.onPaired()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": token})
}

func (s *Server) authorized(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return false
	}
	return tokenMatches(s.cfg.Token, strings.TrimSpace(strings.TrimPrefix(h, "Bearer ")))
}

// readJob checks a print or prepare request; false when it has already answered.
func (s *Server) readJob(w http.ResponseWriter, r *http.Request) (job PrintJob, ok bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return job, false
	}
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "this computer is not paired with the station; pair it from the printer icon"})
		return job, false
	}
	var body struct {
		Printer string `json:"printer"`
		Format  string `json:"format"`
		Data    string `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLabelBytes*4/3+4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad print request"})
		return job, false
	}
	body.Format = strings.ToUpper(strings.TrimSpace(body.Format))
	if !validFormat(body.Format) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": errBadFormat.Error()})
		return job, false
	}
	if strings.TrimSpace(body.Printer) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "choose a printer first"})
		return job, false
	}
	data, err := base64.StdEncoding.DecodeString(body.Data)
	if err != nil || len(data) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "the label data is empty or not base64"})
		return job, false
	}
	if len(data) > maxLabelBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "the label is too large to print"})
		return job, false
	}
	return PrintJob{Printer: body.Printer, Format: body.Format, Data: data}, true
}

// handlePrepare gets a label ready while the packer is still busy with the
// box. Nothing is printed, and a failure costs nothing: printing still works.
func (s *Server) handlePrepare(w http.ResponseWriter, r *http.Request) {
	job, ok := s.readJob(w, r)
	if !ok {
		return
	}
	p, can := s.spooler.(Preparer)
	if !can {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "prepared": false})
		return
	}
	prepared, err := p.Prepare(job)
	if err != nil {
		log.Printf("prepare label: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "prepared": prepared})
}

func (s *Server) handlePrint(w http.ResponseWriter, r *http.Request) {
	job, ok := s.readJob(w, r)
	if !ok {
		return
	}
	started := time.Now()
	jobID, err := s.spooler.Print(job)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errNoPrinter) || errors.Is(err, errBadFormat) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	log.Printf("printed %s label (%d bytes) on %q in %.1fs, job %s", job.Format, len(job.Data), job.Printer, time.Since(started).Seconds(), jobID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": jobID})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

// handleQuit stops the agent: a newer copy installing itself asks the old one
// to leave so the exe can be replaced. Needs the pairing token, like printing.
func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	go func() { time.Sleep(200 * time.Millisecond); os.Exit(0) }()
}

func (s *Server) addr() string { return fmt.Sprintf("127.0.0.1:%d", s.cfg.Port) }

// cachedScanners asks the OS at most every few seconds: the station polls
// status often and the USB listing can be slow. Only the first call waits for
// the OS; after that a stale list is returned at once and refreshed in the
// background, because the station gives /v1/status 1.5 s before it decides
// the agent is not running.
func cachedScanners(list func() ([]Scanner, error)) func() ([]Scanner, error) {
	var (
		mu         sync.Mutex
		last       time.Time
		value      []Scanner
		err        error
		refreshing bool
	)
	return func() ([]Scanner, error) {
		mu.Lock()
		defer mu.Unlock()
		if last.IsZero() {
			value, err = list()
			last = time.Now()
			return value, err
		}
		if time.Since(last) >= 5*time.Second && !refreshing {
			refreshing = true
			go func() {
				v, e := list()
				mu.Lock()
				value, err, last, refreshing = v, e, time.Now(), false
				mu.Unlock()
			}()
		}
		return value, err
	}
}
