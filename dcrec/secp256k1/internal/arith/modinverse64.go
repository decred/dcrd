// Copyright (c) 2026 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package arith

import (
	"math/bits"
)

// References:
//   [SAFEGCD]: Fast constant-time gcd computation and modular inversion
//     https://gcd.cr.yp.to/safegcd-20190413.pdf
//

// low62Mask masks the low 62 bits of a value.
const low62Mask = ((1 << 62) - 1)

// Signed62 is a base-2^62, 5-limb representation of an integer.  Limbs 0
// through 3 are always maintained in the range [0, 2^62).  The final limb is
// a signed int64 that carries both the sign of the overall value as well as any
// contribution beyond the low 248 bits.
//
// It provides sufficient headroom for 256-bit values along with additional
// slack for intermediate values the can temporarily exceed the modulus during
// modular inverse computation.
type Signed62 [5]int64

// accumulator128 provides a 128-bit accumulator for use in intermediate
// calculations that require more than 64 bits.
type accumulator128 struct {
	hi, lo uint64
}

// AddMixedProduct adds the product of the passed parameters to the accumulator
// in constant time.  The second parameter must be non-negative.
//
// It is up to the caller to ensure the second parameter is non-negative and
// the result does not overflow the accumulator.
//
// See [accumulator128.AddSignedProduct] for a variant that treats both
// parameters as signed.
func (a *accumulator128) AddMixedProduct(signedX, nonNegY int64) {
	// [bits.Mul64] treats both operands as unsigned.  Nevertheless, the low 64
	// bits are identical to those of the signed product, so only the high half
	// needs correction.
	//
	// The invariant for the signed high half (high_s) of a product in terms of
	// the high unsigned half (high_u) is:
	//
	//   high_s = high_u - [x < 0]y - [y < 0]x (mod 2^64)
	//
	// See the description in [accumulator128.AddSignedProduct] for details.
	//
	// Since y is guaranteed to be non-negative, the identity reduces to:
	//
	//   high_s = high_u - [x < 0]y (mod 2^64)
	//
	// Thus, subtracting y from the high half of the unsigned product when x < 0
	// produces the correct signed product.
	//
	// Finally, the carry on the final add is discarded per the required
	// precondition that the caller must ensure there is no overflow.
	var carry uint64
	hi, lo := bits.Mul64(uint64(signedX), uint64(nonNegY))
	hi -= uint64(signedX>>63) & uint64(nonNegY)
	a.lo, carry = bits.Add64(a.lo, lo, 0)
	a.hi, _ = bits.Add64(a.hi, hi, carry)
}

// AddSignedProduct adds the product of the passed parameters to the accumulator
// in constant time.
//
// It is up to the caller to ensure the result does not overflow the
// accumulator.
//
// See [accumulator128.AddMixedProduct] for a faster variant when one of the
// parameters is guaranteed to be non-negative.
func (a *accumulator128) AddSignedProduct(x, y int64) {
	// [bits.Mul64] treats both operands as unsigned.  Nevertheless, the low 64
	// bits are identical to those of the signed product, so only the high half
	// needs correction.
	//
	// Concretely, the invariant for the signed high half (high_s) of a product
	// in terms of the high unsigned half (high_u) is:
	//
	//   high_s = high_u - [x < 0]y - [y < 0]x (mod 2^64)
	//
	// The notation [P] means 1 if P is true and 0 otherwise.
	//
	// To see why the identity holds, let sx = [x < 0] and sy = [y < 0].
	//
	// Then:
	//
	//   uint64(x) = x + sx*2^64
	//   uint64(y) = y + sy*2^64
	//
	// Therefore:
	//
	//   uint64(x)*uint64(y) = xy + sx*y*2^64 + sy*x*2^64 + sx*sy*2^128
	//
	// Since the accumulator is modulo 2^128, the last term vanishes leaving:
	//
	//   uint64(x)*uint64(y) ≡ xy + (sx*y + sy*x)*2^64 (mod 2^128)
	//
	// Then, dividing by 2^64 shows the unsigned high half differs from the
	// signed high half by sx*y + sy*x (mod 2^64).
	//
	// Thus, subtracting y from the high half of the unsigned product when x < 0
	// and, likewise, subtracting x when y < 0 produces the correct signed
	// product.
	//
	// Finally, the carry on the final add is discarded per the required
	// precondition that the caller must ensure there is no overflow.
	var carry uint64
	hi, lo := bits.Mul64(uint64(x), uint64(y))
	hi -= uint64(x>>63) & uint64(y)
	hi -= uint64(y>>63) & uint64(x)
	a.lo, carry = bits.Add64(a.lo, lo, 0)
	a.hi, _ = bits.Add64(a.hi, hi, carry)
}

// Rsh62 performs an arithmetic right shift of the signed 128-bit accumulator by
// 62 bits.
func (a *accumulator128) Rsh62() {
	a.lo = a.lo>>62 | a.hi<<2
	a.hi = uint64(int64(a.hi) >> 62)
}

// Low62 returns the low 62 bits of the accumulator as a non-negative int64.
func (a *accumulator128) Low62() int64 {
	return int64(a.lo & low62Mask)
}

// Int64 returns the low 64 bits of the accumulator as an int64.
func (a *accumulator128) Int64() int64 {
	return int64(a.lo)
}

// negInverseMod16 maps odd values in the range [1,15] to the canonical
// representative of the negation of their modular multiplicative inverse
// (mod 16).
//
// Since n is odd, (n - 1) / 2 maps the possible values {1,3,5,7,9,11,13,15} to
// the contiguous index range [0,7].
//
// That is, the table maps:
//
//	(n - 1) / 2 ⟼ -(n^-1) (mod 16)
//
// Concretely:
//
// n=1:  0 ⟼ 15  (1*15 = 15 ≡ -1 (mod 16))
// n=3:  1 ⟼ 5   (3*5 = 15 ≡ -1 (mod 16))
// n=5:  2 ⟼ 3   (5*3 = 15 ≡ -1 (mod 16))
// n=7:  3 ⟼ 9   (7*9 = 63 ≡ -1 (mod 16))
// n=9:  4 ⟼ 7   (9*7 = 63 ≡ -1 (mod 16))
// n=11: 5 ⟼ 13  (11*13 = 143 ≡ -1 (mod 16))
// n=13: 6 ⟼ 11  (13*11 = 143 ≡ -1 (mod 16))
// n=15: 7 ⟼ 1   (15*1 = 15 ≡ -1 (mod 16))
var negInverseMod16 = [8]int64{15, 5, 3, 9, 7, 13, 11, 1}

// divstepMatrix64 is the accumulated transition matrix after a batch of
// divsteps.  It is applied to the running remainders (f and g) and the running
// modular inverse coefficients (d and e) as described in the [SAFEGCD] paper.
//
// It is represented as a 2x2 matrix of integer coefficients named u, v, q, and
// r to match the [SAFEGCD] paper (Theorem 11.2):
//
//	[u v]
//	[q r]
//
// All of the matrix coefficients are scaled by 2^62, so applying the matrix
// requires dividing the resulting products by 2^62:
//
//	(2^-62) * [u v]
//	          [q r]
//
// Thus, applying the transition matrix to the remainders is conceptually:
//
//	(2^-62) * [u v][f] = [(uf + vg)/2^62]
//	          [q r][g]   [(qf + rg)/2^62]
//
// Likewise, applying it to the modular inverse coefficients is conceptually:
//
//	(2^-62) * [u v][d] = [(ud + ve)/2^62]
//	          [q r][e]   [(qd + re)/2^62]
//
// See [transitionRemainders] for more details.
type divstepMatrix64 struct {
	u, v int64
	q, r int64
}

// divstepBatch62NonConst returns the delta value and transition matrix for a
// batch of 62 divsteps as described by the [SAFEGCD] paper in *non-constant*
// time.
//
// A single divstep is defined as the following piecewise function:
//
//	                   { (1 + δ, f, g/2,          g ≡ 0 (mod 2)
//	divstep(δ, f, g) = { (1 − δ, g, (g − f)/2),   g ≡ 1 (mod 2), δ > 0
//	                   { (1 + δ, f, (g + f)/2),   g ≡ 1 (mod 2), δ ≤ 0
//
// Each division by 2 is exact because f is always odd and then either g is
// already even or g is odd and thus g ± f is even.
//
// Notice that each of the transformations to f and g can be described by 2^-1
// times an integer transformation matrix multiplied by a vector:
//
// Case 1: g is even
//
//	[newF] = 2^-1*[2 0][f] = [ f ]
//	[newG]        [0 1][g]   [g/2]
//
// Case 2: g is odd and delta > 0
//
//	[newF] = 2^-1*[0  2][f] = [   g   ]
//	[newG]        [-1 1][g]   [(g-f)/2]
//
// Case 3: g is odd and delta ≤ 0
//
//	[newF] = 2^-1*[2 0][f] = [   f   ]
//	[newG]        [1 1][g]   [(g+f)/2]
//
// Therefore, consecutively applying 62 divsteps is conceptually equivalent to
// composing their transformation matrices by left multiplying the accumulated
// transition matrix by each new single-step transformation matrix, applying the
// transition matrix to the vector, and, finally, dividing out the powers of 2
// introduced by the individual transitions.  That is, applying the accumulated
// transition matrix is ultimately:
//
//	[newF] = 2^-62*[u v][f] = [(uf + vg)/2^62]
//	[newG]         [q r][g]   [(qf + rg)/2^62]
//
// Since the number of divsteps performed is known a priori, the scaling factor
// is also known.  Therefore, the function returns the integer coefficients of
// the scaled transition matrix rather than the rational matrix itself.
//
// One of the most important properties of divstep is that each divstep decision
// only depends on the parity of the evolving g (which is determined by its low
// bit) and the value of delta.  This allows the implementation to work purely
// with the low limbs of the full multi-limb f and g values as machine words.
//
// More precisely, for a fixed initial delta, the transition matrix for the
// remaining k divsteps in the batch only depends on f and g modulo 2^k.
// Consequently, working values whose low k bits agree with the corresponding
// full-width values produce the exact same transition matrix even if their high
// bits differ.
//
// Finally, as proven in the [SAFEGCD] paper, the coefficients of the transition
// matrix are guaranteed to be in [-2^62, 2^62] for 62 batched divsteps.
func divstepBatch62NonConst(delta int64, f, g uint64) (int64, divstepMatrix64) {
	// Note that f, g, and the coefficients of the transition matrix (u, v, q,
	// and r) are conceptually signed, but uint64s are used inside this function
	// since benchmarks show the compiler generates faster code with unsigned
	// values.
	//
	// This works because all of these operations, with the exception of the
	// right shift of g, are identical regardless of working with two's
	// complement signed values or unsigned values.  The handling of the right
	// shift is described below.

	var u, v, q, r uint64 = 1, 0, 0, 1
	for steps := int64(62); ; {
		// The number of trailing zeros of g, limited by the max number of
		// remaining steps, is the number of consecutive divsteps that would
		// take case 1 (g is even).
		//
		// Since that case only consists of dividing g by 2 and multiplying the
		// u and v coefficients of the transition matrix by 2, do them all at
		// once via shifts.
		//
		// After this block, k = steps - shift divsteps remain and only the low
		// k bits of the working f and g values affect the remaining divsteps
		// since all decisions only depend on delta and those low k bits.  In
		// other words, f and g are effectively working (mod 2^k) where k is
		// decreasing with each iteration.
		//
		// Since g is conceptually signed, an arithmetic right shift (ASR),
		// rather than a logical right shift (LSR), would ordinarily be required
		// given they produce different results for negative values.  However,
		// they both produce the same residue (mod 2^k) and therefore the same
		// transition matrix.
		//
		// To see why this is true, consider that ASR and LSR only differ in the
		// sign-extension bits.  More precisely, when g is negative and
		// represented by its uint64 two's complement bit pattern G, its signed
		// value is G - 2^64.  So, for a shift of s = shift bits:
		//
		//   ASR(G, s) = LSR(G, s) - 2^(64-s)
		//
		// Then, since the batch is at most 62 divsteps, 64 - s ≥ steps - s = k
		// and therefore 2^k | 2^(64-s) which means ASR and LSR produce the same
		// residue (mod 2^k) as claimed.
		//
		// Finally, the coefficient shifts are performed on their uint64 two's
		// complement representations.  The proven bounds on the final
		// transition matrix coefficients ensure that converting them to int64
		// below recovers their mathematical signed values.
		shift := steps
		if g != 0 {
			if tz := int64(bits.TrailingZeros64(g)); tz < shift {
				shift = tz
			}
		}
		delta += shift
		g >>= shift
		u <<= shift
		v <<= shift
		steps -= shift

		// Nothing more to do once all steps for this batch are done.
		if steps == 0 {
			break
		}

		// g is guaranteed to be odd at this point because all of the evenness
		// was divided out by removing all of its trailing zeros.
		//
		// Per section 8.2 of [SAFEGCD], when delta > 0 and g is odd, a divstep
		// decomposes to a conditional swap followed by an elimination step.
		//
		// The conditional swap replaces (delta, f, g) with (-delta, g, -f).
		//
		// Likewise, the corresponding transition matrix undergoes the same row
		// transformation:
		//
		//	[u v] -> [ q  r]
		//	[q r]    [-u -v]
		//
		// Apply the corresponding conditional swap to the transition matrix.
		if delta > 0 {
			delta = -delta
			f, g = g, -f
			u, q = q, -u
			v, r = r, -v
		}

		// After the conditional swap, delta ≤ 0, so every subsequent divstep
		// while delta remains ≤ 0 is either case 1 (g even) or case 3 (g odd).
		//
		// Rather than performing the remaining divsteps one at a time, the
		// following combines up to 4 of them into a single operation by taking
		// advantage of the fact that both case 1 and case 3 leave f unchanged
		// and update g by:
		//
		//   g -> (g + bf) / 2, where b = g (mod 2)
		//
		// Consequently, after m such consecutive divsteps, for some integer w,
		// the resulting value of g has the form g' = (g + wf) / 2^m.
		//
		// For m divsteps to be represented by a single operation, the numerator
		// must be divisible by 2^m.  Thus, w must satisfy:
		//
		//   g + w*f ≡ 0 (mod 2^m)
		//
		// Since f is odd, it is invertible modulo every power of two which
		// allows solving for w:
		//
		//   w ≡ -g*f^(-1) (mod 2^m)
		//
		// Notice that the low m bits of w encode the sequence of case-1 and
		// case-3 decisions.  Concretely, a zero bit represents case 1 and a one
		// bit represents case 3.
		//
		// Establishing the limit
		// ----------------------
		//
		// Since both cases increment delta by 1, at most L = -delta+1
		// consecutive elimination divsteps are possible before delta would
		// become > 0 and require another conditional swap per case 2.
		//
		// The total number of possible eliminations, L, is also limited by the
		// remaining number of divsteps and an implementation choice of 4 which
		// was chosen since it empirically provides a good balance between the
		// average performance improvement and table lookup size.
		//
		// Computing w
		// -----------
		//
		// Rather than directly computing -f^(-1) (mod 16), a lookup table that
		// contains each possible odd low nibble of f is used.  Then, the limit,
		// L, is applied by masking, which is well defined because the low L
		// bits of w (mod 2^m) ≡ w (mod 2^L) given 2^L | 2^m.
		//
		// Updating the transition matrix coefficients
		// -------------------------------------------
		//
		// The combined elimination left multiplies the current transition
		// matrix by:
		//
		//   2^-L*[2^L 0]
		//        [w   1]
		//
		// Thus, the matrix coefficients evolve as:
		//   q' = q + w*u
		//   r' = r + w*v
		//
		// Since g + w*f has at least L trailing zero bits by construction, the
		// division of g by 2^L, the corresponding 2^L scaling of u and v, and
		// the updates to delta are deliberately deferred to the shift block of
		// the next loop iteration.
		//
		// Overflow considerations
		// -----------------------
		//
		// Given the maximum value of w is 15, it is possible for some of these
		// operations to overflow, but it does not affect the result because the
		// low k bits are guaranteed to agree with the corresponding full-width
		// values even though the high bits differ.  As previously described,
		// agreement of the low k bits is all that is required to produce the
		// exact same transition matrix.
		limit := -delta + 1
		if limit > steps {
			limit = steps
		}
		if limit > 4 {
			limit = 4
		}
		w := (g * uint64(negInverseMod16[(f&15)>>1])) & ((1 << limit) - 1)
		g += w * f
		q += w * u
		r += w * v
	}

	return delta, divstepMatrix64{int64(u), int64(v), int64(q), int64(r)}
}

// transitionRemainders applies the provided scaled divstep transition matrix
// (scaled by 2^62) directly to the given working remainders in place and in
// constant time.
//
// Concretely, it computes:
//
//	f' = (u*f + v*g) / 2^62
//	g' = (q*f + r*g) / 2^62
//
// Equivalently:
//
//	[f'] = 2^-62*[u v][f]
//	[g']         [q r][g]
//
// Both divisions are exact because, for the given working remainders, the
// provided transition matrix satisfies:
//
//	uf + vg ≡ 0 (mod 2^62)
//	qf + rg ≡ 0 (mod 2^62)
func transitionRemainders(f, g *Signed62, matrix *divstepMatrix64) {
	// The following computes the equations via multiply and add accumulation.
	//
	// The remainders are stored as [Signed62] which maintains limbs 0 through 3
	// in the range [0, 2^62) and limb 4 carries the sign of the represented
	// value.  The fact that the lower limbs are non-negative allows the faster
	// [accumulator128.AddMixedProduct] to be used for them.
	//
	// The remainders are safe to update in place because the transformation is
	// performed from low to high limbs so that each input limb is consumed
	// before it is overwritten by the corresponding output limb.

	// Compute limb 0.  The low 62 bits of each numerator are zero by
	// construction, so discard them by shifting right by 62 bits.
	var accF, accG accumulator128
	accF.AddMixedProduct(matrix.u, f[0])
	accF.AddMixedProduct(matrix.v, g[0])
	accG.AddMixedProduct(matrix.q, f[0])
	accG.AddMixedProduct(matrix.r, g[0])
	accF.Rsh62()
	accG.Rsh62()

	// Add limb 1.  After the resulting value is shifted by 62 bits, its low 62
	// bits become output limb 0.  Shift again to prepare for the next input
	// limb.
	accF.AddMixedProduct(matrix.u, f[1])
	accF.AddMixedProduct(matrix.v, g[1])
	accG.AddMixedProduct(matrix.q, f[1])
	accG.AddMixedProduct(matrix.r, g[1])
	f[0] = accF.Low62()
	g[0] = accG.Low62()
	accF.Rsh62()
	accG.Rsh62()

	// Same for limb 2 and output limb 1.
	accF.AddMixedProduct(matrix.u, f[2])
	accF.AddMixedProduct(matrix.v, g[2])
	accG.AddMixedProduct(matrix.q, f[2])
	accG.AddMixedProduct(matrix.r, g[2])
	f[1] = accF.Low62()
	g[1] = accG.Low62()
	accF.Rsh62()
	accG.Rsh62()

	// Same for limb 3 and output limb 2.
	accF.AddMixedProduct(matrix.u, f[3])
	accF.AddMixedProduct(matrix.v, g[3])
	accG.AddMixedProduct(matrix.q, f[3])
	accG.AddMixedProduct(matrix.r, g[3])
	f[2] = accF.Low62()
	g[2] = accG.Low62()
	accF.Rsh62()
	accG.Rsh62()

	// Add limb 4 and produce output limb 3.
	//
	// Unlike limbs 0 through 3, limb 4 is signed and may be negative, so these
	// products must use [accumulator128.AddSignedProduct].
	accF.AddSignedProduct(matrix.u, f[4])
	accF.AddSignedProduct(matrix.v, g[4])
	accG.AddSignedProduct(matrix.q, f[4])
	accG.AddSignedProduct(matrix.r, g[4])
	f[3] = accF.Low62()
	g[3] = accG.Low62()
	accF.Rsh62()
	accG.Rsh62()

	// The remaining value is the signed top limb.
	f[4] = accF.Int64()
	g[4] = accG.Int64()
}
