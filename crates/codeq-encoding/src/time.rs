//! Points in time as the API and the store write them.

use std::fmt;
use std::str::FromStr;

use jiff::Timestamp;
use jiff::tz::{Offset, TimeZone};
use serde::{Deserialize, Deserializer, Serialize, Serializer};

/// A point in time with the offset of a time zone.
///
/// Its text is RFC 3339 with up to nine digits of a second and without trailing zeros, and `Z`
/// for an offset of zero. Two times are equal when they are the same instant at the same offset.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub struct WallTime {
    instant: Timestamp,
    offset: Offset,
}

/// A text that is no RFC 3339 time.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("not an RFC 3339 time")]
pub struct WallTimeError;

impl WallTime {
    /// Returns the instant as the clocks of `zone` show it.
    pub fn in_zone(instant: Timestamp, zone: &TimeZone) -> Self {
        Self {
            instant,
            offset: zone.to_offset(instant),
        }
    }

    /// Returns the instant in UTC.
    pub const fn utc(instant: Timestamp) -> Self {
        Self {
            instant,
            offset: Offset::UTC,
        }
    }

    /// Returns the instant without its offset.
    pub const fn instant(self) -> Timestamp {
        self.instant
    }
}

impl fmt::Display for WallTime {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let local = self.offset.to_datetime(self.instant);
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
        let (sign, minutes) = (
            if seconds < 0 { '-' } else { '+' },
            seconds.unsigned_abs() / 60,
        );
        write!(f, "{sign}{:02}:{:02}", minutes / 60, minutes % 60)
    }
}

impl FromStr for WallTime {
    type Err = WallTimeError;

    fn from_str(text: &str) -> Result<Self, WallTimeError> {
        let instant: Timestamp = text.parse().map_err(|_| WallTimeError)?;
        let offset = if text.ends_with(['Z', 'z']) {
            Offset::UTC
        } else {
            offset_of(text)?
        };
        Ok(Self { instant, offset })
    }
}

/// Reads the `+hh:mm` at the end of a time.
fn offset_of(text: &str) -> Result<Offset, WallTimeError> {
    let (_, tail) = text
        .split_at_checked(text.len().wrapping_sub(6))
        .ok_or(WallTimeError)?;
    let (sign, rest) = match tail.as_bytes() {
        [b'+', ..] => (1, &tail[1..]),
        [b'-', ..] => (-1, &tail[1..]),
        _ => return Err(WallTimeError),
    };
    let (hours, minutes) = rest.split_once(':').ok_or(WallTimeError)?;
    let number = |digits: &str| digits.parse::<i32>().map_err(|_| WallTimeError);
    let seconds = sign * (number(hours)? * 3600 + number(minutes)? * 60);
    Offset::from_seconds(seconds).map_err(|_| WallTimeError)
}

impl Serialize for WallTime {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for WallTime {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let text = std::borrow::Cow::<str>::deserialize(deserializer)?;
        text.parse().map_err(serde::de::Error::custom)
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
    fn a_time_keeps_the_offset_of_its_zone() {
        let zone = TimeZone::get("America/Sao_Paulo").unwrap();
        let time = WallTime::in_zone("2026-12-25T13:00:00Z".parse().unwrap(), &zone);
        assert_eq!(time.to_string(), "2026-12-25T10:00:00-03:00");
    }
}
