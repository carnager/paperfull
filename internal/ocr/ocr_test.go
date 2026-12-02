package ocr

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func needTools(t *testing.T) {
	t.Helper()
	if err := CheckTools(); err != nil {
		t.Skip(err)
	}
}

// A PDF with text on most pages and one scanned page (say, a signed last
// page) must get that page read too, or its words can't be found.
func TestMixedPDFReadsScannedPages(t *testing.T) {
	needTools(t)
	ctx := context.Background()
	dir := t.TempDir()
	scan := "../../samples/Stromrechnung-2025.pdf" // one scanned page, no text
	// A page with text: let tesseract make a searchable copy of the scan.
	if out, err := exec.Command("pdftoppm", "-r", "150", "-png", "-singlefile", scan, filepath.Join(dir, "img")).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if out, err := exec.Command("tesseract", filepath.Join(dir, "img.png"), filepath.Join(dir, "text"), "-l", "eng", "pdf").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	text := filepath.Join(dir, "text.pdf")
	mixed := filepath.Join(dir, "mixed.pdf")
	if out, err := exec.Command("pdfunite", text, text, scan, mixed).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}

	one, _ := exec.Command("pdftotext", text, "-").Output()
	per := strings.Count(string(one), "Stadtwerke") // a few times on each page
	if per == 0 {
		t.Fatal("test page has no text")
	}

	work := t.TempDir()
	res, err := Process(ctx, Config{Languages: "eng", DPI: 150, Jobs: 2, PSM: 3}, mixed, work)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(res.Text, "Stadtwerke") / per; n != 3 {
		t.Errorf("text from %d pages, want all 3", n)
	}
	if res.ArchivePath == "" {
		t.Fatal("no searchable PDF made")
	}
	if n, err := pdfPages(ctx, res.ArchivePath); err != nil || n != 3 {
		t.Errorf("searchable PDF has %d pages (%v), want 3", n, err)
	}
	out, _ := exec.Command("pdftotext", res.ArchivePath, "-").Output()
	if n := strings.Count(string(out), "Stadtwerke") / per; n != 3 {
		t.Errorf("searchable PDF has text on %d pages, want 3", n)
	}

	// A PDF that has text on every page is left as it is.
	res, err = Process(ctx, Config{Languages: "eng", DPI: 150, Jobs: 2, PSM: 3}, text, t.TempDir())
	if err != nil || res.ArchivePath != "" || !strings.Contains(res.Text, "Stadtwerke") {
		t.Errorf("text PDF: archive %q, err %v", res.ArchivePath, err)
	}
}

func TestToolTimeout(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip(err)
	}
	old := ToolTimeout
	ToolTimeout = 200 * time.Millisecond
	t.Cleanup(func() { ToolTimeout = old })
	start := time.Now()
	_, err := run(context.Background(), "sleep", "30")
	if err == nil || !strings.Contains(err.Error(), "took longer than") {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}
