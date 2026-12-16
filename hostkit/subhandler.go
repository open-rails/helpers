package hostkit

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// UnavailableHandler returns an http.Handler that always writes a canonical
// 503 Service Unavailable JSON error envelope with message.
func UnavailableHandler(message string) http.Handler {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "service unavailable"
	}
	errVal := ServiceUnavailable(msg)
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, errVal)
	})
}

// SubHandler returns handler when non-nil, or UnavailableHandler(unavailableMsg)
// when handler is nil.
func SubHandler(unavailableMsg string, handler http.Handler) http.Handler {
	if handler == nil {
		return UnavailableHandler(unavailableMsg)
	}
	return handler
}

// StrippedSubHandler returns http.StripPrefix(stripPrefix, handler) when
// handler is non-nil (and stripPrefix is non-empty), or UnavailableHandler
// when handler is nil.
func StrippedSubHandler(stripPrefix, unavailableMsg string, handler http.Handler) http.Handler {
	if handler == nil {
		return UnavailableHandler(unavailableMsg)
	}
	if stripPrefix == "" {
		return handler
	}
	return http.StripPrefix(stripPrefix, handler)
}

// MountSubHandler mounts handler onto group at prefix (both exact prefix when
// non-empty and prefix/*path). When handler is nil, every matched route answers
// with a canonical 503 JSON error envelope carrying unavailableMsg.
//
// Optional middleware run before the mounted handler (for example rate limits
// or auth checks).
func MountSubHandler(group gin.IRoutes, prefix, unavailableMsg string, handler http.Handler, middleware ...gin.HandlerFunc) {
	mountSubHandler(group, prefix, "", unavailableMsg, handler, middleware...)
}

// MountStrippedSubHandler mounts handler like MountSubHandler, stripping
// stripPrefix from the request URL before delegating when handler is non-nil.
func MountStrippedSubHandler(group gin.IRoutes, prefix, stripPrefix, unavailableMsg string, handler http.Handler, middleware ...gin.HandlerFunc) {
	mountSubHandler(group, prefix, stripPrefix, unavailableMsg, handler, middleware...)
}

func mountSubHandler(group gin.IRoutes, prefix, stripPrefix, unavailableMsg string, handler http.Handler, middleware ...gin.HandlerFunc) {
	if group == nil {
		return
	}
	target := StrippedSubHandler(stripPrefix, unavailableMsg, handler)
	wrapped := gin.WrapH(target)

	chain := make([]gin.HandlerFunc, 0, len(middleware)+1)
	chain = append(chain, middleware...)
	chain = append(chain, wrapped)

	cleanPrefix := strings.TrimRight(strings.TrimSpace(prefix), "/")
	if cleanPrefix != "" && !strings.HasPrefix(cleanPrefix, "/") {
		cleanPrefix = "/" + cleanPrefix
	}

	if cleanPrefix != "" {
		group.Any(cleanPrefix, chain...)
	}
	group.Any(cleanPrefix+"/*path", chain...)
}
