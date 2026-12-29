package postmedia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const MaxOCRTextRunes = 10000

var (
	ErrOCRUnavailable = errors.New("ocr engine unavailable")
	ErrOCRTimeout     = errors.New("ocr timeout")
	ErrOCRInvalid     = errors.New("ocr result invalid")
)

// OCRClient recognizes text from verified image bytes. Implementations must
// never log image bytes or raw OCR text.
type OCRClient interface {
	Recognize(ctx context.Context, image []byte) (string, error)
	Name() string
	Language() string
}

// TesseractOCR invokes a pinned local Tesseract binary via stdin/stdout. No
// network or hosted API is used. OCRBinPath must be an absolute executable.
type TesseractOCR struct {
	binPath        string
	tessdataPrefix string
	languages      string
	timeout        time.Duration
	maxImageBytes  int
}

func NewTesseractOCR(binPath, tessdataPrefix, languages string, timeout time.Duration, maxImageBytes int) (*TesseractOCR, error) {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" || !filepath.IsAbs(binPath) {
		return nil, ErrOCRUnavailable
	}
	if strings.TrimSpace(languages) == "" {
		languages = "chi_sim+eng"
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	if maxImageBytes <= 0 {
		maxImageBytes = 10 * 1024 * 1024
	}
	return &TesseractOCR{binPath: binPath, tessdataPrefix: strings.TrimSpace(tessdataPrefix), languages: languages, timeout: timeout, maxImageBytes: maxImageBytes}, nil
}

func (t *TesseractOCR) Name() string     { return "tesseract-5" }
func (t *TesseractOCR) Language() string { return t.languages }
func (t *TesseractOCR) Timeout() time.Duration {
	if t == nil || t.timeout <= 0 {
		return 8 * time.Second
	}
	return t.timeout
}

func (t *TesseractOCR) Recognize(ctx context.Context, image []byte) (string, error) {
	if t == nil || t.binPath == "" {
		return "", ErrOCRUnavailable
	}
	if len(image) == 0 || len(image) > t.maxImageBytes {
		return "", ErrOCRInvalid
	}
	runCtx, cancel := context.WithTimeout(ctx, t.Timeout())
	defer cancel()
	cmd := exec.CommandContext(runCtx, t.binPath, "stdin", "stdout", "-l", t.languages, "--psm", "6")
	cmd.Stdin = bytes.NewReader(image)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if t.tessdataPrefix != "" {
		cmd.Env = append(cmd.Environ(), "TESSDATA_PREFIX="+t.tessdataPrefix)
	}
	if err := cmd.Run(); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return "", ErrOCRTimeout
		}
		return "", fmt.Errorf("%w: %v", ErrOCRUnavailable, err)
	}
	text := SanitizeOCRText(stdout.String())
	if text == "" {
		return "", ErrOCRInvalid
	}
	return text, nil
}

// SanitizeOCRText bounds OCR output to valid UTF-8, removes control bytes
// (except tab/newline), normalizes whitespace lines and caps code points.
func SanitizeOCRText(raw string) string {
	if !utf8.ValidString(raw) {
		raw = strings.ToValidUTF8(raw, "")
	}
	var b strings.Builder
	lastSpace := false
	pendingSpace := false
	for _, r := range raw {
		switch {
		case r == '\n':
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			trimmed := strings.TrimRight(b.String(), " \t")
			if trimmed != b.String() {
				b.Reset()
				b.WriteString(trimmed)
			}
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			pendingSpace = false
			lastSpace = true
		case r == '\t' || unicode.IsSpace(r):
			if !lastSpace && b.Len() > 0 {
				pendingSpace = true
			}
		case r == 0 || unicode.IsControl(r):
			continue
		default:
			if pendingSpace {
				b.WriteByte(' ')
				pendingSpace = false
			}
			b.WriteRune(r)
			lastSpace = false
		}
	}
	text := strings.TrimSpace(b.String())
	runes := []rune(text)
	if len(runes) > MaxOCRTextRunes {
		text = string(runes[:MaxOCRTextRunes])
	}
	return text
}
