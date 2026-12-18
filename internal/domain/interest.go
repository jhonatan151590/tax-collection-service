package domain

import "time"

// InterestCents computes simple daily interest, truncated to whole cents:
//
//	principal * (annualRateBps / 10000) * days / 365
//
// It uses integer arithmetic only, so there is no floating point drift.
func InterestCents(principalCents int64, annualRateBps int, days int) int64 {
	if principalCents <= 0 || annualRateBps <= 0 || days <= 0 {
		return 0
	}
	return principalCents * int64(annualRateBps) * int64(days) / (10000 * 365)
}

// AddMonths adds calendar months to a date, clamping the day to the target
// month (Jan 31 + 1 month = Feb 28/29).
func AddMonths(t time.Time, months int) time.Time {
	t = DateOnly(t)
	y, m, d := t.Date()
	total := int(m) - 1 + months
	ny := y + total/12
	nm := time.Month(total%12 + 1)
	if nm < 1 {
		nm += 12
		ny--
	}
	last := daysInMonth(ny, nm)
	if d > last {
		d = last
	}
	return time.Date(ny, nm, d, 0, 0, 0, 0, time.UTC)
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
