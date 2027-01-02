//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

// zoneChange is a time shortly before the clocks of a zone change, or before the end
// of something else that a rule can depend on.
type zoneChange struct{ zone, before string }

// zoneChanges are in years whose rules are known. The day that Pacific/Apia left out,
// 2011-12-30, is not among them: the library looks for the next slot for ever there.
func zoneChanges() []zoneChange {
	return []zoneChange{
		{"America/New_York", "2026-03-08T06:30:30Z"},
		{"America/New_York", "2026-11-01T04:30:30Z"},
		{"Europe/Lisbon", "2026-03-29T00:30:30Z"},
		{"Europe/Lisbon", "2025-10-26T00:30:30Z"},
		{"Australia/Lord_Howe", "2025-10-04T15:00:30Z"},
		{"Australia/Lord_Howe", "2026-04-04T14:00:30Z"},
		{"America/Santiago", "2025-09-07T03:30:30Z"},
		{"America/Santiago", "2026-04-05T02:30:30Z"},
		{"Asia/Kolkata", "2026-12-31T18:00:30Z"},
		{"America/Sao_Paulo", "2026-02-28T02:30:30Z"},
		{"America/Sao_Paulo", "2018-11-04T02:30:30Z"},
		{"America/Sao_Paulo", "2019-02-17T01:30:30Z"},
		{"Asia/Beirut", "2025-03-29T21:30:30Z"},
		{"Pacific/Apia", "2021-04-03T13:00:30Z"},
		{"UTC", "2024-02-28T23:58:30Z"},
		{"", "2023-12-31T23:58:30Z"},
	}
}

// cronRules are valid rules of every form.
var cronRules = []string{
	"* * * * *", "*/5 9-17 * * 1-5", "0 0 * * *", "30 2 * * *", "30 1 * * *", "15,45 */2 * * *", "0 0 1 * *", "0 0 31 * *", "0 0 29 2 *", "0 0 31 2 *", "0 0 * * 0", "0 0 * * 7", "0 0 * * 0,7", "30 4 * * 5-7", "0 0 1 * fri-7/2", "0 0 * * 7/2", "0 0 * * */7", "0 0 * * sun-sat",
	"0 12 1,15 * 1", "0 12 */2 * 1", "0 12 ? * mon", "0 12 1-7 * MON", "0 0 1 jan *", "0 0 1 JAN-mar/2 *", "0 0 1 */3 *", "59 23 31 12 *", "5/15 * * * *", "10-40/15 * * * *", "0 0-23/6 * * *", "1,2,3,4-8,*/30 * * * *", "0  0\t* * *", " 0 0 * * * ", "007 01 * * *",
	"@hourly", "@daily", "@midnight", "@weekly", "@monthly", "@yearly", "@annually", "@every 1s", "@every 90s", "@every 1h30m", "@every 1500ms", "@every 24h", "@every 0.5s",
}

// refusedRules cannot be run.
var refusedRules = []string{
	"", " ", "*", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 0 *", "* * * 13 *", "* * * * 8", "-1 * * * *", "5-1 * * * *", "*/0 * * * *", "*/-1 * * * *", "* * * * mon-sun", "* * * * 7-1", "* * * * 7-7/0", "1-2-3 * * * *", "1/2/3 * * * *",
	"a * * * *", "* * * foo *", "* * * * foo", "1.5 * * * *", "1, * * * *", ",1 * * * *", "+5 * * * *", "99999999999999999999 * * * *", "60 24 32 13 8", "TZ=UTC", "TZ=UTC * * * * *", "CRON_TZ=UTC 0 0 * * 7", "CRON_TZ=", "@", "@foo", "@every", "@every ", "@every x", "@every 1", "@every -1s", "@every 0s", "@Daily", "@reboot", "* * * * * ; x", "* * * * \xff", "é * * * *", "* * * * L", "0 0 1W * *", "0 0 * * 1#2",
}

func cronCases() []question {
	questions := fuzzSeeds()["FuzzParseCron"]
	for _, change := range zoneChanges() {
		for _, rule := range cronRules {
			questions = append(questions, ask("cron.next", rule, change.zone, change.before, 4))
		}
	}
	for _, rule := range append(refusedRules, cronRules...) {
		questions = append(questions, ask("cron.next", rule, "UTC", "2026-03-08T06:59:30Z", 2), ask("cron.closest", rule, "America/New_York"))
	}
	// A zone in the wrong case is one on a file system that does not tell them apart, so
	// none is here.
	for _, zone := range []string{"Not/AZone", "Local", "EST", "EST5EDT", "GMT+3", "Etc/GMT+3", "../UTC", "/UTC", "UTC ", "+03:00", "\x00"} {
		questions = append(questions, ask("cron.next", "0 0 * * *", zone, "2026-03-08T06:59:30Z", 2))
	}
	// After the last slot, and with fractions of a second.
	for _, after := range []string{"2026-03-08T07:00:00Z", "2026-03-08T06:59:59.999999999Z", "2026-03-08T07:00:00.000000001Z", "1969-12-31T23:59:30Z", "2099-12-31T23:59:30Z", "2026-03-08T06:59:30+05:45"} {
		questions = append(questions, ask("cron.next", "0 * * * *", "UTC", after, 2), ask("cron.next", "@every 10s", "", after, 2), ask("cron.next", "0 0 29 2 *", "", after, 2))
	}
	return append(questions, drawnRules(seeded(23))...)
}

func drawnRules(d drawn) []question {
	part := func(low, high int) string {
		from, to := low+d.IntN(high-low+1), low+d.IntN(high-low+1)
		return pick(d, "*", "*", strconv.Itoa(from), strconv.Itoa(min(from, to))+"-"+strconv.Itoa(max(from, to)), "*/"+strconv.Itoa(1+d.IntN(high)), strconv.Itoa(from)+","+strconv.Itoa(to), strconv.Itoa(min(from, to))+"-"+strconv.Itoa(max(from, to))+"/"+strconv.Itoa(1+d.IntN(4)))
	}
	zones := zoneChanges()
	return some(400, func() question {
		rule := strings.Join([]string{part(0, 59), part(0, 23), part(1, 31), part(1, 12), part(0, 7)}, " ")
		after := time.Unix(1577836800+d.Int64N(7*365*86400), 0).UTC()
		return ask("cron.next", rule, pick(d, zones...).zone, after, 3)
	})
}

// someSpecs are wishes for a schedule, valid and not.
func someSpecs() []string {
	return []string{
		`{}`, `{"cron":"0 0 * * *"}`, `{"command":"render"}`, `{"cron":"0 0 * * *","command":"render"}`, `{"cron":" 0 0 * * * ","command":" render ","timezone":" UTC "}`, `{"cron":"0 0 * * *","command":"render","timezone":"America/New_York"}`, `{"cron":"0 0 * * *","command":"render","timezone":"Nowhere"}`,
		`{"cron":"CRON_TZ=UTC 0 0 * * *","command":"render"}`, `{"cron":"0 0 31 2 *","command":"render"}`, `{"cron":"x","command":"render"}`, `{"cron":"0 0 * * *","command":"a b"}`, `{"cron":"0 0 * * *","command":"render","payload":null}`, `{"cron":"0 0 * * *","command":"render","payload":{ "z": 1, "a": [ "<b>", 1.0 ] }}`,
		`{"cron":"0 0 * * *","command":"render","payload":"\ud83d"}`, `{"cron":"0 0 * * *","command":"render","priority":9,"maxAttempts":100,"webhook":"https://hooks.example","jitterSeconds":3600,"overlap":"skip","catchUp":{"policy":"all","max":100}}`,
		`{"cron":"0 0 * * *","command":"render","priority":10}`, `{"cron":"0 0 * * *","command":"render","priority":-1}`, `{"cron":"0 0 * * *","command":"render","maxAttempts":101}`, `{"cron":"0 0 * * *","command":"render","maxAttempts":-1}`, `{"cron":"0 0 * * *","command":"render","webhook":"hooks.example"}`,
		`{"cron":"0 0 * * *","command":"render","jitterSeconds":3601}`, `{"cron":"0 0 * * *","command":"render","jitterSeconds":-1}`, `{"cron":"0 0 * * *","command":"render","overlap":"allow"}`, `{"cron":"0 0 * * *","command":"render","overlap":"Skip"}`, `{"cron":"0 0 * * *","command":"render","catchUp":{}}`,
		`{"cron":"0 0 * * *","command":"render","catchUp":{"policy":"all"}}`, `{"cron":"0 0 * * *","command":"render","catchUp":{"policy":"all","max":101}}`, `{"cron":"0 0 * * *","command":"render","catchUp":{"policy":"one","max":1}}`, `{"cron":"0 0 * * *","command":"render","catchUp":{"policy":"none"}}`, `{"cron":"0 0 * * *","command":"render","paused":true}`,
	}
}

func scheduleCases() []question {
	var questions []question
	specs := someSpecs()
	for i, spec := range specs {
		questions = append(questions, ask("schedule.new", someTenant, "nightly", spec, noon), ask("schedule.same", spec, spec), ask("schedule.same", spec, specs[3]), ask("schedule.same", specs[(i+7)%len(specs)], spec))
	}
	questions = append(questions, ask("schedule.new", "Acme", "nightly", specs[3], noon), ask("schedule.new", someTenant, "Nightly", specs[3], noon), ask("schedule.new", someTenant, "nightly", specs[3], noon.In(time.FixedZone("", 5*3600))))
	for _, interval := range []time.Duration{time.Second, 15 * time.Second, time.Minute, time.Hour, 1500 * time.Millisecond} {
		questions = append(questions, ask("schedule.until_next_tick", noon, int64(interval)), ask("schedule.until_next_tick", noon.Truncate(time.Hour), int64(interval)))
	}
	return concat(questions, decisionCases(), stepCases(), storedScheduleCases())
}

// decisionCases look at a schedule at different times after a slot, for every way to
// catch up.
func decisionCases() []question {
	slot := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	ways := []*schedule.CatchUp{nil, {Policy: schedule.CatchUpNone}, {Policy: schedule.CatchUpOne}, {Policy: schedule.CatchUpAll}, {Policy: schedule.CatchUpAll, Max: 2}}
	late := []time.Duration{-time.Second, 0, time.Nanosecond, 59 * time.Second, time.Minute, time.Minute + time.Nanosecond, 2 * time.Minute, 15 * time.Minute, 16 * time.Minute, 3 * time.Hour, 50 * time.Hour, 2000 * time.Hour}
	var questions []question
	for _, rule := range []string{"*/15 * * * *", "* * * * *", "0 0 * * *", "0 0 31 2 *", "@every 10s"} {
		for _, way := range ways {
			counted := []int{0}
			if way != nil && way.Policy == schedule.CatchUpAll {
				counted = []int{0, 2} // only this way counts the runs
			}
			for _, after := range late {
				for _, runs := range counted {
					s := schedule.Schedule{NextRunAt: slot, CatchUpRuns: runs, Spec: schedule.Spec{Cron: rule, Command: someCommand, CatchUp: way}}
					questions = append(questions, ask("schedule.decide", s, slot.Add(after)))
				}
			}
		}
	}
	paused := schedule.Schedule{NextRunAt: slot, Spec: schedule.Spec{Cron: "* * * * *", Paused: true}}
	never := schedule.Schedule{Spec: schedule.Spec{Cron: "* * * * *"}}
	return append(questions, ask("schedule.decide", paused, slot), ask("schedule.decide", never, slot), ask("schedule.past", never, slot), ask("schedule.past", paused, slot), ask("schedule.past", paused, slot.Add(-time.Second)), ask("schedule.past", paused, slot.Add(-time.Nanosecond)), ask("schedule.past", paused, slot.Add(time.Second)))
}

func stepCases() []question {
	slot := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	var recent []schedule.Run
	for i := range schedule.MaxRecentRuns {
		recent = append(recent, schedule.Run{Slot: slot.Add(-time.Duration(i+1) * time.Hour), Outcome: schedule.OutcomeMissed})
	}
	idle := schedule.Schedule{ScheduleID: "acme.nightly", TenantID: someTenant, Name: "nightly", Spec: schedule.Spec{Cron: "0 * * * *", Command: someCommand}, Version: 3, NextRunAt: slot, CreatedAt: noon, UpdatedAt: noon}
	busy, paused := idle, idle
	busy.RecentRuns, busy.CatchUpRuns, paused.Spec.Paused = recent, 1, true
	fired := schedule.Step{Version: 3, Slot: slot, TaskID: "t1", Next: slot.Add(time.Hour), CatchUpRuns: 2, Runs: []schedule.Run{{Slot: slot.Add(-time.Minute), Outcome: schedule.OutcomeMissed}, {Slot: slot, FiredAt: noon, TaskID: "t1", Outcome: schedule.OutcomeFired}}}
	stale, elsewhere, skipped := fired, fired, fired
	stale.Version, elsewhere.Slot = 2, slot.In(time.FixedZone("", 3600))
	skipped.TaskID, skipped.Runs, skipped.Next = "", []schedule.Run{{Slot: slot, Outcome: schedule.OutcomeRefused, Error: "no <way>"}}, time.Time{}
	var questions []question
	for _, s := range []schedule.Schedule{idle, busy, paused} {
		for _, step := range []schedule.Step{fired, stale, elsewhere, skipped} {
			questions = append(questions, ask("schedule.apply", s, step))
		}
	}
	return questions
}

func storedScheduleCases() []question {
	records := []string{
		``, `{}`, `null`, `[]`, `{`, `{"nextRunAt":"2026-10-19T12:00:00Z"}`, `{"nextRunAt":"2026-10-19T12:30:59.123456789Z"}`, `{"nextRunAt":"2026-10-19T12:30:59.12345679Z"}`, `{"nextRunAt":"2026-10-19T13:00:00Z"}`, `{"nextRunAt":"2026-10-19T14:00:00+02:00"}`, `{"nextRunAt":"x"}`, `{"nextRunAt":5}`,
		`{"scheduleId":"acme.nightly","tenantId":"acme","name":"nightly","spec":{"cron":"0 0 * * *","command":"render","paused":true},"version":2,"nextRunAt":"2026-10-19T12:00:00Z","createdAt":"2026-10-19T12:00:00Z","updatedAt":"2026-10-19T12:00:00Z"}`,
		`{"scheduleId":"acme.nightly","tenantId":"acme","name":"nightly","spec":{"cron":"0 0 * * *","command":"render"},"version":2,"createdAt":"2026-10-19T12:00:00Z","updatedAt":"2026-10-19T12:00:00Z"}`,
		`{"scheduleId":"other.nightly","tenantId":"acme","name":"nightly","spec":{"cron":"0 0 * * *","command":"render"},"version":0}`, `{"a":{"nextRunAt":"2026-10-19T12:00:00Z"}}`, `{"payload":"\"nextRunAt\":\"2026-10-19T12:00:00Z\""}`,
	}
	var questions []question
	for _, record := range records {
		questions = append(questions, ask("schedule.may_be_due", record, noon), ask("schedule.read", "acme.nightly", record))
	}
	return questions
}
