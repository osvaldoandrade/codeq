// Package query reads the parameters of a listing from the query string.
//
// A parameter that is dropped or misread makes a listing answer another question
// than the one that was asked, and nothing in the answer shows it. So a parameter
// that cannot be taken as it was meant is refused.
package query

import (
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The parameters that every paged listing has.
const (
	Limit  = "limit"
	Cursor = "cursor"
)

var errMalformed = domain.ErrInvalidRequest.Withf("invalid query string (percent-encode the values)")

// Only returns the parameters of a query that may have the ones in names and no
// others. An unknown one can be a misspelled filter, whose answer would hold
// everything and look like a filtered one. A parameter that is given twice is refused
// too, and so is a query that does not decode, whose bad parameter would be dropped.
func Only(rawQuery string, names ...string) (url.Values, error) {
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, errMalformed
	}
	for _, name := range slices.Sorted(maps.Keys(params)) {
		if !slices.Contains(names, name) {
			return nil, domain.ErrInvalidRequest.Withf("unknown parameter '%.64s' (use one of %s)", name, strings.Join(names, ", "))
		}
		if len(params[name]) > 1 {
			return nil, domain.ErrInvalidRequest.Withf("'%s' is given more than once", name)
		}
	}
	return params, nil
}

// Known returns the parameters in names for a route that has always ignored the rest
// of its query and goes on doing so, whether or not that rest decodes. It is as strict
// about the ones in names as Only.
func Known(rawQuery string, names ...string) (url.Values, error) {
	known := slices.DeleteFunc(strings.Split(rawQuery, "&"), func(part string) bool {
		name, _, _ := strings.Cut(part, "=")
		name, err := url.QueryUnescape(name)
		return err != nil || !slices.Contains(names, name)
	})
	return Only(strings.Join(known, "&"), names...)
}

// PageLimit returns the limit that a request sets for its page, and 0 when it sets
// none. Which limits are allowed is for the use case to say.
func PageLimit(params url.Values) (int, error) {
	raw := params.Get(Limit)
	if raw == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, domain.ErrInvalidListLimit
	}
	return limit, nil
}
