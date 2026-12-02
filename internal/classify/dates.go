package classify

import (
	"regexp"
	"sort"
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
	// Only a month: "für August 2023", "Abr.Mo. 01.2022".
	reMonthYear    = regexp.MustCompile(`(?:^|[^\pL\d.])(` + monthAlt + `)\.?\s+(\d{4})(?:[^\d]|$)`)
	reNumMonthYear = regexp.MustCompile(`(?:^|[^\d.,/])(\d{1,2})[./](\d{4})(?:[^\d.,/]|$)`)
)

// A date found in the text, and how likely it is the one the document is
// from: the lowest rank wins, the first in the text among equals.
type found struct {
	pos     int
	date    time.Time
	monthly bool // only month and year were given
	rank    rank
}

type rank int

const (
	rankIssue rank = iota // "Datum:", "Erstellt", "Musterstadt, den": when the letter was written
	rankPlain             // a date without a label
	rankMonth             // only a month: "für August 2023"
	rankOld               // much older than the newest date in it: "Eintritt 01.02.10" on a 2023 payslip
	rankOther             // due dates, periods, "Kunde seit", "Stand": a date, but not the letter's
	rankBirth             // "Geb.Dat.": never the letter's date
)

// Words before a date, lower case. Birth is checked first, then the
// others: "Geburtsdatum" and "Fälligkeitsdatum" end in "datum" too. "Datum"
// only counts on its own or in a few words that mean the letter's date:
// payslips have "Eintritts-Datum", forms "Lieferdatum".
var (
	birthLabel = regexp.MustCompile(`(geb\.|geboren|geburt|date of birth|birth ?date|\bborn\b|d\.o\.b|\bdob\b|né\(e\) le|née? le|data di nascita|fecha de nacimiento)`)
	otherLabel = regexp.MustCompile(`(fällig|faellig|zahlbar|\bbis\b|gültig|gueltig|\bgilt\b|\bab\b|\bseit\b|beginn|eintritt|austritt|zeitraum|laufzeit|ablauf|\bzum\b|kündigung|\bstand\b|liefer|leistung|\bdue\b|\bpayable\b|\bvalid\b|\buntil\b|\bsince\b|\bperiod\b|\bexpir|\bstart|\bto\b|^\s*[-–]\s*$)`)
	monthLabel = regexp.MustCompile(`(monat|month|\bmo\.|\bfür\b|\bfuer\b|\bfor\b|abrechnung|periode)`)
	issueLabel = regexp.MustCompile(`((^|[\s:(|])(rechnungs|ausstellungs|erstellungs|druck|brief|bescheid)?datum\b|(^|[\s:(|])date\b|erstellt|ausgestellt|\bden\b|\bdated\b|\bissued\b|\bcreated\b)`)
)

// wordsBefore returns the few words right before pos on the same line,
// up to the previous number: not the line before, not another date's label
// ("Geb. 17.09.1979  Erstellt 18.01.2022"). Runs of spaces (tables) count
// as one, and a word cut off at the start is dropped.
func wordsBefore(t string, pos int) string {
	before := t[max(0, pos-120):pos]
	if i := strings.LastIndexAny(before, "\n0123456789"); i >= 0 {
		before = before[i+1:]
	}
	before = strings.Join(strings.Fields(before), " ")
	if len(before) > 30 {
		before = before[len(before)-30:]
		if i := strings.IndexByte(before, ' '); i >= 0 {
			before = before[i+1:]
		} else {
			before = ""
		}
	}
	if strings.HasSuffix(t[:pos], " ") || strings.HasSuffix(t[:pos], "\t") {
		before += " "
	}
	return before
}

func labelBefore(t string, pos int) rank {
	before := wordsBefore(t, pos)
	switch {
	case birthLabel.MatchString(before):
		return rankBirth
	case otherLabel.MatchString(before):
		return rankOther
	case issueLabel.MatchString(before):
		return rankIssue
	}
	return rankPlain
}

// FindDate returns the date the document is from as YYYY-MM-DD, or "".
// dayFirst decides how 03/04/2024 is read (true = 3 April). A date labelled
// as the letter's ("Datum:", "Erstellt", "Musterstadt, den") wins, then the
// first one without a label, then a month ("für August 2023", as its first
// day), then dates much older than the rest and due dates or periods. Dates
// of birth ("Geb.Dat. 17.09.1979", printed at the top of payslips and
// forms) are never used.
func FindDate(text string, dayFirst bool) string {
	h, ok := best(findDates(text, dayFirst))
	if !ok {
		return ""
	}
	return h.date.Format("2006-01-02")
}

func best(hits []found) (found, bool) {
	var b found
	ok := false
	for _, h := range hits { // in text order
		if h.rank < rankBirth && (!ok || h.rank < b.rank) {
			b, ok = h, true
		}
	}
	return b, ok
}

// CheckDate looks at a date someone else (the AI) picked. If it should be
// replaced, it returns the date to use (may be "") and why; reason "" means
// keep it. A date of birth is replaced. So is a due date, a period or an
// old date when the text has a better one, and a date that isn't in the
// text at all when the text has one labelled as the letter's.
func CheckDate(text, date string, dayFirst bool) (string, string) {
	if date == "" {
		return "", ""
	}
	hits := findDates(text, dayFirst)
	seen := rank(-1)
	for _, h := range hits {
		same := h.date.Format("2006-01-02") == date
		if h.monthly {
			same = h.date.Format("2006-01") == date[:min(7, len(date))]
		}
		if same && (seen < 0 || h.rank < seen) {
			seen = h.rank
		}
	}
	b, ok := best(hits)
	use := ""
	if ok {
		use = b.date.Format("2006-01-02")
	}
	switch {
	case use == date, seen >= 0 && seen <= rankPlain:
		return "", ""
	case seen == rankMonth:
		// It guessed the day of a month the text names ("August 2023").
		// Fine, unless the letter says exactly when it was written.
		if b.rank == rankIssue {
			return use, "the letter has its own date"
		}
		return "", ""
	case seen == rankBirth:
		return use, "date of birth"
	case seen >= 0 && ok && b.rank <= rankMonth:
		return use, "a due date, period or old date; the letter has a better one"
	case seen < 0 && ok && b.rank == rankIssue:
		return use, "not in the text; the letter has its own date"
	}
	return "", ""
}

func findDates(text string, dayFirst bool) []found {
	if len(text) > 20000 {
		text = text[:20000]
	}
	// Text recognition sometimes reads "Juli" as "Julı".
	t := strings.ReplaceAll(strings.ToLower(text), "ı", "i")
	now := time.Now()
	var hits []found
	addHit := func(pos, y, m, d int, monthly bool) {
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
		r := labelBefore(t, pos)
		if monthly && r == rankPlain {
			r = rankMonth
		}
		hits = append(hits, found{pos, dt, monthly, r})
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
		addHit(m[2], y, mo, d, false)
	}
	for _, m := range reISO.FindAllStringSubmatchIndex(t, -1) {
		addHit(m[2], atoi(t, m, 2), atoi(t, m, 4), atoi(t, m, 6), false)
	}
	for _, m := range reDayName.FindAllStringSubmatchIndex(t, -1) {
		addHit(m[2], atoi(t, m, 6), months[t[m[4]:m[5]]], atoi(t, m, 2), false)
	}
	for _, m := range reNameDay.FindAllStringSubmatchIndex(t, -1) {
		addHit(m[2], atoi(t, m, 6), months[t[m[2]:m[3]]], atoi(t, m, 4), false)
	}
	for _, m := range reMonthYear.FindAllStringSubmatchIndex(t, -1) {
		// "21. August 2024" is a whole date, found above.
		if before := strings.TrimRight(t[:m[2]], " ."); before != "" && before[len(before)-1] >= '0' && before[len(before)-1] <= '9' {
			continue
		}
		addHit(m[2], atoi(t, m, 4), months[t[m[2]:m[3]]], 1, true)
	}
	for _, m := range reNumMonthYear.FindAllStringSubmatchIndex(t, -1) {
		// "01.2022" alone is too often a code in a table; it needs a label.
		if monthLabel.MatchString(wordsBefore(t, m[2])) {
			addHit(m[2], atoi(t, m, 4), atoi(t, m, 2), 1, true)
		}
	}
	// Much older than the newest date in the document: an entry date, a
	// form's version, a law cited. Only used if there's nothing else.
	var newest time.Time
	for _, h := range hits {
		if h.rank != rankBirth && h.date.After(newest) {
			newest = h.date
		}
	}
	for i := range hits {
		if (hits[i].rank == rankPlain || hits[i].rank == rankMonth) && hits[i].date.Before(newest.AddDate(-2, 0, 0)) {
			hits[i].rank = rankOld
		}
	}
	sort.SliceStable(hits, func(a, b int) bool { return hits[a].pos < hits[b].pos })
	return hits
}

var reNameDate = regexp.MustCompile(`(?:^|[^\d])((?:19|20)\d\d)([-_.]?)(\d\d)([-_.]?)(\d\d)(?:[^\d]|$)`)

// DateInName returns a date in a file name as YYYY-MM-DD: "2024-03-12
// Rechnung.pdf", "scan_20240312_0815.pdf". Year first only: "01012019" in
// a scanner's name is too ambiguous.
func DateInName(name string) string {
	now := time.Now()
	for _, m := range reNameDate.FindAllStringSubmatch(name, -1) {
		if m[2] != m[4] {
			continue // "2024-0312" is no date
		}
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[3])
		d, _ := strconv.Atoi(m[5])
		dt := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.Local)
		if y >= 1990 && dt.Month() == time.Month(mo) && dt.Day() == d && !dt.After(now.AddDate(0, 0, 1)) {
			return dt.Format("2006-01-02")
		}
	}
	return ""
}

// DeviceClockOK reports whether a date a scanner or camera wrote into a
// file can be believed. Devices whose clock was reset write their default:
// 1 January (2000, 2019, …) just after midnight, or 1970.
func DeviceClockOK(t time.Time) bool {
	if t.Year() < 1990 || t.After(time.Now().AddDate(0, 0, 1)) {
		return false
	}
	return !(t.Month() == time.January && t.Day() == 1 && t.Hour() == 0)
}

func atoi(s string, m []int, i int) int {
	n, _ := strconv.Atoi(s[m[i]:m[i+1]])
	return n
}
