package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePrivate(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCommandSelectionAndRequiredFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(nil, &stdout, &stderr); err == nil {
		t.Fatal("missing command accepted")
	}
	if err := run([]string{"unknown"}, &stdout, &stderr); err == nil {
		t.Fatal("unknown command accepted")
	}
	dir := t.TempDir()
	config := writePrivate(t, dir, "operator.json", `{"databaseUrl":"postgres://hnuhole_c_runtime@127.0.0.1:1/hnuhole_c?sslmode=disable","databasePasswordFile":"db.password"}`)
	writePrivate(t, dir, "db.password", "secret-password\n")
	for _, args := range [][]string{
		{"refresh", "--config", config},
		{"refresh", "--config", config, "--bucket", "abc"},
		{"refresh", "--config", config, "--bucket", "0"},
		{"refresh", "--config", config, "--bucket", "-5"},
		{"inspect"},
		{"inspect", "--config", config, "--limit", "0"},
		{"inspect", "--config", config, "--limit", "101"},
		{"purge", "--config", config, "--before-hours", "0"},
		{"purge", "--config", config, "--batch", "0"},
	} {
		if err := run(args, &stdout, &stderr); err == nil {
			t.Fatalf("invalid arguments accepted: %v", args)
		}
	}
}

func TestOperatorConfigIsStrictAndRedacted(t *testing.T) {
	dir := t.TempDir()
	password := writePrivate(t, dir, "db.password", "private-secret-password\n")
	_ = password
	for _, body := range []string{
		`{"credential":"private-secret"}`,
		`{"databaseUrl":"postgres://user@127.0.0.1/db","databasePasswordFile":"db.password"} {}`,
		`{"databaseUrl":"postgres://user:private-secret@127.0.0.1/db","databasePasswordFile":"db.password"}`,
		`{"databaseUrl":"postgres://user@127.0.0.1/db"}`,
	} {
		config := writePrivate(t, dir, "operator.json", body)
		_, _, err := loadOperatorConfig(config)
		if err == nil {
			t.Fatalf("invalid configuration accepted: %s", body)
		}
		if strings.Contains(err.Error(), "private-secret") {
			t.Fatalf("configuration error exposed private material: %v", err)
		}
	}
	config := writePrivate(t, dir, "operator.json", `{"databaseUrl":"postgres://user@127.0.0.1/db","databasePasswordFile":"db.password"}`)
	if err := os.Chmod(config, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := privateFile(config, 32768); err == nil {
		t.Fatal("public configuration material accepted")
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(config, link); err == nil {
		if _, err := privateFile(link, 32768); err == nil {
			t.Fatal("symlink configuration accepted")
		}
	}
	config = writePrivate(t, dir, "operator.json", `{"databaseUrl":"postgres://user@127.0.0.1/db","databasePasswordFile":"missing.password"}`)
	if _, _, err := loadOperatorConfig(config); err == nil {
		t.Fatal("missing password file accepted")
	}
	config = writePrivate(t, dir, "operator.json", `{"databaseUrl":"postgres://user@127.0.0.1/db","databasePasswordFile":"db.password","policy":{"like":0,"favorite":2,"discussion":3,"windowHours":168,"halfLifeHours":48,"smoothingK":20,"compression":"none","candidateLimit":100,"newAccountDays":7,"newAccountWeight":0.3}}`)
	if _, _, err := loadOperatorConfig(config); err == nil {
		t.Fatal("invalid policy accepted")
	}
}

func TestConnectionFailureIsSanitized(t *testing.T) {
	dir := t.TempDir()
	writePrivate(t, dir, "db.password", "private-secret-password\n")
	config := writePrivate(t, dir, "operator.json", `{"databaseUrl":"postgres://hnuhole_c_runtime@127.0.0.1:1/hnuhole_c?sslmode=disable&connect_timeout=1","databasePasswordFile":"db.password"}`)
	var stdout, stderr bytes.Buffer
	err := run([]string{"inspect", "--config", config}, &stdout, &stderr)
	if err == nil {
		t.Fatal("connection to closed port accepted")
	}
	if strings.Contains(err.Error(), "private-secret-password") {
		t.Fatalf("connection error exposed password: %v", err)
	}
}
