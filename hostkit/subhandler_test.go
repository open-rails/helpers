package hostkit_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func TestMountSubHandler(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	r := gin.New()
	v1 := r.Group("/api/v1")

	// 1. Nil handler answers canonical 503 JSON error envelope.
	hostkit.MountSubHandler(v1, "/contentkit", "content is unavailable", nil)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/contentkit/items/1", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil subhandler status = %d, want 503", rec.Code)
	}
	var env hostkit.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal 503 body: %v (body=%q)", err, rec.Body.String())
	}
	if env.Error.Code != "service_unavailable" || env.Error.Message != "content is unavailable" {
		t.Fatalf("unexpected 503 envelope: %+v", env)
	}

	// 2. Non-nil stripped sub-handler with middleware runs middleware and strips prefix.
	mwRan := false
	sub := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(req.URL.Path))
	})
	hostkit.MountStrippedSubHandler(v1, "/inbox", "/api/v1/inbox", "inbox unavailable", sub, func(c *gin.Context) {
		mwRan = true
		c.Next()
	})

	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/inbox/me/unread", nil))
	if rec2.Code != http.StatusOK || !mwRan || rec2.Body.String() != "/me/unread" {
		t.Fatalf("stripped subhandler: code=%d mwRan=%v body=%q", rec2.Code, mwRan, rec2.Body.String())
	}
}
