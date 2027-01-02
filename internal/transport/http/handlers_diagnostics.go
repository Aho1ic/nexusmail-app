package http

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// diagnostics answers with the report the owner can send along when something does not work. Not for API tokens.
func (s *Server) diagnostics(c *gin.Context) {
	if s.gateway.Diagnostics == nil {
		fail(c, http.StatusNotFound, "not_found", "this server writes no diagnostics report", nil)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="nexusmail-diagnostics.txt"`)
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(s.gateway.Diagnostics.Report(c.Request.Context())))
}
