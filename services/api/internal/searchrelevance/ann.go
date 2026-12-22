package searchrelevance

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"
)

// ANNIndex is a deterministic multi-table random-projection LSH index over
// precomputed vectors. It is a phase-one approximate retrieval helper: callers
// still validate visibility and exact distances for returned candidates.
type ANNIndex struct {
	IDs     []string
	vectors [][]float32
	dim     int
	tables  int
	bits    int
	sample  []int
	signs   [][][]int8
	buckets []map[int][]int
	norms   []float64
}

type ANNResult struct {
	ID       string
	Index    int
	Distance float64
}

// BuildANNIndex indexes vectors in memory. IDs may be nil (index positions are
// then used by callers); vectors must share the same validated dimension.
func BuildANNIndex(ids []string, vectors [][]float32) *ANNIndex {
	if len(vectors) == 0 {
		return &ANNIndex{}
	}
	dim := len(vectors[0])
	idx := &ANNIndex{IDs: ids, vectors: vectors, dim: dim, tables: 4, bits: 8}
	if len(ids) != len(vectors) {
		idx.IDs = nil
	}
	// Sample a bounded set of dimensions so build and query cost stays small.
	sampleCount := 32
	if dim < sampleCount {
		sampleCount = dim
	}
	idx.sample = make([]int, sampleCount)
	for i := 0; i < sampleCount; i++ {
		idx.sample[i] = (i * dim / sampleCount) % dim
	}
	idx.signs = make([][][]int8, idx.tables)
	for t := 0; t < idx.tables; t++ {
		idx.signs[t] = make([][]int8, idx.bits)
		for b := 0; b < idx.bits; b++ {
			row := make([]int8, len(idx.sample))
			for s, d := range idx.sample {
				h := sha256.Sum256([]byte{byte(t), byte(b), byte(d), byte(d >> 8), 'L', 'S', 'H'})
				if binary.LittleEndian.Uint32(h[:4])&1 == 0 {
					row[s] = 1
				} else {
					row[s] = -1
				}
			}
			idx.signs[t][b] = row
		}
	}
	idx.norms = make([]float64, len(vectors))
	for i, v := range vectors {
		var n float64
		for _, x := range v {
			n += float64(x) * float64(x)
		}
		idx.norms[i] = math.Sqrt(n)
	}
	idx.buckets = make([]map[int][]int, idx.tables)
	for t := 0; t < idx.tables; t++ {
		idx.buckets[t] = make(map[int][]int, 256)
		for i, v := range vectors {
			code := idx.code(v, t)
			idx.buckets[t][code] = append(idx.buckets[t][code], i)
		}
	}
	return idx
}

func (idx *ANNIndex) code(v []float32, table int) int {
	code := 0
	for b := 0; b < idx.bits; b++ {
		var sum float64
		row := idx.signs[table][b]
		for s, d := range idx.sample {
			if d < len(v) {
				sum += float64(v[d]) * float64(row[s])
			}
		}
		if sum > 0 {
			code |= 1 << b
		}
	}
	return code
}

// TopK returns up to k nearest indexed vectors below maxDistance, computed
// exactly on the candidate union selected by LSH buckets. If the candidate set
// is smaller than k it falls back to scanning remaining vectors so small
// corpora and adversarial queries keep high recall.
func (idx *ANNIndex) TopK(query []float32, k int, maxDistance float64) []ANNResult {
	if idx == nil || len(idx.vectors) == 0 || k <= 0 || len(query) != idx.dim {
		return nil
	}
	var qnorm float64
	for _, x := range query {
		qnorm += float64(x) * float64(x)
	}
	qnorm = math.Sqrt(qnorm)
	if qnorm == 0 {
		return nil
	}
	seen := make(map[int]bool, 1024)
	candidates := make([]int, 0, 1024)
	for t := 0; t < idx.tables; t++ {
		code := idx.code(query, t)
		for _, i := range idx.buckets[t][code] {
			if !seen[i] {
				seen[i] = true
				candidates = append(candidates, i)
			}
		}
	}
	// Bounded fallback for very small candidate sets (e.g. tiny corpora).
	if len(candidates) < k*4 && len(idx.vectors) <= 4096 {
		for i := range idx.vectors {
			if !seen[i] {
				seen[i] = true
				candidates = append(candidates, i)
			}
		}
	}
	results := make([]ANNResult, 0, minInt(k, len(candidates)))
	for _, i := range candidates {
		v := idx.vectors[i]
		if len(v) != idx.dim || idx.norms[i] == 0 {
			continue
		}
		var dot float64
		for j, x := range v {
			dot += float64(x) * float64(query[j])
		}
		sim := dot / (idx.norms[i] * qnorm)
		if sim > 1 {
			sim = 1
		}
		if sim < -1 {
			sim = -1
		}
		dist := 1 - sim
		if dist > maxDistance {
			continue
		}
		id := ""
		if idx.IDs != nil {
			id = idx.IDs[i]
		}
		results = append(results, ANNResult{ID: id, Index: i, Distance: dist})
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Distance != results[j].Distance {
			return results[i].Distance < results[j].Distance
		}
		return results[i].Index < results[j].Index
	})
	if len(results) > k {
		results = results[:k]
	}
	return results
}
