package hostkit_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/api"
	"github.com/open-rails/helpers/hostkit"
)

func TestAPIErrorIdentityAndImmutability(t *testing.T) {
	t.Parallel()

	sentinel := hostkit.NotFound("gallery_not_found", "gallery not found")
	wrapped := fmt.Errorf("load gallery: %w", sentinel.WithCause(sql.ErrNoRows).WithRequestID("req_123"))

	if !errors.Is(wrapped, sentinel) {
		t.Fatal("expected errors.Is(wrapped, sentinel) to be true")
	}
	if !errors.Is(wrapped, sql.ErrNoRows) {
		t.Fatal("expected errors.Is(wrapped, sql.ErrNoRows) via Unwrap")
	}
	if sentinel.Cause != nil || sentinel.RequestID != "" {
		t.Fatal("WithCause/WithRequestID mutated the original sentinel")
	}
}

func TestWriteErrorTypedEnvelopesAndScrubbing(t *testing.T) {
	t.Parallel()

	// 1. Typed ValidationError with Fields and sanitized Metadata.
	errVal := hostkit.ValidationError("Validation failed",
		hostkit.FieldError{Field: "email", Message: "is required"},
		hostkit.FieldError{Field: "title", Message: "must be at least 3 characters"},
	).WithMetadata(map[string]any{
		"limit":        10,                                 // allowlisted scalar -> kept
		"secret_token": "should-be-dropped",                // disallowed key -> dropped
		"field":        "pq: violates unique constraint x", // internal marker -> dropped
	}).WithRequestID("req_abc")

	rec := httptest.NewRecorder()
	hostkit.WriteError(rec, fmt.Errorf("handler: %w", errVal))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var env hostkit.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error.Type != api.TypeInvalidRequest ||
		env.Error.Code != "validation_failed" ||
		env.Error.Message != "Validation failed" ||
		env.Error.RequestID != "req_abc" ||
		len(env.Error.Fields) != 2 ||
		env.Error.Fields[0].Field != "email" {
		t.Fatalf("unexpected validation envelope: %+v", env)
	}
	if len(env.Error.Metadata) != 1 || env.Error.Metadata["limit"] != float64(10) {
		t.Fatalf("metadata not sanitized properly: %+v", env.Error.Metadata)
	}

	// 2. helpers/api *api.Error interoperability.
	coreErr := api.E(http.StatusForbidden, api.CodeResourceAccessDenied, "step-up required").
		WithParam("code").
		WithMetadata(map[string]any{"retry_after": 30})
	rec2 := httptest.NewRecorder()
	hostkit.WriteError(rec2, fmt.Errorf("auth: %w", coreErr))
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("coreErr status = %d, want 403", rec2.Code)
	}
	var env2 hostkit.ErrorEnvelope
	if err := json.Unmarshal(rec2.Body.Bytes(), &env2); err != nil {
		t.Fatalf("unmarshal coreErr: %v", err)
	}
	if env2.Error.Type != api.TypeAuthorization ||
		env2.Error.Code != string(api.CodeResourceAccessDenied) ||
		env2.Error.Param == nil || *env2.Error.Param != "code" ||
		env2.Error.Metadata["retry_after"] != float64(30) {
		t.Fatalf("unexpected coreErr envelope: %+v", env2)
	}

	// 3. Unknown error and 500 APIError are scrubbed (zero internal detail leaked).
	for _, secretErr := range []error{
		errors.New("pq: password authentication failed for user postgres"),
		hostkit.InternalError(errors.New("secret db error")).WithRequestID("req_500"),
		hostkit.NewAPIError(http.StatusInternalServerError, "db_crash", "internal stack trace").WithFields(hostkit.FieldError{Field: "sql", Message: "secret"}),
	} {
		rec3 := httptest.NewRecorder()
		hostkit.WriteError(rec3, secretErr)
		if rec3.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec3.Code)
		}
		var env3 hostkit.ErrorEnvelope
		if err := json.Unmarshal(rec3.Body.Bytes(), &env3); err != nil {
			t.Fatalf("unmarshal 500: %v", err)
		}
		if env3.Error.Type != api.TypeAPI ||
			env3.Error.Code != "internal_error" ||
			env3.Error.Message != "internal error" ||
			len(env3.Error.Fields) != 0 ||
			len(env3.Error.Metadata) != 0 {
			t.Fatalf("500 error not scrubbed: %+v", env3)
		}
	}
}

func TestErrorWriterTypedMatchersAndGin(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	errDuplicate := errors.New("duplicate key")
	ew := hostkit.NewErrorWriter(
		hostkit.MatchSentinel(sql.ErrNoRows, http.StatusNotFound, "resource_not_found", "resource not found"),
		hostkit.MatchSentinel(errDuplicate, http.StatusConflict, "resource_conflict", "already exists"),
	)

	// String containing "not found" without matching sentinel MUST NOT be sniffed!
	status, env := ew.Resolve(errors.New("item not found in cache"))
	if status != http.StatusInternalServerError || env.Error.Code != "internal_error" {
		t.Fatalf("must not string-sniff errors: status=%d env=%+v", status, env)
	}

	// Typed sentinel wrapped in fmt.Errorf matches cleanly.
	status, env = ew.Resolve(fmt.Errorf("query user: %w", sql.ErrNoRows))
	if status != http.StatusNotFound || env.Error.Code != "resource_not_found" {
		t.Fatalf("sentinel match failed: status=%d env=%+v", status, env)
	}

	// Gin writer writes JSON and aborts.
	r := gin.New()
	secondCalled := false
	r.GET("/test", func(c *gin.Context) {
		ew.WriteErrorGin(c, fmt.Errorf("insert: %w", errDuplicate))
	}, func(c *gin.Context) {
		secondCalled = true
	})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))
	if rec.Code != http.StatusConflict || secondCalled {
		t.Fatalf("Gin WriteError: code=%d secondCalled=%v body=%q", rec.Code, secondCalled, rec.Body.String())
	}
}
