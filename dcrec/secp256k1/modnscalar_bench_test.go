// Copyright (c) 2020-2024 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package secp256k1

import (
	"math/big"
	"testing"
)

// benchmarkVals returns the raw bytes for a couple of unsigned 256-bit
// big-endian integers used throughout the benchmarks.
func benchmarkVals() [2][]byte {
	return [2][]byte{
		hexToBytes("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364143"),
		hexToBytes("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364144"),
	}
}

// BenchmarkBigIntModN benchmarks setting and reducing an unsigned 256-bit
// big-endian integer modulo the group order with stdlib big integers.
func BenchmarkBigIntModN(b *testing.B) {
	buf := benchmarkVals()[0]

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v := new(big.Int).SetBytes(buf)
		v.Mod(v, curveParams.N)
	}
}

// BenchmarkModNScalar benchmarks setting and reducing an unsigned 256-bit
// big-endian integer modulo the group order with the specialized type.
func BenchmarkModNScalar(b *testing.B) {
	slice := benchmarkVals()[0]
	var buf [32]byte
	copy(buf[:], slice)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var s ModNScalar
		s.SetBytes(&buf)
	}
}

// BenchmarkBigIntZero benchmarks zeroing an unsigned 256-bit big-endian
// integer modulo the group order with stdlib big integers.
func BenchmarkBigIntZero(b *testing.B) {
	v1 := new(big.Int).SetBytes(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v1.SetUint64(0)
	}
}

// BenchmarkModNScalarZero benchmarks zeroing an unsigned 256-bit big-endian
// integer modulo the group order with the specialized type.
func BenchmarkModNScalarZero(b *testing.B) {
	var s1 ModNScalar
	s1.SetByteSlice(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s1.Zero()
	}
}

// BenchmarkBigIntIsZero benchmarks determining if an unsigned 256-bit
// big-endian integer modulo the group order is zero with stdlib big integers.
func BenchmarkBigIntIsZero(b *testing.B) {
	v1 := new(big.Int).SetBytes(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = v1.Sign() == 0
	}
}

// BenchmarkModNScalarIsZero benchmarks determining if an unsigned 256-bit
// big-endian integer modulo the group order is zero with the specialized type.
func BenchmarkModNScalarIsZero(b *testing.B) {
	var s1 ModNScalar
	s1.SetByteSlice(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s1.IsZero()
	}
}

// BenchmarkBigIntEquals benchmarks determining equality between two unsigned
// 256-bit big-endian integers modulo the group order with stdlib big integers.
func BenchmarkBigIntEquals(b *testing.B) {
	bufs := benchmarkVals()
	v1 := new(big.Int).SetBytes(bufs[0])
	v2 := new(big.Int).SetBytes(bufs[1])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v1.Cmp(v2)
	}
}

// BenchmarkModNScalarEquals benchmarks determining equality between two
// unsigned 256-bit big-endian integers modulo the group order with the
// specialized type.
func BenchmarkModNScalarEquals(b *testing.B) {
	bufs := benchmarkVals()
	var s1, s2 ModNScalar
	s1.SetByteSlice(bufs[0])
	s2.SetByteSlice(bufs[1])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s1.Equals(&s2)
	}
}

// BenchmarkBigIntAddModN benchmarks adding two unsigned 256-bit big-endian
// integers modulo the group order with stdlib big integers.
func BenchmarkBigIntAddModN(b *testing.B) {
	bufs := benchmarkVals()
	v1 := new(big.Int).SetBytes(bufs[0])
	v2 := new(big.Int).SetBytes(bufs[1])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := new(big.Int).Add(v1, v2)
		result.Mod(result, curveParams.N)
	}
}

// BenchmarkModNScalarAdd benchmarks adding two unsigned 256-bit big-endian
// integers modulo the group order with the specialized type.
func BenchmarkModNScalarAdd(b *testing.B) {
	bufs := benchmarkVals()
	var s1, s2 ModNScalar
	s1.SetByteSlice(bufs[0])
	s2.SetByteSlice(bufs[1])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = new(ModNScalar).Add2(&s1, &s2)
	}
}

// BenchmarkBigIntMulModN benchmarks multiplying two unsigned 256-bit big-endian
// integers modulo the group order with stdlib big integers.
func BenchmarkBigIntMulModN(b *testing.B) {
	bufs := benchmarkVals()
	v1 := new(big.Int).SetBytes(bufs[0])
	v2 := new(big.Int).SetBytes(bufs[1])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := new(big.Int).Mul(v1, v2)
		result.Mod(result, curveParams.N)
	}
}

// BenchmarkModNScalarMul benchmarks multiplying two unsigned 256-bit big-endian
// integers modulo the group order with the specialized type.
func BenchmarkModNScalarMul(b *testing.B) {
	bufs := benchmarkVals()
	var s1, s2 ModNScalar
	s1.SetByteSlice(bufs[0])
	s2.SetByteSlice(bufs[1])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = new(ModNScalar).Mul2(&s1, &s2)
	}
}

// BenchmarkBigIntSquareModN benchmarks squaring an unsigned 256-bit big-endian
// integer modulo the group order with stdlib big integers.
func BenchmarkBigIntSquareModN(b *testing.B) {
	v1 := new(big.Int).SetBytes(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := new(big.Int).Mul(v1, v1)
		result.Mod(result, curveParams.N)
	}
}

// BenchmarkModNScalarSquare benchmarks squaring an unsigned 256-bit big-endian
// integer modulo the group order with the specialized type.
func BenchmarkModNScalarSquare(b *testing.B) {
	var s1 ModNScalar
	s1.SetByteSlice(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = new(ModNScalar).SquareVal(&s1)
	}
}

// BenchmarkBigIntNegateModN benchmarks negating an unsigned 256-bit big-endian
// integer modulo the group order with stdlib big integers.
func BenchmarkBigIntNegateModN(b *testing.B) {
	v1 := new(big.Int).SetBytes(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := new(big.Int).Neg(v1)
		result.Mod(result, curveParams.N)
	}
}

// BenchmarkModNScalarNegate benchmarks negating an unsigned 256-bit big-endian
// integer modulo the group order with the specialized type.
func BenchmarkModNScalarNegate(b *testing.B) {
	var s1 ModNScalar
	s1.SetByteSlice(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = new(ModNScalar).NegateVal(&s1)
	}
}

// inverseBenchmarkVals returns the raw bytes for a series of unsigned 256-bit
// big-endian integers for the benchmarking non-constant time modular inversion.
//
// The global benchmark vals used elsewhere are artificially easy to invert.
// That does not matter for constant-time code, because such code necessarily
// runs the same number of steps.  However, for non-constant time code that has
// a variable number of steps, specific values can skew results.
//
// These are more representative values that produce more realistic performance
// results.
func inverseBenchmarkVals() [][]byte {
	return [][]byte{
		hexToBytes("2d8446c7484f6baa8eb93ed1d3c7a9f494a96334dc0dee3fd647a8ab31c66242"),
		hexToBytes("5eb58d921e4f90dfc8f0cacc98f7e6e7a122aed1cbf1c6b5fe444128076e2adf"),
		hexToBytes("bbb2680df57d3c4b03bb47c2815aa611540ee3a4a56288edb14af60e2bb88c18"),
		hexToBytes("1cddc838272db89e96104f167d7b49420257e5262ce26b2e4ff774e89fcb76ad"),
		hexToBytes("0a98338f4de5146d391c65705fadefcfb84c3153749740e9fa9659822295ee31"),
		hexToBytes("a72058aadfa8765471776fa29c7b5bd9f190d374acb40f457f5abb362df90178"),
		hexToBytes("5fa4ba30fab60e76dd6c939536122c6a245ebe99778515b47e23ca0bc1b79487"),
		hexToBytes("deb7bf17ba6f9456893afba2e39c7618bf08a3970a8c516b0987bf8af79faeac"),
		hexToBytes("29b72dfc4d102634d6361e58018081b49fe82aeb5c7933bbc004c89b1fc2675a"),
		hexToBytes("2e74f8dd56bd781e6dc81c6b94ea22c516f65e885926aa5ee6a4f1ecaa43d114"),
	}
}

// BenchmarkBigIntInverseModN benchmarks calculating the multiplicative inverse
// of an unsigned 256-bit big-endian integer modulo the group order with stdlib
// big integers.
func BenchmarkBigIntInverseModN(b *testing.B) {
	bufs := inverseBenchmarkVals()
	vals := make([]*big.Int, 0, len(bufs))
	for _, buf := range bufs {
		vals = append(vals, new(big.Int).SetBytes(buf))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		new(big.Int).ModInverse(vals[i%len(vals)], curveParams.N)
	}
}

// BenchmarkModNScalarInverseNonConst benchmarks calculating the multiplicative
// inverse of an unsigned 256-bit big-endian integer modulo the group order with
// [ModNScalar.InverseValNonConst].
func BenchmarkModNScalarInverseNonConst(b *testing.B) {
	bufs := inverseBenchmarkVals()
	vals := make([]ModNScalar, 0, len(bufs))
	for _, buf := range bufs {
		var s ModNScalar
		s.SetByteSlice(buf)
		vals = append(vals, s)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = new(ModNScalar).InverseValNonConst(&vals[i%len(vals)])
	}
}

// BenchmarkBigIntIsOverHalfOrder benchmarks determining if an unsigned 256-bit
// big-endian integer modulo the group order exceeds half the group order with
// stdlib big integers.
func BenchmarkBigIntIsOverHalfOrder(b *testing.B) {
	v1 := new(big.Int).SetBytes(benchmarkVals()[0])
	bigHalfOrder := new(big.Int).Rsh(curveParams.N, 1)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = v1.Cmp(bigHalfOrder)
	}
}

// BenchmarkModNScalarIsOverHalfOrder benchmarks determining if an unsigned
// 256-bit big-endian integer modulo the group order exceeds half the group
// order with the specialized type.
func BenchmarkModNScalarIsOverHalfOrder(b *testing.B) {
	var s1 ModNScalar
	s1.SetByteSlice(benchmarkVals()[0])

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s1.IsOverHalfOrder()
	}
}
