package handler

import (
	"github.com/gin-gonic/gin"

	"colink-server/internal/middleware"
	"colink-server/internal/tunnel/coordinator"
	"colink-server/internal/ws"
)

type TunnelHandler struct {
	coordinator *coordinator.Coordinator
	hub         *ws.Hub
}

func NewTunnelHandler(service *coordinator.Coordinator) *TunnelHandler {
	return &TunnelHandler{coordinator: service}
}

func (h *TunnelHandler) SetHub(hub *ws.Hub) { h.hub = hub }

func (h *TunnelHandler) Availability(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if c.Request.ContentLength != 0 || c.Request.URL.RawQuery != "" {
		writeError(c, newInvalidRequestBodyError())
		return
	}
	result, err := h.coordinator.Availability(userIDFromContext(c))
	if err != nil {
		writeError(c, err)
		return
	}
	success(c, result)
}

func (h *TunnelHandler) Allocate(c *gin.Context) {
	if c.Request.URL.RawQuery != "" {
		writeError(c, newInvalidRequestBodyError())
		return
	}
	var request coordinator.AllocateRequest
	if !bindJSON(c, &request) {
		return
	}
	deviceID := middleware.SignedDeviceID(c)
	peerIP := ""
	if h.hub != nil {
		if peer := h.hub.ClientForDevice(userIDFromContext(c), request.PeerDeviceID); peer != nil {
			peerIP = peer.ClientIP()
		}
	}
	result, err := h.coordinator.AllocateFrom(userIDFromContext(c), deviceID, request, c.ClientIP(), peerIP)
	if err != nil {
		writeError(c, err)
		return
	}
	success(c, result)
}

func (h *TunnelHandler) Cancel(c *gin.Context) {
	if c.Request.ContentLength != 0 || c.Request.URL.RawQuery != "" {
		writeError(c, newInvalidRequestBodyError())
		return
	}
	if err := h.coordinator.Cancel(userIDFromContext(c), c.Param("tunnelId"), middleware.SignedDeviceID(c)); err != nil {
		writeError(c, err)
		return
	}
	success(c, nil)
}

func (h *TunnelHandler) Ticket(c *gin.Context) {
	if c.Request.ContentLength != 0 || c.Request.URL.RawQuery != "" {
		writeError(c, newInvalidRequestBodyError())
		return
	}
	result, err := h.coordinator.Ticket(userIDFromContext(c), c.Param("tunnelId"), middleware.SignedDeviceID(c))
	if err != nil {
		writeError(c, err)
		return
	}
	success(c, result)
}
