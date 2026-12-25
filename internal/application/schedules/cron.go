// Package schedules implements recurring schedule administration and firing.
package schedules

import (
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

const (
	fieldCron     = "cron"
	fieldTimezone = "timezone"

	// ruleFields is how many fields a rule has that is no descriptor, and
	// weekdayField is the index of the last one, the day of the week.
	ruleFields   = 5
	weekdayField = 4
	// sundayAsSeven is the second number crontab gives Sunday, besides 0.
	sundayAsSeven = 7
)

// cronParser accepts the five standard fields and the descriptors
// (@hourly, @daily, @every 30s, ...), the dialect Kubernetes CronJob uses.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type cronExpression struct {
	rule cron.Schedule
	loc  *time.Location
}

// Next returns the first slot strictly after t, evaluated in the
// expression's timezone so wall-clock rules follow its DST transitions.
func (e cronExpression) Next(t time.Time) time.Time {
	return e.rule.Next(t.In(e.loc))
}

// ParseCron is the schedule.Parser of the server: a cron rule evaluated in
// an IANA timezone (UTC when empty). Sunday is day 0 or day 7 of the week.
func ParseCron(rule, timezone string) (schedule.Expression, error) {
	loc := time.UTC
	if timezone != "" {
		l, err := time.LoadLocation(timezone)
		if err != nil {
			return nil, &schedule.ValidationError{Field: fieldTimezone, Message: "must be an IANA timezone name"}
		}
		loc = l
	}
	// The library reads a timezone in front of a rule, and panics when nothing
	// follows it.
	if strings.HasPrefix(rule, "TZ=") || strings.HasPrefix(rule, "CRON_TZ=") {
		return nil, &schedule.ValidationError{Field: fieldCron, Message: "must not embed a timezone; use the timezone field"}
	}
	parsed, err := cronParser.Parse(sundayAsZero(rule))
	if err != nil {
		return nil, &schedule.ValidationError{Field: fieldCron, Message: err.Error()}
	}
	return cronExpression{rule: parsed, loc: loc}, nil
}

// sundayAsZero rewrites the day of the week 7 of a five-field rule, which
// crontab reads as Sunday, into the 0 the parser knows. A range up to 7 becomes
// the list of its days, because no range of the parser ends on a Sunday. A rule
// without a 7 comes back as it is, and so does a mistake: the parser names it.
func sundayAsZero(rule string) string {
	fields := strings.Fields(rule)
	if len(fields) != ruleFields {
		return rule
	}
	items, rewritten := strings.Split(fields[weekdayField], ","), false
	for i, item := range items {
		if days := daysThroughSunday(item); days != "" {
			items[i], rewritten = days, true
		}
	}
	if !rewritten {
		return rule
	}
	fields[weekdayField] = strings.Join(items, ",")
	return strings.Join(fields, " ")
}

// daysThroughSunday returns the days of one item of a day-of-week list, "7",
// "5-7" or "1-7/2", as a list that says 0 for Sunday. It returns "" for an item
// that does not end in 7.
func daysThroughSunday(item string) string {
	span, every, stepped := strings.Cut(item, "/")
	step := 1
	if stepped {
		n, err := strconv.Atoi(every)
		if err != nil || n < 1 {
			return ""
		}
		step = min(n, sundayAsSeven+1) // a longer step only reaches the first day
	}
	from, to, ranged := strings.Cut(span, "-")
	if !ranged {
		to = from
	}
	first, firstOK := weekday(from)
	last, lastOK := weekday(to)
	if !firstOK || !lastOK || last != sundayAsSeven {
		return ""
	}
	days := make([]string, 0, sundayAsSeven+1)
	for day := first; day <= last; day += step {
		days = append(days, strconv.Itoa(day%sundayAsSeven))
	}
	return strings.Join(days, ",")
}

// weekday reads a day the way the parser does, as a number or as the first
// three letters of its name in any case, and accepts 7 as well.
func weekday(text string) (int, bool) {
	for day := time.Sunday; day <= time.Saturday; day++ {
		if strings.EqualFold(text, day.String()[:3]) {
			return int(day), true
		}
	}
	n, err := strconv.Atoi(text)
	return n, err == nil && n >= 0 && n <= sundayAsSeven
}
