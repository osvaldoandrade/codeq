package pebble

import (
	"context"
	"encoding/base64"
	"errors"
	"hash/fnv"
	"strings"
	"sync"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ShardedResultRepository routes by task ID across N per-shard
// ResultRepository instances. Phase 8 wrapper that pairs with
// ShardedTaskRepository — task body lives on a specific shard, and
// every read and completion of it lands there too.
type ShardedResultRepository struct {
	shards []*ResultRepository
}

// NewShardedResultRepository builds the wrapper over per-shard repositories.
// It needs at least one shard.
func NewShardedResultRepository(shards []*ResultRepository) (*ShardedResultRepository, error) {
	if len(shards) == 0 {
		return nil, errors.New("pebble: ShardedResultRepository requires at least one shard")
	}
	return &ShardedResultRepository{shards: shards}, nil
}

func (s *ShardedResultRepository) shardOf(key string) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % uint64(len(s.shards))) // #nosec G115 -- modulo bounds the shard index.
}

func (s *ShardedResultRepository) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	return s.shards[s.shardOf(id)].GetTask(ctx, id)
}

func (s *ShardedResultRepository) GetTaskAndResult(ctx context.Context, id string) (*domain.Task, *domain.ResultRecord, error) {
	return s.shards[s.shardOf(id)].GetTaskAndResult(ctx, id)
}

func (s *ShardedResultRepository) GetResult(ctx context.Context, id string) (*domain.ResultRecord, error) {
	return s.shards[s.shardOf(id)].GetResult(ctx, id)
}

// Finish routes to the shard that owns the task.
func (s *ShardedResultRepository) Finish(ctx context.Context, submission coretask.Submission) (coretask.Finished, error) {
	return s.shards[s.shardOf(submission.Result.TaskID)].Finish(ctx, submission)
}

// FinishMany finishes the tasks of each shard together. The shards commit in
// parallel and independently of each other: one that fails answers for its own
// tasks only.
func (s *ShardedResultRepository) FinishMany(ctx context.Context, submissions []coretask.Submission) []coretask.Finished {
	positions := make(map[int][]int, len(s.shards))
	for i, submission := range submissions {
		shard := s.shardOf(submission.Result.TaskID)
		positions[shard] = append(positions[shard], i)
	}
	out := make([]coretask.Finished, len(submissions))
	var wg sync.WaitGroup
	for shard, at := range positions {
		wg.Go(func() {
			part := make([]coretask.Submission, len(at))
			for j, i := range at {
				part[j] = submissions[i]
			}
			for j, finished := range s.shards[shard].FinishMany(ctx, part) {
				out[at[j]] = finished
			}
		})
	}
	wg.Wait()
	return out
}

// DecodeBase64 decodes the content of an artifact. It involves no shard.
func (s *ShardedResultRepository) DecodeBase64(str string) ([]byte, error) {
	if m := len(str) % 4; m != 0 {
		str += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(str)
}

// Compile-time check.
var _ repository.ResultRepository = (*ShardedResultRepository)(nil)
