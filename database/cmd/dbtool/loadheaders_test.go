// Copyright (c) 2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/decred/dcrd/chaincfg/chainhash"
	"github.com/decred/dcrd/database/v3"
	"github.com/decred/slog"
)

type loadHeadersTestDB struct {
	database.DB
	tx database.Tx
}

func (db loadHeadersTestDB) View(fn func(database.Tx) error) error {
	return fn(db.tx)
}

type loadHeadersTestTx struct {
	database.Tx
	metadata    database.Bucket
	fetchErr    error
	singleReads int
	bulkReads   int
}

func (tx *loadHeadersTestTx) Metadata() database.Bucket {
	return tx.metadata
}

func (tx *loadHeadersTestTx) FetchBlockHeader(*chainhash.Hash) ([]byte, error) {
	tx.singleReads++
	return nil, tx.fetchErr
}

func (tx *loadHeadersTestTx) FetchBlockHeaders(hashes []chainhash.Hash) ([][]byte, error) {
	tx.bulkReads++
	return make([][]byte, len(hashes)), tx.fetchErr
}

type databaseBucket = database.Bucket

type loadHeadersTestBucket struct {
	databaseBucket
	iterationErr error
}

func (b loadHeadersTestBucket) Bucket([]byte) database.Bucket {
	return b
}

func (b loadHeadersTestBucket) ForEach(fn func(k, v []byte) error) error {
	if b.iterationErr != nil {
		return b.iterationErr
	}
	hash := chainhash.Hash{1}
	return fn(hash[:], nil)
}

// TestLoadHeaders verifies that loadheaders returns iteration and fetch errors
// and only logs completion when all reads succeed.
func TestLoadHeaders(t *testing.T) {
	prevLog := log
	t.Cleanup(func() { log = prevLog })

	iterationErr := errors.New("block index iteration failed")
	fetchErr := errors.New("header read failed")
	tests := []struct {
		name            string
		bulk            bool
		iterationErr    error
		fetchErr        error
		wantErr         error
		wantSingleReads int
		wantBulkReads   int
	}{
		{name: "single success", wantSingleReads: 1},
		{name: "bulk success", bulk: true, wantBulkReads: 1},
		{
			name:         "count fails",
			iterationErr: iterationErr,
			wantErr:      iterationErr,
		},
		{
			name:            "single read fails",
			fetchErr:        fetchErr,
			wantErr:         fetchErr,
			wantSingleReads: 1,
		},
		{
			name:         "hash collection fails",
			bulk:         true,
			iterationErr: iterationErr,
			wantErr:      iterationErr,
		},
		{
			name:          "bulk read fails",
			bulk:          true,
			fetchErr:      fetchErr,
			wantErr:       fetchErr,
			wantBulkReads: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			log = slog.NewBackend(&logs).Logger("TEST")
			tx := &loadHeadersTestTx{
				metadata: loadHeadersTestBucket{iterationErr: test.iterationErr},
				fetchErr: test.fetchErr,
			}
			cmd := headersCmd{Bulk: test.bulk}
			err := cmd.loadHeaders(loadHeadersTestDB{tx: tx})
			if !errors.Is(err, test.wantErr) {
				t.Errorf("unexpected error: got %v, want %v", err, test.wantErr)
			}
			if tx.singleReads != test.wantSingleReads ||
				tx.bulkReads != test.wantBulkReads {
				t.Errorf("read calls (single, bulk): got (%d, %d), want (%d, %d)",
					tx.singleReads, tx.bulkReads, test.wantSingleReads, test.wantBulkReads)
			}
			if test.wantErr == nil {
				if !strings.Contains(logs.String(), "Loaded 1 headers in ") {
					t.Errorf("missing completion log: %s", logs.String())
				}
			} else if strings.Contains(logs.String(), "Loaded ") {
				t.Errorf("unexpected completion log: %s", logs.String())
			}
		})
	}
}
