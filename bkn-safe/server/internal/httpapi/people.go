// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
)

const maxContactIDs = 200

// registerPeople mounts the colleague search any signed-in user may call.
func registerPeople(g *gin.RouterGroup, dir *directory.Service) {
	g.GET("/people", func(c *gin.Context) {
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		limit := atoiDefault(c.Query("limit"), directory.MaxPeople)
		if limit < 1 || limit > directory.MaxPeople {
			limit = directory.MaxPeople
		}
		people, err := dir.SearchPeople(c.Request.Context(), query, limit)
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"entries": people})
	})
}

// registerUserContacts mounts the lookup notifications are sent out with.
// ClusterIP-only and tokenless, like /directory: never route it through the
// gateway.
func registerUserContacts(r *gin.Engine, dir *directory.Service) {
	r.POST("/api/safe/in/v1/users/contacts", func(c *gin.Context) {
		var req struct {
			IDs []string `json:"ids"`
		}
		if !bind(c, &req) {
			return
		}
		if len(req.IDs) > maxContactIDs {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		contacts, err := dir.Contacts(c.Request.Context(), req.IDs)
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"entries": contacts})
	})
}
