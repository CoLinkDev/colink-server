package handler

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"colink-server/internal/node"
	"colink-server/internal/node/registry"
)

type UsageApplier interface {
	ApplyUsage(event node.UsageEvent) error
	PendingCancellations(nodeID string) ([]node.TunnelCancellation, error)
	AcknowledgeCancellations(nodeID string, tunnelIDs []string) error
}

type InternalNodeHandler struct {
	registry *registry.Registry
	token    string
	usage    UsageApplier
}

func NewInternalRouter(log *zap.Logger, nodeRegistry *registry.Registry, token string, usage UsageApplier) *gin.Engine {
	handler := &InternalNodeHandler{registry: nodeRegistry, token: token, usage: usage}
	router := gin.New()
	router.Use(gin.Recovery(), middlewareLogger(log), func(c *gin.Context) { c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20) })
	v1 := router.Group("/internal/nodes/v1")
	v1.POST("/heartbeat", handler.Heartbeat)
	v1.POST("/usage", handler.Usage)
	return router
}

func middlewareLogger(log *zap.Logger) gin.HandlerFunc {
	if log == nil {
		log = zap.NewNop()
	}
	return func(c *gin.Context) {
		c.Next()
		if len(c.Errors) > 0 {
			log.Warn("internal API request failed", zap.String("path", c.Request.URL.Path), zap.Int("status", c.Writer.Status()))
		}
	}
}

func (h *InternalNodeHandler) Heartbeat(c *gin.Context) {
	var request node.HeartbeatRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	if !h.authorized(c) {
		c.Status(http.StatusUnauthorized)
		return
	}
	response, err := h.registry.Heartbeat(c.Request.Context(), request)
	if err != nil {
		c.Status(internalNodeStatus(err))
		return
	}
	if h.usage != nil {
		if err := h.usage.AcknowledgeCancellations(request.NodeID, request.CancelledTunnelIDs); err != nil {
			c.Status(internalNodeStatus(err))
			return
		}
		response.Cancellations, err = h.usage.PendingCancellations(request.NodeID)
		if err != nil {
			c.Status(internalNodeStatus(err))
			return
		}
	}
	c.JSON(http.StatusOK, response)
}

func (h *InternalNodeHandler) Usage(c *gin.Context) {
	var event node.UsageEvent
	if err := c.ShouldBindJSON(&event); err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	if !h.authorized(c) {
		c.Status(http.StatusUnauthorized)
		return
	}
	if h.usage == nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	if err := h.usage.ApplyUsage(event); err != nil {
		c.Status(internalNodeStatus(err))
		return
	}
	c.Status(http.StatusNoContent)
}

func internalNodeStatus(err error) int {
	switch {
	case errors.Is(err, node.ErrInvalidInput):
		return http.StatusBadRequest
	case errors.Is(err, node.ErrUnknownTunnel):
		return http.StatusNotFound
	case errors.Is(err, node.ErrAllocationMismatch):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func (h *InternalNodeHandler) authorized(c *gin.Context) bool {
	expected := h.token
	if expected == "" {
		return false
	}
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if !strings.HasPrefix(header, "Bearer ") {
		return false
	}
	provided := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	expectedHash := sha256.Sum256([]byte(expected))
	providedHash := sha256.Sum256([]byte(provided))
	return subtle.ConstantTimeCompare(providedHash[:], expectedHash[:]) == 1
}
