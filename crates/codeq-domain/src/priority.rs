//! How urgent a task is.

/// How urgent a task is, from 0 to 9. The highest goes first.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Priority(u8);

impl Priority {
    /// How many there are.
    pub const COUNT: usize = 10;

    const HIGHEST: u8 = 9;

    /// Returns the priority with a number, if there is one.
    pub const fn new(number: u8) -> Option<Self> {
        if number <= Self::HIGHEST {
            Some(Self(number))
        } else {
            None
        }
    }

    /// Returns the priority that is closest to a number.
    pub fn nearest(number: i64) -> Self {
        let number = number.clamp(0, i64::from(Self::HIGHEST));
        Self(u8::try_from(number).unwrap_or_default())
    }

    /// Returns the number.
    pub const fn get(self) -> u8 {
        self.0
    }

    /// Returns all priorities, the highest one first.
    pub fn from_the_highest() -> impl Iterator<Item = Self> {
        (0..=Self::HIGHEST).rev().map(Self)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_priority_is_from_0_to_9() {
        for (number, nearest) in [
            (i64::MIN, 0),
            (-1, 0),
            (4, 4),
            (9, 9),
            (10, 9),
            (i64::MAX, 9),
        ] {
            assert_eq!(Priority::nearest(number).get(), nearest, "{number}");
        }
        assert_eq!(Priority::new(9), Some(Priority::nearest(9)));
        assert_eq!(Priority::new(10), None);
        let all: Vec<_> = Priority::from_the_highest().map(Priority::get).collect();
        assert_eq!(all, [9, 8, 7, 6, 5, 4, 3, 2, 1, 0]);
        assert_eq!(all.len(), Priority::COUNT);
    }
}
