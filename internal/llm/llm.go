// Package llm asks a local language model (via Ollama) to read a document
// and suggest its sender, type, title and date.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Client struct {
	URL   string // e.g. http://127.0.0.1:11434
	Model string // e.g. gemma4:e4b
	HTTP  *http.Client
}

func New(url, model string) *Client {
	return &Client{
		URL:   strings.TrimRight(url, "/"),
		Model: model,
		// Generous: the first request has to load the model into memory.
		HTTP: &http.Client{Timeout: 3 * time.Minute},
	}
}

// Suggestion is what the model thinks about a document. Empty fields mean
// "don't know".
type Suggestion struct {
	Sender string `json:"sender"`
	Type   string `json:"type"`
	Title  string `json:"title"`
	Date   string `json:"date"`
}

const systemPrompt = `You read the OCR text of a scanned document from someone's personal archive and extract metadata. Answer with JSON only.
sender: who issued or sent the document (company, authority or person), exactly as named in the document, short everyday form without legal form or address, e.g. "Stadtwerke Musterstadt", "Finanzamt Musterstadt", "Allianz". Never a form field, a signature line or a heading. NEVER the recipient the document is addressed to. Always answer with the sender from the document, even if it is not in the list of known senders. Use a known sender's spelling only when it is clearly the same organisation. The text comes from text recognition and can have errors: if the sender appears several times (letterhead, footer, bank details), use the best readable one and write the name as it is really spelled. Empty string only if the document names no sender at all.
type: what kind of document it is, in the document's language, one or two words, as specific as a person filing it would say (e.g. Rechnung, Gehaltsabrechnung, Steuerbescheid, Kontoauszug, Vertrag, Mahnung, Vollmacht, Urkunde, Invoice). "Brief" or "Letter" only if nothing more specific fits.
title: what this particular document is about, so it can be told apart from other documents of the same type: the subject, and the month or year it is about if it covers a period. In the document's language, 2 to 6 words. Not just the type on its own. Never the name of the person it is addressed to, no salutation ("Herrn", "Frau"), no sender, no reference numbers. Good: "Gehaltsabrechnung Juli 2021", "Einkommensteuerbescheid 2022", "Nebenkostenabrechnung 2019", "Rechnung Zahnreinigung", "Kostenvoranschlag Fahrradreparatur", "Kündigung Mobilfunkvertrag". Bad: "Rechnung", "Gehaltsmitteilung Herrn Max Mustermann", "Brief".
date: the date the document was issued or created as YYYY-MM-DD, or empty string. Never a date of birth.`

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"sender": map[string]string{"type": "string"},
		"type":   map[string]string{"type": "string"},
		"title":  map[string]string{"type": "string"},
		"date":   map[string]string{"type": "string"},
	},
	"required": []string{"sender", "type", "title", "date"},
}

// maxText keeps the prompt small: the first page or two say who sent it.
const maxText = 4000

func limitList(names []string, n int) string {
	if len(names) > n {
		names = names[:n]
	}
	if len(names) == 0 {
		return "(none yet)"
	}
	return strings.Join(names, ", ")
}

// Suggest reads the document text and returns the model's guess. Known
// senders help it reuse your spelling. Types are not sent: the list made
// small models force documents into ill-fitting types, so the caller maps
// the free answer onto existing types instead.
func (c *Client) Suggest(ctx context.Context, text string, senders []string) (Suggestion, error) {
	var out Suggestion
	if len(text) > maxText {
		text = text[:maxText]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	if strings.TrimSpace(text) == "" {
		return out, nil
	}
	user := "Known senders (for spelling only): " + limitList(senders, 300) + "\n\nDocument text:\n" + text
	content, err := c.chat(ctx, systemPrompt, user, schema)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(content), &out); err != nil {
		return out, fmt.Errorf("%s gave no usable answer: %w", c.Model, err)
	}
	out.Sender = clean(out.Sender, 80)
	if !looksLikeName(out.Sender) {
		out.Sender = ""
	}
	out.Type = clean(out.Type, 40)
	out.Title = clean(dropSalutation(out.Title), 100)
	out.Date = strings.TrimSpace(out.Date)
	if _, err := time.Parse("2006-01-02", out.Date); err != nil || out.Date > time.Now().AddDate(0, 0, 1).Format("2006-01-02") {
		out.Date = ""
	}
	return out, nil
}

// chat sends one question and returns the model's answer, which follows
// the JSON schema.
func (c *Client) chat(ctx context.Context, system, user string, format any) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":  c.Model,
		"stream": false,
		"format": format,
		// Thinking models (qwen3.x) would reason for many seconds before
		// filling a few fields; it doesn't help here. Ignored by others.
		"think":      false,
		"keep_alive": "15m",
		"options":    map[string]any{"temperature": 0},
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking %s: %w", c.Model, err)
	}
	defer resp.Body.Close()
	var r struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", fmt.Errorf("reading answer from %s: %w", c.Model, err)
	}
	if r.Error != "" {
		return "", fmt.Errorf("%s: %s", c.Model, r.Error)
	}
	return r.Message.Content, nil
}

// What SameAs asks about.
const (
	AskType   = "type"
	AskSender = "sender"
)

const sameAsSystem = `You keep a personal document archive tidy. You are given a new name and the names that already exist. Answer with JSON only: {"match": "<existing name>"} if the new name means the same thing as one existing name, else {"match": ""}. The match must be copied exactly from the list.`

// SameAs asks whether a new document type or sender means the same as one
// that exists ("Gehaltsmitteilung" and "Gehaltsabrechnung", "Melteser" and
// "Malteser"). It returns the existing name, or "" if there is none. The
// answer is only accepted if it is one of the existing names.
func (c *Client) SameAs(ctx context.Context, what, name string, existing []string) (string, error) {
	if name == "" || len(existing) == 0 {
		return "", nil
	}
	var user string
	switch what {
	case AskType:
		user = "Existing document types: " + limitList(existing, 300) + "\n\nNew document type: \"" + name + "\"\n\n" +
			"Is the new type the same kind of document as one of the existing types: another word for it, a synonym, " +
			"singular or plural, a different spelling? Someone filing papers would put both into the same folder. " +
			"A more specific kind that is still the same thing counts (\"Stromrechnung\" is a \"Rechnung\"). " +
			"Different kinds do not count, even if related (\"Mahnung\" is not a \"Rechnung\", \"Vertrag\" is not a \"Kündigung\")."
	default:
		user = "Existing senders: " + limitList(existing, 300) + "\n\nNew sender: \"" + name + "\"\n\n" +
			"Is the new sender the same organisation or person as one of the existing senders: a different spelling, " +
			"with or without legal form or department, an abbreviation, or a misspelling from text recognition " +
			"(\"Melteser\" for \"Malteser\")? Different organisations that only share a word do not count " +
			"(\"Stadtwerke Bonn\" is not \"Stadtwerke Köln\")."
	}
	content, err := c.chat(ctx, sameAsSystem, user, map[string]any{
		"type":       "object",
		"properties": map[string]any{"match": map[string]string{"type": "string"}},
		"required":   []string{"match"},
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Match string `json:"match"`
	}
	if err := json.Unmarshal([]byte(content), &out); err != nil {
		return "", fmt.Errorf("%s gave no usable answer: %w", c.Model, err)
	}
	m := clean(out.Match, 200)
	for _, e := range existing {
		if strings.EqualFold(e, m) {
			return e, nil
		}
	}
	return "", nil // nothing, or a name that isn't in the list
}

// Small models put the addressee into titles ("Gehaltsmitteilung Herrn
// Max Mustermann für Juli"); the name is on every letter, it says nothing.
var salutation = regexp.MustCompile(`(?:\b(?:Herrn?|Frau|Mr\.?|Mrs\.?|Ms\.?)\s+)(?:\p{Lu}[\p{L}'-]*\.?\s*){1,3}`)

func dropSalutation(s string) string {
	return strings.Join(strings.Fields(salutation.ReplaceAllString(s, " ")), " ")
}

// formWords appear in form fields and signature lines, which small models
// sometimes take for the sender.
var formWords = regexp.MustCompile(`(?i)\b(unterschrift|signature|datum|date|ort)\b`)

// looksLikeName rejects senders made of OCR debris ("WE R A i P S -") or
// form fields ("Ort, Datum Unterschrift").
func looksLikeName(s string) bool {
	if s == "" || formWords.MatchString(s) {
		return false
	}
	words := strings.Fields(s)
	if len(words) <= 2 {
		return true // "O2", "1&1", "AOK Nordwest"
	}
	letters, total := 0, 0
	long := false
	for _, w := range words {
		n := 0
		for _, r := range w {
			total++
			if unicode.IsLetter(r) {
				letters++
				n++
			}
		}
		if n >= 3 {
			long = true
		}
	}
	return long && letters*10 >= total*6
}

func clean(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(s, `"'.,;: `)
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}

// Check reports whether Ollama is reachable and has the model.
func (c *Client) Check(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/api/tags", nil)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("can't reach Ollama at %s: %w", c.URL, err)
	}
	defer resp.Body.Close()
	var r struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return err
	}
	var have []string
	for _, m := range r.Models {
		if m.Name == c.Model || m.Name == c.Model+":latest" {
			return nil
		}
		have = append(have, m.Name)
	}
	return fmt.Errorf("model %q is not installed in Ollama (run: ollama pull %s; installed: %s)", c.Model, c.Model, strings.Join(have, ", "))
}

// Model is a model installed in Ollama.
type Model struct {
	Name string  `json:"name"`
	GB   float64 `json:"gb"` // download size
}

// Models lists the models installed in the Ollama at url.
func Models(ctx context.Context, url string) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(url, "/")+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach Ollama at %s", url)
	}
	defer resp.Body.Close()
	var r struct {
		Models []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Details struct {
				Families []string `json:"families"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("%s doesn't answer like Ollama: %w", url, err)
	}
	out := []Model{}
	for _, m := range r.Models {
		// Embedding models (BERT and friends) can't write answers.
		if strings.Contains(m.Name, "embed") || slices.ContainsFunc(m.Details.Families, func(f string) bool { return strings.Contains(f, "bert") }) {
			continue
		}
		out = append(out, Model{Name: strings.TrimSuffix(m.Name, ":latest"), GB: float64(m.Size) / (1 << 30)})
	}
	return out, nil
}

// Recommended models, best first, with the GPU memory (GB) they need to run
// at a decent speed next to a desktop, which takes a few GB itself. All
// handle German and English letters well. Picked by comparing them on a
// real archive (December 2026): gemma4:e4b got senders, types and titles
// right more often than qwen2.5:7b and qwen3:8b, and was the fastest.
var Recommended = []struct {
	Name   string
	NeedGB float64
}{
	{"qwen3.6:35b-a3b", 20},
	{"gemma4:e4b", 6},
	{"gemma4:e2b", 0},
}

// Suggest picks the model to offer: the best recommended one that is
// already installed, otherwise the best that fits the GPU memory (0 =
// unknown, then the small one). download tells whether it must be fetched.
func SuggestModel(installed []Model, gpuGB float64) (name string, download bool) {
	for _, r := range Recommended {
		if gpuGB > 0 && gpuGB < r.NeedGB {
			continue // installed, but too big for this card: it would crawl
		}
		for _, m := range installed {
			if m.Name == r.Name {
				return r.Name, false
			}
		}
	}
	for _, r := range Recommended {
		if gpuGB >= r.NeedGB {
			return r.Name, true
		}
	}
	return Recommended[len(Recommended)-1].Name, true
}

// Pull downloads a model into Ollama, calling progress with what Ollama
// reports (a status text and, while downloading, bytes done and total).
func Pull(ctx context.Context, url, model string, progress func(status string, done, total int64)) error {
	body, _ := json.Marshal(map[string]any{"model": model, "stream": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(url, "/")+"/api/pull", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("can't reach Ollama at %s", url)
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Status    string `json:"status"`
			Completed int64  `json:"completed"`
			Total     int64  `json:"total"`
			Error     string `json:"error"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return errors.New(m.Error)
		}
		progress(m.Status, m.Completed, m.Total)
	}
}
