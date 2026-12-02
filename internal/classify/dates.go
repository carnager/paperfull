package classify

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var months = map[string]int{
	"jan": 1, "januar": 1, "january": 1, "jän": 1, "jänner": 1,
	"feb": 2, "februar": 2, "february": 2,
	"mär": 3, "mrz": 3, "märz": 3, "maerz": 3, "mar": 3, "march": 3,
	"apr": 4, "april": 4,
	"mai": 5, "may": 5,
	"jun": 6, "juni": 6, "june": 6,
	"jul": 7, "juli": 7, "july": 7,
	"aug": 8, "august": 8,
	"sep": 9, "sept": 9, "september": 9,
	"okt": 10, "oct": 10, "oktober": 10, "october": 10,
	"nov": 11, "november": 11,
	"dez": 12, "dec": 12, "dezember": 12, "december": 12,
}

const monthAlt = `jänner|januar|january|jän|jan|februar|february|feb|märz|maerz|march|mär|mrz|mar|april|apr|mai|may|juni|june|jun|juli|july|jul|august|aug|september|sept|sep|oktober|october|okt|oct|november|nov|dezember|december|dez|dec`

var (
	reNumeric = regexp.MustCompile(`(?:^|[^\d])(\d{1,2})[./-](\d{1,2})[./-](\d{4}|\d{2})(?:[^\d]|$)`)
	reISO     = regexp.MustCompile(`(?:^|[^\d])(\d{4})-(\d{2})-(\d{2})(?:[^\d]|$)`)
	reDayName = regexp.MustCompile(`(?:^|[^\pL\d])(\d{1,2})\.?\s*(` + monthAlt + `)\.?\s+(\d{4})(?:[^\d]|$)`)
	reNameDay = regexp.MustCompile(`(?:^|[^\pL])(` + monthAlt + `)\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(\d{4})(?:[^\d]|$)`)
)

type found struct {
	pos   int
	date  time.Time
	birth bool // labelled as a date of birth
}

// FindDate returns the first plausible date in the text as YYYY-MM-DD, or "".
// dayFirst decides how 03/04/2024 is read (true = 3 April). Dates of birth
// ("Geb.Dat. 17.09.1979") are skipped: payslips and forms print them at
// the top, but they're never what the document is from.
func FindDate(text string, dayFirst bool) string {
	best := found{pos: -1}
	for _, h := range findDates(text, dayFirst) {
		if !h.birth && (best.pos < 0 || h.pos < best.pos) {
			best = h
		}
	}
	if best.pos < 0 {
		return ""
	}
	return best.date.Format("2006-01-02")
}

// IsBirthDate reports whether date (YYYY-MM-DD) appears in the text only
// as someone's date of birth.
func IsBirthDate(text, date string, dayFirst bool) bool {
	seen := false
	for _, h := range findDates(text, dayFirst) {
		if h.date.Format("2006-01-02") != date {
			continue
		}
		if !h.birth {
			return false
		}
		seen = true
	}
	return seen
}

// Words that label a date of birth, lower case. Matched shortly before the
// date on the same line.
var birthLabel = regexp.MustCompile(`(geb\.|geboren|geburt|date of birth|birth ?date|\bborn\b|d\.o\.b|\bdob\b|né\(e\) le|née? le|data di nascita|fecha de nacimiento)`)

func birthBefore(t string, pos int) bool {
	start := max(0, pos-30)
	before := t[start:pos]
	// Only the label right before this date: not the line before, not
	// another date's label ("Geb. 17.09.1979  Erstellt 18.01.2022").
	if i := strings.LastIndexAny(before, "\n0123456789"); i >= 0 {
		before = before[i+1:]
	}
	return birthLabel.MatchString(before)
}

func findDates(text string, dayFirst bool) []found {
	if len(text) > 20000 {
		text = text[:20000]
	}
	t := strings.ToLower(text)
	now := time.Now()
	var hits []found
	addHit := func(pos, y, m, d int) {
		if y < 100 {
			if y > now.Year()%100+1 {
				y += 1900
			} else {
				y += 2000
			}
		}
		if y < 1900 || m < 1 || m > 12 || d < 1 || d > 31 {
			return
		}
		dt := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.Local)
		if dt.Day() != d || dt.After(now.AddDate(0, 0, 1)) {
			return
		}
		hits = append(hits, found{pos, dt, birthBefore(t, pos)})
	}
	for _, m := range reNumeric.FindAllStringSubmatchIndex(t, -1) {
		a, b, y := atoi(t, m, 2), atoi(t, m, 4), atoi(t, m, 6)
		d, mo := a, b
		if !dayFirst {
			d, mo = b, a
		}
		if mo > 12 && d <= 12 {
			d, mo = mo, d
		}
		addHit(m[2], y, mo, d)
	}
	for _, m := range reISO.FindAllStringSubmatchIndex(t, -1) {
		addHit(m[2], atoi(t, m, 2), atoi(t, m, 4), atoi(t, m, 6))
	}
	for _, m := range reDayName.FindAllStringSubmatchIndex(t, -1) {
		addHit(m[2], atoi(t, m, 6), months[t[m[4]:m[5]]], atoi(t, m, 2))
	}
	for _, m := range reNameDay.FindAllStringSubmatchIndex(t, -1) {
		addHit(m[2], atoi(t, m, 6), months[t[m[2]:m[3]]], atoi(t, m, 4))
	}
	return hits
}

func atoi(s string, m []int, i int) int {
	n, _ := strconv.Atoi(s[m[i]:m[i+1]])
	return n
}
