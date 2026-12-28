// Package paging owns what the paged listings of the administrative API have in
// common: how many entries a page has.
package paging

import "github.com/osvaldoandrade/codeq/pkg/domain"

// The sizes of a page. domain.ErrInvalidListLimit names the largest one.
const (
	DefaultSize = 100
	MaxSize     = 500
)

// Size returns how many entries a page has at most for the limit of a request,
// which is 0 when the request names none.
func Size(limit int) (int, error) {
	switch {
	case limit == 0:
		return DefaultSize, nil
	case limit < 0 || limit > MaxSize:
		return 0, domain.ErrInvalidListLimit
	}
	return limit, nil
}
