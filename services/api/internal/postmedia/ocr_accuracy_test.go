package postmedia

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
)

type ocrSampleManifest struct {
	Version     string `json:"version"`
	Description string `json:"description"`
	Samples     []struct {
		ID         string `json:"id"`
		File       string `json:"file"`
		Category   string `json:"category"`
		Text       string `json:"text"`
		SHA256     string `json:"sha256"`
		ByteLength int    `json:"byteLength"`
	} `json:"samples"`
}

func runeLevenshtein(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if cur[j-1]+1 < m {
				m = cur[j-1] + 1
			}
			if prev[j-1]+cost < m {
				m = prev[j-1] + cost
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func normalizeOCRGroundTruth(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func TestOCRFixtureManifestSHAs(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "ocr-samples")
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest ocrSampleManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Version != "ocr-samples-v1" || len(manifest.Samples) < 8 {
		t.Fatalf("unexpected OCR manifest: %+v", manifest)
	}
	for _, sample := range manifest.Samples {
		data, err := os.ReadFile(filepath.Join(dir, sample.File))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != sample.SHA256 || len(data) != sample.ByteLength || strings.TrimSpace(sample.Text) == "" {
			t.Fatalf("OCR fixture integrity failure: %s", sample.ID)
		}
	}
}

func TestSanitizeOCRTextBoundsAndControls(t *testing.T) {
	out := SanitizeOCRText("  第一行\x00\x01\t 内容\r\n\r\n第二行   \x7f ")
	if out != "第一行 内容\n第二行" {
		t.Fatalf("sanitized text=%q", out)
	}
	long := strings.Repeat("字", MaxOCRTextRunes+50)
	if got := SanitizeOCRText(long); len([]rune(got)) != MaxOCRTextRunes {
		t.Fatalf("bounded rune len=%d", len([]rune(got)))
	}
}

func TestLocalTesseractOCRAccuracy(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("POST_OCR_TESSERACT_BIN"))
	if bin == "" {
		t.Skip("POST_OCR_TESSERACT_BIN not configured; real local OCR acceptance NOT_RUN")
	}
	dir := filepath.Join("..", "..", "testdata", "ocr-samples")
	rawManifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest ocrSampleManifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatal(err)
	}
	client, err := NewTesseractOCR(bin, strings.TrimSpace(os.Getenv("POST_OCR_TESSDATA_PREFIX")), "chi_sim+eng", 15*time.Second, 10*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	type sampleReport struct {
		ID             string  `json:"id"`
		Category       string  `json:"category"`
		Accuracy       float64 `json:"charAccuracy"`
		GroundTruthLen int     `json:"groundTruthRunes"`
		RecognizedLen  int     `json:"recognizedRunes"`
	}
	reports := make([]sampleReport, 0, len(manifest.Samples))
	totalDist, totalGT := 0, 0
	minAccuracy := 1.0
	for _, sample := range manifest.Samples {
		data, err := os.ReadFile(filepath.Join(dir, sample.File))
		if err != nil {
			t.Fatal(err)
		}
		recognized, err := client.Recognize(ctx, data)
		if err != nil {
			t.Fatalf("OCR failed for %s: %v", sample.ID, err)
		}
		gt := normalizeOCRGroundTruth(sample.Text)
		got := normalizeOCRGroundTruth(recognized)
		dist := runeLevenshtein(gt, got)
		accuracy := 1.0
		if len(gt) > 0 {
			accuracy = 1 - float64(dist)/float64(len(gt))
		}
		if accuracy < 0 {
			accuracy = 0
		}
		if accuracy < minAccuracy {
			minAccuracy = accuracy
		}
		totalDist += dist
		totalGT += len(gt)
		reports = append(reports, sampleReport{
			ID: sample.ID, Category: sample.Category, Accuracy: accuracy,
			GroundTruthLen: len(gt), RecognizedLen: len(got),
		})
		t.Logf("ocr sample %s accuracy=%.4f (gt=%d rec=%d)", sample.ID, accuracy, len(gt), len(got))
	}
	overall := 1.0
	if totalGT > 0 {
		overall = 1 - float64(totalDist)/float64(totalGT)
	}
	manifestSum := sha256.Sum256(rawManifest)
	report := map[string]any{
		"version": "search-ocr-eval-v1", "engine": client.Name(), "language": client.Language(),
		"generatedAt": time.Now().UTC().Format(time.RFC3339), "manifestSha256": hex.EncodeToString(manifestSum[:]),
		"sampleCount": len(reports), "overallCharAccuracy": overall, "minCharAccuracy": minAccuracy,
		"threshold": 0.85, "passed": overall >= 0.85, "samples": reports,
	}
	if out := strings.TrimSpace(os.Getenv("POST_OCR_EVAL_OUT")); out != "" {
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out, append(encoded, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if overall < 0.85 {
		t.Fatalf("overall OCR char accuracy %.4f < 0.85", overall)
	}
}
