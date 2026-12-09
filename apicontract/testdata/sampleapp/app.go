package sampleapp

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const MountPath = "/billing"

type ErrorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Author struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

type Item struct {
	ID        uuid.UUID         `json:"id"`
	Title     string            `json:"title"`
	CreatedAt time.Time         `json:"created_at"`
	Author    *Author           `json:"author"`
	Metadata  map[string]string `json:"metadata"`
	Tags      []string          `json:"tags,omitempty"`
}

type Page[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
}

type ItemPath struct {
	ID uuid.UUID `uri:"id" binding:"required,uuid"`
}

type ListQuery struct {
	Limit  int    `form:"limit,default=20" binding:"min=1,max=100"`
	SortBy string `form:"sort" binding:"oneof=new popular"`
}

type CreateItemRequest struct {
	Title    string  `json:"title" binding:"required" validate:"min=3,max=80"`
	Category string  `json:"category" binding:"required,oneof=art comic"`
	Note     *string `json:"note" binding:"required"`
}

func (r CreateItemRequest) Validate() error {
	return ValidateStruct(r)
}

func ValidateStruct(_ any) error { return nil }

func Bind3[P, Q, B any](_ *gin.Context, _ *P, _ *Q, _ *B) bool { return true }

type MiddlewareFactory struct{}

func (m *MiddlewareFactory) Optional() gin.HandlerFunc      { return func(*gin.Context) {} }
func (m *MiddlewareFactory) Authenticated() gin.HandlerFunc { return func(*gin.Context) {} }
func (m *MiddlewareFactory) StepUp() gin.HandlerFunc        { return func(*gin.Context) {} }
func (m *MiddlewareFactory) RequirePermission(string) gin.HandlerFunc {
	return func(*gin.Context) {}
}
func (m *MiddlewareFactory) RateLimit(string) gin.HandlerFunc { return func(*gin.Context) {} }
func (m *MiddlewareFactory) Language() gin.HandlerFunc        { return func(*gin.Context) {} }
func (m *MiddlewareFactory) ErrorNormalizer() gin.HandlerFunc { return func(*gin.Context) {} }

func (m *MiddlewareFactory) AdminGate() gin.HandlerFunc {
	return m.RequirePermission("root:admin:manage")
}

type AuthConfig struct {
	Exclude []string
}

func AuthHTTPConfig() AuthConfig {
	return AuthConfig{
		Exclude: []string{"POST /v1/legacy", "GET /v1/debug"},
	}
}

func MountExternal(_ gin.IRoutes) {}

type ServerInterface interface {
	ListItems(c *gin.Context)
}

type Server struct {
	engine *gin.Engine
	mw     *MiddlewareFactory
}

func (s *Server) SetupRoutes() {
	s.engine.GET("/healthz", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})

	s.engine.Match([]string{"GET", "HEAD"}, "/.well-known/status", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	s.engine.GET("/old", staticRedirect("/new"))

	api := s.engine.Group("/api/v1")
	api.Use(s.mw.Language(), s.mw.ErrorNormalizer())

	var iface ServerInterface = s
	api.GET("/items", s.mw.Optional(), s.mw.RateLimit("items_read"), iface.ListItems)
	api.GET("/items/:id", s.GetItem)
	api.POST("/items", s.mw.Authenticated(), s.mw.StepUp(), s.CreateItem)
	api.POST("/items/:id/upload", s.mw.Authenticated(), s.UploadItem)
	api.GET("/items/:id/export", s.ExportItem)

	permGroup := func(perm string) gin.IRoutes {
		return api.Group("/admin").Use(s.mw.RequirePermission(perm))
	}
	permGroup("root:items:delete").DELETE("/items/:id", s.DeleteItem)

	admin := api.Group("/admin", s.mw.AdminGate())
	admin.GET("/stats", s.AdminStats)

	api.Any("/upstream/*path", gin.WrapH(http.NotFoundHandler()))
	MountExternal(s.engine)

	s.engine.NoRoute(func(c *gin.Context) {
		c.Status(http.StatusNotFound)
	})
}

func staticRedirect(target string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Redirect(http.StatusMovedPermanently, target)
	}
}

func (s *Server) ListItems(c *gin.Context) {
	var q ListQuery
	_ = c.ShouldBindQuery(&q)
	_ = c.DefaultQuery("cursor", "")
	_ = c.QueryArray("tag")
	c.JSON(http.StatusOK, Page[Item]{})
}

func (s *Server) GetItem(c *gin.Context) {
	var p ItemPath
	if !Bind3[ItemPath, struct{}, struct{}](c, &p, nil, nil) {
		writeError(c, http.StatusBadRequest, "bad_id")
		return
	}
	b, _ := json.Marshal(Item{})
	c.Data(http.StatusOK, "application/json; charset=utf-8", b)
}

func (s *Server) CreateItem(c *gin.Context) {
	var req CreateItemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "invalid")
		return
	}
	if err := req.Validate(); err != nil {
		writeError(c, http.StatusUnprocessableEntity, "invalid")
		return
	}
	c.JSON(http.StatusCreated, Item{})
}

func (s *Server) UploadItem(c *gin.Context) {
	_ = c.Param("id")
	_ = c.PostForm("caption")
	_, _ = c.FormFile("file")
	c.Status(http.StatusNoContent)
}

func (s *Server) ExportItem(c *gin.Context) {
	_ = c.Param("id")
	c.Data(http.StatusOK, "text/csv; charset=utf-8", nil)
}

func (s *Server) DeleteItem(c *gin.Context) {
	_ = c.Param("id")
	c.Status(http.StatusNoContent)
}

func (s *Server) AdminStats(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func writeError(c *gin.Context, status int, code string) {
	c.JSON(status, ErrorEnvelope{Code: code})
}
