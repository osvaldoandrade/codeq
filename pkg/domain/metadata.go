package domain

import (
	"context"
	"maps"
	"slices"
	"strings"
)

// Bounds of the metadata of a task. It is a label next to the payload, not a
// second payload: every claim and every listing carries it.
const (
	maxMetadataEntries    = 16
	maxMetadataKeyLength  = 64
	maxMetadataValueBytes = 256

	// reservedMetadataPrefix starts the keys that only the server may set.
	reservedMetadataPrefix = "codeq."
)

// ValidateMetadata checks the metadata a client gives a task: at most 16
// entries, keys of 1 to 64 characters from [A-Za-z0-9._:@+-], values of at most
// 256 bytes, and no key that starts with "codeq.", which is reserved for the
// server. A violation has the code of ErrInvalidRequest and names the entry.
func ValidateMetadata(metadata map[string]string) error {
	return checkMetadata(metadata, false)
}

// ValidateMetadataFilter checks the metadata a listing asks for. No task has an
// entry outside the bounds of ValidateMetadata, so a filter that names one is
// refused instead of matching nothing. It may name a reserved key.
func ValidateMetadataFilter(metadata map[string]string) error {
	return checkMetadata(metadata, true)
}

func checkMetadata(metadata map[string]string, reservedAllowed bool) error {
	if len(metadata) == 0 {
		return nil // most creates have none, and sorting no keys allocates too
	}
	if len(metadata) > maxMetadataEntries {
		return ErrInvalidRequest.Withf("invalid 'metadata' (%d entries; at most %d are allowed)", len(metadata), maxMetadataEntries)
	}
	// In the order of the keys, so that one request always gets one answer.
	for _, key := range slices.Sorted(maps.Keys(metadata)) {
		switch {
		case !validMetadataKey(key):
			return ErrInvalidRequest.Withf("invalid 'metadata' key %.64q (1-64 characters from [A-Za-z0-9._:@+-])", key)
		case !reservedAllowed && strings.HasPrefix(key, reservedMetadataPrefix):
			return ErrInvalidRequest.Withf("invalid 'metadata' key %q (keys that start with %q are reserved for the server)", key, reservedMetadataPrefix)
		case len(metadata[key]) > maxMetadataValueBytes:
			return ErrInvalidRequest.Withf("invalid 'metadata' value of %q (%d bytes; at most %d are allowed)", key, len(metadata[key]), maxMetadataValueBytes)
		}
	}
	return nil
}

func validMetadataKey(key string) bool {
	if key == "" || len(key) > maxMetadataKeyLength {
		return false
	}
	for i := range len(key) {
		if !nameByte(key[i], false) {
			return false
		}
	}
	return true
}

type requestedMetadataKey struct{}

// WithTaskMetadata carries the metadata of a create to storage, the way
// WithMaxDeferrals carries its bound. Without an entry it leaves ctx as it is.
func WithTaskMetadata(ctx context.Context, metadata map[string]string) context.Context {
	if len(metadata) == 0 {
		return ctx
	}
	return context.WithValue(ctx, requestedMetadataKey{}, metadata)
}

// RequestedTaskMetadata returns the metadata of the create, or nil when it has
// none.
func RequestedTaskMetadata(ctx context.Context) map[string]string {
	value, _ := ctx.Value(requestedMetadataKey{}).(map[string]string)
	return value
}
