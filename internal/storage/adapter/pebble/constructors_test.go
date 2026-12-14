package pebble

import "time"

// The helpers below keep test set-up to one line. A constructor error in a
// test is a broken fixture, so they panic instead of threading an error
// through every caller; production code uses the error-returning forms.

func NewTaskRepository(db *DB, tz *time.Location, backoffPolicy string, backoffBaseSeconds, backoffMaxSeconds int) *TaskRepository {
	return newTaskRepository(db, tz, backoffPolicy, backoffBaseSeconds, backoffMaxSeconds, maxHintsPerQueue)
}

func newTaskRepository(db *DB, tz *time.Location, backoffPolicy string, backoffBaseSeconds, backoffMaxSeconds, hintCap int) *TaskRepository {
	repo, err := openTaskRepository(db, tz, backoffPolicy, backoffBaseSeconds, backoffMaxSeconds, hintCap)
	if err != nil {
		panic(err)
	}
	return repo
}

func mustShardedTasks(shards []*TaskRepository) *ShardedTaskRepository {
	repo, err := NewShardedTaskRepository(shards)
	if err != nil {
		panic(err)
	}
	return repo
}

func mustShardedResults(shards []*ResultRepository) *ShardedResultRepository {
	repo, err := NewShardedResultRepository(shards)
	if err != nil {
		panic(err)
	}
	return repo
}
