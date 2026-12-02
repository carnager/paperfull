package classify

import (
	"testing"
	"time"
)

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
		// A labelled letter date beats dates printed before it.
		{"Kunde seit 01.04.2010\nMusterstadt, den 12.03.2024", true, "2024-03-12"},
		{"Zeitraum 01.01.2023 - 31.12.2023\nDatum: 15.01.2024", true, "2024-01-15"},
		{"Fälligkeitsdatum 20.03.2024 Rechnungsdatum 06.03.2024", true, "2024-03-06"},
		{"Zahlbar bis 17.02.2024", true, "2024-02-17"}, // better than nothing
		// From real letters: table headers, form versions, laws cited.
		{"Austritt Besch.-Zeit\n.10 01.02.10 01.02.10 |\nGehaltsmitteilung für August 2023\nts-Datum 08.11.2015", true, "2023-08-01"},
		{"Lieferdatum 08.11.2015\nGilt-ab 01.01.2016\nfür Juli 2021", true, "2021-07-01"},
		{"(Stand:19.08.2024)\nSchreiben vom 05.11.2024 zur Vertrags-Nr.", true, "2024-11-05"},
		{"24.03.2023\nnach dem Stand vom 17.03.23\nABl. L 321 vom 17.12.2018", true, "2023-03-24"},
		{"Abr.Mo. 01.2022", true, "2022-01-01"},
		{"07.2025 PV-AN 65,20 388,50", true, ""}, // a code in a table, not a month
		{"Steinke für Julı 2020", true, "2020-07-01"},
		{"             Lieferdatum                         08.11.2015\nfür Juli 2020", true, "2020-07-01"},
		{"Seite 1 von 2, 21. August 2024", true, "2024-08-21"},
	}
	for _, c := range cases {
		if got := FindDate(c.text, c.dayFirst); got != c.want {
			t.Errorf("FindDate(%q, %v) = %q, want %q", c.text, c.dayFirst, got, c.want)
		}
	}
}

func TestCheckDate(t *testing.T) {
	payslip := "Geb.Dat. 17.09.1979 Versand\nErstellt 18.01.2022\nAbr.Mo. 01.2022"
	invoice := "Rechnungsdatum: 03.02.2024\nLeistungszeitraum 01.01.2024 - 31.01.2024\nZahlbar bis 17.02.2024"
	cases := []struct {
		text, date, want string
		replaced         bool
	}{
		{payslip, "1979-09-17", "2022-01-18", true}, // date of birth
		{payslip, "2022-01-18", "", false},          // the labelled one
		{payslip, "2022-01-31", "2022-01-18", true}, // made up (end of the month) while the letter has a date
		{invoice, "2024-02-17", "2024-02-03", true}, // due date
		{invoice, "2024-01-01", "2024-02-03", true}, // start of the period
		{invoice, "2024-01-31", "2024-02-03", true}, // end of the period ("- 31.01.2024")
		{invoice, "2024-02-03", "", false},
		{"Zahlbar bis 17.02.2024", "2024-02-17", "", false},   // nothing better
		{"Hallo, am 12.03.2024 war", "2024-03-01", "", false}, // no labelled date: the AI may know better
		{"Geb. 01.02.2020\nDatum: 01.02.2020", "2020-02-01", "", false},
		{"Geburtsdatum 01.02.1980", "1980-02-01", "", true},                                            // birth, and nothing else: no date
		{"Gehaltsmitteilung für August 2023\nEintritt 01.02.10", "2023-08-31", "", false},              // a day guessed for the month named: fine
		{"Gehaltsmitteilung für August 2023\n.10 01.02.10 01.02.10", "2010-02-01", "2023-08-01", true}, // the old entry date
	}
	for _, c := range cases {
		got, why := CheckDate(c.text, c.date, true)
		if (why != "") != c.replaced || got != c.want {
			t.Errorf("CheckDate(%q, %s) = %q (%q), want %q replaced=%v", c.text, c.date, got, why, c.want, c.replaced)
		}
	}
}

func TestDateInName(t *testing.T) {
	for name, want := range map[string]string{
		"2026-02-03-E79221E3X114452_01012019_000337_000280.pdf": "2026-02-03",
		"scan_20240312_0815.pdf":                                "2024-03-12",
		"2024_03_12 Rechnung.pdf":                               "2024-03-12",
		"E79221E3X114452_01012019_000106_000285.pdf":            "", // a scanner's MMDDYYYY: too ambiguous
		"Rechnung 4711.pdf":                                     "",
		"2024-0312.pdf":                                         "",
		"2024-13-01.pdf":                                        "",
		"2999-01-01.pdf":                                        "",
	} {
		if got := DateInName(name); got != want {
			t.Errorf("DateInName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestDeviceClockOK(t *testing.T) {
	ok := func(y, mo, d, h int) bool {
		return DeviceClockOK(time.Date(y, time.Month(mo), d, h, 3, 0, 0, time.Local))
	}
	if !ok(2024, 1, 21, 7) || !ok(2024, 1, 1, 14) {
		t.Error("normal dates should be believed")
	}
	if ok(2019, 1, 1, 0) || ok(2000, 1, 1, 0) || ok(1970, 3, 5, 12) || ok(2999, 1, 2, 3) {
		t.Error("reset clocks and impossible dates should not")
	}
}
