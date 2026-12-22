// Copyright (c) 2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/decred/slog"
)

// TestLogProgress ensures progress announcements honor the configured interval.
func TestLogProgress(t *testing.T) {
	originalCfg, originalLog := cfg, log
	t.Cleanup(func() {
		cfg, log = originalCfg, originalLog
	})

	tests := []struct {
		name     string
		progress int
		elapsed  time.Duration
		wantLog  bool
	}{
		{name: "disabled", progress: 0, elapsed: time.Minute},
		{name: "before interval", progress: 10},
		{name: "after interval", progress: 10, elapsed: time.Minute,
			wantLog: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			cfg = &config{Progress: test.progress}
			log = slog.NewBackend(&output).Logger("TEST")
			bi := blockImporter{
				lastLogTime: time.Now().Add(-test.elapsed),
			}
			bi.logProgress()
			if gotLog := output.Len() != 0; gotLog != test.wantLog {
				t.Fatalf("progress logged: got %v, want %v (output: %q)",
					gotLog, test.wantLog, output.String())
			}
		})
	}
}
