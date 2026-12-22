package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/desarso/pageup/internal/api"
	"github.com/desarso/pageup/internal/client"
	"github.com/desarso/pageup/internal/protocol"
	"github.com/desarso/pageup/internal/server"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	runErr := fn()
	writer.Close()
	os.Stdout = original
	output, readErr := io.ReadAll(reader)
	reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(output), runErr
}

func startCLITestServer(t *testing.T) (endpoint, adminConfigPath, bobConfigPath, bobKeyID string, cleanup func()) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := json.Marshal([]api.Key{{
		Name:      "Admin laptop",
		PublicKey: protocol.EncodePublicKey(publicKey),
		Role:      server.RoleAdmin,
	}})
	if err != nil {
		t.Fatal(err)
	}
	service, err := server.New(server.Config{
		DataDir:       t.TempDir(),
		BootstrapKeys: string(bootstrap),
		Version:       "test",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:           time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(service.Handler())

	cfgDir := t.TempDir()
	adminCfg := client.Config{
		Version:    1,
		Endpoint:   httpServer.URL,
		KeyID:      protocol.KeyID(publicKey),
		PrivateKey: protocol.EncodePrivateKey(privateKey),
		Name:       "Admin laptop",
	}
	adminConfigPath = filepath.Join(cfgDir, "admin.json")
	if err := client.SaveConfig(adminConfigPath, adminCfg, true); err != nil {
		t.Fatal(err)
	}

	bobCfg, err := client.GenerateConfig(httpServer.URL, "Bob desktop")
	if err != nil {
		t.Fatal(err)
	}
	bobConfigPath = filepath.Join(cfgDir, "bob.json")
	if err := client.SaveConfig(bobConfigPath, bobCfg, true); err != nil {
		t.Fatal(err)
	}
	adminClient, err := client.New(adminCfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	bobPub, _ := bobCfg.PublicKey()
	bobKey, err := adminClient.AddKey(context.Background(), api.AddKeyRequest{
		Name:      bobCfg.Name,
		PublicKey: protocol.EncodePublicKey(bobPub),
		Role:      server.RoleUpload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return httpServer.URL, adminConfigPath, bobConfigPath, bobKey.ID, httpServer.Close
}

func TestCLIPrivateFilePageSiteGetAndShare(t *testing.T) {
	_, adminConfig, bobConfig, bobID, cleanup := startCLITestServer(t)
	defer cleanup()

	workDir := t.TempDir()
	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(previousDir) })

	// 1. Private file upload shared with Bob, fetched via `pageup get`.
	secretPath := filepath.Join(workDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("classified payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PAGEUP_CONFIG", adminConfig)
	fileURLOut, err := captureStdout(t, func() error {
		return run([]string{"--to", "Bob desktop", secretPath})
	})
	if err != nil {
		t.Fatalf("upload private file: %v", err)
	}
	fileURL := strings.TrimSpace(fileURLOut)

	resp, err := http.Get(fileURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("public GET private file = %d, want 404", resp.StatusCode)
	}

	// Bob downloads to a subdirectory.
	downloadDir := filepath.Join(workDir, "downloads")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PAGEUP_CONFIG", bobConfig)
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "-o", downloadDir, fileURL})
	}); err != nil {
		t.Fatalf("bob get file: %v", err)
	}
	savedFile := filepath.Join(downloadDir, "secret.txt")
	data, err := os.ReadFile(savedFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "classified payload" {
		t.Fatalf("saved file = %q", data)
	}
	info, err := os.Stat(savedFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("private file mode = %o, want 0600", info.Mode().Perm())
	}
	// Refuses overwrite without --force, succeeds with --force.
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "-o", savedFile, fileURL})
	}); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected overwrite error, got %v", err)
	}
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "--force", "-o", savedFile, fileURL})
	}); err != nil {
		t.Fatalf("get --force: %v", err)
	}
	// --stdout streams raw content cleanly.
	stdoutContent, err := captureStdout(t, func() error {
		return run([]string{"get", "--stdout", fileURL})
	})
	if err != nil || stdoutContent != "classified payload" {
		t.Fatalf("get --stdout = %q, %v", stdoutContent, err)
	}

	// 2. Inspect and modify access via `pageup share`.
	t.Setenv("PAGEUP_CONFIG", adminConfig)
	shareOut, err := captureStdout(t, func() error {
		return run([]string{"share", fileURL})
	})
	if err != nil {
		t.Fatalf("share inspect: %v", err)
	}
	if !strings.Contains(shareOut, "private") || !strings.Contains(shareOut, bobID) {
		t.Fatalf("unexpected share output:\n%s", shareOut)
	}
	if _, err := captureStdout(t, func() error {
		return run([]string{"share", "--remove", "Bob desktop", fileURL})
	}); err != nil {
		t.Fatalf("share remove bob: %v", err)
	}
	t.Setenv("PAGEUP_CONFIG", bobConfig)
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "--stdout", fileURL})
	}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 after removing bob, got %v", err)
	}

	// 3. Private multi-page site upload + get extraction + bare UUID fallback.
	siteDir := filepath.Join(workDir, "site-src")
	if err := os.MkdirAll(filepath.Join(siteDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<h1>Home</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "docs", "index.html"), []byte("<h1>Docs</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PAGEUP_CONFIG", adminConfig)
	siteOut, err := captureStdout(t, func() error {
		return run([]string{"--to", "all", siteDir})
	})
	if err != nil {
		t.Fatalf("upload private site: %v", err)
	}
	siteURL := strings.TrimSpace(siteOut)
	siteID := strings.Trim(strings.TrimPrefix(siteURL, strings.Split(siteURL, "/0")[0]+"/"), "/")

	t.Setenv("PAGEUP_CONFIG", bobConfig)
	extractedDir := filepath.Join(workDir, "extracted-site")
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "-o", extractedDir, siteID})
	}); err != nil {
		t.Fatalf("get private site by bare UUID: %v", err)
	}
	gotDocs, err := os.ReadFile(filepath.Join(extractedDir, "docs", "index.html"))
	if err != nil || string(gotDocs) != "<h1>Docs</h1>" {
		t.Fatalf("extracted docs = %q, %v", gotDocs, err)
	}
	zipDest := filepath.Join(workDir, "bundle.zip")
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "-o", zipDest, siteURL})
	}); err != nil {
		t.Fatalf("get private site as zip: %v", err)
	}
	zipBytes, err := os.ReadFile(zipDest)
	if err != nil || !bytes.HasPrefix(zipBytes, []byte("PK")) {
		t.Fatalf("saved zip invalid: %v", err)
	}
	if _, err := captureStdout(t, func() error {
		return run([]string{"get", "--stdout", siteURL})
	}); err == nil || !strings.Contains(err.Error(), "multi-page sites") {
		t.Fatalf("expected stdout error on site, got %v", err)
	}
}

func TestCLIPrivateFlagValidation(t *testing.T) {
	if err := run([]string{"--private", "--open", "report.html"}); err == nil || !strings.Contains(err.Error(), "--open") {
		t.Fatalf("expected --open + --private error, got %v", err)
	}
	if err := run([]string{"update", "--public", "--private", "019f620a-226d-7981-88d3-83da3b460b6c", "report.html"}); err == nil || !strings.Contains(err.Error(), "--public") {
		t.Fatalf("expected --public + --private error, got %v", err)
	}
	if err := run([]string{"share", "--to", "alice", "--add", "bob", "019f620a-226d-7981-88d3-83da3b460b6c"}); err == nil || !strings.Contains(err.Error(), "--to") {
		t.Fatalf("expected --to + --add error, got %v", err)
	}
	if err := run([]string{"share", "--public", "--add", "bob", "019f620a-226d-7981-88d3-83da3b460b6c"}); err == nil || !strings.Contains(err.Error(), "--public") {
		t.Fatalf("expected --public + --add error, got %v", err)
	}
}
