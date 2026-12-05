// Copyright (c) 2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadConfigNegativeProgress ensures negative intervals are rejected.
func TestLoadConfigNegativeProgress(t *testing.T) {
	inFile := filepath.Join(t.TempDir(), "bootstrap.dat")
	if err := os.WriteFile(inFile, nil, 0600); err != nil {
		t.Fatal(err)
	}

	originalArgs := os.Args
	t.Cleanup(func() { os.Args = originalArgs })
	os.Args = []string{"addblock", "--infile", inFile, "--progress=-1"}

	_, _, err := loadConfig()
	const want = "the progress interval must not be negative"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("loadConfig: got error %v, want %q", err, want)
	}
}
