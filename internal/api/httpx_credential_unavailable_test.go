package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/org"
)

func assertWriteErrCredentialUnavailable(t *testing.T, cause error, forbidden ...string) {
	t.Helper()
	if !errors.Is(cause, domain.ErrCredentialUnavailable) {
		t.Fatalf("test fixture no longer wraps domain.ErrCredentialUnavailable: %v", cause)
	}

	// Capture everything writeErr logs. A decrypt failure can carry credential
	// material in its chain, so the log side of this boundary is part of the
	// same contract as the response body.
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))
	defer slog.SetDefault(previous)

	rec := httptest.NewRecorder()
	writeErr(rec, cause)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response body: %v", err)
	}
	if body.Error.Code != "unavailable" {
		t.Errorf("error.code = %q, want %q", body.Error.Code, "unavailable")
	}
	const genericMessage = "model provider credential is unavailable"
	if body.Error.Message != genericMessage {
		t.Errorf("error.message = %q, want the exact generic message %q", body.Error.Message, genericMessage)
	}
	logged := logs.String()
	if logged == "" {
		t.Error("writeErr logged nothing for a credential-unavailable error; the failure must stay observable server-side")
	}
	for _, marker := range append(forbidden, cause.Error()) {
		if strings.Contains(rec.Body.String(), marker) {
			t.Errorf("response leaked forbidden credential material %q: %s", marker, rec.Body.String())
		}
		if strings.Contains(logged, marker) {
			t.Errorf("log leaked forbidden credential material %q: %s", marker, logged)
		}
	}
}

func TestWriteErrCredentialUnavailableIsSafeServiceUnavailable(t *testing.T) {
	const (
		plaintextMarker = "plaintext-provider-credential-secret-marker"
		blobMarker      = "encrypted-provider-blob-secret-marker"
	)
	cause := fmt.Errorf(
		"failed to decrypt model provider credential: %w; plaintext=%s; encrypted_blob=%s",
		domain.ErrCredentialUnavailable,
		plaintextMarker,
		blobMarker,
	)
	assertWriteErrCredentialUnavailable(t, cause, plaintextMarker, blobMarker)

	mixedCause := fmt.Errorf(
		"failed to decrypt model provider credential: %w; authorization: %w; plaintext=%s",
		org.ErrConflictf("reservation expired"),
		domain.ErrCredentialUnavailable,
		plaintextMarker,
	)
	var domainErr *org.Error
	if !errors.As(mixedCause, &domainErr) {
		t.Fatal("mixed credential fixture does not contain an *org.Error")
	}
	assertWriteErrCredentialUnavailable(t, mixedCause, plaintextMarker)
}
