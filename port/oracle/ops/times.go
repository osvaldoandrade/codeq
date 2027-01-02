//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"encoding/binary"
	"encoding/json"
	"time"

	"github.com/bytedance/sonic"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var timeOps = []Op{
	{
		Name: "time.parse", In: "text", Out: "seconds nanoseconds offset",
		From: "time.Parse with time.RFC3339 and time.RFC3339Nano, which read runAt, expiresAt, before and a lease",
		Do: func(in Args) Answer {
			t, err := time.Parse(time.RFC3339Nano, in.Text(0))
			return parts(t, err)
		},
	},
	{
		Name: "time.read_json", In: "json", Out: "seconds nanoseconds offset",
		From: "time.Time.UnmarshalJSON, which reads the times of records and of the bodies with a time.Time",
		Do: func(in Args) Answer {
			var t time.Time
			err := json.Unmarshal(in.Bytes(0), &t)
			return parts(t, err)
		},
	},
	{
		Name: "time.read_stored", In: "json", Out: "seconds nanoseconds offset",
		From: "sonic.Unmarshal of a time.Time, which reads the times of stored tasks and results",
		Do: func(in Args) Answer {
			var t time.Time
			err := sonic.Unmarshal(in.Bytes(0), &t)
			return parts(t, err)
		},
	},
	{
		Name: "time.write_json", In: "seconds nanoseconds offset", Out: "json",
		From: "time.Time.MarshalJSON, which writes every time of a record and of an answer",
		Do:   func(in Args) Answer { return result(json.Marshal(timeOf(in))) },
	},
	{
		Name: "time.write_seconds", In: "seconds nanoseconds offset", Out: "text",
		From: "time.Time.Format with time.RFC3339",
		Do:   func(in Args) Answer { return ok(timeOf(in).Format(time.RFC3339)) },
	},
	{
		Name: "time.lease_text", In: "until absolute", Out: "text",
		From: adapter + "taskLeaseText, internal/core/task.LeaseText",
		Do: func(in Args) Answer {
			task := domain.Task{}
			if until := in.Time(0); in.Bool(1) {
				task.ExpiresAt = &until
			}
			return ok(taskLeaseText(&task, in.Time(0)))
		},
	},
	{
		Name: "time.lease_end", In: "text worker", Out: "unix held",
		From: adapter + "storedLeaseEnd",
		Do: func(in Args) Answer {
			unix, held := storedLeaseEnd(&domain.Task{LeaseUntil: in.Text(0), WorkerID: in.Text(1)})
			return ok(unix, held)
		},
	},
	{
		Name: "time.whole_second", In: "time", Out: "time",
		From: adapter + "wholeSecond",
		Do:   func(in Args) Answer { return ok(wholeSecond(in.Time(0))) },
	},
	{
		Name: "time.score", In: "time", Out: "seconds milliseconds",
		From: adapter + "unixSeconds, " + adapter + "unixMillis",
		Do:   func(in Args) Answer { return ok(unixSeconds(in.Time(0)), unixMillis(in.Time(0))) },
	},
	{
		Name: "time.of_score", In: "score", Out: "seconds milliseconds",
		From: adapter + "secondsTime, " + adapter + "millisAt",
		Do: func(in Args) Answer {
			score := in.Uint64(0)
			return ok(secondsTime(score).Unix(), millisAt(binary.BigEndian.AppendUint64(nil, score)).UnixMilli())
		},
	},
	{
		Name: "time.run_time", In: "claimed ended", Out: "nanoseconds known",
		From: "internal/core/task.RunTime",
		Do: func(in Args) Answer {
			claimed := in.Time(0)
			took, known := coretask.RunTime(&domain.Task{ClaimedAt: &claimed}, in.Time(1))
			return ok(took, known)
		},
	},
}

// timeOf is a time given by the seconds since 1970, the nanoseconds of the second,
// and the offset of its zone in seconds.
func timeOf(in Args) time.Time {
	return time.Unix(in.Int64(0), in.Int64(1)).In(time.FixedZone("", in.Int(2)))
}

// parts takes a time apart. No client gets the text of the error: each route has one
// of its own.
func parts(t time.Time, err error) Answer {
	if err != nil {
		return refused(err)
	}
	_, offset := t.Zone()
	return ok(t.Unix(), t.Nanosecond(), offset)
}
