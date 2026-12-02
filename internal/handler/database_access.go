package handler

import (
	"net/http"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/gin-gonic/gin"
)

type DatabaseAccessHandler struct {
	service *service.DatabaseAccess
}

func (h *DatabaseAccessHandler) Preview(c *gin.Context) {
	var request struct {
		ResourceIDs []string               `json:"resource_ids"`
		Settings    map[string]interface{} `json:"settings"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid database preview request"})
		return
	}
	result, err := h.service.PreviewDatabaseRows(c.Request.Context(), c.Param("id"), request.ResourceIDs, request.Settings)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func NewDatabaseAccessHandler(svc *service.DatabaseAccess) *DatabaseAccessHandler {
	return &DatabaseAccessHandler{service: svc}
}

func (h *DatabaseAccessHandler) GenerateSQL(c *gin.Context) {
	var request struct {
		Question string `json:"question"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid SQL generation request"})
		return
	}
	draft, err := h.service.GenerateDatabaseSQL(c.Request.Context(), c.Param("id"), request.Question)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": draft})
}

func (h *DatabaseAccessHandler) Query(c *gin.Context) {
	var request struct {
		SQL      string `json:"sql"`
		Question string `json:"question"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid database query request"})
		return
	}
	result, err := h.service.QueryDatabase(c.Request.Context(), c.Param("id"), request.SQL, request.Question)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}
