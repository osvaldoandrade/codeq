package query

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestReadsWhatWasMeant(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]url.Values{
		"":                     {},
		"limit=7&cursor=YQ-_":  {Limit: {"7"}, Cursor: {"YQ-_"}},
		"cursor=a%2Bb":         {Cursor: {"a+b"}},
		"limit=&cursor=":       {Limit: {""}, Cursor: {""}},
		"%6Cimit=7":            {Limit: {"7"}},
		"limit=7&&cursor=next": {Limit: {"7"}, Cursor: {"next"}},
	} {
		params, err := Only(query, Limit, Cursor)
		if err != nil || params.Encode() != want.Encode() {
			t.Errorf("%q: %v, %v; want %v", query, params, err, want)
		}
	}
}

func TestRefusesWhatWouldBeMisread(t *testing.T) {
	t.Parallel()
	const twice, malformed = "'cursor' is given more than once", "invalid query string (percent-encode the values)"
	for query, message := range map[string]string{
		"cursor=a&cursor=b":            twice,
		"cursor=a&cursor=":             twice,
		"cursor=%zz":                   malformed,
		"limit=7;cursor=a":             malformed,
		"tag=%zz":                      malformed,
		"tag=a":                        "unknown parameter 'tag' (use one of limit, cursor)",
		"Limit=7":                      "unknown parameter 'Limit' (use one of limit, cursor)",
		"tag=a&tag=b":                  "unknown parameter 'tag' (use one of limit, cursor)",
		strings.Repeat("x", 65) + "=a": "unknown parameter '" + strings.Repeat("x", 64) + "' (use one of limit, cursor)",
	} {
		_, err := Only(query, Limit, Cursor)
		expectRefusal(t, query, err, message)
	}
}

func TestKnownIgnoresTheRestOfTheQuery(t *testing.T) {
	t.Parallel()
	for _, rest := range []string{"", "tag=a", "tag=a&tag=b", "Limit=8", "tag", "tag=%zz", "%zz=8", "tag=a;limit=8", "limit;cursor=a"} {
		for query, want := range map[string]string{rest: "", rest + "&limit=7": "limit=7", "%6Cimit=7&" + rest + "&cursor=a%2Bb": "cursor=a%2Bb&limit=7"} {
			if params, err := Known(query, Limit, Cursor); err != nil || params.Encode() != want {
				t.Errorf("%q: %v, %v; want %s", query, params, err, want)
			}
		}
	}
	for query, message := range map[string]string{
		"tag=a&cursor=a&cursor=b": "'cursor' is given more than once",
		"cursor=a&%63ursor=b":     "'cursor' is given more than once",
		"tag=a&cursor=%zz":        "invalid query string (percent-encode the values)",
		"limit=7;cursor=a":        "invalid query string (percent-encode the values)",
	} {
		_, err := Known(query, Limit, Cursor)
		expectRefusal(t, query, err, message)
	}
}

func expectRefusal(t *testing.T, query string, err error, message string) {
	t.Helper()
	if refused, ok := errors.AsType[*domain.Error](err); !ok || refused.Code != domain.ErrInvalidRequest.Code || refused.Message != message {
		t.Errorf("%q: %v, want %s with %q", query, err, domain.ErrInvalidRequest.Code, message)
	}
}

func TestPageLimit(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]int{"": 0, "0": 0, "7": 7, "-1": -1, "501": 501} {
		if limit, err := PageLimit(url.Values{Limit: {raw}}); err != nil || limit != want {
			t.Errorf("%q: %d, %v; want %d", raw, limit, err, want)
		}
	}
	if limit, err := PageLimit(nil); err != nil || limit != 0 {
		t.Errorf("no limit: %d, %v", limit, err)
	}
	for _, raw := range []string{"ten", "7 ", "1e2", "0x10", "99999999999999999999"} {
		if _, err := PageLimit(url.Values{Limit: {raw}}); !errors.Is(err, domain.ErrInvalidListLimit) {
			t.Errorf("%q: %v, want %v", raw, err, domain.ErrInvalidListLimit)
		}
	}
}
