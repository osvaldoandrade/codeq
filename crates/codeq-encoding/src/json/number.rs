//! Writing a number with a fraction.

/// Returns the shortest digits that give `value` when they are read: without a fraction when it is
/// whole, and with an exponent only when it is very small or very large.
pub(super) fn text(value: f64) -> String {
    let (digits, exponent) = shortest(value.abs());
    let sign = if value.is_sign_negative() { "-" } else { "" };
    if value == 0.0 {
        return format!("{sign}0");
    }
    let (first, others) = digits.split_at(1);
    match usize::try_from(exponent) {
        Err(_) if exponent >= -6 => {
            let zeros = "0".repeat(exponent.unsigned_abs() as usize - 1);
            format!("{sign}0.{zeros}{digits}")
        }
        Ok(more) if more < 21 => match others.split_at_checked(more) {
            None => format!("{sign}{digits:0<width$}", width = more + 1),
            Some((whole, "")) => format!("{sign}{first}{whole}"),
            Some((whole, fraction)) => format!("{sign}{first}{whole}.{fraction}"),
        },
        _ if others.is_empty() => format!("{sign}{first}e{exponent:+}"),
        _ => format!("{sign}{first}.{others}e{exponent:+}"),
    }
}

/// Returns the digits of a positive number, and the power of ten of the first one.
fn shortest(value: f64) -> (String, i32) {
    let few = format!("{value:e}");
    let count = few
        .bytes()
        .take_while(|c| *c != b'e')
        .filter(u8::is_ascii_digit)
        .count();
    // Two numbers with this few digits can be as near as each other. This takes the even one.
    let even = format!("{value:.*e}", count - 1);
    let (digits, exponent) = even.split_once('e').unwrap_or((&even, "0"));
    (
        digits.replace('.', ""),
        exponent.parse().unwrap_or_default(),
    )
}
