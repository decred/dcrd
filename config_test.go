// Copyright (c) 2018-2024 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/decred/slog"
)

func TestMain(m *testing.M) {
	flag.Parse()

	// Trim -test.* flags from the command line arguments list to allow
	// go-flags tests to succeed.
	os.Args = append([]string{os.Args[0]}, flag.Args()...)

	os.Exit(m.Run())
}

// In order to test command line arguments and environment variables, append
// the flags to the os.Args variable like so:
//   os.Args = append(os.Args, "--altdnsnames=\"hostname1,hostname2\"")
//
// For environment variables, use the following to set the variable before the
// func that loads the configuration is called:
//   os.Setenv("DCRD_ALT_DNSNAMES", "hostname1,hostname2")
//
// These args and env variables will then get parsed during configuration load.

// TestLoadConfig ensures that basic configuration loading succeeds.
func TestLoadConfig(t *testing.T) {
	appName := filepath.Base(os.Args[0])
	appName = strings.TrimSuffix(appName, filepath.Ext(appName))
	_, _, err := loadConfig(appName)
	if err != nil {
		t.Fatalf("Failed to load dcrd config: %s", err)
	}
}

// TestParseAndSetDebugLevels ensures invalid debug level specifications leave
// the logging levels unchanged, extra equals signs are rejected, and deprecated
// subsystem IDs are returned for valid specifications.
func TestParseAndSetDebugLevels(t *testing.T) {
	oldLevel := rpcsLog.Level()
	defer rpcsLog.SetLevel(oldLevel)

	tests := []struct {
		name      string   // test description
		input     string   // debug level specification
		wantIDs   []string // expected deprecated IDs
		wantLevel string   // expected RPCS log level
		valid     bool     // expected validity
	}{{
		name:      "invalid subsystem after valid pair",
		input:     "RPCS=debug,INVALID=trace",
		wantLevel: "warn",
	}, {
		name:      "additional equals sign",
		input:     "RPCS=debug=trace",
		wantLevel: "warn",
	}, {
		name:      "trailing comma",
		input:     "RPCS=debug,",
		wantLevel: "warn",
	}, {
		name:      "trailing equals sign",
		input:     "RPCS=debug=",
		wantLevel: "warn",
	}, {
		name:      "deprecated subsystem before invalid subsystem",
		input:     "RPCS=debug,ADXR=trace,INVALID=debug",
		wantLevel: "warn",
	}, {
		name:      "deprecated subsystem after invalid subsystem",
		input:     "RPCS=debug,INVALID=debug,ADXR=trace",
		wantLevel: "warn",
	}, {
		name:      "deprecated subsystem with invalid log level",
		input:     "RPCS=debug,ADXR=invalid",
		wantLevel: "warn",
	}, {
		name:      "deprecated subsystem before valid subsystem",
		input:     "ADXR=trace,RPCS=debug",
		wantIDs:   []string{"ADXR"},
		wantLevel: "debug",
		valid:     true,
	}, {
		name:      "deprecated subsystem after valid subsystem",
		input:     "RPCS=debug,ADXR=trace",
		wantIDs:   []string{"ADXR"},
		wantLevel: "debug",
		valid:     true,
	}, {
		name:      "duplicate deprecated subsystem only reported once",
		input:     "RPCS=debug,ADXR=debug,ADXR=trace",
		wantIDs:   []string{"ADXR"},
		wantLevel: "debug",
		valid:     true,
	}}

	for _, test := range tests {
		// Force the RPCS level to warn to start with and determine the expected
		// level after the parse from the test data.
		setLogLevel("RPCS", "warn")
		wantLevel, ok := slog.LevelFromString(test.wantLevel)
		if !ok {
			t.Fatalf("%q: invalid log level in test data", test.wantLevel)
		}

		// Parse and set the log levels according to the test data.
		deprecatedIDs, err := parseAndSetDebugLevels(test.input)
		if err != nil && test.valid {
			t.Errorf("%q: unexpected err: %v", test.name, err)
			continue
		} else if err == nil && !test.valid {
			t.Errorf("%q: unexpectedly succeeded", test.name)
			continue
		}

		// Ensure the expected deprecated subsystem IDs are returned.
		if !slices.Equal(deprecatedIDs, test.wantIDs) {
			t.Errorf("%q: unexpected deprecated IDs -- got %v, want %v",
				test.name, deprecatedIDs, test.wantIDs)
			continue
		}

		// Ensure the RPCS log level is set to the expected one.
		if gotLevel := rpcsLog.Level(); gotLevel != wantLevel {
			t.Errorf("%q: RPCS log level changed to %v, want %v", test.name,
				gotLevel, wantLevel)
			continue
		}
	}
}

// TestDefaultAltDNSNames ensures that there are no additional hostnames added
// by default during the configuration load phase.
func TestDefaultAltDNSNames(t *testing.T) {
	appName := filepath.Base(os.Args[0])
	appName = strings.TrimSuffix(appName, filepath.Ext(appName))
	cfg, _, err := loadConfig(appName)
	if err != nil {
		t.Fatalf("Failed to load dcrd config: %s", err)
	}
	if len(cfg.AltDNSNames) != 0 {
		t.Fatalf("Invalid default value for altdnsnames: %s", cfg.AltDNSNames)
	}
}

// TestAltDNSNamesWithEnv ensures the DCRD_ALT_DNSNAMES environment variable is
// parsed into a slice of additional hostnames as intended.
func TestAltDNSNamesWithEnv(t *testing.T) {
	appName := filepath.Base(os.Args[0])
	appName = strings.TrimSuffix(appName, filepath.Ext(appName))
	t.Setenv("DCRD_ALT_DNSNAMES", "hostname1,hostname2")
	cfg, _, err := loadConfig(appName)
	if err != nil {
		t.Fatalf("Failed to load dcrd config: %s", err)
	}
	hostnames := strings.Join(cfg.AltDNSNames, ",")
	if hostnames != "hostname1,hostname2" {
		t.Fatalf("altDNSNames should be %s but was %s", "hostname1,hostname2",
			hostnames)
	}
}

// TestAltDNSNamesWithArg ensures the altdnsnames configuration option parses
// additional hostnames into a slice of hostnames as intended.
func TestAltDNSNamesWithArg(t *testing.T) {
	appName := filepath.Base(os.Args[0])
	appName = strings.TrimSuffix(appName, filepath.Ext(appName))
	old := os.Args
	os.Args = append(os.Args, "--altdnsnames=\"hostname1,hostname2\"")
	cfg, _, err := loadConfig(appName)
	if err != nil {
		t.Fatalf("Failed to load dcrd config: %s", err)
	}
	hostnames := strings.Join(cfg.AltDNSNames, ",")
	if hostnames != "hostname1,hostname2" {
		t.Fatalf("altDNSNames should be %s but was %s", "hostname1,hostname2",
			hostnames)
	}
	os.Args = old
}
