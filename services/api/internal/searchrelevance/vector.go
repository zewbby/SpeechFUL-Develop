package searchrelevance

import (
	"encoding/binary"
	"errors"
	"math"
)

var (
	ErrInvalidVector = errors.New("invalid embedding vector")
	ErrDimension     = errors.New("embedding dimension mismatch")
)

// ValidateVector enforces length, finite values and non-zero L2 norm. NaN/Inf,
// truncated and zero vectors are failures that must degrade the semantic path.
func ValidateVector(v []float32, dimension int) error {
	if dimension < 1 || len(v) != dimension {
		return ErrDimension
	}
	var normSq float64
	for _, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return ErrInvalidVector
		}
		// Reject values so large that squaring overflows float64 in distance math.
		if math.Abs(f) > 1e18 {
			return ErrInvalidVector
		}
		normSq += f * f
	}
	if normSq == 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
		return ErrInvalidVector
	}
	return nil
}

// EncodeVector encodes a validated vector as little-endian float32 raw bytes.
// DecodeVector verifies the exact 4*dimension length and the same validity
// rules, so corrupted cache values are treated as misses/failures.
func EncodeVector(v []float32, dimension int) ([]byte, error) {
	if err := ValidateVector(v, dimension); err != nil {
		return nil, err
	}
	out := make([]byte, 4*dimension)
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(x))
	}
	return out, nil
}

func DecodeVector(data []byte, dimension int) ([]float32, error) {
	if dimension < 1 || len(data) != 4*dimension {
		return nil, ErrDimension
	}
	v := make([]float32, dimension)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[i*4:]))
	}
	if err := ValidateVector(v, dimension); err != nil {
		return nil, err
	}
	return v, nil
}

// CosineDistance returns 1 - cosine similarity in [0,2]. Lower is closer.
func CosineDistance(a, b []float32) (float64, error) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, ErrDimension
	}
	if err := ValidateVector(a, len(a)); err != nil {
		return 0, err
	}
	if err := ValidateVector(b, len(b)); err != nil {
		return 0, err
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	sim := dot / (math.Sqrt(na) * math.Sqrt(nb))
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0, ErrInvalidVector
	}
	if sim > 1 {
		sim = 1
	}
	if sim < -1 {
		sim = -1
	}
	return 1 - sim, nil
}

// CosineDistanceRaw computes cosine distance directly from little-endian
// float32 raw bytes without allocating a float32 slice. It validates finite
// values and non-zero norms; invalid stored bytes return false.
func CosineDistanceRaw(raw []byte, query []float32) (float64, bool) {
	if len(query) == 0 || len(raw) != 4*len(query) {
		return 0, false
	}
	var dot, nb, nq float64
	for i, q := range query {
		fq := float64(q)
		if math.IsNaN(fq) || math.IsInf(fq, 0) {
			return 0, false
		}
		bits := binary.LittleEndian.Uint32(raw[i*4:])
		fv := math.Float32frombits(bits)
		if math.IsNaN(float64(fv)) || math.IsInf(float64(fv), 0) || math.Abs(float64(fv)) > 1e18 {
			return 0, false
		}
		v := float64(fv)
		dot += v * fq
		nb += v * v
		nq += fq * fq
	}
	if nb == 0 || nq == 0 {
		return 0, false
	}
	sim := dot / (math.Sqrt(nb) * math.Sqrt(nq))
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0, false
	}
	if sim > 1 {
		sim = 1
	}
	if sim < -1 {
		sim = -1
	}
	return 1 - sim, true
}
