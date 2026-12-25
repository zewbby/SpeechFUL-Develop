package searchrelevance

import (
	"math"
	"math/bits"
	"sort"
)

const (
	// SignBitsLen is the persisted sign-bit code length used for the Hamming
	// prefilter in PostgreSQL and in-memory evaluation.
	SignBitsLen  = 1024
	SignBytesLen = SignBitsLen / 8
	// SignPrefilterLimit bounds exact cosine reranking candidates.
	SignPrefilterLimit = 5000
	// SignRerankShortlist is the number of int8-coarse candidates reranked
	// with the more precise int16 payload.
	SignRerankShortlist = 512
)

// SignBitsBytes returns a fixed-width 128-byte sign code (1 bit per dimension,
// LSB-first) for a vector. Dimensions above 1024 use the first 1024
// components; shorter vectors are zero-padded.
func SignBitsBytes(v []float32) []byte {
	out := make([]byte, SignBytesLen)
	limit := len(v)
	if limit > SignBitsLen {
		limit = SignBitsLen
	}
	for i := 0; i < limit; i++ {
		if v[i] >= 0 {
			out[i/8] |= 1 << uint(i%8)
		}
	}
	return out
}

func signWords(v []float32) []uint64 {
	words := make([]uint64, SignBitsLen/64)
	limit := len(v)
	if limit > SignBitsLen {
		limit = SignBitsLen
	}
	for i := 0; i < limit; i++ {
		if v[i] >= 0 {
			words[i/64] |= 1 << uint(i%64)
		}
	}
	return words
}

// SignWordsFromBytes decodes the persisted 128-byte sign code into words.
func SignWordsFromBytes(code []byte) []uint64 {
	words := make([]uint64, SignBitsLen/64)
	if len(code) != SignBytesLen {
		return words
	}
	for i := 0; i < SignBitsLen; i++ {
		if code[i/8]&(1<<uint(i%8)) != 0 {
			words[i/64] |= 1 << uint(i%64)
		}
	}
	return words
}

func hammingWords(a, b []uint64) int {
	d := 0
	for i := range a {
		d += bits.OnesCount64(a[i] ^ b[i])
	}
	return d
}

func topHamming(signs [][]uint64, query []float32, limit int) []int {
	if limit <= 0 || len(signs) == 0 {
		return nil
	}
	if limit > len(signs) {
		limit = len(signs)
	}
	q := signWords(query)
	counts := make([]int, SignBitsLen+1)
	dist := make([]uint16, len(signs))
	for i := range signs {
		d := hammingWords(signs[i], q)
		dist[i] = uint16(d)
		counts[d]++
	}
	cutoff, seen := 0, 0
	for d := 0; d <= SignBitsLen; d++ {
		if seen+counts[d] >= limit {
			cutoff = d
			break
		}
		seen += counts[d]
	}
	out := make([]int, 0, limit)
	remaining := limit - seen
	for i := range signs {
		d := int(dist[i])
		if d < cutoff {
			out = append(out, i)
		} else if d == cutoff && remaining > 0 {
			out = append(out, i)
			remaining--
		}
	}
	return out
}

// SignIndex is the compact in-memory sign-code snapshot used to avoid loading
// full vectors in the request path. It is built in the background from
// persisted sign_bits and is invalidated by the search index revision.
type SignIndex struct {
	IDs    []string
	codes  []uint64
	words  int
	i8     []byte
	dim    int
	i8Norm []float64
}

func BuildSignIndex(ids []string, codes [][]byte) *SignIndex {
	if len(ids) != len(codes) {
		return &SignIndex{}
	}
	words := SignBitsLen / 64
	out := &SignIndex{IDs: append([]string(nil), ids...), codes: make([]uint64, len(codes)*words), words: words}
	for i, code := range codes {
		if len(code) != SignBytesLen {
			continue
		}
		base := i * words
		for bit := 0; bit < SignBitsLen; bit++ {
			if code[bit/8]&(1<<uint(bit%8)) != 0 {
				out.codes[base+bit/64] |= 1 << uint(bit%64)
			}
		}
	}
	return out
}

// BuildSignIndexWithInt8 attaches compact int8 coarse vectors to the sign
// snapshot. When any int8 payload is malformed the snapshot stays sign-only
// and callers fall back to reading int8 payloads from PostgreSQL.
func BuildSignIndexWithInt8(ids []string, signs, i8 [][]byte, dim int) *SignIndex {
	idx := BuildSignIndex(ids, signs)
	if idx == nil || dim <= 0 || len(i8) != len(ids) || len(ids) == 0 {
		return idx
	}
	flat := make([]byte, len(ids)*dim)
	norms := make([]float64, len(ids))
	for i, raw := range i8 {
		if len(raw) != dim {
			return idx
		}
		copy(flat[i*dim:(i+1)*dim], raw)
		var nb float64
		for _, b := range raw {
			v := float64(int8(b))
			nb += v * v
		}
		if nb == 0 {
			return idx
		}
		norms[i] = math.Sqrt(nb)
	}
	idx.i8 = flat
	idx.dim = dim
	idx.i8Norm = norms
	return idx
}

// CoarseTopIDs runs the same Hamming prefilter as TopIDs and then ranks those
// candidates by int8 cosine distance, returning at most shortlist IDs. It
// returns ok=false when the snapshot has no int8 coarse payload.
func (s *SignIndex) CoarseTopIDs(query []float32, prefilterLimit, shortlist int) ([]string, bool) {
	if s == nil || len(s.IDs) == 0 || len(s.i8) != len(s.IDs)*s.dim || s.dim <= 0 || len(query) != s.dim {
		return nil, false
	}
	if prefilterLimit <= 0 {
		prefilterLimit = SignPrefilterLimit
	}
	if shortlist <= 0 {
		shortlist = SignRerankShortlist
	}
	if prefilterLimit > len(s.IDs) {
		prefilterLimit = len(s.IDs)
	}
	q := signWords(query)
	counts := make([]int, SignBitsLen+1)
	dist := make([]uint16, len(s.IDs))
	for i := range s.IDs {
		base := i * s.words
		d := 0
		for w := 0; w < s.words; w++ {
			d += bits.OnesCount64(s.codes[base+w] ^ q[w])
		}
		dist[i] = uint16(d)
		counts[d]++
	}
	cutoff, seen := 0, 0
	for d := 0; d <= SignBitsLen; d++ {
		if seen+counts[d] >= prefilterLimit {
			cutoff = d
			break
		}
		seen += counts[d]
	}
	candidateIdx := make([]int, 0, prefilterLimit)
	remaining := prefilterLimit - seen
	for i := range s.IDs {
		d := int(dist[i])
		if d < cutoff {
			candidateIdx = append(candidateIdx, i)
		} else if d == cutoff && remaining > 0 {
			candidateIdx = append(candidateIdx, i)
			remaining--
		}
	}
	var qnorm float64
	for _, x := range query {
		fq := float64(x)
		if math.IsNaN(fq) || math.IsInf(fq, 0) {
			return nil, true
		}
		qnorm += fq * fq
	}
	if qnorm == 0 {
		return nil, true
	}
	qnorm = math.Sqrt(qnorm)
	type coarse struct {
		id   string
		dist float64
	}
	list := make([]coarse, 0, len(candidateIdx))
	for _, i := range candidateIdx {
		base := i * s.dim
		var dot float64
		for j := 0; j < s.dim; j++ {
			dot += float64(int8(s.i8[base+j])) * float64(query[j])
		}
		sim := dot / (s.i8Norm[i] * qnorm)
		if sim > 1 {
			sim = 1
		}
		if sim < -1 {
			sim = -1
		}
		list = append(list, coarse{id: s.IDs[i], dist: 1 - sim})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].dist != list[j].dist {
			return list[i].dist < list[j].dist
		}
		return list[i].id > list[j].id
	})
	if len(list) > shortlist {
		list = list[:shortlist]
	}
	out := make([]string, len(list))
	for i, item := range list {
		out[i] = item.id
	}
	return out, true
}

// TopIDs returns up to limit post IDs with the smallest sign-bit Hamming
// distance to query using an O(n) counting selection over the 0..1024 range.
func (s *SignIndex) TopIDs(query []float32, limit int) []string {
	if s == nil || len(s.IDs) == 0 || limit <= 0 {
		return nil
	}
	if limit > len(s.IDs) {
		limit = len(s.IDs)
	}
	q := signWords(query)
	counts := make([]int, SignBitsLen+1)
	dist := make([]uint16, len(s.IDs))
	for i := range s.IDs {
		base := i * s.words
		d := 0
		for w := 0; w < s.words; w++ {
			d += bits.OnesCount64(s.codes[base+w] ^ q[w])
		}
		dist[i] = uint16(d)
		counts[d]++
	}
	cutoff, seen := 0, 0
	for d := 0; d <= SignBitsLen; d++ {
		if seen+counts[d] >= limit {
			cutoff = d
			break
		}
		seen += counts[d]
	}
	out := make([]string, 0, limit)
	remainingCut := limit - seen
	for i := range s.IDs {
		d := int(dist[i])
		if d < cutoff {
			out = append(out, s.IDs[i])
		} else if d == cutoff && remainingCut > 0 {
			out = append(out, s.IDs[i])
			remainingCut--
		}
	}
	return out
}

// ANNIndex mirrors the production persisted sign-bit Hamming prefilter plus
// int8-quantized cosine reranking: it ranks all vectors by sign-bit Hamming
// distance, keeps bounded candidates and reranks them with int8 cosine.
// There is no full-scan fallback after the prefilter step.
type ANNIndex struct {
	IDs     []string
	vectors [][]float32
	dim     int
	signs   [][]uint64
}

type ANNResult struct {
	ID       string
	Index    int
	Distance float64
}

func BuildANNIndex(ids []string, vectors [][]float32) *ANNIndex {
	if len(vectors) == 0 {
		return &ANNIndex{}
	}
	dim := len(vectors[0])
	idx := &ANNIndex{IDs: ids, vectors: vectors, dim: dim}
	if len(ids) != len(vectors) {
		idx.IDs = nil
	}
	idx.signs = make([][]uint64, len(vectors))
	for i, v := range vectors {
		idx.signs[i] = signWords(v)
	}
	return idx
}

// TopK returns up to k nearest indexed vectors below maxDistance using the
// sign-bit Hamming prefilter followed by int8 cosine reranking.
func (idx *ANNIndex) TopK(query []float32, k int, maxDistance float64) []ANNResult {
	if idx == nil || len(idx.vectors) == 0 || k <= 0 || len(query) != idx.dim {
		return nil
	}
	candidateIdxs := topHamming(idx.signs, query, SignPrefilterLimit)
	if len(candidateIdxs) < k {
		k = len(candidateIdxs)
	}
	type coarse struct {
		idx int
		d   float64
	}
	coarseList := make([]coarse, 0, len(candidateIdxs))
	for _, i := range candidateIdxs {
		v := idx.vectors[i]
		if len(v) != idx.dim {
			continue
		}
		if d, ok := CosineDistanceInt8FromVector(v, query); ok {
			coarseList = append(coarseList, coarse{i, d})
		}
	}
	sort.SliceStable(coarseList, func(i, j int) bool {
		if coarseList[i].d != coarseList[j].d {
			return coarseList[i].d < coarseList[j].d
		}
		return coarseList[i].idx < coarseList[j].idx
	})
	shortlist := SignRerankShortlist
	if shortlist > len(coarseList) {
		shortlist = len(coarseList)
	}
	results := make([]ANNResult, 0, shortlist)
	for _, c := range coarseList[:shortlist] {
		i := c.idx
		v := idx.vectors[i]
		dist, ok := CosineDistanceInt16FromVector(v, query)
		if !ok || dist > maxDistance {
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

// QuantizeInt16 normalizes a vector and stores each component as a signed
// little-endian int16 (rounded, clamped), giving a compact 2-byte-per-dimension
// rerank payload with negligible cosine error.
func QuantizeInt16(v []float32) []byte {
	out := make([]byte, len(v)*2)
	if len(v) == 0 {
		return out
	}
	var norm float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return out
		}
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return out
	}
	inv := 32767 / math.Sqrt(norm)
	for i, x := range v {
		q := int(math.Round(float64(x) * inv))
		if q > 32767 {
			q = 32767
		}
		if q < -32767 {
			q = -32767
		}
		bits := uint16(int16(q))
		out[i*2] = byte(bits)
		out[i*2+1] = byte(bits >> 8)
	}
	return out
}

// CosineDistanceInt16 computes cosine distance between a stored int16 vector
// and a float query. Invalid lengths, non-finite query values or zero norms
// return false.
func CosineDistanceInt16(raw []byte, query []float32) (float64, bool) {
	if len(query) == 0 || len(raw) != len(query)*2 {
		return 0, false
	}
	var dot, nb, nq float64
	for i, q := range query {
		fq := float64(q)
		if math.IsNaN(fq) || math.IsInf(fq, 0) {
			return 0, false
		}
		v := float64(int16(uint16(raw[i*2]) | uint16(raw[i*2+1])<<8))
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

// CosineDistanceInt16FromVector quantizes v on the fly and computes int16
// cosine distance against query without allocating a payload.
func CosineDistanceInt16FromVector(v, query []float32) (float64, bool) {
	if len(v) == 0 || len(v) != len(query) {
		return 0, false
	}
	var norm float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return 0, false
		}
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return 0, false
	}
	inv := 32767 / math.Sqrt(norm)
	var dot, nb, nq float64
	for i, q := range query {
		fq := float64(q)
		if math.IsNaN(fq) || math.IsInf(fq, 0) {
			return 0, false
		}
		q16 := int(math.Round(float64(v[i]) * inv))
		if q16 > 32767 {
			q16 = 32767
		}
		if q16 < -32767 {
			q16 = -32767
		}
		dot += float64(q16) * fq
		nb += float64(q16) * float64(q16)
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

// QuantizeInt8 normalizes a vector and stores each component as signed int8.
func QuantizeInt8(v []float32) []byte {
	out := make([]byte, len(v))
	if len(v) == 0 {
		return out
	}
	var norm float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return out
		}
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return out
	}
	inv := 127 / math.Sqrt(norm)
	for i, x := range v {
		q := int(math.Round(float64(x) * inv))
		if q > 127 {
			q = 127
		}
		if q < -127 {
			q = -127
		}
		out[i] = byte(int8(q))
	}
	return out
}

// CosineDistanceInt8 computes cosine distance between stored int8 bytes and a
// float query.
func CosineDistanceInt8(raw []byte, query []float32) (float64, bool) {
	if len(query) == 0 || len(raw) != len(query) {
		return 0, false
	}
	var dot, nb, nq float64
	for i, q := range query {
		fq := float64(q)
		if math.IsNaN(fq) || math.IsInf(fq, 0) {
			return 0, false
		}
		v := float64(int8(raw[i]))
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

// CosineDistanceInt8FromVector quantizes v on the fly and computes int8 cosine
// distance against query.
func CosineDistanceInt8FromVector(v, query []float32) (float64, bool) {
	if len(v) == 0 || len(v) != len(query) {
		return 0, false
	}
	var norm float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return 0, false
		}
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return 0, false
	}
	inv := 127 / math.Sqrt(norm)
	var dot, nb, nq float64
	for i, q := range query {
		fq := float64(q)
		if math.IsNaN(fq) || math.IsInf(fq, 0) {
			return 0, false
		}
		q8 := int(math.Round(float64(v[i]) * inv))
		if q8 > 127 {
			q8 = 127
		}
		if q8 < -127 {
			q8 = -127
		}
		dot += float64(q8) * fq
		nb += float64(q8) * float64(q8)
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
