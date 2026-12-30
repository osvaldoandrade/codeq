// Package health serves the endpoints an orchestrator, an operator and the
// other nodes of a cluster call without a token: the liveness and readiness
// probes and the version. None of them returns tenant data.
package health

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/peerreport"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Prober reports whether the node can serve its role. *readiness.State
// satisfies it.
type Prober interface {
	Probe(ctx context.Context) readiness.Report
}

// Version is the body of GET /version: the build of the running binary, the data
// format it reads and writes, the cluster the node belongs to, and where the node
// takes streams. The leader of a Raft cluster reads the same body from every member
// before it writes the record of the cluster, and the other nodes read it from the
// leader to name it to their clients (internal/peerreport).
type Version struct {
	buildinfo.Info
	clusterid.Report
	peerreport.Streams
}

// Handler answers the probes and the version request.
type Handler struct {
	prober  Prober
	version func() Version
}

// NewHandler builds the handler. version is read on every version request.
func NewHandler(prober Prober, version func() Version) *Handler {
	return &Handler{prober: prober, version: version}
}

// Live answers GET /livez with 200 whenever the process serves HTTP. It
// checks nothing else: a liveness probe restarts the process, and a restart
// repairs neither a store that fails nor a cluster without a leader.
func (h *Handler) Live(c *gin.Context) {
	noStore(c)
	c.JSON(http.StatusOK, gin.H{"status": readiness.StatusOK})
}

// Ready answers GET /readyz, and GET /healthz for probes that predate it:
// 200 while the node can serve its role, 503 not_ready otherwise. Either body
// has the status of the node and names each check and its result.
func (h *Handler) Ready(c *gin.Context) {
	noStore(c)
	report := h.prober.Probe(c.Request.Context())
	if report.Ready() {
		c.JSON(http.StatusOK, report)
		return
	}
	fields := gin.H{"status": report.Status}
	if len(report.Checks) > 0 {
		fields["checks"] = report.Checks
	}
	apierror.Write(c, domain.ErrNotReady, fields)
}

// Version answers GET /version.
func (h *Handler) Version(c *gin.Context) {
	noStore(c)
	c.JSON(http.StatusOK, h.version())
}

// noStore keeps an intermediary from answering a probe with an old state.
func noStore(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
}
