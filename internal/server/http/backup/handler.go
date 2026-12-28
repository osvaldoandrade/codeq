// Package backup serves the backup of a cluster over HTTP.
package backup

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	backupapp "github.com/osvaldoandrade/codeq/internal/application/backup"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/download"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
)

const contentType = "application/x-tar"

// Handler sends backups.
type Handler struct {
	service *backupapp.Service
	idle    time.Duration
}

// NewHandler returns the handler of a node. A client may pause for idle.
func NewHandler(service *backupapp.Service, idle time.Duration) *Handler {
	return &Handler{service: service, idle: idle}
}

// Take captures the cluster and sends the archive (package archive).
//
// Until the first byte every failure has an answer. After it a failure ends the
// connection: the archive is then without its end, which whoever reads it finds
// out even if the client does not look at the connection.
func (h *Handler) Take(c *gin.Context) {
	// The server notices that a client has left only once it has read the body.
	if _, err := io.Copy(io.Discard, c.Request.Body); err != nil {
		apierror.Write(c, apierror.Body(err))
		return
	}
	backup, err := h.service.Begin(c.Request.Context(), middleware.Subject(c))
	if err != nil {
		refuse(c, err)
		return
	}
	defer backup.Close()
	c.Header("Content-Type", contentType)
	c.Status(http.StatusOK)
	ctx := c.Request.Context()
	_ = download.Send(ctx, c.Writer, h.idle, func(out io.Writer) error { return backup.Send(ctx, out) })
}

func refuse(c *gin.Context, err error) {
	var split *backupapp.SplitError
	if errors.As(err, &split) {
		apierror.Write(c, err, gin.H{"leaders": split.Leaders})
		return
	}
	leaderforward.WriteError(c, err)
}
