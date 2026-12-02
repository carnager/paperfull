// Package system looks at the machine paperfull runs on: which programs and
// OCR languages are installed, how to install missing ones on this system,
// how much GPU memory there is, and under which addresses it can be reached.
package system

import (
	"bufio"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Language is an OCR language tesseract can have.
type Language struct {
	Code string `json:"code"` // tesseract's code, e.g. "deu"
	Name string `json:"name"` // e.g. "German"
	ISO  string `json:"iso"`  // two-letter code browsers and locales use, e.g. "de"
}

// Languages people commonly scan letters in. Others work too (any installed
// tesseract language can be picked), they just show up with their code.
var Languages = []Language{
	{"eng", "English", "en"}, {"deu", "German", "de"}, {"fra", "French", "fr"},
	{"spa", "Spanish", "es"}, {"ita", "Italian", "it"}, {"nld", "Dutch", "nl"},
	{"por", "Portuguese", "pt"}, {"pol", "Polish", "pl"}, {"ces", "Czech", "cs"},
	{"slk", "Slovak", "sk"}, {"hun", "Hungarian", "hu"}, {"ron", "Romanian", "ro"},
	{"swe", "Swedish", "sv"}, {"dan", "Danish", "da"}, {"nor", "Norwegian", "no"},
	{"fin", "Finnish", "fi"}, {"tur", "Turkish", "tr"}, {"ell", "Greek", "el"},
	{"rus", "Russian", "ru"}, {"ukr", "Ukrainian", "uk"}, {"hrv", "Croatian", "hr"},
	{"slv", "Slovenian", "sl"}, {"srp", "Serbian", "sr"}, {"bul", "Bulgarian", "bg"},
	{"cat", "Catalan", "ca"}, {"est", "Estonian", "et"}, {"lav", "Latvian", "lv"},
	{"lit", "Lithuanian", "lt"}, {"jpn", "Japanese", "ja"}, {"chi_sim", "Chinese", "zh"},
	{"kor", "Korean", "ko"}, {"ara", "Arabic", "ar"}, {"heb", "Hebrew", "he"},
}

// LanguageName returns a readable name for a tesseract language code.
func LanguageName(code string) string {
	for _, l := range Languages {
		if l.Code == code {
			return l.Name
		}
	}
	return code
}

// LanguageForISO maps "de" (or "de-AT", "de_DE.UTF-8") to tesseract's "deu".
func LanguageForISO(tag string) string {
	tag = strings.ToLower(tag)
	if i := strings.IndexAny(tag, "-_.@"); i >= 0 {
		tag = tag[:i]
	}
	if tag == "nb" || tag == "nn" {
		tag = "no"
	}
	for _, l := range Languages {
		if l.ISO == tag {
			return l.Code
		}
	}
	return ""
}

// InstalledLanguages lists the OCR languages tesseract has (without the
// "osd" orientation data, see HasOSD). nil if tesseract isn't installed.
func InstalledLanguages() []string {
	out, err := exec.Command("tesseract", "--list-langs").Output()
	if err != nil {
		return nil
	}
	langs := []string{}
	for _, l := range strings.Split(string(out), "\n")[1:] {
		if l = strings.TrimSpace(l); l != "" && l != "osd" && l != "equ" {
			langs = append(langs, l)
		}
	}
	slices.Sort(langs)
	return langs
}

// HasOSD reports whether tesseract can tell which way up a page is.
func HasOSD() bool {
	out, _ := exec.Command("tesseract", "--list-langs").Output()
	return slices.Contains(strings.Fields(string(out)), "osd")
}

// Distro identifies the system for install instructions: "arch",
// "debian" (also Ubuntu, Mint, …), "fedora", "macos" or "" (unknown).
func Distro() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return ""
	}
	defer f.Close()
	ids := []string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if ok && (k == "ID" || k == "ID_LIKE") {
			ids = append(ids, strings.Fields(strings.Trim(v, `"'`))...)
		}
	}
	for _, d := range []string{"arch", "debian", "ubuntu", "fedora"} {
		if slices.Contains(ids, d) {
			if d == "ubuntu" {
				return "debian"
			}
			return d
		}
	}
	return ""
}

// Install returns the command that installs a missing piece on this
// system, or "" if we don't know it. what is "tesseract", "poppler",
// "osd", "libreoffice", "ollama" or "lang:<tesseract code>".
func Install(distro, what string) string {
	lang, isLang := strings.CutPrefix(what, "lang:")
	switch distro {
	case "arch":
		pkg := map[string]string{"tesseract": "tesseract", "poppler": "poppler", "osd": "tesseract-data-osd",
			"libreoffice": "libreoffice-fresh", "ollama": "ollama"}[what]
		if isLang {
			pkg = "tesseract-data-" + lang
		}
		if pkg != "" {
			return "sudo pacman -S " + pkg
		}
	case "debian":
		pkg := map[string]string{"tesseract": "tesseract-ocr", "poppler": "poppler-utils", "osd": "tesseract-ocr-osd",
			"libreoffice": "libreoffice"}[what]
		if isLang {
			pkg = "tesseract-ocr-" + strings.ReplaceAll(lang, "_", "-")
		}
		if pkg != "" {
			return "sudo apt install " + pkg
		}
	case "fedora":
		pkg := map[string]string{"tesseract": "tesseract", "poppler": "poppler-utils", "libreoffice": "libreoffice"}[what]
		if isLang {
			pkg = "tesseract-langpack-" + lang
		}
		if pkg != "" {
			return "sudo dnf install " + pkg
		}
	case "macos":
		pkg := map[string]string{"tesseract": "tesseract", "poppler": "poppler", "osd": "tesseract-lang",
			"ollama": "ollama"}[what]
		if isLang {
			pkg = "tesseract-lang"
		}
		if what == "libreoffice" {
			return "brew install --cask libreoffice"
		}
		if pkg != "" {
			return "brew install " + pkg
		}
	}
	if what == "ollama" {
		return "curl -fsSL https://ollama.com/install.sh | sh"
	}
	return ""
}

// GPUMemoryGB returns the memory of the largest graphics card in GB, or 0
// when it can't be found out. On Macs, where the GPU shares the main
// memory, it is about two thirds of that.
func GPUMemoryGB() float64 {
	best := 0.0
	if out, err := exec.Command("nvidia-smi", "--query-gpu=memory.total", "--format=csv,noheader,nounits").Output(); err == nil {
		for _, l := range strings.Fields(string(out)) {
			if mb, err := strconv.ParseFloat(l, 64); err == nil {
				best = max(best, mb/1024)
			}
		}
	}
	// AMD (and Intel Arc) cards report their memory in sysfs.
	files, _ := filepath.Glob("/sys/class/drm/card*/device/mem_info_vram_total")
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			if n, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64); err == nil {
				best = max(best, n/(1<<30))
			}
		}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			if n, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64); err == nil {
				best = max(best, n/(1<<30)*2/3)
			}
		}
	}
	return best
}

// Addresses lists this machine's addresses in the local network (no
// loopback, no link-local), for "open paperfull on your phone at …".
func Addresses() []string {
	var out []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		// Container and VPN bridges aren't where a phone would find us.
		if strings.HasPrefix(ifc.Name, "docker") || strings.HasPrefix(ifc.Name, "br-") ||
			strings.HasPrefix(ifc.Name, "veth") || strings.HasPrefix(ifc.Name, "virbr") {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, ipn.IP.String())
		}
	}
	return out
}
