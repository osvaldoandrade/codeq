package ops

import (
	"encoding/json"
	"net/url"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The functions of the services and of the transports that no exported one shows
// the result of.

//go:linkname canonicalPayload github.com/osvaldoandrade/codeq/internal/server/http/tasks.canonicalPayload
func canonicalPayload(raw json.RawMessage) (string, error)

//go:linkname bindResults github.com/osvaldoandrade/codeq/internal/server/http/tasks.bindResults
func bindResults(c *gin.Context, req any) error

// resultJSON reads a result that a stream brings.
//
//go:linkname resultJSON github.com/osvaldoandrade/codeq/internal/server/grpc/worker.resultJSON
var resultJSON sonic.API

//go:linkname samePayload github.com/osvaldoandrade/codeq/internal/core/fanout.samePayload
func samePayload(left, right string) bool

//go:linkname errInvalidResultJSON github.com/osvaldoandrade/codeq/internal/server/grpc/worker.errInvalidResultJSON
var errInvalidResultJSON *domain.Error

//go:linkname taskPageSize github.com/osvaldoandrade/codeq/internal/services.pageSize
func taskPageSize(limit int) (int, error)

//go:linkname validateCreate github.com/osvaldoandrade/codeq/internal/services.validateCreate
func validateCreate(cmd domain.Command, webhook, idempotencyKey, deduplicationKey, taskID string) error

//go:linkname validateOutcome github.com/osvaldoandrade/codeq/internal/services.validateOutcome
func validateOutcome(req domain.SubmitResultRequest) error

//go:linkname keptArtifacts github.com/osvaldoandrade/codeq/internal/services.keptArtifacts
func keptArtifacts(artifacts []domain.ArtifactIn) []domain.ArtifactOut

//go:linkname closestSlots github.com/osvaldoandrade/codeq/internal/application/schedules.closestSlots
func closestSlots(rule schedule.Expression) time.Duration

//go:linkname untilNext github.com/osvaldoandrade/codeq/internal/application/schedules.untilNext
func untilNext(now time.Time, interval time.Duration) time.Duration

//go:linkname validPeerURL github.com/osvaldoandrade/codeq/internal/leaderforward.validPeerURL
func validPeerURL(raw string) bool

//go:linkname targetURL github.com/osvaldoandrade/codeq/internal/leaderforward.targetURL
func targetURL(peer string, original *url.URL) string

//go:linkname allowedTarget github.com/osvaldoandrade/codeq/internal/leaderforward.(*Forwarder).allowedTarget
func allowedTarget(f *leaderforward.Forwarder, addr string) bool

//go:linkname claimWaitSeconds github.com/osvaldoandrade/codeq/internal/leaderforward.claimWaitSeconds
func claimWaitSeconds(body []byte) int

//go:linkname withField github.com/osvaldoandrade/codeq/internal/leaderforward.withField
func withField(body []byte, field, value string) []byte

//go:linkname perCode github.com/osvaldoandrade/codeq/pkg/domain.perCode
var perCode []*domain.Error
