// Copyright (c) 2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package arith

import (
	"fmt"
	"math/big"
	"math/rand"
	"testing"
	"time"
)

// bigTwoTo62 is the value 2^62 as a stdlib [big.Int].
var bigTwoTo62 = new(big.Int).Lsh(big.NewInt(1), 62)

// abs returns the absolute value of the given 64-bit signed integer as an
// unsigned 64-bit integer.
func abs(x int64) uint64 {
	t := x >> 63
	return uint64((x ^ t) - t)
}

// checkDivstep62Invariants returns an error if any of the invariants of a
// transition matrix after 62 divsteps are violated.
func checkDivstep62Invariants(matrix *divstepMatrix64) error {
	// The absolute value of all coefficients must be ≤ 2^62.
	const shift = 62
	const maxAbsCoeff = uint64(1 << shift)
	if abs(matrix.u) > maxAbsCoeff {
		return fmt.Errorf("abs(matrix coeff u = %d) > 2^%d", matrix.u, shift)
	}
	if abs(matrix.v) > maxAbsCoeff {
		return fmt.Errorf("abs(matrix coeff v = %d) > 2^%d", matrix.v, shift)
	}
	if abs(matrix.q) > maxAbsCoeff {
		return fmt.Errorf("abs(matrix coeff q = %d) > 2^%d", matrix.q, shift)
	}
	if abs(matrix.r) > maxAbsCoeff {
		return fmt.Errorf("abs(matrix coeff r = %d) > 2^%d", matrix.r, shift)
	}

	// The determinant of the transition matrix must be 2^62.  For the
	// implemented coefficient representation, each divstep transforms the
	// matrix by left multiplying with a matrix of determinant 2:
	//
	//	g even:       [[2, 0], [ 0, 1]]
	//	g odd, δ > 0: [[0, 2], [-1, 1]]
	//	g odd, δ ≤ 0: [[2, 0], [ 1, 1]]
	//
	// Therefore, by det(AB) = det(A)det(B), the determinant after 62 divsteps
	// is 2^62.
	bigUR := new(big.Int).Mul(big.NewInt(matrix.u), big.NewInt(matrix.r))
	bigVQ := new(big.Int).Mul(big.NewInt(matrix.v), big.NewInt(matrix.q))
	det := new(big.Int).Sub(bigUR, bigVQ)
	if det.Cmp(bigTwoTo62) != 0 {
		return fmt.Errorf("det(M) != 2^62 -- got: %d", det)
	}
	return nil
}

// divstepBatch62Ref returns the expected delta value and transition matrix
// after 62 divsteps using a straightforward variable-time reference
// implementation with signed integers.
func divstepBatch62Ref(delta, f, g int64) (int64, divstepMatrix64) {
	var u, v, q, r int64 = 1, 0, 0, 1
	for step := 0; step < 62; step++ {
		if g&1 == 0 {
			delta, g, u, v = 1+delta, g/2, 2*u, 2*v
			continue
		}

		if delta > 0 {
			delta, f, g, u, v, q, r = 1-delta, g, (g-f)/2, 2*q, 2*r, q-u, r-v
			continue
		}
		delta, g, u, v, q, r = 1+delta, (g+f)/2, 2*u, 2*v, q+u, r+v
	}

	return delta, divstepMatrix64{u, v, q, r}
}

// TestDivstepBatch62 ensures [divstepBatch62NonConst] computes the expected
// delta and transition matrix for 62 divsteps for edge conditions by comparing
// with a straightforward reference implementation and also ensures the required
// invariants hold.
func TestDivstepBatch62(t *testing.T) {
	tests := []struct {
		name        string
		delta, f, g int64
	}{
		{"delta = 0", 0, 1, 0},
		{"positive delta", 1, 5, 0},
		{"negative delta", -1, 1, 0},
		{"f = 1", 1, 1, 0},
		{"f = -1", 1, -1, 0},
		{"f = max positive odd", 1, (1 << 62) - 1, 0},
		{"f = max negative odd", 1, -((1 << 62) - 1), 0},
		{"g = 0", 1, 3, 0},
		{"g = 1", 1, 1, 1},
		{"g = -1", 1, 1, -1},
		{"g = max positive", 1, 1, 1 << 62},
		{"g = max negative", 1, 1, -(1 << 62)},
		{"f,g near max positive", 1, (1 << 62) - 1, (1 << 62) - 1},
		{"f near max positive, g max negative", 1, (1 << 62) - 1, -(1 << 62)},
		{"f near max negative, g max positive", 1, -((1 << 62) - 1), 1 << 62},
		{"f,g near max negative", 1, -((1 << 62) - 1), -(1 << 62)},
	}

	for _, test := range tests {
		// Ensure the implementation produces the same delta and transition
		// matrices as a reference implementation.
		delta, matrix := divstepBatch62NonConst(test.delta, uint64(test.f),
			uint64(test.g))
		wantDelta, wantMatrix := divstepBatch62Ref(test.delta, test.f, test.g)
		if delta != wantDelta || matrix != wantMatrix {
			t.Fatalf("mismatch for delta=%d, f=%d, g=%d\n got: delta %d, "+
				"matrix %d\nwant: delta %d, matrix %d", test.delta, test.f,
				test.g, delta, matrix, wantDelta, wantMatrix)
		}

		// Ensure transition matrix invariants are not violated.
		if err := checkDivstep62Invariants(&matrix); err != nil {
			t.Fatalf("transition matrix invariants violated: %v", err)
		}
	}
}

// TestDivstepBatch62Random ensures [divstepBatch62NonConst] computes the
// expected delta and transition matrix for 62 divsteps with random values by
// comparing with a straightforward reference implementation and also ensures
// the required invariants hold.
func TestDivstepBatch62Random(t *testing.T) {
	// Use a unique random seed each test instance and log it if the tests fail.
	seed := time.Now().UnixNano()
	rng := rand.New(rand.NewSource(seed))
	defer func(t *testing.T, seed int64) {
		if t.Failed() {
			t.Logf("random seed: %d", seed)
		}
	}(t, seed)

	for i := 0; i < 1e5; i++ {
		// Choose a random delta from a deliberately conservative range that
		// exercises both signs and zero.
		randDelta := int64(int16(rng.Uint32()))

		// Choose a random f and g such that f is odd and in (-2^62, 2^62) and
		// g is in [-2^62, 2^62].
		f := rng.Int63n(1<<62) | 1
		if rng.Intn(2) == 1 {
			f = -f
		}
		g := rng.Int63n(1<<62 + 1)
		if rng.Intn(2) == 1 {
			g = -g
		}

		// Ensure the implementation produces the same delta and transition
		// matrices as a reference implementation.
		delta, matrix := divstepBatch62NonConst(randDelta, uint64(f), uint64(g))
		wantDelta, wantMatrix := divstepBatch62Ref(randDelta, f, g)
		if delta != wantDelta || matrix != wantMatrix {
			t.Fatalf("mismatch for delta=%d, f=%d, g=%d\n got: delta %d, "+
				"matrix %d\nwant: delta %d, matrix %d", randDelta, f, g, delta,
				matrix, wantDelta, wantMatrix)
		}

		// Ensure transition matrix invariants are not violated.
		if err := checkDivstep62Invariants(&matrix); err != nil {
			t.Fatalf("transition matrix invariants violated: %v", err)
		}
	}
}
