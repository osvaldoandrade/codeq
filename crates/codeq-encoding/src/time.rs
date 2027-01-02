//! Points in time as the API and the store write them.

use std::fmt;
use std::str::FromStr;

use jiff::civil::{self, DateTime};
use jiff::tz::{Offset, TimeZone};
use jiff::{SignedDuration, Timestamp};
use serde::de::{Error, Visitor};
use serde::{Deserialize, Deserializer, Serialize, Serializer};

const MINUTE: i32 = 60;
const HOUR: i32 = 60 * MINUTE;

/// A point in time with the offset of a time zone, from the year 0 to the year 9999.
///
/// Its text is RFC 3339 with up to nine digits of a second and without trailing zeros, and `Z`
/// for an offset of zero. Two times are equal when they are the same instant at the same offset.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub struct WallTime {
    /// What the clocks show. A [`Timestamp`] does not reach the last day of the year 9999, which
    /// clients write for a time that never comes.
    local: DateTime,
    offset: Offset,
}

/// A text that is no RFC 3339 time.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("not an RFC 3339 time")]
pub struct WallTimeError;

impl WallTime {
    /// Returns the instant as the clocks of `zone` show it.
    pub fn in_zone(instant: Timestamp, zone: &TimeZone) -> Self {
        Self::at(instant, zone.to_offset(instant))
    }

    /// Returns the instant in UTC.
    pub fn utc(instant: Timestamp) -> Self {
        Self::at(instant, Offset::UTC)
    }

    fn at(instant: Timestamp, offset: Offset) -> Self {
        Self::new(offset.to_datetime(instant), offset)
    }

    /// Returns the time at which clocks that are `offset` ahead of UTC show `local`.
    pub const fn new(local: DateTime, offset: Offset) -> Self {
        Self { local, offset }
    }

    /// Returns the instant without its offset. For the last day and a half of the year 9999 it is
    /// the last one that a [`Timestamp`] can hold; [`WallTime::since_epoch`] is exact there.
    pub fn instant(self) -> Timestamp {
        self.offset
            .to_timestamp(self.local)
            .unwrap_or(Timestamp::MAX)
    }

    /// Returns the time since 1970-01-01T00:00:00Z, which is negative before it.
    pub fn since_epoch(self) -> SignedDuration {
        const EPOCH: DateTime = civil::date(1970, 1, 1).at(0, 0, 0, 0);
        self.local.duration_since(EPOCH) - SignedDuration::from_secs(self.offset.seconds().into())
    }

    /// Returns the offset of the time zone from UTC in seconds.
    pub const fn offset_seconds(self) -> i32 {
        self.offset.seconds()
    }
}

impl fmt::Display for WallTime {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let local = self.local;
        write!(
            f,
            "{:04}-{:02}-{:02}",
            local.year(),
            local.month(),
            local.day()
        )?;
        write!(
            f,
            "T{:02}:{:02}:{:02}",
            local.hour(),
            local.minute(),
            local.second()
        )?;
        let nanos = local.subsec_nanosecond();
        if nanos != 0 {
            let digits = format!("{nanos:09}");
            write!(f, ".{}", digits.trim_end_matches('0'))?;
        }
        let seconds = self.offset.seconds();
        if seconds == 0 {
            return f.write_str("Z");
        }
        // Zones had offsets with seconds before 1972. The text leaves them out.
        let minutes = seconds / MINUTE;
        let sign = if minutes < 0 { '-' } else { '+' };
        let minutes = minutes.unsigned_abs();
        write!(f, "{sign}{:02}:{:02}", minutes / 60, minutes % 60)
    }
}

impl FromStr for WallTime {
    type Err = WallTimeError;

    /// Reads an RFC 3339 time, and what else clients have always been allowed to write: an hour
    /// with one digit, a comma before the fraction, more than nine digits of it, which are cut
    /// off, and an offset of up to 24 hours and 60 minutes.
    fn from_str(text: &str) -> Result<Self, WallTimeError> {
        read(text.as_bytes()).ok_or(WallTimeError)
    }
}

fn read(text: &[u8]) -> Option<WallTime> {
    let (year, text) = digits(text, 4)?;
    let (month, text) = digits(after(text, b"-")?, 2)?;
    let (day, text) = digits(after(text, b"-")?, 2)?;
    let text = after(text, b"T")?;
    let (hour, text) = digits(text, 2).or_else(|| digits(text, 1))?;
    let (minute, text) = digits(after(text, b":")?, 2)?;
    let (second, text) = digits(after(text, b":")?, 2)?;
    let (nanosecond, text) = fraction(text);
    let small = |number: i32| i8::try_from(number).ok();
    let date = civil::Date::new(year.try_into().ok()?, small(month)?, small(day)?).ok()?;
    let time = civil::Time::new(small(hour)?, small(minute)?, small(second)?, nanosecond).ok()?;
    Some(WallTime {
        local: date.to_datetime(time),
        offset: offset(text)?,
    })
}

/// Reads exactly `count` digits.
fn digits(text: &[u8], count: usize) -> Option<(i32, &[u8])> {
    let (digits, rest) = text.split_at_checked(count)?;
    let value = digits.iter().try_fold(0, |value, c| {
        c.is_ascii_digit().then(|| value * 10 + i32::from(c - b'0'))
    })?;
    Some((value, rest))
}

fn after<'a>(text: &'a [u8], separator: &[u8]) -> Option<&'a [u8]> {
    text.strip_prefix(separator)
}

/// Reads the nanoseconds, if there is a fraction, and leaves out digits after the ninth.
fn fraction(text: &[u8]) -> (i32, &[u8]) {
    let [b'.' | b',', rest @ ..] = text else {
        return (0, text);
    };
    let end = rest
        .iter()
        .position(|c| !c.is_ascii_digit())
        .unwrap_or(rest.len());
    if end == 0 {
        return (0, text);
    }
    let (digits, rest) = rest.split_at(end);
    let nine = digits
        .iter()
        .copied()
        .chain(std::iter::repeat(b'0'))
        .take(9);
    let nanos = nine.fold(0, |value, c| value * 10 + i32::from(c - b'0'));
    (nanos, rest)
}

/// Reads the offset, after which nothing may come.
fn offset(text: &[u8]) -> Option<Offset> {
    let (sign, rest) = match text {
        b"Z" => return Some(Offset::UTC),
        [b'+', rest @ ..] => (1, rest),
        [b'-', rest @ ..] => (-1, rest),
        _ => return None,
    };
    let (hours, rest) = digits(rest, 2)?;
    let (minutes, rest) = digits(after(rest, b":")?, 2)?;
    if hours > 24 || minutes > 60 || !rest.is_empty() {
        return None;
    }
    Offset::from_seconds(sign * (hours * HOUR + minutes * MINUTE)).ok()
}

impl Serialize for WallTime {
    /// Writes the text, and fails for what RFC 3339 does not have: a year before the year 0, and an
    /// offset of a day or more.
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        if self.local.year() < 0 || self.offset.seconds().abs() >= 24 * HOUR {
            return Err(serde::ser::Error::custom("a time that RFC 3339 cannot say"));
        }
        serializer.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for WallTime {
    /// Reads the text of a time. A JSON string that has an escape in it is refused, whatever it
    /// stands for, as it always was.
    ///
    /// Only what reads from a text in memory can tell that there is no escape, such as
    /// `serde_json::from_slice` and `from_str`. `serde_json::from_reader` and `from_value` do not
    /// lend the text, so with them every time is refused.
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct Text;

        impl<'de> Visitor<'de> for Text {
            type Value = WallTime;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("an RFC 3339 time")
            }

            // Only a string without an escape can be lent.
            fn visit_borrowed_str<E: Error>(self, text: &'de str) -> Result<WallTime, E> {
                text.parse().map_err(E::custom)
            }
        }

        deserializer.deserialize_str(Text)
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]

    use super::*;

    #[test]
    fn trailing_zeros_of_a_second_are_left_out() {
        for (text, expected) in [
            ("2026-12-25T10:00:00Z", "2026-12-25T10:00:00Z"),
            ("2026-12-25T10:00:00.120000000Z", "2026-12-25T10:00:00.12Z"),
            (
                "2026-12-25T10:00:00.000000001-03:00",
                "2026-12-25T10:00:00.000000001-03:00",
            ),
            ("2026-12-25T10:00:00+05:30", "2026-12-25T10:00:00+05:30"),
            ("2026-12-25T10:00:00+00:00", "2026-12-25T10:00:00Z"),
        ] {
            assert_eq!(text.parse::<WallTime>().unwrap().to_string(), expected);
        }
    }

    #[test]
    fn a_time_is_read_from_a_text_in_memory_only() {
        let json = r#""2026-12-25T10:00:00Z""#;
        assert!(serde_json::from_str::<WallTime>(json).is_ok());
        assert!(serde_json::from_reader::<_, WallTime>(json.as_bytes()).is_err());
        assert!(serde_json::from_value::<WallTime>(json.trim_matches('"').into()).is_err());
    }

    #[test]
    fn a_time_keeps_the_offset_of_its_zone() {
        let zone = TimeZone::get("America/Sao_Paulo").unwrap();
        let time = WallTime::in_zone("2026-12-25T13:00:00Z".parse().unwrap(), &zone);
        assert_eq!(time.to_string(), "2026-12-25T10:00:00-03:00");
    }
}
