package classify

import "testing"

func TestFindDate(t *testing.T) {
	cases := []struct {
		text     string
		dayFirst bool
		want     string
	}{
		{"Rechnungsdatum: 14.03.2025", true, "2025-03-14"},
		{"Musterstadt, den 21. August 2024", true, "2024-08-21"},
		{"Datum: 02. Januar 2026", true, "2026-01-02"},
		{"am 3. März 2023 erhalten", true, "2023-03-03"},
		{"Invoice date: March 5, 2024", true, "2024-03-05"},
		{"Date: 2023-11-30", true, "2023-11-30"},
		{"03/04/2024", true, "2024-04-03"},
		{"03/04/2024", false, "2024-03-04"},
		{"13/04/2024", false, "2024-04-13"}, // impossible month swaps back
		{"Kunde 4711, Tel 0171-555 1234", true, ""},
		{"gültig bis 31.12.2999, ausgestellt 01.02.2020", true, "2020-02-01"}, // future dates skipped
		{"31.02.2024 is not a date, 28.02.2024 is", true, "2024-02-28"},
		{"Stand 01.05.22", true, "2022-05-01"},
		// Dates of birth are skipped (the payslip that started this).
		{"Kd / Ak 1431 / 21 PersNr. 210122\nSV-Nr. 13170979S076 Sachb. 0003\nGeb.Dat. 17.09.1979 Versand\nErstellt 18.01.2022", true, "2022-01-18"},
		{"Geb. 17.09.1979  Erstellt 18.01.2022", true, "2022-01-18"},
		{"Geburtsdatum: 01.02.1980\nBescheid vom 05.06.2024", true, "2024-06-05"},
		{"Date of birth: March 5, 1980. Issued March 6, 2024", true, "2024-03-06"},
		{"geboren am 3. März 1950", true, ""},
		{"Osborne 12.03.2024", true, "2024-03-12"},
	}
	for _, c := range cases {
		if got := FindDate(c.text, c.dayFirst); got != c.want {
			t.Errorf("FindDate(%q, %v) = %q, want %q", c.text, c.dayFirst, got, c.want)
		}
	}
}

func TestIsBirthDate(t *testing.T) {
	text := "Geb.Dat. 17.09.1979 Versand\nErstellt 18.01.2022"
	if !IsBirthDate(text, "1979-09-17", true) {
		t.Error("17.09.1979 is labelled as a date of birth")
	}
	if IsBirthDate(text, "2022-01-18", true) || IsBirthDate(text, "2020-01-01", true) {
		t.Error("only labelled dates count")
	}
	// The same date elsewhere without the label: it may be the real one.
	if IsBirthDate("Geb. 01.02.2020\nDatum: 01.02.2020", "2020-02-01", true) {
		t.Error("also appears as a plain date")
	}
}
