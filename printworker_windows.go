//go:build windows

package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// pdfWorker keeps one printpdf_windows.ps1 running (-Worker), so a label does
// not pay for starting PowerShell, reading the printer's settings and drawing
// the page while the packer waits: Prepare does that ahead of time and Print
// only sends it. The worker ends with the agent (its input closes).
type pdfWorker struct {
	mu    sync.Mutex // one order at a time
	cmd   *exec.Cmd
	in    io.WriteCloser
	lines chan string
}

type workerOrder struct {
	Op      string `json:"op"`
	Key     string `json:"key"`
	Pdf     string `json:"pdf"`
	Printer string `json:"printer"`
	Label   int    `json:"label"`
}

type workerAnswer struct {
	OK    bool   `json:"ok"`
	Ready bool   `json:"ready"`
	Sent  bool   `json:"sent"`
	Error string `json:"error"`
}

// errNotSent: the worker failed before anything went to the printer, so the
// label may safely be printed another way.
var errNotSent = errors.New("the label was not sent to the printer")

const (
	workerStartTimeout   = 45 * time.Second
	workerPrepareTimeout = 12 * time.Second // a print may be waiting behind it
	workerPrintTimeout   = 50 * time.Second // under the server's 60 s write timeout
)

func labelKey(printer string, data []byte, label bool) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%t\x00", printer, label)
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (w *pdfWorker) start() error {
	if w.cmd != nil {
		return nil
	}
	dir := filepath.Join(os.TempDir(), "uscf-print-agent")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	script := filepath.Join(dir, "printworker.ps1")
	if err := os.WriteFile(script, printPDFScript, 0o600); err != nil {
		return err
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script, "-Worker")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	lines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if s, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "@@"); ok {
				lines <- s
			}
		}
		close(lines)
		_ = cmd.Wait()
	}()
	w.cmd, w.in, w.lines = cmd, in, lines
	if _, err := w.answer(workerStartTimeout); err != nil {
		return err
	}
	return nil
}

func (w *pdfWorker) stop() {
	if w.cmd != nil {
		_ = w.in.Close()
		_ = w.cmd.Process.Kill()
		w.cmd = nil
		// Let the reader finish: nothing listens to a stopped worker's answers.
		go func(lines chan string) {
			for range lines {
			}
		}(w.lines)
	}
}

// answer reads the worker's next answer; a silent or broken worker is stopped, and the next label starts a new one.
func (w *pdfWorker) answer(timeout time.Duration) (workerAnswer, error) {
	var a workerAnswer
	select {
	case line, ok := <-w.lines:
		if ok {
			if raw, err := base64.StdEncoding.DecodeString(line); err == nil && json.Unmarshal(raw, &a) == nil {
				return a, nil
			}
		}
		w.stop()
		return a, errors.New("the print helper stopped")
	case <-time.After(timeout):
		w.stop()
		return a, errors.New("the print helper took too long")
	}
}

// do makes a label ready ("prepare") or prints it ("print"). An error wrapping
// errNotSent means nothing reached the printer.
func (w *pdfWorker) do(op, printer string, data []byte, label bool) (ready bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.start(); err != nil {
		w.stop()
		return false, fmt.Errorf("%w: %v", errNotSent, err)
	}
	pdf := filepath.Join(os.TempDir(), "uscf-print-agent", fmt.Sprintf("label-%d.pdf", time.Now().UnixNano()))
	if err := os.WriteFile(pdf, data, 0o600); err != nil {
		return false, fmt.Errorf("%w: %v", errNotSent, err)
	}
	defer os.Remove(pdf)
	order := workerOrder{Op: op, Key: labelKey(printer, data, label), Pdf: pdf, Printer: printer}
	timeout := workerPrepareTimeout
	if label {
		order.Label = 1
	}
	if op == "print" {
		timeout = workerPrintTimeout
	}
	raw, _ := json.Marshal(order)
	if _, err := io.WriteString(w.in, base64.StdEncoding.EncodeToString(raw)+"\n"); err != nil {
		w.stop()
		return false, fmt.Errorf("%w: %v", errNotSent, err)
	}
	a, err := w.answer(timeout)
	if err != nil {
		if op == "print" {
			// It may have reached the printer: never print it a second time by itself.
			return false, fmt.Errorf("%v; check whether the label came out of %q before printing it again", err, printer)
		}
		return false, fmt.Errorf("%w: %v", errNotSent, err)
	}
	if !a.OK {
		if !a.Sent {
			return false, fmt.Errorf("%w: %s", errNotSent, a.Error)
		}
		return false, fmt.Errorf("could not print the PDF label: %s", a.Error)
	}
	return a.Ready, nil
}
