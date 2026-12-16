package hostkit

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/api"
)

// FieldError describes a validation or input failure on a specific request field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// APIError is the canonical typed HTTP error for host applications.
//
// Handlers return or pass *APIError (or wrap it with fmt.Errorf("%w", ...))
// and WriteError renders it via errors.As / errors.Is with zero string
// sniffing and zero response-buffering JSON re-parsing.
type APIError struct {
	Status    int            `json:"-"`
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Fields    []FieldError   `json:"fields,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	RequestID string         `json:"request_id,omitempty"`
	Cause     error          `json:"-"`
}

// ErrorBody is the object rendered under the canonical envelope's "error" key.
// It extends helpers/api's ErrorObject with optional structured Fields while
// keeping identical wire fields (type, code, message, param, request_id, metadata).
type ErrorBody struct {
	Type      api.Type       `json:"type"`
	Code      string         `json:"code,omitempty"`
	Message   string         `json:"message"`
	Param     *string        `json:"param,omitempty"`
	Fields    []FieldError   `json:"fields,omitempty"`
	RequestID string         `json:"request_id,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// ErrorEnvelope is the canonical JSON wire body: {"error":{...}}.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

// Error implements error.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		if e.Message != "" {
			return e.Message + ": " + e.Cause.Error()
		}
		return e.Cause.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// Unwrap exposes Cause for errors.Is and errors.As traversal.
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is matches any *APIError carrying the same non-empty Code.
func (e *APIError) Is(target error) bool {
	if e == nil {
		return false
	}
	t, ok := target.(*APIError)
	return ok && t != nil && t.Code != "" && t.Code == e.Code
}

// WithCause returns a shallow copy of e wrapping cause.
func (e *APIError) WithCause(cause error) *APIError {
	cp := e.clone()
	cp.Cause = cause
	return cp
}

// WithFields returns a shallow copy of e with field errors attached.
func (e *APIError) WithFields(fields ...FieldError) *APIError {
	cp := e.clone()
	if len(fields) > 0 {
		cp.Fields = append([]FieldError(nil), fields...)
	} else {
		cp.Fields = nil
	}
	return cp
}

// WithMetadata returns a shallow copy of e with sanitized metadata merged in.
func (e *APIError) WithMetadata(m map[string]any) *APIError {
	cp := e.clone()
	merged := make(map[string]any, len(e.Metadata)+len(m))
	for k, v := range e.Metadata {
		merged[k] = v
	}
	for k, v := range m {
		merged[k] = v
	}
	cp.Metadata = api.SanitizeMetadata(merged)
	return cp
}

// WithRequestID returns a shallow copy of e carrying requestID.
func (e *APIError) WithRequestID(requestID string) *APIError {
	cp := e.clone()
	cp.RequestID = requestID
	return cp
}

func (e *APIError) clone() *APIError {
	if e == nil {
		return &APIError{}
	}
	cp := *e
	if len(e.Fields) > 0 {
		cp.Fields = append([]FieldError(nil), e.Fields...)
	}
	if len(e.Metadata) > 0 {
		cp.Metadata = make(map[string]any, len(e.Metadata))
		for k, v := range e.Metadata {
			cp.Metadata[k] = v
		}
	}
	return &cp
}

// NewAPIError constructs a typed *APIError.
func NewAPIError(status int, code, message string) *APIError {
	return &APIError{
		Status:  status,
		Code:    code,
		Message: message,
	}
}

// BadRequest creates a 400 *APIError.
func BadRequest(code, message string) *APIError {
	if code == "" {
		code = string(api.CodeInvalidParam)
	}
	return NewAPIError(http.StatusBadRequest, code, message)
}

// ValidationError creates a 400 validation_failed *APIError with field details.
func ValidationError(message string, fields ...FieldError) *APIError {
	if message == "" {
		message = "validation failed"
	}
	return NewAPIError(http.StatusBadRequest, "validation_failed", message).WithFields(fields...)
}

// Unauthorized creates a 401 *APIError.
func Unauthorized(code, message string) *APIError {
	if code == "" {
		code = string(api.CodeAuthenticationRequired)
	}
	if message == "" {
		message = "authentication required"
	}
	return NewAPIError(http.StatusUnauthorized, code, message)
}

// Forbidden creates a 403 *APIError.
func Forbidden(code, message string) *APIError {
	if code == "" {
		code = string(api.CodeResourceAccessDenied)
	}
	if message == "" {
		message = "forbidden"
	}
	return NewAPIError(http.StatusForbidden, code, message)
}

// NotFound creates a 404 *APIError.
func NotFound(code, message string) *APIError {
	if code == "" {
		code = string(api.CodeResourceNotFound)
	}
	if message == "" {
		message = "not found"
	}
	return NewAPIError(http.StatusNotFound, code, message)
}

// Conflict creates a 409 *APIError.
func Conflict(code, message string) *APIError {
	if code == "" {
		code = string(api.CodeResourceConflict)
	}
	if message == "" {
		message = "conflict"
	}
	return NewAPIError(http.StatusConflict, code, message)
}

// TooManyRequests creates a 429 *APIError.
func TooManyRequests(code, message string) *APIError {
	if code == "" {
		code = string(api.CodeRateLimitExceeded)
	}
	if message == "" {
		message = "too many requests"
	}
	return NewAPIError(http.StatusTooManyRequests, code, message)
}

// ServiceUnavailable creates a 503 *APIError.
func ServiceUnavailable(message string) *APIError {
	if message == "" {
		message = "service unavailable"
	}
	return NewAPIError(http.StatusServiceUnavailable, string(api.CodeServiceUnavailable), message)
}

// InternalError creates a 500 *APIError wrapping cause. Its cause and internal
// details are never rendered onto the wire.
func InternalError(cause error) *APIError {
	return &APIError{
		Status:  http.StatusInternalServerError,
		Code:    string(api.CodeInternalError),
		Message: "internal error",
		Cause:   cause,
	}
}

// ErrorMatcher maps a typed domain or driver error onto an *APIError using
// errors.Is / errors.As without string sniffing.
type ErrorMatcher func(err error) (*APIError, bool)

// MatchSentinel builds an ErrorMatcher that matches target via errors.Is.
func MatchSentinel(target error, status int, code, message string) ErrorMatcher {
	return func(err error) (*APIError, bool) {
		if target != nil && errors.Is(err, target) {
			return &APIError{
				Status:  status,
				Code:    code,
				Message: message,
				Cause:   err,
			}, true
		}
		return nil, false
	}
}

// ErrorWriter resolves errors into canonical HTTP responses using typed
// errors.As / errors.Is checks and optional startup-registered matchers.
type ErrorWriter struct {
	matchers []ErrorMatcher
}

// NewErrorWriter builds an ErrorWriter with typed domain error matchers
// evaluated in registration order when an error is neither *APIError nor *api.Error.
func NewErrorWriter(matchers ...ErrorMatcher) *ErrorWriter {
	filtered := make([]ErrorMatcher, 0, len(matchers))
	for _, m := range matchers {
		if m != nil {
			filtered = append(filtered, m)
		}
	}
	return &ErrorWriter{matchers: filtered}
}

var defaultErrorWriter = &ErrorWriter{}

// ResolveError translates err into its HTTP status and canonical ErrorEnvelope
// using errors.As (*APIError, *api.Error). Any unclassified error or 500 error
// is scrubbed to a generic 500 internal_error envelope.
func ResolveError(err error) (int, ErrorEnvelope) {
	return defaultErrorWriter.Resolve(err)
}

// WriteError writes err as the canonical JSON ErrorEnvelope over net/http.
func WriteError(w http.ResponseWriter, err error) {
	defaultErrorWriter.WriteError(w, err)
}

// WriteErrorGin writes err as the canonical JSON ErrorEnvelope through Gin and
// aborts further middleware execution.
func WriteErrorGin(c *gin.Context, err error) {
	defaultErrorWriter.WriteErrorGin(c, err)
}

// Resolve translates err into its HTTP status and canonical ErrorEnvelope.
func (ew *ErrorWriter) Resolve(err error) (int, ErrorEnvelope) {
	if err == nil {
		return internalErrorEnvelope("")
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return envelopeFromAPIError(apiErr)
	}

	var coreErr *api.Error
	if errors.As(err, &coreErr) && coreErr != nil {
		return envelopeFromCoreError(coreErr)
	}

	if ew != nil {
		for _, match := range ew.matchers {
			if mapped, ok := match(err); ok && mapped != nil {
				return envelopeFromAPIError(mapped)
			}
		}
	}

	return internalErrorEnvelope("")
}

// WriteError writes err as the canonical JSON ErrorEnvelope over net/http.
func (ew *ErrorWriter) WriteError(w http.ResponseWriter, err error) {
	status, env := ew.Resolve(err)
	writeJSONEnvelope(w, status, env)
}

// WriteErrorGin writes err as the canonical JSON ErrorEnvelope through Gin and
// aborts the request chain.
func (ew *ErrorWriter) WriteErrorGin(c *gin.Context, err error) {
	ew.WriteError(c.Writer, err)
	c.Abort()
}

func envelopeFromAPIError(e *APIError) (int, ErrorEnvelope) {
	status := e.Status
	if status == 0 || status == http.StatusInternalServerError {
		return internalErrorEnvelope(e.RequestID)
	}

	code := e.Code
	if code == "" {
		code = string(api.CodeForStatus(status))
	}
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(status)
	}

	var fields []FieldError
	if len(e.Fields) > 0 {
		fields = append([]FieldError(nil), e.Fields...)
	}

	return status, ErrorEnvelope{
		Error: ErrorBody{
			Type:      api.TypeForStatus(status),
			Code:      code,
			Message:   msg,
			Fields:    fields,
			RequestID: e.RequestID,
			Metadata:  api.SanitizeMetadata(e.Metadata),
		},
	}
}

func envelopeFromCoreError(e *api.Error) (int, ErrorEnvelope) {
	status, coreEnv := api.EnvelopeFor(e)
	if status == http.StatusInternalServerError {
		return internalErrorEnvelope(coreEnv.Error.RequestID)
	}
	return status, ErrorEnvelope{
		Error: ErrorBody{
			Type:      coreEnv.Error.Type,
			Code:      string(coreEnv.Error.Code),
			Message:   coreEnv.Error.Message,
			Param:     coreEnv.Error.Param,
			RequestID: coreEnv.Error.RequestID,
			Metadata:  coreEnv.Error.Metadata,
		},
	}
}

func internalErrorEnvelope(requestID string) (int, ErrorEnvelope) {
	return http.StatusInternalServerError, ErrorEnvelope{
		Error: ErrorBody{
			Type:      api.TypeAPI,
			Code:      string(api.CodeInternalError),
			Message:   "internal error",
			RequestID: requestID,
		},
	}
}

var hdrJSONContentType = cap1("application/json; charset=utf-8")

func writeJSONEnvelope(w http.ResponseWriter, status int, env ErrorEnvelope) {
	w.Header()["Content-Type"] = hdrJSONContentType
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(env)
}
