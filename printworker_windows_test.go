//go:build windows

package main

import (
	"errors"
	"testing"
	"time"
)

// Prints nothing: a printer that does not exist must be reported as "not sent",
// so the label may be printed the usual way, and the helper must survive it.
func TestWorkerReportsNotSentAndSurvives(t *testing.T) {
	if testing.Short() {
		t.Skip("starts PowerShell")
	}
	var w pdfWorker
	defer w.stop()
	for i := 0; i < 2; i++ {
		start := time.Now()
		if _, err := w.do("print", "No Such Printer (test)", []byte("%PDF-1.4"), true); !errors.Is(err, errNotSent) {
			t.Fatalf("want errNotSent, got %v", err)
		}
		t.Logf("answer %d after %s", i+1, time.Since(start))
		if w.cmd == nil {
			t.Fatal("the helper should still be running")
		}
	}
}
