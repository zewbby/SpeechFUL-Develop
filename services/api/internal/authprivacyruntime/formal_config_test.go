package authprivacyruntime

// These tests generate a complete, test-only production C configuration: CA,
// public/internal workload certificates, independent purpose keys, a bound
// Gate and the opt-in recommendation profile. They prove the formal startup
// path and the safe refusal path without installing a real Gate or database.

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacyhttp"
)

type formalCConfig struct {
	dir string
	cfg Config
}

func newFormalCConfig(t *testing.T, environment string, withRecommendation bool) *formalCConfig {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, data []byte, mode os.FileMode) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, mode); err != nil {
			t.Fatal(err)
		}
		return name
	}
	writePEM := func(name, kind string, der []byte, mode os.FileMode) string {
		t.Helper()
		return write(name, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), mode)
	}
	now := time.Now().UTC()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "formal test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	writePEM("ca.pem", "CERTIFICATE", caDER, 0644)

	leaf := func(serial int64, template *x509.Certificate) (certName, keyName string) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template.SerialNumber = big.NewInt(serial)
		template.NotBefore = now.Add(-time.Hour)
		template.NotAfter = now.Add(24 * time.Hour)
		der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return writePEM(fmt.Sprintf("leaf-%d.pem", serial), "CERTIFICATE", der, 0644),
			writePEM(fmt.Sprintf("leaf-%d.key", serial), "PRIVATE KEY", keyDER, 0600)
	}
	publicCert, publicKey := leaf(2, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "C public"},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	})
	identity, err := authprivacyhttp.IdentityURI(environment, authprivacyhttp.CommunityService)
	if err != nil {
		t.Fatal(err)
	}
	internalCert, internalKey := leaf(3, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "C internal"},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:        []*url.URL{identity},
	})

	ed := func(name string) (pubName, privName string) {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return write(name+".pub", pub, 0644), write(name+".key", priv, 0600)
	}
	signingPub, signingKey := ed("c-signing")
	verifierSigningPub, _ := ed("v-signing")
	evidencePub, _ := ed("gate-evidence")
	recoveryPub, _ := ed("gate-recovery")
	breakGlassPub, _ := ed("gate-breakglass")
	_, anchorKey := ed("gate-anchor")
	peerEvidencePub, _ := ed("peer-evidence")
	peerRecoveryPub, _ := ed("peer-recovery")
	peerBreakGlassPub, _ := ed("peer-breakglass")
	peerAnchorPub, _ := ed("peer-anchor")
	raw := func(name string) string {
		t.Helper()
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		return write(name, b[:], 0600)
	}
	nowT := time.Now().UTC().Truncate(time.Microsecond)
	digest := sha256.Sum256([]byte("formal-test-measured-profile"))
	cfg := Config{
		Environment:             environment,
		DatabaseURL:             "postgres://hnuhole_c_runtime@127.0.0.1:5432/hnuhole_c?sslmode=disable",
		DatabasePasswordFile:    write("db-c-runtime.password", []byte("formal-test-db-password\n"), 0600),
		PublicListen:            "127.0.0.1:18443",
		InternalListen:          "127.0.0.1:18444",
		PublicOrigin:            "https://127.0.0.1:18443",
		PeerOrigin:              "https://127.0.0.1:19444",
		AllowedOrigins:          []string{"https://127.0.0.1:18443", "https://127.0.0.1:19444"},
		CAFile:                  "ca.pem",
		PublicCertificateFile:   publicCert,
		PublicKeyFile:           publicKey,
		InternalCertificateFile: internalCert,
		InternalKeyFile:         internalKey,
		NetworkKeyFile:          raw("c-network.key"),
		SigningKeyFile:          signingKey,
		TrustedCommunityKeyFile: signingPub,
		TrustedVerifierKeyFile:  verifierSigningPub,
		RequestKeyFile:          raw("c-request.key"),
		PasswordBlocklistFile:   write("password-blocklist.txt", []byte("correcthorsebatterystaple\n"), 0644),
		Gate: &GateConfig{
			Domain:                  "hnuhole-c-" + environment,
			EvidenceFile:            write("gate-evidence.json", []byte(`{}`), 0644),
			EvidencePublicKeyFile:   evidencePub,
			RecoveryPublicKeyFile:   recoveryPub,
			BreakGlassPublicKeyFile: breakGlassPub,
			AnchorFile:              write("gate-anchor.json", []byte(`{}`), 0644),
			AnchorKeyFile:           anchorKey,
		},
		Posts: &PostsConfig{
			CommandKeyFile:     raw("c-post-command.key"),
			FingerprintKeyFile: raw("c-post-fingerprint.key"),
			CursorKeyFile:      raw("c-post-cursor.key"),
		},
		PeerGatePublicKeyFiles:  []string{peerEvidencePub, peerRecoveryPub, peerBreakGlassPub, peerAnchorPub},
		RequestTimeoutSeconds:   30,
		SQLTimeoutSeconds:       10,
		ShutdownTimeoutSeconds:  10,
		WorkerBatch:             10,
		WorkerTimeoutSeconds:    10,
		WorkerIntervalSeconds:   10,
		PasswordWorkers:         2,
		NetworkMutationCapacity: 100,
		NetworkQueryCapacity:    100,
		NetworkMaxEntries:       1000,
	}
	if withRecommendation {
		cfg.Recommendation = &RecommendationConfig{
			Enabled:                     true,
			ProfileHash:                 hex.EncodeToString(digest[:]),
			MeasuredAt:                  nowT.Add(-time.Minute),
			ValidUntil:                  nowT.Add(30 * time.Minute),
			MinUnitsPerSecond:           100000,
			MaxPauseMicros:              int64(time.Second / time.Microsecond),
			WorstGrowthBytesPerMutation: 65536,
			TransportKeyFile:            raw("c-transport.key"),
			TransportKeyID:              1,
			KeyIssueFrom:                nowT.Add(-time.Minute),
			KeyIssueUntil:               nowT.Add(time.Hour),
			KeyVerifyUntil:              nowT.Add(time.Hour + 40*time.Minute),
		}
	}
	return &formalCConfig{dir: dir, cfg: cfg}
}

func (f *formalCConfig) write(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, "community.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFormalProductionCommunityConfigStarts(t *testing.T) {
	f := newFormalCConfig(t, "production", true)
	cfg, err := LoadConfig(f.write(t), authprivacyhttp.CommunityService)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Environment != "production" || cfg.Recommendation == nil || !cfg.Recommendation.Enabled {
		t.Fatal("production recommendation config did not load enabled")
	}
	installed, codec, err := cfg.buildRecommendationRuntime()
	if err != nil || codec == nil || !installed.Enabled || installed.Capacity.Profile == ([32]byte{}) {
		t.Fatal("production recommendation runtime did not assemble", err)
	}
	if id, _, err := installed.NewRound(); err != nil || id.String() == "00000000-0000-0000-0000-000000000000" {
		t.Fatal("production recommendation runtime has no round identity", err)
	}
}

func TestFormalProductionCommunityConfigDefaultsRecommendationOff(t *testing.T) {
	f := newFormalCConfig(t, "production", false)
	cfg, err := LoadConfig(f.write(t), authprivacyhttp.CommunityService)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Recommendation != nil {
		t.Fatal("omitted recommendation config was not default-off")
	}
}

func TestFormalConfigRefusesVerifierAndUnsupportedEnvironment(t *testing.T) {
	community := newFormalCConfig(t, "production", true)
	if _, err := LoadConfig(community.write(t), authprivacyhttp.VerifierService); err == nil {
		t.Fatal("V loaded a production C configuration")
	}
	staging := newFormalCConfig(t, "staging", false)
	if _, err := LoadConfig(staging.write(t), authprivacyhttp.CommunityService); err == nil {
		t.Fatal("unsupported environment loaded")
	}
}

func TestFormalConfigSafelyRefusesIncompleteRecommendation(t *testing.T) {
	for name, change := range map[string]func(*RecommendationConfig){
		"expired-capacity":   func(r *RecommendationConfig) { r.ValidUntil = time.Now().UTC().Add(-time.Minute) },
		"future-measurement": func(r *RecommendationConfig) { r.MeasuredAt = time.Now().UTC().Add(time.Hour) },
		"missing-key-file":   func(r *RecommendationConfig) { r.TransportKeyFile = "absent.key" },
		"zero-key-id":        func(r *RecommendationConfig) { r.TransportKeyID = 0 },
		"expired-issue":      func(r *RecommendationConfig) { r.KeyIssueUntil = time.Now().UTC().Add(-time.Minute) },
	} {
		f := newFormalCConfig(t, "production", true)
		change(f.cfg.Recommendation)
		if _, err := LoadConfig(f.write(t), authprivacyhttp.CommunityService); err == nil {
			t.Fatalf("production accepted %s recommendation", name)
		}
	}
}
