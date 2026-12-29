package domain

const (
	maxConcurrencyKeyLength = 128
	// MaxConcurrencyLimit is the highest concurrencyLimit a task can have.
	MaxConcurrencyLimit = 10_000
)

// Requests the server refuses with invalid_request because of the concurrency
// fields of a create.
var (
	// ErrInvalidConcurrencyKey rejects a concurrencyKey outside the allowed
	// shape, which is the one of a task ID with fewer characters.
	ErrInvalidConcurrencyKey = ErrInvalidRequest.Withf("invalid 'concurrencyKey' (1-128 characters from [A-Za-z0-9._:@+-], starting with a letter or digit)")
	// ErrInvalidConcurrencyLimit rejects a concurrencyLimit outside its range.
	ErrInvalidConcurrencyLimit = ErrInvalidRequest.Withf("invalid 'concurrencyLimit' (must be between 1 and 10000)")
	// ErrConcurrencyLimitWithoutKey rejects a limit that applies to nothing.
	ErrConcurrencyLimitWithoutKey = ErrInvalidRequest.Withf("'concurrencyLimit' needs a 'concurrencyKey'")
	// ErrTaskIDWithConcurrencyKey rejects a named task with a concurrency key on
	// a store with several shards. All tasks of a key live in one shard, and the
	// ID of a task says which shard that is.
	ErrTaskIDWithConcurrencyKey = ErrInvalidRequest.Withf("'taskId' and 'concurrencyKey' are mutually exclusive on a server with more than one shard")
)

// ValidateConcurrency checks the concurrency fields a client gives a task: no
// key and no limit, or a valid key with a limit of 1 to 10000, where 0 leaves
// the limit to the topic.
func ValidateConcurrency(key string, limit int) error {
	switch {
	case key == "" && limit != 0:
		return ErrConcurrencyLimitWithoutKey
	case key != "" && (len(key) > maxConcurrencyKeyLength || !validName(key)):
		return ErrInvalidConcurrencyKey
	case limit < 0 || limit > MaxConcurrencyLimit:
		return ErrInvalidConcurrencyLimit
	}
	return nil
}
